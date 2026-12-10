// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"
)

const (
	// checkoutSessionTTL is how long a hosted setup page stays open.
	// Stripe allows at most 24 hours from creation; the margin keeps a
	// slow request or clock skew from going over.
	checkoutSessionTTL = 24*time.Hour - 5*time.Minute

	// checkoutSessionRenewBefore replaces a session this long before it
	// expires, so a client never hands out a link about to stop working.
	checkoutSessionRenewBefore = 10 * time.Minute

	// setupLinkWait is how long to wait for billing to create the
	// PaymentMethodSetupLink before looking again.
	setupLinkWait = 5 * time.Second

	// reasonHostedCollectionUnsupported fails a Hosted payment method this
	// provider can't host a page for.
	reasonHostedCollectionUnsupported = "HostedCollectionUnsupported"
)

// hostedSetupStripe is the part of the Stripe client the hosted setup flow
// uses.
type hostedSetupStripe interface {
	stripeCustomerEnsurer
	CreateSetupCheckoutSession(ctx context.Context, p stripeinternal.SetupCheckoutSessionParams) (*stripeinternal.CheckoutSessionResult, error)
	GetCheckoutSession(ctx context.Context, id string) (*stripeinternal.CheckoutSessionResult, error)
	ExpireCheckoutSession(ctx context.Context, id string) error
}

// reconcileHosted collects a Hosted payment method's card on a Stripe
// Checkout session in setup mode instead of a SetupIntent the client
// confirms itself. The session's link goes on the billing
// PaymentMethodSetupLink of the same name, which billing creates and only
// those who can add payment methods can read.
//
// The session's SetupIntent carries the same metadata as an embedded
// SetupIntent, so the existing setup_intent webhooks make the payment
// method Active.
func (r *StripePaymentMethodReconciler) reconcileHosted(ctx context.Context, spm *stripev1alpha1.StripePaymentMethod, pm *billingv1alpha1.PaymentMethod) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	cfg, err := stripeinternal.ResolveConfig(ctx, r.Client, r.ProviderConfigName)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("resolving StripeProviderConfig: %w", err)
	}
	if cfg.HostedSetup == nil {
		return ctrl.Result{}, r.failHosted(ctx, spm, pm, reasonHostedCollectionUnsupported,
			"This payment provider has no hosted setup page configured. Add the card another way.")
	}

	var link billingv1alpha1.PaymentMethodSetupLink
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: pm.Namespace, Name: pm.Name}, &link); err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(1).Info("waiting for billing to create the setup link", "paymentMethod", pm.Name)
			return ctrl.Result{RequeueAfter: setupLinkWait}, nil
		}
		return ctrl.Result{}, fmt.Errorf("getting PaymentMethodSetupLink %s/%s: %w", pm.Namespace, pm.Name, err)
	}

	stripe := r.hostedStripe(cfg)
	now := r.clock()

	if cs := spm.Status.CheckoutSession; cs != nil && cs.ID != "" {
		if checkoutSessionFresh(cs, now) {
			done, err := r.publishOpenSession(ctx, stripe, spm, &link, now)
			if err != nil {
				return ctrl.Result{}, err
			}
			if done {
				if err := r.ensurePaymentMethodAwaiting(ctx, spm); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{RequeueAfter: cs.ExpiresAt.Sub(now) - checkoutSessionRenewBefore}, nil
			}
		}
		// Expired, about to, or no longer open: stop the old link working
		// before handing out a new one. Best effort; Stripe expires it
		// anyway.
		if err := stripe.ExpireCheckoutSession(ctx, cs.ID); err != nil {
			logger.Info("expiring old Checkout session failed; creating a new one anyway",
				"checkoutSession", cs.ID, "error", err.Error())
		}
	}

	var ba billingv1alpha1.BillingAccount
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: pm.Namespace, Name: pm.Spec.BillingAccountRef.Name}, &ba); err != nil {
		return ctrl.Result{}, fmt.Errorf("getting BillingAccount %q: %w", pm.Spec.BillingAccountRef.Name, err)
	}
	customerID, err := r.customers().Ensure(ctx, stripe, &ba)
	if errors.Is(err, errNamespaceTerminating) {
		return ctrl.Result{}, nil
	}
	var taxErr *stripeinternal.TaxIDError
	if errors.As(err, &taxErr) {
		// As for SetupIntents: the customer exists, only its tax IDs
		// failed. Don't hold up the card for that.
		logger.Info("tax IDs failed to apply on Stripe customer; continuing without them",
			"customer", customerID, "billingAccount", ba.Name, "error", taxErr.Underlying)
		err = nil
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("ensuring Stripe customer: %w", err)
	}

	session, err := stripe.CreateSetupCheckoutSession(ctx, stripeinternal.SetupCheckoutSessionParams{
		CustomerID:                   customerID,
		StripePaymentMethodNamespace: spm.Namespace,
		StripePaymentMethodName:      spm.Name,
		SuccessURL:                   cfg.HostedSetup.SuccessURL,
		CancelURL:                    cfg.HostedSetup.CancelURL,
		ExpiresAt:                    now.Add(checkoutSessionTTL),
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	expiresAt := metav1.NewTime(session.ExpiresAt)

	base := spm.DeepCopy()
	spm.Status.Phase = stripev1alpha1.StripePaymentMethodPhaseAwaitingConfirmation
	spm.Status.StripeCustomerID = customerID
	spm.Status.CheckoutSession = &stripev1alpha1.StripeCheckoutSessionStatus{ID: session.ID, ExpiresAt: &expiresAt}
	apimeta.SetStatusCondition(&spm.Status.Conditions, metav1.Condition{
		Type:               "CheckoutSessionReady",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: spm.Generation,
		Reason:             "LinkAvailable",
		Message:            fmt.Sprintf("Stripe Checkout session %s created (expires %s).", session.ID, expiresAt.Format(time.RFC3339)),
	})
	spm.Status.ObservedGeneration = spm.Generation
	if err := r.Client.Status().Patch(ctx, spm, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, fmt.Errorf("patching StripePaymentMethod status: %w", err)
	}
	logger.Info("created Stripe Checkout session", "checkoutSession", session.ID,
		"customer", customerID, "stripePaymentMethod", spm.Name, "expiresAt", session.ExpiresAt)

	if err := r.patchSetupLink(ctx, &link, session.URL, &expiresAt); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.ensurePaymentMethodAwaiting(ctx, spm); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: session.ExpiresAt.Sub(now) - checkoutSessionRenewBefore}, nil
}

// publishOpenSession makes sure the setup link carries the current
// session's link. It reports false when the session isn't open any more
// and needs replacing.
func (r *StripePaymentMethodReconciler) publishOpenSession(ctx context.Context, stripe hostedSetupStripe, spm *stripev1alpha1.StripePaymentMethod, link *billingv1alpha1.PaymentMethodSetupLink, now time.Time) (bool, error) {
	cs := spm.Status.CheckoutSession
	if link.Status.URL != "" && link.Status.ExpiresAt != nil && link.Status.ExpiresAt.Equal(cs.ExpiresAt) {
		return true, nil
	}
	// The link is missing or stale (the last patch failed, say). The URL
	// isn't kept on StripePaymentMethod, so ask Stripe for it.
	session, err := stripe.GetCheckoutSession(ctx, cs.ID)
	if err != nil {
		return false, err
	}
	switch session.Status {
	case "open":
		return true, r.patchSetupLink(ctx, link, session.URL, cs.ExpiresAt)
	case "complete":
		// The card was added; the setup_intent.succeeded webhook finishes
		// the job. Don't open another session meanwhile.
		return true, nil
	default:
		return false, nil
	}
}

// patchSetupLink writes the hosted page's link and expiry to the billing
// PaymentMethodSetupLink.
func (r *StripePaymentMethodReconciler) patchSetupLink(ctx context.Context, link *billingv1alpha1.PaymentMethodSetupLink, url string, expiresAt *metav1.Time) error {
	base := link.DeepCopy()
	link.Status.URL = url
	link.Status.ExpiresAt = expiresAt
	if err := r.Client.Status().Patch(ctx, link, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patching PaymentMethodSetupLink %s/%s status: %w", link.Namespace, link.Name, err)
	}
	return nil
}

// failHosted fails a Hosted payment method this provider can't collect,
// on both the StripePaymentMethod and the billing PaymentMethod.
func (r *StripePaymentMethodReconciler) failHosted(ctx context.Context, spm *stripev1alpha1.StripePaymentMethod, pm *billingv1alpha1.PaymentMethod, reason, message string) error {
	spmBase := spm.DeepCopy()
	spm.Status.Phase = stripev1alpha1.StripePaymentMethodPhaseFailed
	spm.Status.FailureReason = reason
	spm.Status.FailureMessage = message
	spm.Status.ObservedGeneration = spm.Generation
	if err := r.Client.Status().Patch(ctx, spm, client.MergeFrom(spmBase)); err != nil {
		return fmt.Errorf("patching StripePaymentMethod status: %w", err)
	}

	pmBase := pm.DeepCopy()
	pm.Status.Phase = billingv1alpha1.PaymentMethodPhaseFailed
	pm.Status.FailureReason = reason
	pm.Status.FailureMessage = message
	apimeta.SetStatusCondition(&pm.Status.Conditions, metav1.Condition{
		Type:               billingv1alpha1.PaymentMethodConditionInstrumentReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: pm.Generation,
		Reason:             reason,
		Message:            message,
	})
	if err := r.Client.Status().Patch(ctx, pm, client.MergeFrom(pmBase)); err != nil {
		return fmt.Errorf("patching PaymentMethod status: %w", err)
	}
	return nil
}

// checkoutSessionFresh reports whether a session is far enough from expiry
// to keep handing out.
func checkoutSessionFresh(cs *stripev1alpha1.StripeCheckoutSessionStatus, now time.Time) bool {
	return cs.ExpiresAt != nil && now.Add(checkoutSessionRenewBefore).Before(cs.ExpiresAt.Time)
}

func (r *StripePaymentMethodReconciler) hostedStripe(cfg *stripeinternal.ResolvedConfig) hostedSetupStripe {
	if r.HostedStripe != nil {
		return r.HostedStripe(cfg)
	}
	return stripeinternal.NewClient(cfg)
}

func (r *StripePaymentMethodReconciler) clock() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}
