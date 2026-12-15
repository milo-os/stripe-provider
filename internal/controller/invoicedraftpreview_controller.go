// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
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

// previewMessageMaxLength is the longest message a draft's preview takes.
const previewMessageMaxLength = 1024

// InvoiceDraftPreviewReconciler previews the separate invoices staff are
// preparing in billing: what each would come to with tax, on the draft's
// status.preview. For each generation of a Manual draft with lines, it
// keeps a Preview StripeInvoice, owned by the draft, which asks Stripe and
// deletes itself after a while. Nothing is created in Stripe.
//
// The upcoming invoice billing builds isn't previewed, nor a draft that's
// been sent.
type InvoiceDraftPreviewReconciler struct {
	Client client.Client

	// ProviderConfigName names the StripeProviderConfig, for its custom
	// charge pricing.
	ProviderConfigName string
}

// +kubebuilder:rbac:groups=billing.miloapis.com,resources=invoicedrafts,verbs=get;list;watch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=invoicedrafts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripeinvoices,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripeproviderconfigs,verbs=get;list;watch

// Reconcile previews one invoice draft.
func (r *InvoiceDraftPreviewReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var draft billingv1alpha1.InvoiceDraft
	if err := r.Client.Get(ctx, req.NamespacedName, &draft); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !previewsDraft(&draft) {
		return ctrl.Result{}, nil
	}
	// One that said why it couldn't be worked out is tried again: its
	// StripeInvoice may have been since.
	if p := draft.Status.Preview; p != nil && p.ObservedGeneration == draft.Generation && p.Message == "" {
		return ctrl.Result{}, nil
	}
	if len(draft.Spec.Lines) == 0 {
		return ctrl.Result{}, r.setPreview(ctx, &draft, nil)
	}

	var si stripev1alpha1.StripeInvoice
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: draft.Namespace, Name: draftPreviewName(&draft)}, &si)
	switch {
	case apierrors.IsNotFound(err):
		return ctrl.Result{}, r.createPreview(ctx, &draft)
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("getting StripeInvoice to preview InvoiceDraft %s: %w", draft.Name, err)
	case !metav1.IsControlledBy(&si, &draft):
		// Left by an earlier draft with this name, and on its way out.
		return ctrl.Result{RequeueAfter: stripeInvoiceWaitRequeue}, nil
	}

	ready := apimeta.FindStatusCondition(si.Status.Conditions, stripev1alpha1.StripeInvoiceConditionReady)
	switch {
	case ready == nil:
		return ctrl.Result{}, nil
	case ready.Status != metav1.ConditionTrue:
		return ctrl.Result{}, r.setPreview(ctx, &draft, &billingv1alpha1.InvoiceDraftPreview{Message: ready.Message})
	}
	if c := apimeta.FindStatusCondition(si.Status.Conditions, stripev1alpha1.StripeInvoiceConditionAmountsMatch); c != nil && c.Status == metav1.ConditionFalse {
		return ctrl.Result{}, r.setPreview(ctx, &draft, &billingv1alpha1.InvoiceDraftPreview{
			Message: "Stripe's amounts differ from the invoice's: " + c.Message,
		})
	}
	return ctrl.Result{}, r.setPreview(ctx, &draft, previewFromStripe(&draft, &si))
}

// previewsDraft reports whether a draft is a separate invoice staff are
// still preparing.
func previewsDraft(d *billingv1alpha1.InvoiceDraft) bool {
	return d.DeletionTimestamp.IsZero() && d.Spec.Send == billingv1alpha1.InvoiceDraftSendManual &&
		(d.Status.Phase == "" || d.Status.Phase == billingv1alpha1.InvoiceDraftPhaseDraft)
}

// createPreview asks for a preview of the draft's current lines, or says on
// the draft why they can't be invoiced.
func (r *InvoiceDraftPreviewReconciler) createPreview(ctx context.Context, d *billingv1alpha1.InvoiceDraft) error {
	custom, err := customChargePricing(ctx, r.Client, r.ProviderConfigName)
	if err != nil {
		return err
	}
	lines, reason, msg := stripeInvoiceLines(d.Spec.Lines, billingv1alpha1.InvoicePeriod{Start: d.Spec.Date, End: d.Spec.Date}, custom)
	if reason != "" {
		return r.setPreview(ctx, d, &billingv1alpha1.InvoiceDraftPreview{Message: msg})
	}
	si := &stripev1alpha1.StripeInvoice{
		ObjectMeta: metav1.ObjectMeta{Namespace: d.Namespace, Name: draftPreviewName(d)},
		Spec: stripev1alpha1.StripeInvoiceSpec{
			BillingAccountRef: stripev1alpha1.BillingAccountLocalRef{Name: d.Spec.BillingAccountRef.Name},
			Purpose:           stripev1alpha1.StripeInvoicePurposePreview,
			Currency:          "USD",
			Lines:             lines,
		},
	}
	if err := controllerutil.SetControllerReference(d, si, r.Client.Scheme()); err != nil {
		return err
	}
	if err := r.Client.Create(ctx, si); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating StripeInvoice %s: %w", si.Name, err)
	}
	log.FromContext(ctx).Info("previewing an invoice draft", "invoiceDraft", d.Name, "stripeInvoice", si.Name, "lines", len(lines))
	return nil
}

// previewFromStripe is Stripe's amounts for a draft. A line left off the
// StripeInvoice, because it bills nothing, has no tax.
func previewFromStripe(d *billingv1alpha1.InvoiceDraft, si *stripev1alpha1.StripeInvoice) *billingv1alpha1.InvoiceDraftPreview {
	taxes := map[string]string{}
	for _, l := range si.Status.Lines {
		taxes[l.Key] = l.Tax
	}
	p := &billingv1alpha1.InvoiceDraftPreview{
		Tax:             si.Status.Tax,
		TotalWithTax:    si.Status.Total,
		StartingBalance: si.Status.StartingBalance,
		AmountDue:       si.Status.AmountDue,
	}
	for i := range d.Spec.Lines {
		p.LineTaxes = append(p.LineTaxes, orZero(taxes[billingLineKey(i)]))
	}
	return p
}

// setPreview writes the draft's preview, for its current generation.
func (r *InvoiceDraftPreviewReconciler) setPreview(ctx context.Context, d *billingv1alpha1.InvoiceDraft, p *billingv1alpha1.InvoiceDraftPreview) error {
	base := d.DeepCopy()
	if p != nil {
		p.ObservedGeneration = d.Generation
		if msg := []rune(p.Message); len(msg) > previewMessageMaxLength {
			p.Message = string(msg[:previewMessageMaxLength])
		}
	}
	d.Status.Preview = p
	if equality.Semantic.DeepEqual(base.Status, d.Status) {
		return nil
	}
	if err := r.Client.Status().Patch(ctx, d, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("updating InvoiceDraft %s's preview: %w", d.Name, err)
	}
	return nil
}

// draftPreviewName is the name of the StripeInvoice that previews a draft
// as it is now: a preview's spec can't change, so each generation has its
// own.
func draftPreviewName(d *billingv1alpha1.InvoiceDraft) string {
	prefix, suffix := "preview-"+d.Name, fmt.Sprintf("-%d", d.Generation)
	if len(prefix)+len(suffix) > 253 {
		sum := sha256.Sum256([]byte(d.Name))
		suffix = "-" + hex.EncodeToString(sum[:])[:10] + suffix
		prefix = prefix[:253-len(suffix)]
	}
	return prefix + suffix
}

// SetupWithManager wires the reconciler, unless billing's InvoiceDraft
// isn't served: watching it would stop the manager.
func (r *InvoiceDraftPreviewReconciler) SetupWithManager(mgr ctrl.Manager) error {
	gvk := billingv1alpha1.GroupVersion.WithKind("InvoiceDraft")
	if _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		if apimeta.IsNoMatchError(err) {
			mgr.GetLogger().Info("billing's InvoiceDraft isn't served; invoice drafts won't be previewed")
			return nil
		}
		return fmt.Errorf("looking for billing's InvoiceDraft: %w", err)
	}
	r.Client = mgr.GetClient()
	return ctrl.NewControllerManagedBy(mgr).
		Named("invoicedraftpreview").
		For(&billingv1alpha1.InvoiceDraft{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			d, ok := obj.(*billingv1alpha1.InvoiceDraft)
			return ok && previewsDraft(d)
		}))).
		Owns(&stripev1alpha1.StripeInvoice{}).
		Complete(r)
}
