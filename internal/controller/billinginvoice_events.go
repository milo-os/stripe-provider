// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"time"

	"github.com/shopspring/decimal"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// PaymentAttemptsReportedAnnotation, on a StripeInvoice that writes a
// billing Invoice, is how many of Stripe's attempts to charge it the
// activity timeline has covered, so a failed one isn't recorded twice.
const PaymentAttemptsReportedAnnotation = "stripe.billing.miloapis.com/payment-attempts-reported"

// minDueDateMove is how far a due date has to move to be worth an entry on
// the timeline. People move due dates by days.
const minDueDateMove = 12 * time.Hour

// invoiceEvent is an activity timeline Event to record on an Invoice. The
// reasons and annotation keys are billing's; see api/v1alpha1/events.go in
// go.miloapis.com/billing.
//
// The message has to differ between two events with the same reason on one
// Invoice: the recorder counts events that read the same as one event seen
// again, and keeps the first one's detail.
type invoiceEvent struct {
	reason    string
	eventType string
	message   string
	detail    map[string]string
	// staffOnly events are recorded without the organization's scope
	// annotations, so they only reach the platform timeline.
	staffOnly bool
}

// recordInvoiceEvents records events on inv, on its organization's
// timeline unless they're staff-only. A nil recorder records nothing.
func recordInvoiceEvents(recorder record.EventRecorder, inv *billingv1alpha1.Invoice, events ...invoiceEvent) {
	if recorder == nil {
		return
	}
	for _, e := range events {
		annotations := map[string]string{}
		if !e.staffOnly {
			maps.Copy(annotations, billingv1alpha1.OrganizationScopeAnnotations(inv.Namespace))
		}
		maps.Copy(annotations, e.detail)
		recorder.AnnotatedEventf(inv, annotations, e.eventType, e.reason, "%s", e.message)
	}
}

// invoiceEventDetail is the annotations every invoice event carries, plus
// the key and value pairs in extra that have a value.
func invoiceEventDetail(inv *billingv1alpha1.Invoice, extra ...string) map[string]string {
	detail := map[string]string{billingv1alpha1.EventAnnotationBillingAccount: inv.Spec.BillingAccountRef.Name}
	if !inv.Spec.Period.Start.IsZero() {
		detail[billingv1alpha1.EventAnnotationPeriodStart] = billingv1alpha1.EventTime(inv.Spec.Period.Start.Time)
	}
	pairs := append([]string{
		billingv1alpha1.EventAnnotationCurrency, inv.Status.CurrencyCode,
		billingv1alpha1.EventAnnotationInvoiceNumber, inv.Status.Number,
	}, extra...)
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			detail[pairs[i]] = pairs[i+1]
		}
	}
	return detail
}

// invoiceStatusEvents is the timeline events for an Invoice whose status
// went from before to inv.Status, the same ones openmeter-provider records
// for the invoices it projects. It's called only once the new status is
// written, so each change is recorded once.
//
// uncollectible says a Void invoice was written off rather than voided.
func invoiceStatusEvents(inv *billingv1alpha1.Invoice, before billingv1alpha1.InvoiceStatus, uncollectible bool) []invoiceEvent {
	after := inv.Status
	var events []invoiceEvent
	add := func(eventType, reason, message string, extra ...string) {
		events = append(events, invoiceEvent{reason: reason, eventType: eventType, message: message, detail: invoiceEventDetail(inv, extra...)})
	}

	if before.Phase == "" && after.Phase != "" && after.Phase != billingv1alpha1.InvoicePhaseVoid {
		due := ""
		if after.DueDate != nil {
			due = billingv1alpha1.EventTime(after.DueDate.Time)
		}
		credit, amountDue := creditUsedBy(inv), ""
		if credit != "" {
			amountDue = after.AmountDue
		}
		add(corev1.EventTypeNormal, billingv1alpha1.EventReasonInvoiceIssued, "Invoice issued.",
			billingv1alpha1.EventAnnotationAmount, after.Total,
			billingv1alpha1.EventAnnotationCredit, credit,
			billingv1alpha1.EventAnnotationAmountDue, amountDue,
			billingv1alpha1.EventAnnotationDueDate, due)
	}

	if after.Phase != before.Phase {
		switch after.Phase {
		case billingv1alpha1.InvoicePhasePaid:
			amount, credit := after.AmountPaid, ""
			if !positive(amount) {
				// Nothing was paid: the account's credit covered it, or it
				// was settled outside Stripe.
				amount = after.Total
				if credit = creditUsedBy(inv); credit != "" {
					amount = credit
				}
			}
			add(corev1.EventTypeNormal, billingv1alpha1.EventReasonInvoicePaymentSucceeded, "Invoice paid.",
				billingv1alpha1.EventAnnotationAmount, amount,
				billingv1alpha1.EventAnnotationCredit, credit)
		case billingv1alpha1.InvoicePhasePastDue:
			// It can fall due again, if its due date is moved.
			message := "Invoice is past due."
			if after.DueDate != nil {
				message = fmt.Sprintf("Invoice is past due: it was due %s.", billingv1alpha1.EventTime(after.DueDate.Time))
			}
			add(corev1.EventTypeWarning, billingv1alpha1.EventReasonInvoicePastDue, message,
				billingv1alpha1.EventAnnotationAmountDue, after.AmountDue)
		case billingv1alpha1.InvoicePhaseVoid:
			switch {
			case before.Phase == "":
				// Voided before anyone was shown it.
			case uncollectible:
				add(corev1.EventTypeWarning, billingv1alpha1.EventReasonInvoiceMarkedUncollectible, "Invoice marked uncollectible.",
					billingv1alpha1.EventAnnotationAmountDue, after.AmountDue)
			default:
				credit := ""
				if positive(before.CreditsApplied) {
					credit = before.CreditsApplied
				}
				add(corev1.EventTypeNormal, billingv1alpha1.EventReasonInvoiceVoided, "Invoice voided.",
					billingv1alpha1.EventAnnotationCredit, credit)
			}
		}
	}

	if dueDateMoved(before, after) {
		from, to := billingv1alpha1.EventTime(before.DueDate.Time), billingv1alpha1.EventTime(after.DueDate.Time)
		add(corev1.EventTypeNormal, billingv1alpha1.EventReasonInvoiceDueDateChanged,
			fmt.Sprintf("Invoice due date changed from %s to %s.", from, to),
			billingv1alpha1.EventAnnotationDueDate, to,
			billingv1alpha1.EventAnnotationPreviousDueDate, from)
	}

	if awaitingPayment(after) && positive(after.AmountPaid) && positive(after.AmountDue) && amountOf(after.AmountPaid).GreaterThan(amountOf(before.AmountPaid)) {
		add(corev1.EventTypeNormal, billingv1alpha1.EventReasonInvoicePartiallyPaid,
			fmt.Sprintf("Invoice partly paid: %s so far.", after.AmountPaid),
			billingv1alpha1.EventAnnotationAmountPaid, after.AmountPaid,
			billingv1alpha1.EventAnnotationAmountDue, after.AmountDue)
	}
	return events
}

// reportPaymentAttempt records Stripe's latest attempt to charge inv, if it
// failed or waits on the card holder and hasn't been recorded. The attempts
// covered are noted on si first, so one is never recorded twice; if the
// provider stops between the two, that entry is lost. It returns result, or
// when to try again.
func (r *BillingInvoiceReconciler) reportPaymentAttempt(ctx context.Context, inv *billingv1alpha1.Invoice, si *stripev1alpha1.StripeInvoice, result ctrl.Result) (ctrl.Result, error) {
	// On an invoice that's no longer open, the attempt succeeded or Stripe
	// stopped trying, which the status events cover.
	attempts := si.Status.PaymentAttempts
	reported, _ := strconv.ParseInt(si.Annotations[PaymentAttemptsReportedAnnotation], 10, 64)
	if si.Status.State != stripev1alpha1.StripeInvoiceStateOpen || attempts <= reported {
		return result, nil
	}
	event, decided := paymentAttemptEvent(inv, si)
	if !decided {
		// Stripe's events have it read again once it is.
		return result, nil
	}

	base := si.DeepCopy()
	if si.Annotations == nil {
		si.Annotations = map[string]string{}
	}
	si.Annotations[PaymentAttemptsReportedAnnotation] = strconv.FormatInt(attempts, 10)
	if err := r.Client.Patch(ctx, si, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, fmt.Errorf("noting the payment attempts reported on StripeInvoice %s: %w", si.Name, err)
	}
	if event != nil {
		recordInvoiceEvents(r.Recorder, inv, *event)
	}
	return result, nil
}

// paymentAttemptEvent is the event for the latest attempt to charge an open
// invoice, nil when it didn't fail, and whether the attempt is decided: a
// bank debit takes days to clear.
func paymentAttemptEvent(inv *billingv1alpha1.Invoice, si *stripev1alpha1.StripeInvoice) (*invoiceEvent, bool) {
	return latestPaymentAttemptEvent(inv, si.Status.Payments, si.Status.PaymentAttempts, si.Status.NextPaymentAttempt, inv.Status.AmountDue)
}

// latestPaymentAttemptEvent is paymentAttemptEvent for an invoice with
// payments, Stripe's count of attempts to charge it, when it tries next, and
// amountDue still to pay.
func latestPaymentAttemptEvent(
	inv *billingv1alpha1.Invoice,
	payments []stripev1alpha1.StripeInvoicePayment,
	attempts int64,
	nextAttempt *metav1.Time,
	amountDue string,
) (*invoiceEvent, bool) {
	var latest *stripev1alpha1.StripeInvoicePayment
	for i := range payments {
		if p := &payments[i]; latest == nil || !p.Time.Before(&latest.Time) {
			latest = p
		}
	}
	// With no payment at all, there was nothing to charge.
	reason := string(billingv1alpha1.DeclineReasonDeclined)
	if latest != nil {
		switch latest.Status {
		case stripev1alpha1.StripeInvoicePaymentStatusPending:
			if !latest.ActionRequired {
				return nil, false
			}
			return &invoiceEvent{
				reason:    billingv1alpha1.EventReasonInvoicePaymentActionRequired,
				eventType: corev1.EventTypeWarning,
				message:   fmt.Sprintf("Payment attempt %d needs the card holder to confirm it.", attempts),
				detail:    invoiceEventDetail(inv, billingv1alpha1.EventAnnotationAmount, amountDue),
			}, true
		case stripev1alpha1.StripeInvoicePaymentStatusFailed:
			if latest.FailureReason != "" {
				reason = latest.FailureReason
			}
		default:
			// A payment went through and left some of the invoice unpaid.
			return nil, true
		}
	}
	next := ""
	if nextAttempt != nil {
		next = billingv1alpha1.EventTime(nextAttempt.Time)
	}
	return &invoiceEvent{
		reason:    billingv1alpha1.EventReasonInvoicePaymentFailed,
		eventType: corev1.EventTypeWarning,
		message:   fmt.Sprintf("Payment attempt %d failed.", attempts),
		detail: invoiceEventDetail(inv,
			billingv1alpha1.EventAnnotationAmount, amountDue,
			billingv1alpha1.EventAnnotationDeclineReason, reason,
			billingv1alpha1.EventAnnotationNextAttempt, next),
	}, true
}

// creditUsedBy is how much of the account's credit came off an issued
// invoice, "" for none. The invoice is issued moments before that's settled,
// so until then it's what was neither paid nor is still due.
func creditUsedBy(inv *billingv1alpha1.Invoice) string {
	if len(inv.Spec.Credits) == 0 {
		return ""
	}
	s := inv.Status
	used := amountOf(s.CreditsApplied)
	if s.CreditsApplied == "" {
		used = amountOf(s.Total).Sub(amountOf(s.AmountPaid)).Sub(amountOf(s.AmountDue))
	}
	if !used.IsPositive() {
		return ""
	}
	return used.StringFixed(2)
}

// awaitingPayment reports whether an invoice has been issued and is still
// to be paid.
func awaitingPayment(s billingv1alpha1.InvoiceStatus) bool {
	return s.Phase == billingv1alpha1.InvoicePhaseOpen || s.Phase == billingv1alpha1.InvoicePhasePastDue
}

// dueDateMoved reports whether an invoice that was and is still to be paid
// has a new due date.
func dueDateMoved(before, after billingv1alpha1.InvoiceStatus) bool {
	if !awaitingPayment(before) || !awaitingPayment(after) || before.DueDate == nil || after.DueDate == nil {
		return false
	}
	return after.DueDate.Sub(before.DueDate.Time).Abs() >= minDueDateMove
}

// amountOf is a status amount, zero when it's unset.
func amountOf(s string) decimal.Decimal {
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero
	}
	return d
}

func positive(s string) bool { return amountOf(s).IsPositive() }
