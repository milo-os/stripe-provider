// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

const billingInvoiceNS = "organization-acme"

func day(s string) metav1.Time {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		panic(err)
	}
	return metav1.NewTime(t)
}

func billedPeriod(start, end string) *billingv1alpha1.BilledPeriod {
	return &billingv1alpha1.BilledPeriod{Start: day(start), End: day(end)}
}

// billingInvoice is the invoice billing sends for acme on 15 January: two
// racks in advance, discounted usage, a credit for a discounted period that
// was given back, and a line staff added.
func billingInvoice() *billingv1alpha1.Invoice {
	return &billingv1alpha1.Invoice{
		ObjectMeta: metav1.ObjectMeta{Namespace: billingInvoiceNS, Name: "acme-2027-01-15", UID: "invoice-uid"},
		Spec: billingv1alpha1.InvoiceSpec{
			BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: "acme"},
			Period:            billingv1alpha1.InvoicePeriod{Start: day("2026-12-15"), End: metav1.NewTime(day("2027-01-15").Add(-time.Second))},
			Lines: []billingv1alpha1.InvoiceLine{
				{
					Source: billingv1alpha1.InvoiceLineSourceService, Description: "Colocation Rack", ServiceKey: "rack",
					Period: billedPeriod("2027-01-15", "2027-02-15"), Quantity: "2", UnitAmount: "1000.00", Amount: "2000.00",
					ServicePricing: "rack-v1", SKU: "COLO-RACK", TaxCode: "txcd_10000000",
				},
				{
					Source: billingv1alpha1.InvoiceLineSourceUsage, Description: "Compute (us-east)", ServiceKey: "cpu", Rate: "region=us-east",
					Period: billedPeriod("2026-12-15", "2027-01-15"), Quantity: "3", Unit: "vcpu-hour", Amount: "10.00", Discount: "1.00",
					ServicePricing: "cpu-v1",
				},
				{
					Source: billingv1alpha1.InvoiceLineSourceCredit, Description: "Cross Connect (credit)", ServiceKey: "xc",
					Period: billedPeriod("2027-01-10", "2027-02-10"), Quantity: "1", Amount: "-300.00", Discount: "-30.00",
					ServicePricing: "xc-v1",
				},
				{
					Source: billingv1alpha1.InvoiceLineSourceUsage, Description: "Storage", ServiceKey: "storage",
					Period: billedPeriod("2026-12-15", "2027-01-15"), Quantity: "0", Amount: "0.00", ServicePricing: "storage-v1",
				},
				{
					Source: billingv1alpha1.InvoiceLineSourceStaff, Description: "Remote hands", Amount: "150.00",
				},
			},
		},
	}
}

func showStripeLine(l stripev1alpha1.StripeInvoiceLine) string {
	s := fmt.Sprintf("%s %s %s %s×%s=%s %s/%s", l.Key, l.Description, l.ServicePricingRef.Name, l.Quantity, l.UnitAmount, l.Amount,
		l.Period.Start.UTC().Format(time.DateOnly), l.Period.End.UTC().Format(time.RFC3339))
	if l.DiscountAmount != "" {
		s += " off " + l.DiscountAmount
	}
	if l.Tax != nil {
		s += " tax " + l.Tax.Code
	}
	return s
}

func linesToWrite(inv *billingv1alpha1.Invoice, customPricing string) ([]stripev1alpha1.StripeInvoiceLine, string, string) {
	return stripeInvoiceLines(inv.Spec.Lines, inv.Spec.Period, customPricing)
}

func TestStripeInvoiceLines(t *testing.T) {
	lines, reason, msg := linesToWrite(billingInvoice(), "custom-charge")
	if reason != "" {
		t.Fatalf("%s: %s", reason, msg)
	}
	var got []string
	for _, l := range lines {
		got = append(got, showStripeLine(l))
	}
	want := []string{
		"line-001 Colocation Rack rack-v1 2×1000=2000.00 2027-01-15/2027-02-14T23:59:59Z tax txcd_10000000",
		// Usage has no unit price of its own: the one that comes to its
		// amount.
		"line-002 Compute (us-east) cpu-v1 3×3.3333333333=10.00 2026-12-15/2027-01-14T23:59:59Z off 1.00",
		// A credit goes on at its amount after its discount, undiscounted.
		"line-003 Cross Connect (credit) xc-v1 1×-270=-270.00 2027-01-10/2027-02-09T23:59:59Z",
		// Storage bills nothing, and is left off. Staff's line has no
		// pricing or period: the custom charge pricing and the invoice's.
		"line-005 Remote hands custom-charge 1×150=150.00 2026-12-15/2027-01-14T23:59:59Z",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if md := lines[1].Metadata; md["rate"] != "region=us-east" || md["service_key"] != "cpu" || md["line_source"] != "Usage" || md["service_pricing"] != "cpu-v1" {
		t.Errorf("usage metadata = %v", md)
	}
	if md := lines[0].Metadata; md["sku"] != "COLO-RACK" {
		t.Errorf("rack metadata = %v", md)
	}
}

func TestStripeInvoiceLinesCantBeWritten(t *testing.T) {
	inv := billingInvoice()
	if _, reason, _ := linesToWrite(inv, ""); reason != invoiceReasonLineWithoutPricing {
		t.Errorf("without custom charge pricing: reason %q, want %s", reason, invoiceReasonLineWithoutPricing)
	}

	inv.Spec.Lines = inv.Spec.Lines[3:4]
	if _, reason, _ := linesToWrite(inv, "custom-charge"); reason != invoiceReasonNothingToBill {
		t.Errorf("only a zero line: reason %q, want %s", reason, invoiceReasonNothingToBill)
	}

	inv = billingInvoice()
	inv.Spec.Lines = nil
	for i := 0; i <= maxBillingInvoiceLines; i++ {
		inv.Spec.Lines = append(inv.Spec.Lines, billingv1alpha1.InvoiceLine{
			Source: billingv1alpha1.InvoiceLineSourceStaff, Description: "Remote hands", Amount: "1.00",
		})
	}
	if _, reason, _ := linesToWrite(inv, "custom-charge"); reason != invoiceReasonTooManyLines {
		t.Errorf("%d lines: reason %q, want %s", len(inv.Spec.Lines), reason, invoiceReasonTooManyLines)
	}
}

func TestLineQuantityAndUnit(t *testing.T) {
	for _, tc := range []struct {
		quantity, unit, amount string
		want                   string
	}{
		{"2", "1000.00", "2000.00", "2×1000"},
		// A unit price that doesn't come to the amount isn't used.
		{"3", "3.33", "10.00", "3×3.3333333333"},
		{"123.456789", "", "17.29", "123.456789×0.1400490013"},
		// A quantity Stripe can't take is written as one.
		{"0.0000000000001", "", "5.00", "1×5.00"},
		{"100000000", "", "5.00", "1×5.00"},
	} {
		q, u := lineQuantityAndUnit(decimal.RequireFromString(tc.quantity), tc.unit, decimal.RequireFromString(tc.amount))
		if got := q + "×" + u; got != tc.want {
			t.Errorf("%s × %q = %s: got %s, want %s", tc.quantity, tc.unit, tc.amount, got, tc.want)
		}
		if q != "1" && !decimal.RequireFromString(q).Mul(decimal.RequireFromString(u)).Round(2).Equal(decimal.RequireFromString(tc.amount)) {
			t.Errorf("%s × %s doesn't come to %s", q, u, tc.amount)
		}
	}
}

func billingInvoiceWorld(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := billingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := stripev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cfg := &stripev1alpha1.StripeProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       stripev1alpha1.StripeProviderConfigSpec{CustomChargePricing: "custom-charge"},
	}
	return fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(append(objs, cfg)...).
		WithStatusSubresource(&billingv1alpha1.Invoice{}, &billingv1alpha1.InvoiceDraft{}, &billingv1alpha1.InvoiceRequest{}, &stripev1alpha1.StripeInvoice{}).
		Build()
}

func reconcileBillingInvoice(t *testing.T, cl client.Client, now time.Time) reconcile.Result {
	t.Helper()
	r := &BillingInvoiceReconciler{Client: cl, ProviderConfigName: "default", Now: func() time.Time { return now }}
	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: billingInvoiceNS, Name: "acme-2027-01-15"}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func getBillingInvoice(t *testing.T, cl client.Client) *billingv1alpha1.Invoice {
	t.Helper()
	var inv billingv1alpha1.Invoice
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: billingInvoiceNS, Name: "acme-2027-01-15"}, &inv); err != nil {
		t.Fatal(err)
	}
	return &inv
}

func TestBillingInvoiceWrittenToStripe(t *testing.T) {
	cl := billingInvoiceWorld(t, billingInvoice())
	now := time.Date(2027, time.January, 15, 6, 0, 0, 0, time.UTC)
	reconcileBillingInvoice(t, cl, now)

	var si stripev1alpha1.StripeInvoice
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: billingInvoiceNS, Name: "billing-acme-2027-01-15"}, &si); err != nil {
		t.Fatalf("no StripeInvoice: %v", err)
	}
	if si.Spec.Purpose != stripev1alpha1.StripeInvoicePurposeInvoice || !si.Spec.Finalize || si.Spec.BillingAccountRef.Name != "acme" ||
		si.Spec.Source == nil || si.Spec.Source.System != stripev1alpha1.StripeInvoiceSourceBilling || si.Spec.Source.InvoiceID != "acme-2027-01-15" {
		t.Errorf("StripeInvoice spec = %+v", si.Spec)
	}
	if len(si.Spec.Lines) != 4 {
		t.Errorf("StripeInvoice has %d lines, want 4", len(si.Spec.Lines))
	}
	if !metav1.IsControlledBy(&si, getBillingInvoice(t, cl)) {
		t.Errorf("owner references = %+v", si.OwnerReferences)
	}
	ready := apimeta.FindStatusCondition(getBillingInvoice(t, cl).Status.Conditions, billingv1alpha1.InvoiceConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != invoiceReasonWriting {
		t.Errorf("Ready = %+v, want False while it's written", ready)
	}

	// Waiting on a Product: the Invoice says so.
	apimeta.SetStatusCondition(&si.Status.Conditions, metav1.Condition{
		Type: stripev1alpha1.StripeInvoiceConditionSynced, Status: metav1.ConditionFalse, Reason: "WaitingForProduct", Message: "StripeProduct cpu-v1 isn't ready",
	})
	if err := cl.Status().Update(context.Background(), &si); err != nil {
		t.Fatal(err)
	}
	reconcileBillingInvoice(t, cl, now)
	if ready := apimeta.FindStatusCondition(getBillingInvoice(t, cl).Status.Conditions, billingv1alpha1.InvoiceConditionReady); ready.Reason != "WaitingForProduct" {
		t.Errorf("Ready = %+v, want the StripeInvoice's reason", ready)
	}

	// Finalized and sent: open until it's due, then past due.
	due := metav1.NewTime(now.AddDate(0, 0, 30))
	si.Status.State = stripev1alpha1.StripeInvoiceStateOpen
	si.Status.InvoiceID = "in_123"
	si.Status.Number = "1042-0003"
	si.Status.HostedInvoiceURL = "https://invoice.stripe.com/i/123"
	si.Status.Total, si.Status.AmountPaid, si.Status.AmountRemaining = "1909.00", "0.00", "1909.00"
	si.Status.DueDate = &due
	if err := cl.Status().Update(context.Background(), &si); err != nil {
		t.Fatal(err)
	}
	res := reconcileBillingInvoice(t, cl, now)
	inv := getBillingInvoice(t, cl)
	s := inv.Status
	if s.Phase != billingv1alpha1.InvoicePhaseOpen || s.Number != "1042-0003" || s.Total != "1909.00" || s.AmountDue != "1909.00" ||
		s.AmountPaid != "0.00" || s.CurrencyCode != "USD" || s.DocumentURI != "https://invoice.stripe.com/i/123" || s.DueDate == nil {
		t.Errorf("status = %+v", s)
	}
	if ready := apimeta.FindStatusCondition(s.Conditions, billingv1alpha1.InvoiceConditionReady); ready.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %+v, want True once it's in Stripe", ready)
	}
	if res.RequeueAfter < 30*24*time.Hour || res.RequeueAfter > 30*24*time.Hour+time.Minute {
		t.Errorf("requeue after %s, want when it falls due", res.RequeueAfter)
	}
	reconcileBillingInvoice(t, cl, due.Add(time.Hour))
	if got := getBillingInvoice(t, cl).Status.Phase; got != billingv1alpha1.InvoicePhasePastDue {
		t.Errorf("phase = %s after its due date, want PastDue", got)
	}

	// Paid.
	paid := metav1.NewTime(due.Add(2 * time.Hour))
	si.Status.State = stripev1alpha1.StripeInvoiceStatePaid
	si.Status.AmountPaid, si.Status.AmountRemaining = "1909.00", "0.00"
	si.Status.PaidAt = &paid
	if err := cl.Status().Update(context.Background(), &si); err != nil {
		t.Fatal(err)
	}
	reconcileBillingInvoice(t, cl, paid.Add(time.Minute))
	if s := getBillingInvoice(t, cl).Status; s.Phase != billingv1alpha1.InvoicePhasePaid || s.AmountDue != "0" || s.PaidAt == nil || !s.PaidAt.Equal(&paid) {
		t.Errorf("status = %+v, want Paid", s)
	}
}

// A separate invoice's own due date goes to Stripe in place of the
// account's payment terms.
func TestBillingInvoiceDueDate(t *testing.T) {
	inv := billingInvoice()
	inv.Spec.DaysUntilDue = ptr.To[int32](45)
	cl := billingInvoiceWorld(t, inv)
	reconcileBillingInvoice(t, cl, time.Date(2027, time.January, 15, 6, 0, 0, 0, time.UTC))

	var si stripev1alpha1.StripeInvoice
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: billingInvoiceNS, Name: "billing-acme-2027-01-15"}, &si); err != nil {
		t.Fatal(err)
	}
	if ptr.Deref(si.Spec.DaysUntilDue, 0) != 45 {
		t.Errorf("daysUntilDue = %v, want 45", si.Spec.DaysUntilDue)
	}
}

func TestBillingInvoiceLeavesProviderInvoicesAlone(t *testing.T) {
	inv := billingInvoice()
	inv.Spec.Lines = nil
	cl := billingInvoiceWorld(t, inv)
	reconcileBillingInvoice(t, cl, time.Now())
	var list stripev1alpha1.StripeInvoiceList
	if err := cl.List(context.Background(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 0 {
		t.Errorf("made %d StripeInvoices for an invoice without lines", len(list.Items))
	}
	if len(getBillingInvoice(t, cl).Status.Conditions) != 0 {
		t.Error("wrote the status of an invoice without lines")
	}
}

func TestBillingInvoiceWithoutCustomChargePricing(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = billingv1alpha1.AddToScheme(scheme)
	_ = stripev1alpha1.AddToScheme(scheme)
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(billingInvoice()).
		WithStatusSubresource(&billingv1alpha1.Invoice{}).Build()
	reconcileBillingInvoice(t, cl, time.Now())
	ready := apimeta.FindStatusCondition(getBillingInvoice(t, cl).Status.Conditions, billingv1alpha1.InvoiceConditionReady)
	if ready == nil || ready.Reason != invoiceReasonLineWithoutPricing {
		t.Errorf("Ready = %+v, want %s", ready, invoiceReasonLineWithoutPricing)
	}
}

func TestBillingStripeInvoiceName(t *testing.T) {
	if got := billingStripeInvoiceName("acme-2027-01-15"); got != "billing-acme-2027-01-15" {
		t.Errorf("name = %s", got)
	}
	long := strings.Repeat("a", 250)
	if got := billingStripeInvoiceName(long); len(got) != 253 || got == billingStripeInvoiceName(long+"b") {
		t.Errorf("long name = %s (%d)", got, len(got))
	}
}

// The credits an Invoice may use go to Stripe limited to the lines of their
// services, and what it used comes back once that's settled.
func TestBillingInvoiceCredits(t *testing.T) {
	inv := billingInvoice()
	inv.Spec.Credits = []billingv1alpha1.InvoiceCredit{
		{Grant: "compute", Amount: "20.00", Services: []string{"cpu", "gpu"}},
		{Grant: "unused-service", Amount: "20.00", Services: []string{"storage"}}, // its line bills nothing
		{Grant: "goodwill", Amount: "100.00"},
	}
	cl := billingInvoiceWorld(t, inv)
	now := time.Date(2027, time.January, 15, 6, 0, 0, 0, time.UTC)
	reconcileBillingInvoice(t, cl, now)
	var si stripev1alpha1.StripeInvoice
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: billingInvoiceNS, Name: "billing-acme-2027-01-15"}, &si); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(si.Spec.Credits); got != "[{compute 20.00 [line-002]} {goodwill 100.00 []}]" {
		t.Errorf("credits = %s", got)
	}

	// While it's being finalized, what it plans to use isn't reported.
	si.Status.State, si.Status.Total = stripev1alpha1.StripeInvoiceStateOpen, "1909.00"
	si.Status.Credits = []stripev1alpha1.StripeInvoiceCreditUsed{{Name: "compute", Amount: "9.50"}, {Name: "goodwill", Amount: "100.00"}}
	if err := cl.Status().Update(context.Background(), &si); err != nil {
		t.Fatal(err)
	}
	reconcileBillingInvoice(t, cl, now)
	if s := getBillingInvoice(t, cl).Status; s.CreditsApplied != "" || len(s.Credits) != 0 {
		t.Errorf("reported %q %v before it settled", s.CreditsApplied, s.Credits)
	}

	si.Status.CreditsApplied, si.Status.AmountRemaining = "109.50", "1799.50"
	if err := cl.Status().Update(context.Background(), &si); err != nil {
		t.Fatal(err)
	}
	reconcileBillingInvoice(t, cl, now)
	if s := getBillingInvoice(t, cl).Status; s.CreditsApplied != "109.50" || fmt.Sprint(s.Credits) != "[{compute 9.50} {goodwill 100.00}]" ||
		s.Total != "1909.00" || s.AmountDue != "1799.50" {
		t.Errorf("status = %+v", s)
	}
}

// Billing sends the account's next invoice once this one has settled, so
// one that uses no credit, or will never be issued, says so.
func TestBillingInvoiceSettlesWithoutCredit(t *testing.T) {
	none := billingInvoice()
	none.Spec.Credits = []billingv1alpha1.InvoiceCredit{{Grant: "unused-service", Amount: "20.00", Services: []string{"dns"}}}
	nothing := billingInvoice()
	nothing.Spec.Credits = []billingv1alpha1.InvoiceCredit{{Grant: "goodwill", Amount: "20.00"}}
	nothing.Spec.Lines = nothing.Spec.Lines[3:4]
	for name, inv := range map[string]*billingv1alpha1.Invoice{"none of its services": none, "nothing to bill": nothing} {
		cl := billingInvoiceWorld(t, inv)
		for range 2 {
			reconcileBillingInvoice(t, cl, time.Now())
		}
		if got := getBillingInvoice(t, cl).Status.CreditsApplied; got != "0.00" {
			t.Errorf("%s: creditsApplied = %q, want 0.00", name, got)
		}
	}
}
