// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"errors"
	"fmt"
	"time"

	stripego "github.com/stripe/stripe-go/v87"
)

// SetupCheckoutSessionParams are what a Checkout session in setup mode
// needs: whose card it collects, which StripePaymentMethod it finishes,
// where Stripe sends the person afterwards, and when it stops working.
type SetupCheckoutSessionParams struct {
	CustomerID string
	// StripePaymentMethodNamespace and StripePaymentMethodName go on the
	// session's SetupIntent metadata, under the same keys
	// CreateSetupIntent uses, so the existing setup_intent webhooks find
	// the StripePaymentMethod.
	StripePaymentMethodNamespace string
	StripePaymentMethodName      string
	SuccessURL                   string
	CancelURL                    string
	ExpiresAt                    time.Time
}

// CheckoutSessionResult is the subset of a Checkout session the controller
// needs.
type CheckoutSessionResult struct {
	ID        string
	URL       string
	Status    string
	ExpiresAt time.Time
}

// CreateSetupCheckoutSession creates a hosted Checkout session in setup
// mode that saves a card to the customer for later off-session charges,
// and requires a full billing address.
func (c *Client) CreateSetupCheckoutSession(ctx context.Context, p SetupCheckoutSessionParams) (*CheckoutSessionResult, error) {
	if p.CustomerID == "" {
		return nil, errors.New("CreateSetupCheckoutSession requires a customer id")
	}
	params := &stripego.CheckoutSessionCreateParams{
		Mode:                      stripego.String(string(stripego.CheckoutSessionModeSetup)),
		Customer:                  stripego.String(p.CustomerID),
		AllowedPaymentMethodTypes: stripego.StringSlice([]string{"card"}),
		BillingAddressCollection:  stripego.String(string(stripego.CheckoutSessionBillingAddressCollectionRequired)),
		SuccessURL:                stripego.String(p.SuccessURL),
		CancelURL:                 stripego.String(p.CancelURL),
		ExpiresAt:                 stripego.Int64(p.ExpiresAt.Unix()),
		SetupIntentData: &stripego.CheckoutSessionCreateSetupIntentDataParams{
			Metadata: setupIntentMetadata(p.StripePaymentMethodNamespace, p.StripePaymentMethodName),
		},
	}
	s, err := c.api.V1CheckoutSessions.Create(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("creating Stripe Checkout session: %w", err)
	}
	return checkoutSessionResult(s), nil
}

// GetCheckoutSession retrieves a Checkout session.
func (c *Client) GetCheckoutSession(ctx context.Context, id string) (*CheckoutSessionResult, error) {
	s, err := c.api.V1CheckoutSessions.Retrieve(ctx, id, &stripego.CheckoutSessionRetrieveParams{})
	if err != nil {
		return nil, fmt.Errorf("retrieving Stripe Checkout session %q: %w", id, err)
	}
	return checkoutSessionResult(s), nil
}

// ExpireCheckoutSession expires an open Checkout session so its link stops
// working. Idempotent: a session that's already complete, expired or gone
// returns nil.
func (c *Client) ExpireCheckoutSession(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	if _, err := c.api.V1CheckoutSessions.Expire(ctx, id, &stripego.CheckoutSessionExpireParams{}); err != nil {
		var stripeErr *stripego.Error
		if errors.As(err, &stripeErr) && (stripeErr.Code == stripego.ErrorCodeResourceMissing ||
			stripeErr.HTTPStatusCode == 400) {
			// Stripe answers 400 for a session that isn't open any more.
			return nil
		}
		return fmt.Errorf("expiring Stripe Checkout session %q: %w", id, err)
	}
	return nil
}

func checkoutSessionResult(s *stripego.CheckoutSession) *CheckoutSessionResult {
	return &CheckoutSessionResult{
		ID:        s.ID,
		URL:       s.URL,
		Status:    string(s.Status),
		ExpiresAt: time.Unix(s.ExpiresAt, 0).UTC(),
	}
}

// setupIntentMetadata is the metadata the setup_intent webhooks use to find
// the StripePaymentMethod a SetupIntent belongs to.
func setupIntentMetadata(namespace, name string) map[string]string {
	return map[string]string{
		"stripe_payment_method_namespace": namespace,
		"stripe_payment_method_name":      name,
	}
}
