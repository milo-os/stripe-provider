// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"fmt"
	"time"

	stripego "github.com/stripe/stripe-go/v87"
)

// MetadataCreditFor, on a change to a customer's balance, is the UID of the
// StripeInvoice it gives account credit to.
const MetadataCreditFor = "datum_credit_for"

// RecalculateInvoice has Stripe work a draft's tax out again, from the
// customer as it is now, and reads the result: what the invoice will come to
// when it's finalized. An invoice past draft is just read.
func (c *Client) RecalculateInvoice(ctx context.Context, id string) (*InvoiceResult, error) {
	inv, err := c.retrieveInvoice(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("retrieving Stripe invoice %s: %w", id, err)
	}
	if inv.Status == stripego.InvoiceStatusDraft {
		if inv, err = c.recalculateTax(ctx, id); err != nil {
			return nil, err
		}
	}
	return c.invoiceResult(ctx, inv)
}

// recalculateTax updates a draft, which has Stripe work its tax out again,
// such as for a customer that has since gained an address.
func (c *Client) recalculateTax(ctx context.Context, id string) (*stripego.Invoice, error) {
	params := &stripego.InvoiceUpdateParams{AutomaticTax: &stripego.InvoiceUpdateAutomaticTaxParams{Enabled: stripego.Bool(true)}}
	params.AddExpand(expandTaxRates)
	inv, err := c.api.V1Invoices.Update(ctx, id, params)
	if err != nil {
		return nil, fmt.Errorf("recalculating tax on Stripe invoice %s: %w", id, err)
	}
	return inv, nil
}

// InvoiceCredit is account credit for one invoice.
type InvoiceCredit struct {
	CustomerID string
	// For is the UID of the StripeInvoice it's for, kept on each change to
	// the customer's balance so it's found again.
	For string
	// Since is when the StripeInvoice was made: nothing is older.
	Since       time.Time
	Description string
}

// InvoiceCreditGiven is how much account credit the customer's balance was
// given for an invoice, in cents, less what was taken back.
func (c *Client) InvoiceCreditGiven(ctx context.Context, credit InvoiceCredit) (int64, error) {
	params := &stripego.CustomerBalanceTransactionListParams{
		Customer: stripego.String(credit.CustomerID),
		// An hour earlier, in case Stripe's clock and the cluster's differ.
		CreatedRange: &stripego.RangeQueryParams{GreaterThanOrEqual: credit.Since.Add(-time.Hour).Unix()},
	}
	params.Limit = stripego.Int64(100)
	var given int64
	for txn, err := range c.api.V1CustomerBalanceTransactions.List(ctx, params).All(ctx) {
		if err != nil {
			return 0, fmt.Errorf("listing balance transactions of Stripe customer %s: %w", credit.CustomerID, err)
		}
		if txn.Metadata[MetadataCreditFor] == credit.For {
			// Stripe signs credit to the customer as negative.
			given -= txn.Amount
		}
	}
	return given, nil
}

// SetInvoiceCredit makes the account credit the customer's balance was given
// for an invoice come to amount cents, by adding or taking back the
// difference. Stripe takes the balance off the customer's next invoice as
// it's finalized, after tax.
//
// It reads what was given first, so doing it again changes nothing.
func (c *Client) SetInvoiceCredit(ctx context.Context, credit InvoiceCredit, amount int64) error {
	given, err := c.InvoiceCreditGiven(ctx, credit)
	if err != nil || given == amount {
		return err
	}
	if _, err := c.api.V1CustomerBalanceTransactions.Create(ctx, &stripego.CustomerBalanceTransactionCreateParams{
		Customer:    stripego.String(credit.CustomerID),
		Amount:      stripego.Int64(given - amount),
		Currency:    stripego.String("usd"),
		Description: stripego.String(credit.Description),
		Metadata:    map[string]string{MetadataCreditFor: credit.For},
	}); err != nil {
		return fmt.Errorf("changing the balance of Stripe customer %s: %w", credit.CustomerID, err)
	}
	return nil
}
