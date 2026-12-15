// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"strings"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// separateInvoiceDraft is an invoice staff are preparing: discounted remote
// hands, a line that bills nothing, and an install from the price list.
func separateInvoiceDraft() *billingv1alpha1.InvoiceDraft {
	return &billingv1alpha1.InvoiceDraft{
		ObjectMeta: metav1.ObjectMeta{Namespace: billingInvoiceNS, Name: "acme-x7k2p", UID: "draft-uid", Generation: 3},
		Spec: billingv1alpha1.InvoiceDraftSpec{
			BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: "acme"},
			Date:              day("2027-01-20"),
			Send:              billingv1alpha1.InvoiceDraftSendManual,
			Lines: []billingv1alpha1.InvoiceLine{
				{
					Source: billingv1alpha1.InvoiceLineSourceStaff, Description: "Remote hands", Period: billedPeriod("2027-01-18", "2027-01-20"),
					Quantity: "2", UnitAmount: "150.00", Amount: "300.00", DiscountPercent: "10", Discount: "30.00", Note: "ticket 123",
				},
				{Source: billingv1alpha1.InvoiceLineSourceCredit, Description: "Nothing", Quantity: "0", Amount: "0.00"},
				{
					Source: billingv1alpha1.InvoiceLineSourceStaff, Description: "Cross connect install", Period: billedPeriod("2027-01-18", "2027-01-19"),
					Quantity: "1", UnitAmount: "500.00", Amount: "500.00", ServicePricing: "xc-install-v1",
				},
			},
		},
	}
}

func reconcileDraftPreview(t *testing.T, cl client.Client) *billingv1alpha1.InvoiceDraft {
	t.Helper()
	r := &InvoiceDraftPreviewReconciler{Client: cl, ProviderConfigName: "default"}
	key := types.NamespacedName{Namespace: billingInvoiceNS, Name: "acme-x7k2p"}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	var d billingv1alpha1.InvoiceDraft
	if err := cl.Get(context.Background(), key, &d); err != nil {
		t.Fatal(err)
	}
	return &d
}

func stripePreviews(t *testing.T, cl client.Client) []stripev1alpha1.StripeInvoice {
	t.Helper()
	var list stripev1alpha1.StripeInvoiceList
	if err := cl.List(context.Background(), &list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

// stripeAnswers sets a preview's status as StripeInvoiceReconciler would.
func stripeAnswers(t *testing.T, cl client.Client, si stripev1alpha1.StripeInvoice, ready metav1.ConditionStatus, msg string, set func(*stripev1alpha1.StripeInvoiceStatus)) {
	t.Helper()
	apimeta.SetStatusCondition(&si.Status.Conditions, metav1.Condition{
		Type: stripev1alpha1.StripeInvoiceConditionReady, Status: ready, Reason: "Test", Message: msg,
	})
	if set != nil {
		set(&si.Status)
	}
	if err := cl.Status().Update(context.Background(), &si); err != nil {
		t.Fatal(err)
	}
}

func withTax(s *stripev1alpha1.StripeInvoiceStatus) {
	s.Tax, s.Total, s.StartingBalance, s.AmountDue = "61.60", "831.60", "-31.60", "800.00"
	s.Lines = []stripev1alpha1.StripeInvoiceLineStatus{{Key: "line-001", Tax: "21.60"}, {Key: "line-003", Tax: "40.00"}}
}

func TestInvoiceDraftPreview(t *testing.T) {
	cl := billingInvoiceWorld(t, separateInvoiceDraft())
	for range 2 {
		if d := reconcileDraftPreview(t, cl); d.Status.Preview != nil {
			t.Fatalf("preview = %+v before Stripe answered", d.Status.Preview)
		}
	}
	previews := stripePreviews(t, cl)
	if len(previews) != 1 || previews[0].Name != "preview-acme-x7k2p-3" || previews[0].Spec.Purpose != stripev1alpha1.StripeInvoicePurposePreview ||
		previews[0].Spec.Finalize || len(previews[0].Spec.Lines) != 2 {
		t.Fatalf("StripeInvoices = %+v, want one preview of the two lines that bill", previews)
	}
	if l := previews[0].Spec.Lines[0]; l.DiscountAmount != "30.00" || l.ServicePricingRef.Name != "custom-charge" || l.Note != "" {
		t.Errorf("remote hands = %+v", l)
	}

	// Waiting on something: it says so, then replaces that with the amounts.
	stripeAnswers(t, cl, previews[0], metav1.ConditionFalse, "StripeProduct xc-install-v1 isn't ready", nil)
	if p := reconcileDraftPreview(t, cl).Status.Preview; p == nil || p.Message != "StripeProduct xc-install-v1 isn't ready" || p.Tax != "" {
		t.Fatalf("preview = %+v, want why it's waiting", p)
	}
	stripeAnswers(t, cl, stripePreviews(t, cl)[0], metav1.ConditionTrue, "", withTax)
	p := reconcileDraftPreview(t, cl).Status.Preview
	if p == nil || p.Message != "" || p.ObservedGeneration != 3 || p.Tax != "61.60" || p.TotalWithTax != "831.60" ||
		p.StartingBalance != "-31.60" || p.AmountDue != "800.00" || strings.Join(p.LineTaxes, " ") != "21.60 0 40.00" {
		t.Fatalf("preview = %+v", p)
	}

	// The StripeInvoice goes after a while, and the preview stays.
	si := stripePreviews(t, cl)[0]
	if err := cl.Delete(context.Background(), &si); err != nil {
		t.Fatal(err)
	}
	if d := reconcileDraftPreview(t, cl); d.Status.Preview == nil || len(stripePreviews(t, cl)) != 0 {
		t.Fatal("a preview that was worked out was asked for again")
	}

	// Staff change the draft: the old preview stands until the new one's in.
	d := reconcileDraftPreview(t, cl)
	d.Generation = 4
	d.Spec.Lines = d.Spec.Lines[:1]
	if err := cl.Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if got := reconcileDraftPreview(t, cl).Status.Preview; got == nil || got.ObservedGeneration != 3 {
		t.Errorf("preview = %+v, want the old one, for generation 3", got)
	}
	if previews := stripePreviews(t, cl); len(previews) != 1 || previews[0].Name != "preview-acme-x7k2p-4" {
		t.Errorf("StripeInvoices = %+v, want one for the changed draft", previews)
	}
}

func TestInvoiceDraftPreviewWhenAmountsDiffer(t *testing.T) {
	cl := billingInvoiceWorld(t, separateInvoiceDraft())
	reconcileDraftPreview(t, cl)
	stripeAnswers(t, cl, stripePreviews(t, cl)[0], metav1.ConditionTrue, "", func(s *stripev1alpha1.StripeInvoiceStatus) {
		withTax(s)
		apimeta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: stripev1alpha1.StripeInvoiceConditionAmountsMatch, Status: metav1.ConditionFalse, Reason: "AmountsDiffer", Message: "line-001 is 299.99",
		})
	})
	if p := reconcileDraftPreview(t, cl).Status.Preview; p == nil || !strings.Contains(p.Message, "line-001 is 299.99") || p.TotalWithTax != "" {
		t.Errorf("preview = %+v, want why and no amounts", p)
	}
}

func TestInvoiceDraftNotPreviewed(t *testing.T) {
	for name, change := range map[string]func(*billingv1alpha1.InvoiceDraft){
		"the upcoming invoice": func(d *billingv1alpha1.InvoiceDraft) { d.Spec.Send = billingv1alpha1.InvoiceDraftSendOnDate },
		"one being sent":       func(d *billingv1alpha1.InvoiceDraft) { d.Spec.Send = billingv1alpha1.InvoiceDraftSendNow },
		"one with no lines":    func(d *billingv1alpha1.InvoiceDraft) { d.Spec.Lines = nil },
	} {
		t.Run(name, func(t *testing.T) {
			draft := separateInvoiceDraft()
			change(draft)
			cl := billingInvoiceWorld(t, draft)
			if d := reconcileDraftPreview(t, cl); d.Status.Preview != nil || len(stripePreviews(t, cl)) != 0 {
				t.Errorf("previewed: %+v", d.Status.Preview)
			}
		})
	}
}

func TestDraftPreviewName(t *testing.T) {
	d := separateInvoiceDraft()
	d.Name = strings.Repeat("a", 253)
	long := draftPreviewName(d)
	d.Generation++
	if next := draftPreviewName(d); len(long) > 253 || long == next {
		t.Errorf("names = %q (%d) and %q", long, len(long), next)
	}
}
