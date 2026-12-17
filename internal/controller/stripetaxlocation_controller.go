// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"encoding/json"
	"fmt"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"
)

// stripeTaxLocationCreator is what the StripeTaxLocation reconciler needs of
// Stripe, so tests can stand in for it.
type stripeTaxLocationCreator interface {
	CreateTaxLocation(ctx context.Context, d stripeinternal.TaxLocationDetails) (string, error)
}

// StripeTaxLocationReconciler gives Stripe the address each Location's
// charges are taxed at. Another address makes another Stripe tax location;
// the old one stays, for the invoices that used it.
type StripeTaxLocationReconciler struct {
	Client client.Client

	// ProviderConfigName names the StripeProviderConfig for SDK
	// credentials, as for the other reconcilers.
	ProviderConfigName string

	// stripeClientFactory lets tests stand in for Stripe. Production
	// leaves it nil.
	stripeClientFactory func() stripeTaxLocationCreator
}

// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripetaxlocations,verbs=get;list;watch
// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripetaxlocations/status,verbs=get;update;patch

func (r *StripeTaxLocationReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var loc stripev1alpha1.StripeTaxLocation
	if err := r.Client.Get(ctx, req.NamespacedName, &loc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !loc.DeletionTimestamp.IsZero() || taxLocationReady(&loc) {
		return ctrl.Result{}, nil
	}

	var syncErr error
	if loc.Status.TaxLocationID == "" || loc.Status.Address == nil || *loc.Status.Address != loc.Spec.Address {
		var id string
		if id, syncErr = r.create(ctx, &loc); syncErr == nil {
			loc.Status.TaxLocationID = id
			loc.Status.Address = loc.Spec.Address.DeepCopy()
		}
	}
	loc.Status.ObservedGeneration = loc.Generation
	ready := metav1.Condition{
		Type: stripev1alpha1.StripeTaxLocationConditionReady, Status: metav1.ConditionTrue,
		Reason: "Synced", Message: "Stripe has the address", ObservedGeneration: loc.Generation,
	}
	if syncErr != nil {
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, "StripeError", syncErr.Error()
	}
	apimeta.SetStatusCondition(&loc.Status.Conditions, ready)
	if err := r.Client.Status().Update(ctx, &loc); err != nil {
		return ctrl.Result{}, fmt.Errorf("updating StripeTaxLocation status: %w", err)
	}
	if syncErr == nil {
		log.FromContext(ctx).Info("gave Stripe a location's address", "location", loc.Name, "taxLocation", loc.Status.TaxLocationID)
	}
	return ctrl.Result{}, syncErr
}

func (r *StripeTaxLocationReconciler) create(ctx context.Context, loc *stripev1alpha1.StripeTaxLocation) (string, error) {
	var stripe stripeTaxLocationCreator
	if r.stripeClientFactory != nil {
		stripe = r.stripeClientFactory()
	} else {
		cfg, err := stripeinternal.ResolveConfig(ctx, r.Client, r.ProviderConfigName)
		if err != nil {
			return "", fmt.Errorf("resolving StripeProviderConfig: %w", err)
		}
		stripe = stripeinternal.NewClient(cfg)
	}
	a := loc.Spec.Address
	raw, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	return stripe.CreateTaxLocation(ctx, stripeinternal.TaxLocationDetails{
		IdempotencyKey: "stripetaxlocation-" + string(loc.UID) + "-" + shortHash(string(raw)),
		Description:    loc.Name,
		Line1:          a.Line1, Line2: a.Line2, City: a.City, State: a.State, PostalCode: a.PostalCode, Country: a.Country,
	})
}

// taxLocationReady reports whether Stripe has the address the location has
// now.
func taxLocationReady(loc *stripev1alpha1.StripeTaxLocation) bool {
	return loc.Status.TaxLocationID != "" && loc.Status.Address != nil && *loc.Status.Address == loc.Spec.Address &&
		loc.Status.ObservedGeneration == loc.Generation &&
		apimeta.IsStatusConditionTrue(loc.Status.Conditions, stripev1alpha1.StripeTaxLocationConditionReady)
}

// SetupWithManager wires the reconciler.
func (r *StripeTaxLocationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.Client = mgr.GetClient()
	return ctrl.NewControllerManagedBy(mgr).
		Named("stripetaxlocation").
		For(&stripev1alpha1.StripeTaxLocation{}).
		Complete(r)
}
