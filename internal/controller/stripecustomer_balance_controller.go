// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"
)

const (
	// StripeCustomerRefreshAnnotation is touched by the webhook when Stripe
	// says a customer changed, to have its balance read again at once.
	StripeCustomerRefreshAnnotation = "stripe.billing.miloapis.com/refresh"

	// customerBalanceRefreshInterval is how often a customer's balance is
	// read from Stripe again, so a missed event only delays it.
	customerBalanceRefreshInterval = 6 * time.Hour
)

// stripeBalanceReader is the part of Stripe the balance reconciler needs.
type stripeBalanceReader interface {
	CustomerBalance(ctx context.Context, customerID string) (*stripeinternal.CustomerBalance, error)
}

// StripeCustomerBalanceReconciler publishes a Stripe customer's balance,
// and the changes Stripe made to it, on its StripeCustomer's status. It
// reads them when the customer's ID is first published, when the webhook
// says the customer changed, and every few hours.
//
// It writes only status.balance and status.balanceTransactions, as a merge
// patch, so it never undoes what StripeCustomers writes to the rest of the
// status.
type StripeCustomerBalanceReconciler struct {
	Client client.Client

	// ProviderConfigName names the StripeProviderConfig for SDK
	// credentials, as for the other reconcilers.
	ProviderConfigName string

	// stripeClientFactory lets tests stand in for Stripe. Production
	// leaves it nil.
	stripeClientFactory func() stripeBalanceReader
}

// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripecustomers,verbs=get;list;watch
// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripecustomers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripeproviderconfigs,verbs=get;list;watch

func (r *StripeCustomerBalanceReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var sc stripev1alpha1.StripeCustomer
	if err := r.Client.Get(ctx, req.NamespacedName, &sc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !sc.DeletionTimestamp.IsZero() || sc.Status.StripeCustomerID == "" {
		// No Stripe customer yet: its ID being published brings it back.
		return ctrl.Result{}, nil
	}
	stripe, err := r.buildStripeClient(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	balance, err := stripe.CustomerBalance(ctx, sc.Status.StripeCustomerID)
	if errors.Is(err, stripeinternal.ErrCustomerDeleted) {
		log.FromContext(ctx).Info("Stripe customer was deleted; leaving its last balance",
			"stripeCustomer", sc.Name, "customerID", sc.Status.StripeCustomerID)
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	base := sc.DeepCopy()
	sc.Status.Balance = majorUnits(balance.Balance)
	sc.Status.BalanceTransactions = nil
	for _, t := range balance.Transactions {
		sc.Status.BalanceTransactions = append(sc.Status.BalanceTransactions, stripev1alpha1.StripeCustomerBalanceTransaction{
			ID: t.ID, Type: t.Type, Amount: majorUnits(t.Amount), Time: metav1.NewTime(t.Time),
			Description: t.Description, Invoice: t.InvoiceID, CreditNote: t.CreditNoteID, AccountCredit: t.AccountCredit,
		})
	}
	if !apiequality.Semantic.DeepEqual(base.Status, sc.Status) {
		if err := r.Client.Status().Patch(ctx, &sc, client.MergeFrom(base)); err != nil {
			return ctrl.Result{}, fmt.Errorf("patching StripeCustomer %q balance: %w", sc.Name, err)
		}
	}
	return ctrl.Result{RequeueAfter: customerBalanceRefreshInterval}, nil
}

func (r *StripeCustomerBalanceReconciler) buildStripeClient(ctx context.Context) (stripeBalanceReader, error) {
	if r.stripeClientFactory != nil {
		return r.stripeClientFactory(), nil
	}
	cfg, err := stripeinternal.ResolveConfig(ctx, r.Client, r.ProviderConfigName)
	if err != nil {
		return nil, fmt.Errorf("resolving StripeProviderConfig: %w", err)
	}
	return stripeinternal.NewClient(cfg), nil
}

// StripeCustomerBalanceIs reports whether sc's status already holds a
// balance of cents: the webhook asks, to tell a change to the balance from
// any other change to the customer.
func StripeCustomerBalanceIs(sc *stripev1alpha1.StripeCustomer, cents int64) bool {
	return sc.Status.Balance == majorUnits(cents)
}

// customerBalanceStale passes a StripeCustomer when it's created, when its
// Stripe customer's ID is published, and when the webhook asks for its
// balance to be read again. Every other change, this reconciler's own
// status writes among them, is left alone: each pass costs Stripe calls.
var customerBalanceStale = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldSC, okOld := e.ObjectOld.(*stripev1alpha1.StripeCustomer)
		newSC, okNew := e.ObjectNew.(*stripev1alpha1.StripeCustomer)
		return okOld && okNew && (oldSC.Status.StripeCustomerID != newSC.Status.StripeCustomerID ||
			oldSC.Annotations[StripeCustomerRefreshAnnotation] != newSC.Annotations[StripeCustomerRefreshAnnotation])
	},
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// SetupWithManager wires the reconciler.
func (r *StripeCustomerBalanceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.Client = mgr.GetClient()
	return ctrl.NewControllerManagedBy(mgr).
		Named("stripecustomerbalance").
		For(&stripev1alpha1.StripeCustomer{}, builder.WithPredicates(customerBalanceStale)).
		Complete(r)
}
