// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// timeline is a recorder that keeps each event as the entry it makes:
// its reason, then the detail that isn't the same on all of them.
type timeline struct {
	t        *testing.T
	entries  []string
	messages map[string]bool
}

func (r *timeline) Event(runtime.Object, string, string, string) {
	r.t.Error("recorded an event without annotations")
}

func (r *timeline) Eventf(runtime.Object, string, string, string, ...any) {
	r.t.Error("recorded an event without annotations")
}

func (r *timeline) AnnotatedEventf(_ runtime.Object, annotations map[string]string, _, reason, format string, args ...any) {
	r.t.Helper()
	// The recorder would count an event that reads the same as an earlier
	// one as that one again.
	key := reason + fmt.Sprintf(format, args...)
	if r.messages[key] {
		r.t.Errorf("%s recorded twice with the same message", reason)
	}
	if r.messages == nil {
		r.messages = map[string]bool{}
	}
	r.messages[key] = true

	for k, want := range map[string]string{
		billingv1alpha1.ScopeTypeAnnotation:           "Organization",
		billingv1alpha1.ScopeNameAnnotation:           "acme",
		billingv1alpha1.EventAnnotationBillingAccount: "acme",
		billingv1alpha1.EventAnnotationPeriodStart:    "2026-12-15T00:00:00Z",
		billingv1alpha1.EventAnnotationCurrency:       "USD",
		billingv1alpha1.EventAnnotationInvoiceNumber:  "1042-0003",
	} {
		if annotations[k] != want {
			r.t.Errorf("%s: %s = %q, want %q", reason, k, annotations[k], want)
		}
	}
	entry := reason
	for _, k := range slices.Sorted(maps.Keys(annotations)) {
		switch k {
		case billingv1alpha1.ScopeTypeAnnotation, billingv1alpha1.ScopeNameAnnotation, billingv1alpha1.EventAnnotationBillingAccount,
			billingv1alpha1.EventAnnotationPeriodStart, billingv1alpha1.EventAnnotationCurrency, billingv1alpha1.EventAnnotationInvoiceNumber:
		default:
			entry += " " + strings.TrimPrefix(k, billingv1alpha1.EventAnnotationPrefix) + "=" + annotations[k]
		}
	}
	r.entries = append(r.entries, entry)
}

// invoiceOnTimeline is a billing invoice being written to Stripe, and its
// timeline.
type invoiceOnTimeline struct {
	t        *testing.T
	cl       client.Client
	timeline *timeline
	now      time.Time
}

// newInvoiceOnTimeline starts one that may use credit.
func newInvoiceOnTimeline(t *testing.T, credit ...billingv1alpha1.InvoiceCredit) *invoiceOnTimeline {
	t.Helper()
	inv := billingInvoice()
	inv.Spec.Credits = credit
	w := &invoiceOnTimeline{
		t: t, cl: billingInvoiceWorld(t, inv), timeline: &timeline{t: t},
		now: time.Date(2027, time.January, 15, 6, 0, 0, 0, time.UTC),
	}
	w.reconcile()
	return w
}

// reconcile reconciles twice: nothing is recorded again the second time.
func (w *invoiceOnTimeline) reconcile() {
	w.t.Helper()
	r := &BillingInvoiceReconciler{Client: w.cl, ProviderConfigName: "default", Recorder: w.timeline, Now: func() time.Time { return w.now }}
	for range 2 {
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: billingInvoiceNS, Name: "acme-2027-01-15"}}); err != nil {
			w.t.Fatal(err)
		}
	}
}

// stripe has Stripe report a change.
func (w *invoiceOnTimeline) stripe(change func(*stripev1alpha1.StripeInvoiceStatus)) {
	w.t.Helper()
	var si stripev1alpha1.StripeInvoice
	if err := w.cl.Get(context.Background(), types.NamespacedName{Namespace: billingInvoiceNS, Name: "billing-acme-2027-01-15"}, &si); err != nil {
		w.t.Fatal(err)
	}
	change(&si.Status)
	if err := w.cl.Status().Update(context.Background(), &si); err != nil {
		w.t.Fatal(err)
	}
	w.reconcile()
}

// expect checks what has been recorded since it was last called.
func (w *invoiceOnTimeline) expect(want ...string) {
	w.t.Helper()
	if !slices.Equal(w.timeline.entries, want) {
		w.t.Errorf("timeline:\n  %s\nwant:\n  %s", strings.Join(w.timeline.entries, "\n  "), strings.Join(want, "\n  "))
	}
	w.timeline.entries = nil
}

// open has Stripe finalize the invoice, due on due unless it's zero.
func (w *invoiceOnTimeline) open(due time.Time) {
	w.t.Helper()
	w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.InvoiceID, s.Number = stripev1alpha1.StripeInvoiceStateOpen, "in_123", "1042-0003"
		s.Total, s.AmountPaid, s.AmountRemaining = "1909.00", "0.00", "1909.00"
		s.DueDate = metaTime(due)
	})
}

func TestBillingInvoiceActivity_SentForPayment(t *testing.T) {
	w := newInvoiceOnTimeline(t)
	w.expect()

	w.open(time.Date(2027, time.February, 14, 0, 0, 0, 0, time.UTC))
	w.expect("InvoiceIssued amount=1909.00 due-date=2027-02-14T00:00:00Z")

	w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) { s.DueDate = metaTime(s.DueDate.AddDate(0, 0, 7)) })
	w.expect("InvoiceDueDateChanged due-date=2027-02-21T00:00:00Z previous-due-date=2027-02-14T00:00:00Z")
	w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) { s.DueDate = metaTime(s.DueDate.AddDate(0, 0, 7)) })
	w.expect("InvoiceDueDateChanged due-date=2027-02-28T00:00:00Z previous-due-date=2027-02-21T00:00:00Z")

	// Two part payments, which aren't failed attempts to charge it.
	for _, p := range []struct{ paid, due string }{{"500.00", "1409.00"}, {"900.00", "1009.00"}} {
		w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) {
			s.AmountPaid, s.AmountRemaining = p.paid, p.due
			s.PaymentAttempts++
			s.Payments = append(s.Payments, stripev1alpha1.StripeInvoicePayment{
				ID: "inpay_" + p.paid, Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: p.paid, Time: metav1.NewTime(w.now),
			})
		})
		w.expect("InvoicePartiallyPaid amount-due=" + p.due + " amount-paid=" + p.paid)
	}

	w.now = time.Date(2027, time.March, 1, 0, 0, 0, 0, time.UTC)
	w.reconcile()
	w.expect("InvoicePastDue amount-due=1009.00")

	w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State = stripev1alpha1.StripeInvoiceStatePaid
		s.AmountPaid, s.AmountRemaining = "1909.00", "0.00"
	})
	w.expect("InvoicePaymentSucceeded amount=1909.00")
}

func TestBillingInvoiceActivity_Charged(t *testing.T) {
	w := newInvoiceOnTimeline(t)
	w.open(time.Time{})
	w.expect("InvoiceIssued amount=1909.00")

	attempt := func(n int64, p stripev1alpha1.StripeInvoicePayment, next time.Time) {
		t.Helper()
		w.now = w.now.Add(24 * time.Hour)
		p.ID, p.Amount, p.Time = "inpay_1", "1909.00", metav1.NewTime(w.now)
		w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) {
			s.PaymentAttempts, s.NextPaymentAttempt = n, metaTime(next)
			s.Payments = []stripev1alpha1.StripeInvoicePayment{p}
		})
	}
	next := time.Date(2027, time.January, 19, 6, 0, 0, 0, time.UTC)
	pending, failed := stripev1alpha1.StripeInvoicePaymentStatusPending, stripev1alpha1.StripeInvoicePaymentStatusFailed

	// A bank debit isn't decided until it clears or doesn't.
	attempt(1, stripev1alpha1.StripeInvoicePayment{Status: pending}, time.Time{})
	w.expect()
	attempt(1, stripev1alpha1.StripeInvoicePayment{Status: failed, FailureReason: "InsufficientFunds"}, next)
	w.expect("InvoicePaymentFailed amount=1909.00 decline-reason=InsufficientFunds next-attempt=2027-01-19T06:00:00Z")

	// The same payment fails again: another attempt, another entry.
	attempt(2, stripev1alpha1.StripeInvoicePayment{Status: failed, FailureReason: "InsufficientFunds"}, next)
	w.expect("InvoicePaymentFailed amount=1909.00 decline-reason=InsufficientFunds next-attempt=2027-01-19T06:00:00Z")

	attempt(3, stripev1alpha1.StripeInvoicePayment{Status: pending, ActionRequired: true}, time.Time{})
	w.expect("InvoicePaymentActionRequired amount=1909.00")

	w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.PaymentAttempts = stripev1alpha1.StripeInvoiceStatePaid, 4
		s.AmountPaid, s.AmountRemaining = "1909.00", "0.00"
	})
	w.expect("InvoicePaymentSucceeded amount=1909.00")
}

// With nothing to charge, Stripe counts an attempt and makes no payment.
func TestBillingInvoiceActivity_NothingToCharge(t *testing.T) {
	w := newInvoiceOnTimeline(t)
	w.open(time.Time{})
	w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) { s.PaymentAttempts = 1 })
	w.expect("InvoiceIssued amount=1909.00", "InvoicePaymentFailed amount=1909.00 decline-reason=Declined")
}

func TestBillingInvoiceActivity_VoidedOrWrittenOff(t *testing.T) {
	w := newInvoiceOnTimeline(t)
	w.open(time.Time{})
	w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) { s.State = stripev1alpha1.StripeInvoiceStateVoid })
	w.expect("InvoiceIssued amount=1909.00", "InvoiceVoided")

	w = newInvoiceOnTimeline(t)
	w.open(time.Time{})
	w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) { s.State = stripev1alpha1.StripeInvoiceStateUncollectible })
	w.expect("InvoiceIssued amount=1909.00", "InvoiceMarkedUncollectible amount-due=1909.00")
}

func TestBillingInvoiceActivity_Credit(t *testing.T) {
	settled := func(applied string) func(*stripev1alpha1.StripeInvoiceStatus) {
		return func(s *stripev1alpha1.StripeInvoiceStatus) { s.CreditsApplied = applied }
	}
	open := func(w *invoiceOnTimeline, remaining, applied string) {
		w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) {
			s.State, s.InvoiceID, s.Number = stripev1alpha1.StripeInvoiceStateOpen, "in_123", "1042-0003"
			s.Total, s.AmountPaid, s.AmountRemaining, s.CreditsApplied = "1909.00", "0.00", remaining, applied
		})
	}
	grant := billingv1alpha1.InvoiceCredit{Grant: "outage", Amount: "40.00"}

	// Issued before what it used is settled, then paid, or voided.
	w := newInvoiceOnTimeline(t, grant)
	open(w, "1869.00", "")
	w.expect("InvoiceIssued amount=1909.00 amount-due=1869.00 credit=40.00")
	w.stripe(settled("40.00"))
	w.expect()
	w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.AmountPaid, s.AmountRemaining = stripev1alpha1.StripeInvoiceStatePaid, "1869.00", "0.00"
	})
	w.expect("InvoicePaymentSucceeded amount=1869.00")

	w = newInvoiceOnTimeline(t, grant)
	open(w, "1869.00", "40.00")
	w.expect("InvoiceIssued amount=1909.00 amount-due=1869.00 credit=40.00")
	w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) { s.State = stripev1alpha1.StripeInvoiceStateVoid })
	w.stripe(settled("0.00"))
	w.expect("InvoiceVoided credit=40.00")

	// It covers the whole invoice, which Stripe marks paid straight away.
	w = newInvoiceOnTimeline(t, billingv1alpha1.InvoiceCredit{Grant: "outage", Amount: "5000.00"})
	w.stripe(func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.InvoiceID, s.Number = stripev1alpha1.StripeInvoiceStatePaid, "in_123", "1042-0003"
		s.Total, s.AmountPaid, s.AmountRemaining = "1909.00", "0.00", "0.00"
	})
	w.expect("InvoiceIssued amount=1909.00 amount-due=0 credit=1909.00", "InvoicePaymentSucceeded amount=1909.00 credit=1909.00")

	// It used none of what it could.
	w = newInvoiceOnTimeline(t, grant)
	open(w, "1909.00", "0.00")
	w.expect("InvoiceIssued amount=1909.00")
}

// A reconcile from an older copy of the invoice, or of its StripeInvoice,
// records nothing: it's done again from the current one.
func TestBillingInvoiceActivity_StaleCopyRecordsNothing(t *testing.T) {
	w := newInvoiceOnTimeline(t)
	ctx := context.Background()
	invKey := types.NamespacedName{Namespace: billingInvoiceNS, Name: "acme-2027-01-15"}
	siKey := types.NamespacedName{Namespace: billingInvoiceNS, Name: "billing-acme-2027-01-15"}
	var oldInvoice billingv1alpha1.Invoice
	if err := w.cl.Get(ctx, invKey, &oldInvoice); err != nil {
		t.Fatal(err)
	}
	w.open(time.Time{})
	var oldStripeInvoice stripev1alpha1.StripeInvoice
	failed := func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.PaymentAttempts = 1
		s.Payments = []stripev1alpha1.StripeInvoicePayment{{
			ID: "inpay_1", Status: stripev1alpha1.StripeInvoicePaymentStatusFailed, Amount: "1909.00", Time: metav1.NewTime(w.now),
		}}
	}
	if err := w.cl.Get(ctx, siKey, &oldStripeInvoice); err != nil {
		t.Fatal(err)
	}
	failed(&oldStripeInvoice.Status)
	w.stripe(failed)
	w.expect("InvoiceIssued amount=1909.00", "InvoicePaymentFailed amount=1909.00 decline-reason=Declined")

	for name, stale := range map[string]func(client.Object) bool{
		"invoice": func(obj client.Object) bool {
			inv, ok := obj.(*billingv1alpha1.Invoice)
			if ok {
				oldInvoice.DeepCopyInto(inv)
			}
			return ok
		},
		"StripeInvoice": func(obj client.Object) bool {
			si, ok := obj.(*stripev1alpha1.StripeInvoice)
			if ok {
				oldStripeInvoice.DeepCopyInto(si)
			}
			return ok
		},
	} {
		cl := interceptor.NewClient(w.cl.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if stale(obj) {
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		r := &BillingInvoiceReconciler{Client: cl, ProviderConfigName: "default", Recorder: w.timeline, Now: func() time.Time { return w.now }}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: invKey})
		if err != nil || res.RequeueAfter != time.Second {
			t.Errorf("stale %s: %+v, %v, want to try again", name, res, err)
		}
		w.expect()
	}
}
