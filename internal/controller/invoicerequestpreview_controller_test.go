// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// previewRequest is one billing has built: a rack in Dallas at a discount,
// and a line staff added.
func previewRequest() *billingv1alpha1.InvoiceRequest {
	date := day("2027-02-15")
	return &billingv1alpha1.InvoiceRequest{
		ObjectMeta: metav1.ObjectMeta{Namespace: billingInvoiceNS, Name: "acme-preview-1", UID: "request-uid"},
		Spec: billingv1alpha1.InvoiceRequestSpec{
			BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: "acme"}, Mode: billingv1alpha1.InvoiceRequestModePreview,
		},
		Status: billingv1alpha1.InvoiceRequestStatus{
			Phase: billingv1alpha1.InvoiceRequestPhasePending, InvoiceDate: &date, Total: "2000.00", CurrencyCode: "USD",
			InvoiceLines: []billingv1alpha1.InvoiceLine{
				{
					Source: billingv1alpha1.InvoiceLineSourceService, Description: "Colocation Rack · Dallas", Location: "us-central-1", ServicePricing: "rack-v2",
					Quantity: "2", UnitAmount: "1000.00", Amount: "2000.00", Discount: "200.00", TaxCode: "txcd_20030000", Period: billedPeriod("2027-02-15", "2027-03-15"),
				},
				{Source: billingv1alpha1.InvoiceLineSourceStaff, Description: "Remote hands", Quantity: "1", UnitAmount: "200.00", Amount: "200.00"},
			},
			Conditions: []metav1.Condition{{
				Type: billingv1alpha1.InvoiceRequestConditionCompleted, Status: metav1.ConditionFalse, Reason: "WaitingForTax", Message: "The invoice of 2027-02-15 as it stands",
				LastTransitionTime: metav1.Now(),
			}},
		},
	}
}

func reconcileRequestPreview(t *testing.T, cl client.Client, after time.Duration) *billingv1alpha1.InvoiceRequest {
	t.Helper()
	r := &InvoiceRequestPreviewReconciler{Client: cl, ProviderConfigName: "default", now: func() time.Time { return time.Now().Add(after) }}
	key := types.NamespacedName{Namespace: billingInvoiceNS, Name: "acme-preview-1"}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	var ir billingv1alpha1.InvoiceRequest
	if err := cl.Get(context.Background(), key, &ir); err != nil {
		t.Fatal(err)
	}
	return &ir
}

func requestCompleted(ir *billingv1alpha1.InvoiceRequest) metav1.Condition {
	return *apimeta.FindStatusCondition(ir.Status.Conditions, billingv1alpha1.InvoiceRequestConditionCompleted)
}

func TestInvoiceRequestPreview(t *testing.T) {
	ir := previewRequest()
	ir.Spec.Draft = true
	cl := billingInvoiceWorld(t, ir)
	for range 2 {
		if got := reconcileRequestPreview(t, cl, 0); got.Status.Phase != billingv1alpha1.InvoiceRequestPhasePending {
			t.Fatalf("status = %+v before Stripe answered", got.Status)
		}
	}
	previews := stripePreviews(t, cl)
	if len(previews) != 1 || previews[0].Spec.Purpose != stripev1alpha1.StripeInvoicePurposePreviewDraft || previews[0].Spec.Finalize ||
		len(previews[0].Spec.Lines) != 2 || previews[0].Spec.Lines[0].Location != "us-central-1" {
		t.Fatalf("StripeInvoices = %+v, want one draft of both lines, at their location", previews)
	}

	stripeAnswers(t, cl, previews[0], metav1.ConditionTrue, "", func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.Tax, s.Total, s.StartingBalance, s.AmountDue = "165.00", "2165.00", "0", "2165.00"
		s.DashboardURL = "https://dashboard.stripe.com/test/invoices/in_1"
		s.Lines = []stripev1alpha1.StripeInvoiceLineStatus{{Key: "line-001", Tax: "165.00"}}
	})
	got := reconcileRequestPreview(t, cl, 0)
	s := got.Status
	if s.Phase != billingv1alpha1.InvoiceRequestPhaseSucceeded || s.Tax != "165.00" || s.TotalWithTax != "2165.00" || s.AmountDue != "2165.00" ||
		s.Total != "2000.00" || s.CompletedAt == nil || s.Draft == nil || s.Draft.URL != "https://dashboard.stripe.com/test/invoices/in_1" {
		t.Fatalf("status = %+v", s)
	}
	if len(s.Lines) != 2 || s.Lines[0].Amount != "1800.00" || s.Lines[0].Discount != "200.00" || s.Lines[0].Tax != "165.00" ||
		s.Lines[1].Tax != "0" || s.Lines[1].Period != nil {
		t.Errorf("lines = %+v", s.Lines)
	}
	// Periods end on their last day, as on the invoice.
	if end := s.Lines[0].Period.End.UTC().Format(time.DateOnly); end != "2027-03-14" {
		t.Errorf("the rack's period ends on %s, want 2027-03-14", end)
	}
	if c := requestCompleted(got); c.Status != metav1.ConditionTrue || c.Message != "The invoice of 2027-02-15 as it stands" {
		t.Errorf("condition = %+v", c)
	}
}

func TestInvoiceRequestPreviewWithoutStripe(t *testing.T) {
	cl := billingInvoiceWorld(t, previewRequest())
	reconcileRequestPreview(t, cl, 0)
	stripeAnswers(t, cl, stripePreviews(t, cl)[0], metav1.ConditionFalse, "BillingAccount acme has no Stripe customer yet", nil)
	if got := reconcileRequestPreview(t, cl, -time.Hour); got.Status.Phase != billingv1alpha1.InvoiceRequestPhasePending {
		t.Fatalf("gave up on Stripe straight away: %+v", got.Status)
	}
	got := reconcileRequestPreview(t, cl, time.Hour)
	if got.Status.Phase != billingv1alpha1.InvoiceRequestPhaseSucceeded || got.Status.Tax != "" || len(got.Status.Lines) != 2 || got.Status.Lines[0].Tax != "" ||
		!strings.HasSuffix(requestCompleted(got).Message, "before tax: BillingAccount acme has no Stripe customer yet") {
		t.Errorf("status = %+v, want the lines without tax, and why", got.Status)
	}
}

// Those billing hasn't built, or has answered itself, aren't touched.
func TestInvoiceRequestNotPreviewed(t *testing.T) {
	for name, change := range map[string]func(*billingv1alpha1.InvoiceRequest){
		"not built by billing": func(ir *billingv1alpha1.InvoiceRequest) { ir.Status.InvoiceLines = nil },
		"failed":               func(ir *billingv1alpha1.InvoiceRequest) { ir.Status.Phase = billingv1alpha1.InvoiceRequestPhaseFailed },
	} {
		ir := previewRequest()
		change(ir)
		cl := billingInvoiceWorld(t, ir)
		if reconcileRequestPreview(t, cl, 0); len(stripePreviews(t, cl)) != 0 {
			t.Errorf("%s: asked Stripe", name)
		}
	}
}
