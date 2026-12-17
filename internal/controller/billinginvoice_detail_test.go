// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.miloapis.com/billing/api/usage/ledger"
	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// issueBillingInvoice writes the test invoice to Stripe and has Stripe
// finalize it on 15 January, with tax on every line, as set changes it.
func issueBillingInvoice(t *testing.T, cl client.Client, set func(*stripev1alpha1.StripeInvoiceStatus)) billingv1alpha1.InvoiceStatus {
	t.Helper()
	ctx, now := context.Background(), day("2027-01-20").Time
	reconcileBillingInvoice(t, cl, now)
	var si stripev1alpha1.StripeInvoice
	if err := cl.Get(ctx, types.NamespacedName{Namespace: billingInvoiceNS, Name: "billing-acme-2027-01-15"}, &si); err != nil {
		t.Fatal(err)
	}
	s := &si.Status
	s.State, s.InvoiceID, s.Number = stripev1alpha1.StripeInvoiceStateOpen, "in_123", "1042-0003"
	s.FinalizedAt, s.DueDate = ptr.To(day("2027-01-15")), ptr.To(day("2027-02-14"))
	s.Lines = []stripev1alpha1.StripeInvoiceLineStatus{
		{Key: "line-001", Amount: "2000.00", Tax: "200.00", TaxCode: "txcd_10000000"},
		{Key: "line-002", Amount: "10.00", Discount: "1.00", Tax: "0.90", TaxCode: "txcd_10103001"},
		{Key: "line-003", Amount: "-270.00", Tax: "-27.00"},
		{Key: "line-005", Amount: "150.00", Tax: "15.00"},
	}
	s.Subtotal, s.Discount, s.Tax, s.Total = "1890.00", "1.00", "188.90", "2077.90"
	s.AmountPaid, s.AmountRemaining, s.StartingBalance = "0.00", "2077.90", "0.00"
	s.Taxes = []stripev1alpha1.StripeInvoiceTax{
		{Name: "Sales Tax", Jurisdiction: "Texas", Country: "US", State: "TX", Rate: "10", TaxableAmount: "1889.00", Amount: "188.90", TaxabilityReason: "standard_rated"},
		{Name: "Sales Tax", Jurisdiction: "Illinois", Country: "US", State: "IL", Rate: "0", Amount: "0.00", TaxabilityReason: "not_collecting"},
		{Name: "Levy", Country: "USA", Amount: "0.00", TaxabilityReason: "something_new"},
	}
	if set != nil {
		set(s)
	}
	if err := cl.Status().Update(ctx, &si); err != nil {
		t.Fatal(err)
	}
	reconcileBillingInvoice(t, cl, now)
	return getBillingInvoice(t, cl).Status
}

func showStatusLine(l billingv1alpha1.InvoiceStatusLine) string {
	s := fmt.Sprintf("%s %s %s×%s=%s discount %q tax %s code %q", l.Key, l.Description, l.Quantity, l.UnitAmount, l.Amount, l.Discount, l.Tax, l.TaxCode)
	if l.Source == nil {
		return s + " no source"
	}
	s += " " + string(l.Source.Type)
	if ref := l.Source.ServicePricingRef; ref != nil {
		s += " " + ref.Namespace + "/" + ref.Name
	}
	return s
}

// ledgerEntries is billing's account ledger for an account with one invoice.
func ledgerEntries(inv *billingv1alpha1.Invoice, customerBalance string) (string, string) {
	got := ledger.Build(ledger.Account{Invoices: []billingv1alpha1.Invoice{*inv}, CustomerBalance: customerBalance}, day("2027-03-31").Time)
	var b strings.Builder
	for _, e := range got.Entries {
		fmt.Fprintf(&b, "%s %s %s -> %s\n", e.Time.UTC().Format(time.DateOnly), e.Type, e.Amount, e.Balance)
	}
	return b.String(), got.BalanceMismatch
}

func TestBillingInvoiceDetail(t *testing.T) {
	s := issueBillingInvoice(t, billingInvoiceWorld(t, billingInvoice()), nil)

	if s.IssuedAt == nil || !s.IssuedAt.Equal(ptr.To(day("2027-01-15"))) || s.VoidedAt != nil || s.VoidReason != "" {
		t.Errorf("issued %v, voided %v %q", s.IssuedAt, s.VoidedAt, s.VoidReason)
	}
	if s.Subtotal != "1890.00" || s.Discount != "1.00" || s.Tax != "188.90" || s.StartingBalance != "" {
		t.Errorf("subtotal %s, discount %s, tax %s, starting balance %q", s.Subtotal, s.Discount, s.Tax, s.StartingBalance)
	}
	var lines []string
	for _, l := range s.Lines {
		lines = append(lines, showStatusLine(l))
	}
	want := []string{
		`line-001 Colocation Rack 2×1000=2000.00 discount "" tax 200.00 code "txcd_10000000" Fee milo-system/rack-v1`,
		`line-002 Compute (us-east) 3×3.3333333333=9.00 discount "1.00" tax 0.90 code "txcd_10103001" Usage milo-system/cpu-v1`,
		`line-003 Cross Connect (credit) 1×-270=-270.00 discount "" tax -27.00 code "" no source`,
		// The custom charge pricing it's written under isn't its own.
		`line-005 Remote hands 1×150=150.00 discount "" tax 15.00 code "" Staff`,
	}
	if diff := cmp.Diff(want, lines); diff != "" {
		t.Errorf("lines (-want +got):\n%s", diff)
	}
	wantTaxes := []billingv1alpha1.InvoiceTax{
		{Name: "Sales Tax", Jurisdiction: "Texas", Country: "US", State: "TX", Rate: "10", TaxableAmount: "1889.00", Amount: "188.90", Reason: billingv1alpha1.InvoiceTaxReasonTaxed},
		{Name: "Sales Tax", Jurisdiction: "Illinois", Country: "US", State: "IL", Rate: "0", Amount: "0.00", Reason: billingv1alpha1.InvoiceTaxReasonNotCollecting},
		// A country billing's schema would refuse is left off.
		{Name: "Levy", Amount: "0.00", Reason: billingv1alpha1.InvoiceTaxReasonUnknown},
	}
	if diff := cmp.Diff(wantTaxes, s.Taxes); diff != "" {
		t.Errorf("taxes (-want +got):\n%s", diff)
	}
}

// A card payment that's declined and then goes through, a credit note
// refunded to the card, a refund with no credit note, and a chargeback: the
// ledger has each, and agrees with what Stripe says is owed.
func TestBillingInvoiceDetailPaymentsAndRefunds(t *testing.T) {
	account := billingv1alpha1.BillingAccountRef{Name: "acme"}
	other := billingv1alpha1.BillingAccountRef{Name: "other"}
	method := func(name string, ref billingv1alpha1.BillingAccountRef, stripeID string) []client.Object {
		return []client.Object{
			&billingv1alpha1.PaymentMethod{
				ObjectMeta: metav1.ObjectMeta{Namespace: billingInvoiceNS, Name: name},
				Spec:       billingv1alpha1.PaymentMethodSpec{BillingAccountRef: ref},
			},
			&stripev1alpha1.StripePaymentMethod{
				ObjectMeta: metav1.ObjectMeta{Namespace: billingInvoiceNS, Name: name},
				Spec:       stripev1alpha1.StripePaymentMethodSpec{PaymentMethodRef: stripev1alpha1.PaymentMethodLocalRef{Name: name}},
				Status:     stripev1alpha1.StripePaymentMethodStatus{StripePaymentMethodID: stripeID},
			},
		}
	}
	objs := append(method("visa", account, "pm_visa"), method("theirs", other, "pm_theirs")...)
	cl := billingInvoiceWorld(t, append(objs, billingInvoice())...)

	s := issueBillingInvoice(t, cl, func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.PaidAt = stripev1alpha1.StripeInvoiceStatePaid, ptr.To(day("2027-01-17"))
		s.AmountPaid, s.AmountRemaining = "2077.90", "0.00"
		s.Payments = []stripev1alpha1.StripeInvoicePayment{
			{
				ID: "inpay_1", Status: stripev1alpha1.StripeInvoicePaymentStatusFailed, Amount: "2077.90", Time: day("2027-01-16"), FailureReason: "InsufficientFunds",
				Method: &stripev1alpha1.StripeInvoicePaymentMethod{Type: stripev1alpha1.StripeInvoicePaymentMethodCard, Brand: "visa", Last4: "0341", StripePaymentMethodID: "pm_theirs"},
			},
			{
				ID: "inpay_2", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: "2077.90", Time: day("2027-01-17"),
				Method: &stripev1alpha1.StripeInvoicePaymentMethod{Type: stripev1alpha1.StripeInvoicePaymentMethodCard, Brand: "visa", Last4: "4242", StripePaymentMethodID: "pm_visa"},
			},
		}
		s.CreditNotes = []stripev1alpha1.StripeInvoiceCreditNote{
			{ID: "cn_1", Number: "1042-0003-CN-01", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued, Amount: "100.00", IssuedAt: day("2027-01-18"), Reason: stripev1alpha1.StripeInvoiceCreditReasonOrderChange, Memo: "One rack fewer"},
		}
		s.Refunds = []stripev1alpha1.StripeInvoiceRefund{
			{ID: "re_1", Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: "100.00", Time: day("2027-01-18"), PaymentID: "inpay_2", CreditNoteID: "cn_1"},
			{ID: "re_2", Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: "20.00", Time: day("2027-01-19"), PaymentID: "inpay_2", Reason: stripev1alpha1.StripeInvoiceCreditReasonOther},
		}
		s.Disputes = []stripev1alpha1.StripeInvoiceDispute{
			{ID: "du_1", Status: stripev1alpha1.StripeInvoiceDisputeStatusLost, Amount: "50.00", OpenedAt: day("2027-02-01"), ClosedAt: ptr.To(day("2027-03-01")), PaymentID: "inpay_2", Reason: "fraudulent"},
		}
	})

	if len(s.Payments) != 2 || s.Payments[0].Method.PaymentMethodRef != nil || s.Payments[0].FailureReason != billingv1alpha1.DeclineReason("InsufficientFunds") {
		t.Errorf("payments = %+v, want the declined one without another account's payment method", s.Payments)
	} else if ref := s.Payments[1].Method.PaymentMethodRef; ref == nil || ref.Name != "visa" || s.Payments[1].Method.Last4 != "4242" {
		t.Errorf("payment method = %+v", s.Payments[1].Method)
	}
	if len(s.CreditNotes) != 1 || s.CreditNotes[0].Memo != "One rack fewer" || len(s.Refunds) != 2 || s.Refunds[0].CreditNoteID != "cn_1" || len(s.Disputes) != 1 {
		t.Errorf("credit notes %+v, refunds %+v, disputes %+v", s.CreditNotes, s.Refunds, s.Disputes)
	}
	got, mismatch := ledgerEntries(getBillingInvoice(t, cl), "0.00")
	want := `2027-01-15 Invoice 2077.90 -> 2077.90
2027-01-17 Payment -2077.90 -> 0.00
2027-01-18 CreditNote -100.00 -> -100.00
2027-01-18 Refund 100.00 -> 0.00
2027-01-19 Refund 20.00 -> 20.00
2027-01-19 RefundCredit -20.00 -> 0.00
2027-02-01 Dispute 50.00 -> 50.00
2027-03-01 DisputeLost -50.00 -> 0.00
`
	if got != want || mismatch != "" {
		t.Errorf("ledger, mismatch %q:\n%s\nwant:\n%s", mismatch, got, want)
	}
}

// Account credit is creditsApplied, not a balance the customer started with,
// though it reaches the invoice through their balance in Stripe.
func TestBillingInvoiceDetailAccountCredit(t *testing.T) {
	inv := billingInvoice()
	inv.Spec.Credits = []billingv1alpha1.InvoiceCredit{{Grant: "goodwill", Amount: "100.00"}}
	cl := billingInvoiceWorld(t, inv)
	s := issueBillingInvoice(t, cl, func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.Credits = []stripev1alpha1.StripeInvoiceCreditUsed{{Name: "goodwill", Amount: "100.00"}}
		s.CreditsApplied, s.BalanceBeforeCredit = "100.00", "0.00"
		s.StartingBalance, s.AmountRemaining = "-100.00", "1977.90"
	})
	if s.StartingBalance != "" || s.CreditsApplied != "100.00" {
		t.Errorf("starting balance %q, credits applied %q; want none and 100.00", s.StartingBalance, s.CreditsApplied)
	}
	got, mismatch := ledgerEntries(getBillingInvoice(t, cl), "0.00")
	want := `2027-01-15 Invoice 2077.90 -> 2077.90
2027-01-15 Credit -100.00 -> 1977.90
`
	if got != want || mismatch != "" {
		t.Errorf("ledger, mismatch %q:\n%s\nwant:\n%s", mismatch, got, want)
	}

	// A balance the customer had of their own is kept.
	s = issueBillingInvoice(t, cl, func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.CreditsApplied, s.BalanceBeforeCredit, s.StartingBalance = "100.00", "0.23", "-99.77"
	})
	if s.StartingBalance != "0.23" {
		t.Errorf("starting balance %q, want 0.23", s.StartingBalance)
	}
}

func TestBillingInvoiceDetailVoid(t *testing.T) {
	cl := billingInvoiceWorld(t, billingInvoice())
	s := issueBillingInvoice(t, cl, func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.MarkedUncollectibleAt = stripev1alpha1.StripeInvoiceStateUncollectible, ptr.To(day("2027-03-01"))
	})
	if s.VoidReason != billingv1alpha1.InvoiceVoidReasonUncollectible || !s.VoidedAt.Equal(ptr.To(day("2027-03-01"))) {
		t.Errorf("written off: %q at %v", s.VoidReason, s.VoidedAt)
	}
	// Stripe lets a written-off invoice be paid after all.
	s = issueBillingInvoice(t, cl, func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.PaidAt, s.AmountPaid = stripev1alpha1.StripeInvoiceStatePaid, ptr.To(day("2027-03-02")), "2077.90"
	})
	if s.VoidReason != "" || s.VoidedAt != nil {
		t.Errorf("paid after being written off: %q at %v, want neither", s.VoidReason, s.VoidedAt)
	}
	s = issueBillingInvoice(t, cl, func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.VoidedAt = stripev1alpha1.StripeInvoiceStateVoid, ptr.To(day("2027-03-03"))
	})
	if s.VoidReason != billingv1alpha1.InvoiceVoidReasonVoided || !s.VoidedAt.Equal(ptr.To(day("2027-03-03"))) {
		t.Errorf("voided: %q at %v", s.VoidReason, s.VoidedAt)
	}
	if got, mismatch := ledgerEntries(getBillingInvoice(t, cl), "0.00"); got != "2027-01-15 Invoice 2077.90 -> 2077.90\n2027-03-03 Void -2077.90 -> 0.00\n" || mismatch != "" {
		t.Errorf("ledger, mismatch %q:\n%s", mismatch, got)
	}
}

// An invoice sent before its detail was copied gets it without its activity
// being recorded again, and keeps its lines when Stripe's amounts for one
// are missing.
func TestBillingInvoiceDetailBackfill(t *testing.T) {
	cl := billingInvoiceWorld(t, billingInvoice())
	issueBillingInvoice(t, cl, nil)
	inv := getBillingInvoice(t, cl)
	inv.Status.IssuedAt, inv.Status.Lines, inv.Status.Taxes, inv.Status.Subtotal = nil, nil, nil, ""
	if err := cl.Status().Update(context.Background(), inv); err != nil {
		t.Fatal(err)
	}
	events := record.NewFakeRecorder(10)
	r := &BillingInvoiceReconciler{Client: cl, ProviderConfigName: "default", Recorder: events, Now: func() time.Time { return day("2027-01-20").Time }}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(inv)}); err != nil {
		t.Fatal(err)
	}
	if s := getBillingInvoice(t, cl).Status; s.IssuedAt == nil || len(s.Lines) != 4 || len(s.Taxes) != 3 || s.Subtotal != "1890.00" {
		t.Errorf("status = %+v, want its detail filled in", s)
	}
	if len(events.Events) != 0 {
		t.Errorf("recorded %q again", <-events.Events)
	}

	s := issueBillingInvoice(t, cl, func(s *stripev1alpha1.StripeInvoiceStatus) { s.Lines = s.Lines[:2] })
	if len(s.Lines) != 4 {
		t.Errorf("%d lines, want the 4 it had", len(s.Lines))
	}
}

// Every reason Stripe gives for a tax's amount has a meaning in billing.
func TestBillingTaxReason(t *testing.T) {
	if got := billingTaxReason(""); got != "" {
		t.Errorf("no reason = %q, want none", got)
	}
	for stripeReason := range billingTaxReasons {
		if got := billingTaxReason(stripeReason); got == "" {
			t.Errorf("%s has no reason", stripeReason)
		}
	}
	if got := billingTaxReason("reverse_charge"); got != billingv1alpha1.InvoiceTaxReasonReverseCharge {
		t.Errorf("reverse_charge = %q", got)
	}
}
