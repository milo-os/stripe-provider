// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// requestPreviewWait is how long a request waits for Stripe before it's
// completed without tax, with why.
const requestPreviewWait = time.Minute

// InvoiceRequestPreviewReconciler completes the previews billing builds: an
// InvoiceRequest whose lines billing has written gets their tax and totals
// from Stripe, through a StripeInvoice of its own, as a separate invoice does
// while staff prepare it. With spec.draft, Stripe keeps it as a draft for
// staff to open, for a day.
//
// A request Stripe can't answer, say because the account has no Stripe
// customer yet, is completed without tax, and says why.
type InvoiceRequestPreviewReconciler struct {
	Client client.Client

	// ProviderConfigName names the StripeProviderConfig, for its custom
	// charge pricing.
	ProviderConfigName string

	now func() time.Time
}

// +kubebuilder:rbac:groups=billing.miloapis.com,resources=invoicerequests,verbs=get;list;watch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=invoicerequests/status,verbs=get;update;patch

// waitsForTax reports whether billing has built a request's lines and
// nobody has completed it.
func waitsForTax(ir *billingv1alpha1.InvoiceRequest) bool {
	return ir.DeletionTimestamp.IsZero() && ir.Spec.Mode == billingv1alpha1.InvoiceRequestModePreview &&
		ir.Status.Phase == billingv1alpha1.InvoiceRequestPhasePending && len(ir.Status.InvoiceLines) > 0
}

func (r *InvoiceRequestPreviewReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var ir billingv1alpha1.InvoiceRequest
	if err := r.Client.Get(ctx, req.NamespacedName, &ir); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !waitsForTax(&ir) {
		return ctrl.Result{}, nil
	}

	var si stripev1alpha1.StripeInvoice
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: ir.Namespace, Name: requestPreviewName(&ir)}, &si)
	switch {
	case apierrors.IsNotFound(err):
		problem, err := r.createPreview(ctx, &ir)
		if err != nil {
			return ctrl.Result{}, err
		}
		if problem != "" {
			return ctrl.Result{}, r.complete(ctx, &ir, nil, problem)
		}
		return ctrl.Result{RequeueAfter: requestPreviewWait}, nil
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("getting StripeInvoice to preview InvoiceRequest %s: %w", ir.Name, err)
	case !metav1.IsControlledBy(&si, &ir):
		// Left by an earlier request with this name, and on its way out.
		return ctrl.Result{RequeueAfter: stripeInvoiceWaitRequeue}, nil
	}

	ready := apimeta.FindStatusCondition(si.Status.Conditions, stripev1alpha1.StripeInvoiceConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue {
		if wait := builtAt(&ir).Add(requestPreviewWait).Sub(r.clock()); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
		why := "Stripe hasn't answered"
		if ready != nil {
			why = ready.Message
		}
		return ctrl.Result{}, r.complete(ctx, &ir, nil, why)
	}
	if c := apimeta.FindStatusCondition(si.Status.Conditions, stripev1alpha1.StripeInvoiceConditionAmountsMatch); c != nil && c.Status == metav1.ConditionFalse {
		return ctrl.Result{}, r.complete(ctx, &ir, nil, "Stripe's amounts differ from the invoice's: "+c.Message)
	}
	return ctrl.Result{}, r.complete(ctx, &ir, &si, "")
}

// builtAt is when billing built the request's lines.
func builtAt(ir *billingv1alpha1.InvoiceRequest) time.Time {
	if c := apimeta.FindStatusCondition(ir.Status.Conditions, billingv1alpha1.InvoiceRequestConditionCompleted); c != nil {
		return c.LastTransitionTime.Time
	}
	return ir.CreationTimestamp.Time
}

// createPreview asks Stripe for the request's tax, or says why it can't.
func (r *InvoiceRequestPreviewReconciler) createPreview(ctx context.Context, ir *billingv1alpha1.InvoiceRequest) (problem string, err error) {
	custom, err := customChargePricing(ctx, r.Client, r.ProviderConfigName)
	if err != nil {
		return "", err
	}
	lines, reason, msg := stripeInvoiceLines(ir.Status.InvoiceLines, requestPeriod(ir), custom)
	if reason != "" {
		return msg, nil
	}
	purpose := stripev1alpha1.StripeInvoicePurposePreview
	if ir.Spec.Draft {
		purpose = stripev1alpha1.StripeInvoicePurposePreviewDraft
	}
	si := &stripev1alpha1.StripeInvoice{
		ObjectMeta: metav1.ObjectMeta{Namespace: ir.Namespace, Name: requestPreviewName(ir)},
		Spec: stripev1alpha1.StripeInvoiceSpec{
			BillingAccountRef: stripev1alpha1.BillingAccountLocalRef{Name: ir.Spec.BillingAccountRef.Name},
			Purpose:           purpose,
			Currency:          "USD",
			Lines:             lines,
		},
	}
	if err := controllerutil.SetControllerReference(ir, si, r.Client.Scheme()); err != nil {
		return "", err
	}
	if err := r.Client.Create(ctx, si); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", fmt.Errorf("creating StripeInvoice %s: %w", si.Name, err)
	}
	log.FromContext(ctx).Info("previewing an invoice", "invoiceRequest", ir.Name, "stripeInvoice", si.Name, "lines", len(lines))
	return "", nil
}

// complete writes the request's lines and totals, with tax from si. Without
// si, they're before tax, and why says so.
func (r *InvoiceRequestPreviewReconciler) complete(ctx context.Context, ir *billingv1alpha1.InvoiceRequest, si *stripev1alpha1.StripeInvoice, why string) error {
	taxes := map[string]string{}
	if si != nil {
		for _, l := range si.Status.Lines {
			taxes[l.Key] = l.Tax
		}
		ir.Status.Tax, ir.Status.TotalWithTax = si.Status.Tax, si.Status.Total
		ir.Status.StartingBalance, ir.Status.AmountDue = si.Status.StartingBalance, si.Status.AmountDue
		if si.Status.DashboardURL != "" {
			ir.Status.Draft = &billingv1alpha1.InvoiceRequestDraft{URL: si.Status.DashboardURL, ExpiresAt: si.Status.ExpiresAt}
		}
	}
	ir.Status.Lines = nil
	for i, l := range ir.Status.InvoiceLines {
		line := billingv1alpha1.InvoiceRequestLine{
			Description: l.Description, Amount: afterDiscount(l), Quantity: l.Quantity, UnitAmount: l.UnitAmount, Discount: l.Discount,
		}
		if l.Period != nil {
			p := linePeriod(l.Period, requestPeriod(ir))
			line.Period = &billingv1alpha1.InvoicePeriod{Start: p.Start, End: p.End}
		}
		if si != nil {
			line.Tax = orZero(taxes[billingLineKey(i)])
		}
		ir.Status.Lines = append(ir.Status.Lines, line)
	}

	msg := "The invoice as it stands"
	if c := apimeta.FindStatusCondition(ir.Status.Conditions, billingv1alpha1.InvoiceRequestConditionCompleted); c != nil && c.Message != "" {
		msg = c.Message
	}
	if why != "" {
		msg += ", before tax: " + why
	}
	if m := []rune(msg); len(m) > previewMessageMaxLength {
		msg = string(m[:previewMessageMaxLength])
	}
	at := metav1.NewTime(r.clock())
	ir.Status.Phase, ir.Status.CompletedAt = billingv1alpha1.InvoiceRequestPhaseSucceeded, &at
	apimeta.SetStatusCondition(&ir.Status.Conditions, metav1.Condition{
		Type: billingv1alpha1.InvoiceRequestConditionCompleted, Status: metav1.ConditionTrue,
		Reason: billingv1alpha1.InvoiceRequestReasonSucceeded, Message: msg, ObservedGeneration: ir.Generation,
	})
	if err := r.Client.Status().Update(ctx, ir); err != nil {
		return fmt.Errorf("completing InvoiceRequest %s: %w", ir.Name, err)
	}
	return nil
}

// afterDiscount is what a line comes to once its discount is off, as a
// request's lines give it.
func afterDiscount(l billingv1alpha1.InvoiceLine) string {
	amount, err := decimal.NewFromString(l.Amount)
	discount, err2 := decimal.NewFromString(orZero(l.Discount))
	if err != nil || err2 != nil {
		return l.Amount
	}
	return amount.Sub(discount).StringFixed(2)
}

// requestPeriod is the period of a line without one: the invoice's day.
func requestPeriod(ir *billingv1alpha1.InvoiceRequest) billingv1alpha1.InvoicePeriod {
	day := ir.CreationTimestamp
	if ir.Status.InvoiceDate != nil {
		day = *ir.Status.InvoiceDate
	}
	return billingv1alpha1.InvoicePeriod{Start: day, End: day}
}

// requestPreviewName is the StripeInvoice that works out a request's tax.
func requestPreviewName(ir *billingv1alpha1.InvoiceRequest) string {
	name := "request-" + ir.Name
	if len(name) > 253 {
		sum := sha256.Sum256([]byte(ir.Name))
		name = name[:242] + "-" + hex.EncodeToString(sum[:])[:10]
	}
	return name
}

func (r *InvoiceRequestPreviewReconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// SetupWithManager wires the reconciler, unless billing's InvoiceRequest
// isn't served yet.
func (r *InvoiceRequestPreviewReconciler) SetupWithManager(mgr ctrl.Manager) error {
	gvk := billingv1alpha1.GroupVersion.WithKind("InvoiceRequest")
	if _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		if apimeta.IsNoMatchError(err) {
			mgr.GetLogger().Info("billing's InvoiceRequest isn't served; its previews won't be completed")
			return nil
		}
		return fmt.Errorf("looking for billing's InvoiceRequest: %w", err)
	}
	r.Client = mgr.GetClient()
	return ctrl.NewControllerManagedBy(mgr).
		Named("invoicerequestpreview").
		For(&billingv1alpha1.InvoiceRequest{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			ir, ok := obj.(*billingv1alpha1.InvoiceRequest)
			return ok && waitsForTax(ir)
		}))).
		Owns(&stripev1alpha1.StripeInvoice{}).
		Complete(r)
}
