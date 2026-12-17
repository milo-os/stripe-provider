// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"
)

const (
	// invoiceRefreshInterval is how often an invoice that's still open is
	// read from Stripe again, so a missed event only delays its state.
	invoiceRefreshInterval = 6 * time.Hour

	// paymentSettleInterval is how often an invoice that was just paid is
	// read again while another of its payments is pending, for
	// paymentSettleWindow. When two payments cover an invoice, Stripe says
	// it's paid a few seconds before it settles the second.
	paymentSettleInterval = time.Minute
	paymentSettleWindow   = 10 * time.Minute

	// StripeInvoiceRefreshAnnotation is touched by the webhook on each of an
	// invoice's Stripe events, to have it read again at once.
	StripeInvoiceRefreshAnnotation = "stripe.billing.miloapis.com/refresh"
)

// reconcileInvoice writes a real invoice: its Stripe draft is kept in step
// with the spec's lines until spec.finalize, when it's finalized, and then
// its state is read from Stripe until it's paid, voided or uncollectible.
// See docs/architecture/invoicing.md#invoice-controller.
func (r *StripeInvoiceReconciler) reconcileInvoice(ctx context.Context, inv *stripev1alpha1.StripeInvoice) (ctrl.Result, error) {
	if controllerutil.AddFinalizer(inv, StripeInvoiceDraftFinalizer) {
		if err := r.Client.Update(ctx, inv); err != nil {
			return ctrl.Result{}, fmt.Errorf("adding finalizer: %w", err)
		}
	}
	stripe, err := r.buildStripeClient(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	if !invoiceFinalized(inv) && inv.Status.State != stripev1alpha1.StripeInvoiceStateDeleted {
		// The draft is written again just before it's finalized, even if
		// nothing changed here, so a line someone added or removed in the
		// Stripe dashboard is put right rather than billed.
		if needsSync(inv) || inv.Spec.Finalize {
			result, waiting, err := r.syncInvoice(ctx, inv, stripe)
			if waiting != nil {
				return ctrl.Result{RequeueAfter: stripeInvoiceWaitRequeue}, r.setStatus(ctx, inv, func(s *stripev1alpha1.StripeInvoiceStatus) {
					setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionSynced, metav1.ConditionFalse, waiting.reason, waiting.message)
				})
			}
			if err != nil {
				return ctrl.Result{}, err
			}
			if result == nil {
				// The draft is gone from Stripe; status says so.
				return ctrl.Result{}, r.settleCredit(ctx, inv, stripe, nil)
			}
		}
		if inv.Spec.Finalize && apimeta.IsStatusConditionTrue(inv.Status.Conditions, stripev1alpha1.StripeInvoiceConditionSynced) {
			if err := r.ensureInvoicePrefix(ctx, inv, stripe); err != nil {
				return ctrl.Result{}, errors.Join(err, r.setStatus(ctx, inv, func(s *stripev1alpha1.StripeInvoiceStatus) {
					setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionFinalized, metav1.ConditionFalse, "NumberingFailed", stripeinternal.ErrorMessage(err))
				}))
			}
			if err := r.giveCredit(ctx, inv, stripe); err != nil {
				return ctrl.Result{}, errors.Join(err, r.setStatus(ctx, inv, func(s *stripev1alpha1.StripeInvoiceStatus) {
					setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionFinalized, metav1.ConditionFalse, "CreditFailed", stripeinternal.ErrorMessage(err))
				}))
			}
			result, err := stripe.FinalizeInvoice(ctx, inv.Status.InvoiceID)
			if err != nil {
				return ctrl.Result{}, errors.Join(err, r.setStatus(ctx, inv, func(s *stripev1alpha1.StripeInvoiceStatus) {
					setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionFinalized, metav1.ConditionFalse, "StripeError", stripeinternal.ErrorMessage(err))
				}))
			}
			if err := r.setStatus(ctx, inv, func(s *stripev1alpha1.StripeInvoiceStatus) { applyInvoiceState(s, inv, result, r.now()) }); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.settleCredit(ctx, inv, stripe, result); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: invoiceRefreshInterval}, nil
		}
	}

	return r.refreshInvoice(ctx, inv, stripe)
}

// ensureInvoicePrefix has the account's Stripe customer number its invoices
// with the account's customer number before one is finalized, when invoice
// numbers are turned on. An invoice is never finalized on a random prefix
// because this failed: the error stops the finalize.
func (r *StripeInvoiceReconciler) ensureInvoicePrefix(ctx context.Context, inv *stripev1alpha1.StripeInvoice, stripe stripeInvoicer) error {
	if r.Customers == nil {
		return nil
	}
	key := types.NamespacedName{Namespace: inv.Namespace, Name: inv.Spec.BillingAccountRef.Name}
	return r.Customers.EnsureInvoicePrefix(ctx, stripe, r.ProviderConfigName, key, func(n int64) {
		r.event(inv, "Warning", "CustomerNumberRefused",
			fmt.Sprintf("Stripe refused customer number %d as already taken; handing out the next one", n))
	})
}

// syncInvoice writes the draft and its lines, and reads back Stripe's
// amounts. It returns no result when the draft is gone from Stripe, having
// recorded that.
func (r *StripeInvoiceReconciler) syncInvoice(ctx context.Context, inv *stripev1alpha1.StripeInvoice, stripe stripeInvoicer) (*stripeinternal.InvoiceResult, *waitReason, error) {
	draft, waiting, err := r.invoiceDraft(ctx, inv)
	if err != nil || waiting != nil {
		return nil, waiting, err
	}
	result, err := stripe.EnsureDraftInvoice(ctx, inv.Status.InvoiceID, *draft)
	if errors.Is(err, stripeinternal.ErrInvoiceMissing) {
		return nil, nil, r.setStatus(ctx, inv, func(s *stripev1alpha1.StripeInvoiceStatus) {
			s.State = stripev1alpha1.StripeInvoiceStateDeleted
			setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionSynced, metav1.ConditionFalse, "Deleted",
				fmt.Sprintf("Stripe draft %s was deleted in Stripe", inv.Status.InvoiceID))
		})
	}
	if err != nil {
		return nil, nil, errors.Join(err, r.setStatus(ctx, inv, func(s *stripev1alpha1.StripeInvoiceStatus) {
			if result != nil && result.ID != "" {
				// Recorded so the next attempt, and the finalizer, find it.
				s.InvoiceID = result.ID
			}
			setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionSynced, metav1.ConditionFalse, syncErrorReason(err), stripeinternal.ErrorMessage(err))
		}))
	}
	return result, nil, r.setStatus(ctx, inv, func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.InvoiceID = result.ID
		s.DashboardURL = stripe.DashboardInvoiceURL(result.ID)
		applyAmounts(s, result)
		applyInvoiceState(s, inv, result, r.now())
		if result.Status != "draft" {
			// Finalized in Stripe by someone else: its lines are what they are.
			setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionSynced, metav1.ConditionFalse, "Finalized",
				"The invoice was finalized in Stripe before its lines were last written")
			return
		}
		s.LinesHash = linesHash(inv.Spec.Lines)
		r.setAmountsMatch(s, inv, result)
		if apimeta.IsStatusConditionTrue(s.Conditions, stripev1alpha1.StripeInvoiceConditionAmountsMatch) {
			setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionSynced, metav1.ConditionTrue, "Synced",
				"The Stripe draft holds the invoice's lines")
		} else {
			msg := apimeta.FindStatusCondition(s.Conditions, stripev1alpha1.StripeInvoiceConditionAmountsMatch).Message
			setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionSynced, metav1.ConditionFalse, "AmountsDiffer", msg)
		}
	})
}

// refreshInvoice reads the invoice's state from Stripe, so a change made
// there (finalized, paid, voided, or a draft deleted) reaches status, and
// keeps reading it every few hours until it's settled: paid or void, with
// no payment, refund or dispute still undecided.
func (r *StripeInvoiceReconciler) refreshInvoice(ctx context.Context, inv *stripev1alpha1.StripeInvoice, stripe stripeInvoicer) (ctrl.Result, error) {
	if inv.Status.State == stripev1alpha1.StripeInvoiceStateDeleted {
		return ctrl.Result{}, r.settleCredit(ctx, inv, stripe, nil)
	}
	if inv.Status.InvoiceID == "" {
		return ctrl.Result{}, nil
	}
	result, err := stripe.RetrieveInvoice(ctx, inv.Status.InvoiceID)
	if errors.Is(err, stripeinternal.ErrInvoiceMissing) && !invoiceFinalized(inv) {
		if err := r.setStatus(ctx, inv, func(s *stripev1alpha1.StripeInvoiceStatus) {
			s.State = stripev1alpha1.StripeInvoiceStateDeleted
			setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionSynced, metav1.ConditionFalse, "Deleted",
				fmt.Sprintf("Stripe draft %s was deleted in Stripe", inv.Status.InvoiceID))
		}); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.settleCredit(ctx, inv, stripe, nil)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	err = r.setStatus(ctx, inv, func(s *stripev1alpha1.StripeInvoiceStatus) {
		applyAmounts(s, result)
		applyInvoiceState(s, inv, result, r.now())
		if invoiceFinalized(&stripev1alpha1.StripeInvoice{Status: *s}) && s.LinesHash != "" && s.LinesHash != linesHash(inv.Spec.Lines) {
			setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionSynced, metav1.ConditionFalse, "Finalized",
				"The lines changed after the invoice was finalized; Stripe keeps the ones it was finalized with")
		}
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.settleCredit(ctx, inv, stripe, result); err != nil {
		return ctrl.Result{}, err
	}
	switch inv.Status.State {
	case stripev1alpha1.StripeInvoiceStatePaid, stripev1alpha1.StripeInvoiceStateVoid:
		if !unsettled(&inv.Status) {
			return ctrl.Result{}, nil
		}
		if paid := inv.Status.PaidAt; paid != nil && paymentPending(&inv.Status) && r.now().Sub(paid.Time) < paymentSettleWindow {
			return ctrl.Result{RequeueAfter: paymentSettleInterval}, nil
		}
	}
	return ctrl.Result{RequeueAfter: invoiceRefreshInterval}, nil
}

// unsettled reports whether a paid or void invoice still has something
// Stripe has yet to decide: a payment or a refund on its way, or a dispute or
// inquiry that isn't closed. It's read every few hours until they are, so a
// missed event doesn't leave a dispute open for good.
func unsettled(s *stripev1alpha1.StripeInvoiceStatus) bool {
	if paymentPending(s) {
		return true
	}
	for _, r := range s.Refunds {
		if r.Status == stripev1alpha1.StripeInvoiceRefundStatusPending {
			return true
		}
	}
	for _, d := range s.Disputes {
		if d.ClosedAt == nil {
			return true
		}
	}
	return false
}

// paymentPending reports whether one of the invoice's payments is pending.
func paymentPending(s *stripev1alpha1.StripeInvoiceStatus) bool {
	for _, p := range s.Payments {
		if p.Status == stripev1alpha1.StripeInvoicePaymentStatusPending {
			return true
		}
	}
	return false
}

// needsSync reports whether the draft has to be written: it never has been,
// its lines or the rest of its spec (such as its due days) changed, or the
// last attempt didn't finish. Asking for it to be finalized isn't a change
// to write.
func needsSync(inv *stripev1alpha1.StripeInvoice) bool {
	synced := apimeta.FindStatusCondition(inv.Status.Conditions, stripev1alpha1.StripeInvoiceConditionSynced)
	return inv.Status.InvoiceID == "" ||
		inv.Status.LinesHash != linesHash(inv.Spec.Lines) ||
		synced == nil || synced.Status != metav1.ConditionTrue ||
		synced.ObservedGeneration != inv.Generation
}

func invoiceFinalized(inv *stripev1alpha1.StripeInvoice) bool {
	switch inv.Status.State {
	case "", stripev1alpha1.StripeInvoiceStateDraft, stripev1alpha1.StripeInvoiceStateDeleted:
		return false
	}
	return true
}

// setCollection has the invoice charged or sent by the account's payment
// arrangement: sent on payment terms, due the invoice's own days later when
// it sets them, else the account's net days; otherwise charged to the
// default payment method, and the invoice's days are ignored.
func (r *StripeInvoiceReconciler) setCollection(ctx context.Context, inv *stripev1alpha1.StripeInvoice, draft *stripeinternal.InvoiceDraft) error {
	var account billingv1alpha1.BillingAccount
	key := types.NamespacedName{Namespace: inv.Namespace, Name: inv.Spec.BillingAccountRef.Name}
	if err := r.Client.Get(ctx, key, &account); err != nil {
		if apierrors.IsNotFound(err) {
			draft.CollectionMethod = stripeinternal.CollectionChargeAutomatically
			return nil
		}
		return fmt.Errorf("getting BillingAccount %s: %w", key, err)
	}
	draft.CollectionMethod = stripeinternal.CollectionChargeAutomatically
	if hasInvoiceArrangement(&account) {
		draft.CollectionMethod = stripeinternal.CollectionSendInvoice
		draft.DaysUntilDue = int64(billingv1alpha1.StandardPaymentTermsNetDays)
		if terms := account.Status.PaymentArrangement.Invoice; terms != nil && terms.NetDays > 0 {
			draft.DaysUntilDue = int64(terms.NetDays)
		}
		if days := inv.Spec.DaysUntilDue; days != nil && *days > 0 {
			draft.DaysUntilDue = int64(*days)
		}
	}
	return nil
}

// applyAmounts copies Stripe's amounts into status. Stripe doesn't return
// the tax code a line was written with, so a result that was only read
// leaves each line the code recorded when it was last written.
func applyAmounts(s *stripev1alpha1.StripeInvoiceStatus, result *stripeinternal.InvoiceResult) {
	taxCodes := map[string]string{}
	for _, l := range s.Lines {
		taxCodes[l.Key] = l.TaxCode
	}
	s.Subtotal = majorUnits(result.Subtotal)
	s.Discount = majorUnits(result.Discount)
	s.Tax = majorUnits(result.Tax)
	s.Total = majorUnits(result.Total)
	s.StartingBalance = majorUnits(result.StartingBalance)
	s.AmountDue = majorUnits(result.AmountDue)
	s.AmountPaid = majorUnits(result.AmountPaid)
	s.AmountRemaining = majorUnits(result.AmountRemaining)
	s.Taxes = invoiceTaxes(result)
	s.Lines = nil
	for _, l := range result.Lines {
		taxCode := l.TaxCode
		if !result.TaxCodesKnown {
			taxCode = taxCodes[l.Key]
		}
		s.Lines = append(s.Lines, stripev1alpha1.StripeInvoiceLineStatus{
			Key: l.Key, InvoiceItemID: l.InvoiceItemID,
			Amount: majorUnits(l.Amount), Discount: majorUnits(l.Discount), Tax: majorUnits(l.Tax),
			TaxCode: taxCode,
		})
	}
}

const (
	// These are the most of each that status holds, as its schema allows.
	maxStatusTaxes       = 50
	maxStatusPayments    = 50
	maxStatusCreditNotes = 50
	maxStatusRefunds     = 50
	maxStatusDisputes    = 20
)

// newest is the last limit of items, which are oldest first.
func newest[T any](items []T, limit int) []T {
	if len(items) > limit {
		return items[len(items)-limit:]
	}
	return items
}

// invoiceTaxes is Stripe's breakdown of the invoice's tax, for status.
func invoiceTaxes(result *stripeinternal.InvoiceResult) []stripev1alpha1.StripeInvoiceTax {
	var out []stripev1alpha1.StripeInvoiceTax
	for _, t := range result.Taxes {
		if len(out) == maxStatusTaxes {
			break
		}
		out = append(out, stripev1alpha1.StripeInvoiceTax{
			Name: t.Name, Jurisdiction: t.Jurisdiction, Country: t.Country, State: t.State,
			Rate: t.Rate, TaxableAmount: majorUnits(t.TaxableAmount), Amount: majorUnits(t.Amount),
			TaxabilityReason: t.TaxabilityReason,
		})
	}
	return out
}

// invoicePayments is the invoice's payments, oldest first, for status. An
// invoice with more than status holds keeps its newest.
func invoicePayments(result *stripeinternal.InvoiceResult) []stripev1alpha1.StripeInvoicePayment {
	var out []stripev1alpha1.StripeInvoicePayment
	for _, p := range newest(result.Payments, maxStatusPayments) {
		payment := stripev1alpha1.StripeInvoicePayment{
			ID: p.ID, Status: p.Status, Amount: majorUnits(p.Amount), Time: metav1.NewTime(p.Time),
			FailureReason: string(p.FailureReason), ActionRequired: p.ActionRequired, Reference: p.Reference,
		}
		if m := p.Method; m != nil {
			payment.Method = &stripev1alpha1.StripeInvoicePaymentMethod{
				Type: m.Type, Brand: m.Brand, Last4: m.Last4, BankName: m.BankName,
				StripePaymentMethodID: m.PaymentMethodID,
			}
		}
		out = append(out, payment)
	}
	return out
}

// invoiceCreditNotes is the invoice's credit notes, oldest first, for
// status.
func invoiceCreditNotes(result *stripeinternal.InvoiceResult) []stripev1alpha1.StripeInvoiceCreditNote {
	var out []stripev1alpha1.StripeInvoiceCreditNote
	for _, n := range newest(result.CreditNotes, maxStatusCreditNotes) {
		out = append(out, stripev1alpha1.StripeInvoiceCreditNote{
			ID: n.ID, Number: n.Number, Status: n.Status, Amount: majorUnits(n.Amount),
			IssuedAt: metav1.NewTime(n.IssuedAt), VoidedAt: metaTime(n.VoidedAt), Reason: n.Reason, Memo: n.Memo,
		})
	}
	return out
}

// invoiceRefunds is the refunds of the invoice's payments, oldest first,
// for status.
func invoiceRefunds(result *stripeinternal.InvoiceResult) []stripev1alpha1.StripeInvoiceRefund {
	var out []stripev1alpha1.StripeInvoiceRefund
	for _, r := range newest(result.Refunds, maxStatusRefunds) {
		out = append(out, stripev1alpha1.StripeInvoiceRefund{
			ID: r.ID, Status: r.Status, Amount: majorUnits(r.Amount), Time: metav1.NewTime(r.Time),
			PaymentID: r.PaymentID, CreditNoteID: r.CreditNoteID, Reason: r.Reason,
		})
	}
	return out
}

// invoiceDisputes is the disputes of the invoice's payments, oldest first,
// for status.
//
// Stripe keeps no time for when a dispute was lost or an inquiry closed. A
// closed dispute Stripe gives no time for keeps the closedAt status
// already has for it, and otherwise takes now: the first time it's read
// closed, which Stripe's charge.dispute.closed event makes moments after.
func invoiceDisputes(result *stripeinternal.InvoiceResult, had []stripev1alpha1.StripeInvoiceDispute, now time.Time) []stripev1alpha1.StripeInvoiceDispute {
	closedAt := map[string]*metav1.Time{}
	for _, d := range had {
		closedAt[d.ID] = d.ClosedAt
	}
	var out []stripev1alpha1.StripeInvoiceDispute
	for _, d := range newest(result.Disputes, maxStatusDisputes) {
		dispute := stripev1alpha1.StripeInvoiceDispute{
			ID: d.ID, Status: d.Status, Amount: majorUnits(d.Amount), OpenedAt: metav1.NewTime(d.OpenedAt),
			PaymentID: d.PaymentID, Reason: d.Reason,
		}
		switch {
		case !d.Closed:
		case !d.ClosedAt.IsZero():
			dispute.ClosedAt = metaTime(d.ClosedAt)
		case closedAt[d.ID] != nil:
			dispute.ClosedAt = closedAt[d.ID]
		default:
			dispute.ClosedAt = metaTime(now.Truncate(time.Second))
		}
		out = append(out, dispute)
	}
	return out
}

// applyInvoiceState copies where the invoice stands in Stripe into status.
//
// now dates a dispute Stripe has closed without saying when: see
// invoiceDisputes.
func applyInvoiceState(s *stripev1alpha1.StripeInvoiceStatus, inv *stripev1alpha1.StripeInvoice, result *stripeinternal.InvoiceResult, now time.Time) {
	s.State = invoiceState(result.Status)
	s.Number = result.Number
	s.HostedInvoiceURL = result.HostedInvoiceURL
	s.FinalizedAt = metaTime(result.FinalizedAt)
	s.PaidAt = metaTime(result.PaidAt)
	s.DueDate = metaTime(result.DueDate)
	s.PaymentAttempts = result.AttemptCount
	s.NextPaymentAttempt = metaTime(result.NextPaymentAttempt)
	s.VoidedAt = metaTime(result.VoidedAt)
	s.MarkedUncollectibleAt = metaTime(result.MarkedUncollectibleAt)
	s.Payments = invoicePayments(result)
	s.CreditNotes = invoiceCreditNotes(result)
	s.Refunds = invoiceRefunds(result)
	s.Disputes = invoiceDisputes(result, s.Disputes, now)
	s.AmountPaid = majorUnits(result.AmountPaid)
	s.AmountRemaining = majorUnits(result.AmountRemaining)
	if invoiceFinalized(&stripev1alpha1.StripeInvoice{Status: *s}) {
		setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionFinalized, metav1.ConditionTrue, "Finalized",
			fmt.Sprintf("Stripe finalized invoice %s", result.Number))
	}
	switch {
	case s.State == stripev1alpha1.StripeInvoiceStateOpen && result.AttemptCount > 0:
		msg := fmt.Sprintf("Stripe couldn't charge the invoice after %d attempt(s)", result.AttemptCount)
		if !result.NextPaymentAttempt.IsZero() {
			msg += "; it tries again at " + result.NextPaymentAttempt.Format(time.RFC3339)
		}
		setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionPaymentFailed, metav1.ConditionTrue, "PaymentFailed", msg)
	case apimeta.FindStatusCondition(s.Conditions, stripev1alpha1.StripeInvoiceConditionPaymentFailed) != nil:
		setCondition(s, inv, stripev1alpha1.StripeInvoiceConditionPaymentFailed, metav1.ConditionFalse, "NoFailure",
			"No payment attempt is failing")
	}
}

func invoiceState(stripeStatus string) stripev1alpha1.StripeInvoiceState {
	switch stripeStatus {
	case "open":
		return stripev1alpha1.StripeInvoiceStateOpen
	case "paid":
		return stripev1alpha1.StripeInvoiceStatePaid
	case "void":
		return stripev1alpha1.StripeInvoiceStateVoid
	case "uncollectible":
		return stripev1alpha1.StripeInvoiceStateUncollectible
	}
	return stripev1alpha1.StripeInvoiceStateDraft
}

func setCondition(s *stripev1alpha1.StripeInvoiceStatus, inv *stripev1alpha1.StripeInvoice, kind string, status metav1.ConditionStatus, reason, message string) {
	apimeta.SetStatusCondition(&s.Conditions, metav1.Condition{
		Type: kind, Status: status, Reason: reason, Message: message, ObservedGeneration: inv.Generation,
	})
}

func metaTime(t time.Time) *metav1.Time {
	if t.IsZero() {
		return nil
	}
	mt := metav1.NewTime(t)
	return &mt
}

// linesHash is a hash of the spec lines, to see when they change.
func linesHash(lines []stripev1alpha1.StripeInvoiceLine) string {
	b, _ := json.Marshal(lines)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// syncErrorReason is the condition reason for a failed write of the
// invoice: PrecisionLoss when a line was refused before reaching Stripe,
// because its amount can't be written to Stripe's decimal places.
func syncErrorReason(err error) string {
	if errors.Is(err, stripeinternal.ErrLinePrecision) {
		return "PrecisionLoss"
	}
	return "StripeError"
}
