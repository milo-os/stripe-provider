// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	stripego "github.com/stripe/stripe-go/v87"
)

// MaxBalanceTransactions is how many of a customer's balance transactions
// are read: the newest.
const MaxBalanceTransactions = 100

// CustomerBalance is a Stripe customer's balance and the changes to it, in
// minor units.
type CustomerBalance struct {
	// Balance is what Stripe carries onto the customer's next invoice,
	// signed as Stripe signs it: positive for what they owe, negative for
	// credit.
	Balance int64
	// Transactions are the newest MaxBalanceTransactions changes, oldest
	// first.
	Transactions []BalanceTransactionResult
}

// BalanceTransactionResult is one change to a customer's balance, in minor
// units.
type BalanceTransactionResult struct {
	ID string
	// Type is Stripe's own, such as "adjustment" or "applied_to_invoice".
	Type string
	// Amount is negative for credit given to the customer, positive for a
	// debit.
	Amount      int64
	Time        time.Time
	Description string
	// InvoiceID is the invoice the change belongs to, "" for none.
	InvoiceID string
	// CreditNoteID is the credit note that was credited to the balance, ""
	// for none.
	CreditNoteID string
	// AccountCredit says it gave account credit for an invoice to use, or
	// took it back (see SetInvoiceCredit).
	AccountCredit bool
}

// ErrCustomerDeleted is returned by CustomerBalance for a customer someone
// deleted in Stripe, which has no balance to read.
var ErrCustomerDeleted = errors.New("the Stripe customer was deleted")

// CustomerBalance reads a customer's balance and its newest changes: two
// calls, the customer and one page of its balance transactions.
func (c *Client) CustomerBalance(ctx context.Context, customerID string) (*CustomerBalance, error) {
	customer, err := c.api.V1Customers.Retrieve(ctx, customerID, &stripego.CustomerRetrieveParams{})
	if err != nil {
		return nil, fmt.Errorf("retrieving Stripe customer %s: %w", customerID, err)
	}
	if customer.Deleted {
		return nil, fmt.Errorf("%w: %s", ErrCustomerDeleted, customerID)
	}
	res := &CustomerBalance{Balance: customer.Balance}
	params := &stripego.CustomerBalanceTransactionListParams{Customer: stripego.String(customerID)}
	params.Limit = stripego.Int64(MaxBalanceTransactions)
	for txn, err := range c.api.V1CustomerBalanceTransactions.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("listing balance transactions of Stripe customer %s: %w", customerID, err)
		}
		t := BalanceTransactionResult{
			ID: txn.ID, Type: string(txn.Type), Amount: txn.Amount, Time: unixTime(txn.Created),
			Description: txn.Description, AccountCredit: txn.Metadata[MetadataCreditFor] != "",
		}
		if txn.Invoice != nil {
			t.InvoiceID = txn.Invoice.ID
		}
		if txn.CreditNote != nil {
			t.CreditNoteID = txn.CreditNote.ID
		}
		res.Transactions = append(res.Transactions, t)
		// Only the first page: the newest.
		if len(res.Transactions) == MaxBalanceTransactions {
			break
		}
	}
	// Stripe lists the newest first.
	slices.Reverse(res.Transactions)
	slices.SortStableFunc(res.Transactions, func(a, b BalanceTransactionResult) int {
		return a.Time.Compare(b.Time)
	})
	return res, nil
}
