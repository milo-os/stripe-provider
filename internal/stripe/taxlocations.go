// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"fmt"

	stripego "github.com/stripe/stripe-go/v87"
)

// TaxLocationDetails is a Stripe tax location to make.
type TaxLocationDetails struct {
	// IdempotencyKey names the Location and its address, so a create whose
	// response was lost isn't repeated.
	IdempotencyKey string
	// Description says what it's for in Stripe: the Location's name.
	Description string

	Line1, Line2, City, State, PostalCode, Country string
}

// CreateTaxLocation makes the performance location that Products taxed at
// an address name, and returns its ID. Stripe can't change or delete one.
func (c *Client) CreateTaxLocation(ctx context.Context, d TaxLocationDetails) (string, error) {
	address := &stripego.AddressParams{
		Line1:   stripego.String(d.Line1),
		City:    stripego.String(d.City),
		Country: stripego.String(d.Country),
	}
	if d.Line2 != "" {
		address.Line2 = stripego.String(d.Line2)
	}
	if d.State != "" {
		address.State = stripego.String(d.State)
	}
	if d.PostalCode != "" {
		address.PostalCode = stripego.String(d.PostalCode)
	}
	params := &stripego.TaxLocationCreateParams{
		Address:     address,
		Description: stripego.String(d.Description),
		Type:        stripego.String(string(stripego.TaxLocationTypePerformance)),
	}
	params.SetIdempotencyKey(d.IdempotencyKey)
	location, err := c.api.V1TaxLocations.Create(ctx, params)
	if err != nil {
		return "", fmt.Errorf("creating Stripe tax location for %s: %w", d.Description, err)
	}
	return location.ID, nil
}
