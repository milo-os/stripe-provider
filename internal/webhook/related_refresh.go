// SPDX-License-Identifier: AGPL-3.0-only

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	stripego "github.com/stripe/stripe-go/v87"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	"go.miloapis.com/stripe-provider/internal/controller"
	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"
)

// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripeinvoices,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripecustomers,verbs=get;list;watch;patch

// relatedPayload is the subset of a credit note, charge, refund, dispute or
// customer that says whose it is.
type relatedPayload struct {
	ID string `json:"id"`
	// Invoice is a credit note's invoice.
	Invoice json.RawMessage `json:"invoice"`
	// PaymentIntent is a charge's, refund's or dispute's.
	PaymentIntent json.RawMessage `json:"payment_intent"`
	// Balance is a customer's.
	Balance int64 `json:"balance"`
}

func decodeRelated(event *stripego.Event) (*relatedPayload, error) {
	if event.Data == nil || len(event.Data.Raw) == 0 {
		return nil, errors.New("event has no data")
	}
	var p relatedPayload
	if err := json.Unmarshal(event.Data.Raw, &p); err != nil {
		return nil, fmt.Errorf("decoding %s payload: %w", event.Type, err)
	}
	return &p, nil
}

// objectID returns the ID in a field Stripe sends as an ID, or as the
// object when it was expanded. It's "" for null.
func objectID(raw json.RawMessage) string {
	var id string
	if err := json.Unmarshal(raw, &id); err == nil {
		return id
	}
	var expanded struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &expanded); err == nil {
		return expanded.ID
	}
	return ""
}

// refreshCreditNoteInvoice has the StripeInvoice whose invoice a credit
// note is against read it from Stripe again.
func (wh *Webhook) refreshCreditNoteInvoice(ctx context.Context, event *stripego.Event) error {
	p, err := decodeRelated(event)
	if err != nil {
		return err
	}
	return wh.refreshStripeInvoicesByID(ctx, event, objectID(p.Invoice))
}

// refreshPaymentInvoices has the StripeInvoices that a refunded or disputed
// payment paid read their invoices from Stripe again. A charge, a refund
// and a dispute name their PaymentIntent, not an invoice, so Stripe is
// asked which invoices it paid: one call.
func (wh *Webhook) refreshPaymentInvoices(ctx context.Context, event *stripego.Event) error {
	p, err := decodeRelated(event)
	if err != nil {
		return err
	}
	intent := objectID(p.PaymentIntent)
	if intent == "" {
		// Not a payment of an invoice we wrote: those all have one.
		return nil
	}
	lookup := wh.invoicesPaidBy
	if lookup == nil {
		cfg, err := stripeinternal.ResolveConfig(ctx, wh.Client, wh.ProviderConfigName)
		if err != nil {
			return fmt.Errorf("resolving StripeProviderConfig: %w", err)
		}
		lookup = stripeinternal.NewClient(cfg).InvoicesPaidBy
	}
	invoices, err := lookup(ctx, intent)
	if err != nil {
		return err
	}
	return wh.refreshStripeInvoicesByID(ctx, event, invoices...)
}

// refreshStripeInvoicesByID stamps the event's ID on each StripeInvoice that
// wrote one of the Stripe invoices, to have it read again. Invoices nothing
// here wrote, and preview drafts, are left alone.
func (wh *Webhook) refreshStripeInvoicesByID(ctx context.Context, event *stripego.Event, invoiceIDs ...string) error {
	invoiceIDs = slices.DeleteFunc(invoiceIDs, func(id string) bool { return id == "" })
	if len(invoiceIDs) == 0 {
		return nil
	}
	var list stripev1alpha1.StripeInvoiceList
	if err := wh.Client.List(ctx, &list); err != nil {
		return fmt.Errorf("listing StripeInvoices: %w", err)
	}
	for i := range list.Items {
		si := &list.Items[i]
		if si.Spec.Purpose != stripev1alpha1.StripeInvoicePurposeInvoice || !slices.Contains(invoiceIDs, si.Status.InvoiceID) {
			continue
		}
		if err := wh.stampRefresh(ctx, si, controller.StripeInvoiceRefreshAnnotation, event.ID); err != nil {
			return err
		}
	}
	return nil
}

// refreshCustomerBalance has a StripeCustomer's balance read from Stripe
// again when Stripe says the customer changed and its balance isn't the
// one status holds. Stripe has no event for a balance transaction: a
// change to the balance is a change to the customer. Our own updates to
// the customer's details send the same event, and are left alone.
func (wh *Webhook) refreshCustomerBalance(ctx context.Context, event *stripego.Event) error {
	p, err := decodeRelated(event)
	if err != nil {
		return err
	}
	if p.ID == "" {
		return errors.New("customer payload missing id")
	}
	var list stripev1alpha1.StripeCustomerList
	if err := wh.Client.List(ctx, &list); err != nil {
		return fmt.Errorf("listing StripeCustomers: %w", err)
	}
	for i := range list.Items {
		sc := &list.Items[i]
		if sc.Status.StripeCustomerID != p.ID || controller.StripeCustomerBalanceIs(sc, p.Balance) {
			continue
		}
		if err := wh.stampRefresh(ctx, sc, controller.StripeCustomerRefreshAnnotation, event.ID); err != nil {
			return err
		}
	}
	return nil
}

// stampRefresh writes the event's ID to obj's refresh annotation, which its
// controller takes as word that Stripe has news of it. An object that's
// gone, or already stamped with this event, is left alone.
func (wh *Webhook) stampRefresh(ctx context.Context, obj client.Object, annotation, eventID string) error {
	annotations := obj.GetAnnotations()
	if annotations[annotation] == eventID {
		return nil
	}
	patch := client.MergeFrom(obj.DeepCopyObject().(client.Object))
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[annotation] = eventID
	obj.SetAnnotations(annotations)
	if err := wh.Client.Patch(ctx, obj, patch); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("patching %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	return nil
}
