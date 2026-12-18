// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"fmt"
	"strings"
	"time"

	stripego "github.com/stripe/stripe-go/v87"
)

// Stripe invoice statuses.
const (
	InvoiceStatusDraft         = "draft"
	InvoiceStatusOpen          = "open"
	InvoiceStatusPaid          = "paid"
	InvoiceStatusUncollectible = "uncollectible"
	InvoiceStatusVoid          = "void"
)

// maxCustomerInvoices bounds ListCustomerInvoices: 20 pages of 100 is far
// more invoices than one customer has.
const maxCustomerInvoices = 2000

// CustomerInvoice is one of a Stripe customer's invoices, whoever made it,
// with amounts in the currency's minor unit (cents for USD).
type CustomerInvoice struct {
	ID string
	// Number is the invoice number printed on the invoice, set once it is
	// finalized.
	Number   string
	Status   string
	Currency string // ISO 4217, upper case
	Total    int64
	// AmountDue is what the customer owes after credit notes issued before
	// payment, and AmountRemaining what's still to pay of it.
	AmountDue       int64
	AmountPaid      int64
	AmountRemaining int64
	Created         time.Time
	PeriodStart     time.Time
	PeriodEnd       time.Time
	DueDate         *time.Time
	PaidAt          *time.Time
	// HostedInvoiceURL is "" while the invoice is a draft.
	HostedInvoiceURL string
	Metadata         map[string]string
	// AttemptCount is how many times Stripe has tried to collect the
	// invoice, and NextPaymentAttempt when it will try next (nil when it
	// won't retry).
	AttemptCount       int64
	NextPaymentAttempt *time.Time
}

// ListCustomerInvoices returns every invoice of the Stripe customer, drafts
// included, newest first.
func (c *Client) ListCustomerInvoices(ctx context.Context, customerID string) ([]CustomerInvoice, error) {
	params := &stripego.InvoiceListParams{Customer: stripego.String(customerID)}
	params.Limit = stripego.Int64(100)
	var out []CustomerInvoice
	for inv, err := range c.api.V1Invoices.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("listing Stripe invoices of customer %s: %w", customerID, err)
		}
		if len(out) == maxCustomerInvoices {
			return nil, fmt.Errorf("listing Stripe invoices of customer %s: more than %d", customerID, maxCustomerInvoices)
		}
		out = append(out, customerInvoice(inv))
	}
	return out, nil
}

// SetInvoiceMetadata sets the given metadata keys on the invoice, leaving
// its other keys as they are. Stripe allows this on an invoice in any
// status.
func (c *Client) SetInvoiceMetadata(ctx context.Context, invoiceID string, metadata map[string]string) error {
	params := &stripego.InvoiceUpdateParams{Metadata: metadata}
	if _, err := c.api.V1Invoices.Update(ctx, invoiceID, params); err != nil {
		return fmt.Errorf("setting metadata on Stripe invoice %s: %w", invoiceID, err)
	}
	return nil
}

// InvoicePayments returns the invoice's payments, oldest first, as
// RetrieveInvoice reads them, without the bank transfers behind them.
func (c *Client) InvoicePayments(ctx context.Context, invoiceID string) ([]PaymentResult, error) {
	payments, _, err := c.invoicePayments(ctx, invoiceID)
	return payments, err
}

func customerInvoice(inv *stripego.Invoice) CustomerInvoice {
	out := CustomerInvoice{
		ID:                 inv.ID,
		Number:             inv.Number,
		Status:             string(inv.Status),
		Currency:           strings.ToUpper(string(inv.Currency)),
		Total:              inv.Total,
		AmountDue:          inv.AmountDue,
		AmountPaid:         inv.AmountPaid,
		AmountRemaining:    inv.AmountRemaining,
		Created:            unixTime(inv.Created),
		PeriodStart:        unixTime(inv.PeriodStart),
		PeriodEnd:          unixTime(inv.PeriodEnd),
		DueDate:            unixTimePtr(inv.DueDate),
		HostedInvoiceURL:   inv.HostedInvoiceURL,
		Metadata:           inv.Metadata,
		AttemptCount:       inv.AttemptCount,
		NextPaymentAttempt: unixTimePtr(inv.NextPaymentAttempt),
	}
	if t := inv.StatusTransitions; t != nil {
		out.PaidAt = unixTimePtr(t.PaidAt)
	}
	return out
}

func unixTimePtr(sec int64) *time.Time {
	if sec == 0 {
		return nil
	}
	t := unixTime(sec)
	return &t
}

// zeroDecimalCurrencies are the currencies Stripe counts in whole units
// rather than hundredths (https://docs.stripe.com/currencies#zero-decimal).
var zeroDecimalCurrencies = map[string]bool{
	"BIF": true, "CLP": true, "DJF": true, "GNF": true, "JPY": true, "KMF": true,
	"KRW": true, "MGA": true, "PYG": true, "RWF": true, "UGX": true, "VND": true,
	"VUV": true, "XAF": true, "XOF": true, "XPF": true,
}

// FormatAmount writes an amount in currency's minor unit as a decimal
// string, the way Milo Invoices carry amounts: 123456 USD is "1234.56".
func FormatAmount(minor int64, currency string) string {
	if zeroDecimalCurrencies[strings.ToUpper(currency)] {
		return fmt.Sprintf("%d", minor)
	}
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	return fmt.Sprintf("%s%d.%02d", sign, minor/100, minor%100)
}
