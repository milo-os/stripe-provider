// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	stripego "github.com/stripe/stripe-go/v87"

	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// OutOfBandRefundSuffix follows a credit note's ID to make the ID of the
// refund that stands for its amount settled outside Stripe.
const OutOfBandRefundSuffix = "-out-of-band"

// CreditNoteResult is one credit note against an invoice, in minor units.
type CreditNoteResult struct {
	ID, Number string
	Status     stripev1alpha1.StripeInvoiceCreditNoteStatus
	// Amount is the credit note's total, tax included.
	Amount int64
	// IssuedAt is when it was created; VoidedAt is zero unless it's void.
	IssuedAt, VoidedAt time.Time
	Reason             stripev1alpha1.StripeInvoiceCreditReason
	Memo               string
}

// RefundResult is money returned from one of an invoice's payments, in
// minor units.
type RefundResult struct {
	ID     string
	Status stripev1alpha1.StripeInvoiceRefundStatus
	// Amount is this invoice's part of the refund: what its credit notes
	// give it, or all of it when the charge paid this invoice alone.
	Amount int64
	// Time is when the refund was made: Stripe keeps no time for when it
	// reached its status.
	Time time.Time
	// PaymentID is the invoice payment refunded, "" for an amount settled
	// outside Stripe.
	PaymentID string
	// CreditNoteID is the credit note that lists the refund, "" for a
	// refund made without one.
	CreditNoteID string
	Reason       stripev1alpha1.StripeInvoiceCreditReason
}

// DisputeResult is a dispute against one of an invoice's payments, in
// minor units.
type DisputeResult struct {
	ID     string
	Status stripev1alpha1.StripeInvoiceDisputeStatus
	Amount int64
	// OpenedAt is when Stripe created the dispute.
	OpenedAt time.Time
	// Closed is true once it's won, lost or a closed inquiry. Stripe keeps
	// no time for that: ClosedAt is when a won dispute's funds came back,
	// and zero for any other.
	Closed   bool
	ClosedAt time.Time
	// PaymentID is the invoice payment disputed.
	PaymentID string
	// Reason is the bank's, in Stripe's own words.
	Reason string
}

// invoiceCredits reads what was credited, refunded and disputed on an
// invoice: its credit notes, in one call, and the refunds and disputes of
// each payment's charge, in a call each for the charges Stripe marks as
// refunded or disputed. An invoice nobody has refunded or disputed costs
// only the credit notes.
//
// Stripe keeps refunds and disputes against the charge, not the invoice,
// and one charge can pay several invoices. So each is reported for this
// invoice only as far as it's known to be this invoice's:
//
//   - A refund one of the invoice's credit notes lists is reported at the
//     amount the credit note gives it, which is this invoice's part: a
//     refund can be split between credit notes on different invoices.
//   - Any other refund, and every dispute, is reported, in full, only when
//     the charge paid this invoice and nothing else. On a charge shared
//     with another invoice Stripe doesn't say whose it is, so it's left
//     out of both rather than counted on both.
func (c *Client) invoiceCredits(ctx context.Context, invoiceID string, links []paymentLink) ([]CreditNoteResult, []RefundResult, []DisputeResult, error) {
	paymentOf := map[string]string{}
	for _, l := range links {
		for _, id := range []string{l.chargeID, l.intentID, l.recordID} {
			if id != "" {
				paymentOf[id] = l.paymentID
			}
		}
	}

	notes, err := c.creditNotes(ctx, invoiceID)
	if err != nil {
		return nil, nil, nil, err
	}
	var noteResults []CreditNoteResult
	// noteOf is the first credit note that lists each refund, and credited
	// is how much of the refund this invoice's credit notes give it
	// between them. stripeRefunds are the refunds themselves, by ID, and
	// ours are the ones found on a charge that paid this invoice alone.
	noteOf := map[string]*CreditNoteResult{}
	credited := map[string]int64{}
	stripeRefunds := map[string]*stripego.Refund{}
	ours := map[string]bool{}
	// unread counts the refunds a credit note lists that Stripe didn't
	// return in full, to be found on their charge.
	unread := 0
	var refunds []RefundResult
	for _, n := range notes {
		noteResults = append(noteResults, creditNoteResult(n))
	}
	for i, n := range notes {
		note := &noteResults[i]
		for _, r := range n.Refunds {
			switch {
			case r.PaymentRecordRefund != nil:
				// A refund recorded against a payment made outside Stripe:
				// Stripe keeps no refund for it, only the credit note's word.
				id := r.PaymentRecordRefund.RefundGroup
				if id == "" {
					id = n.ID + "-" + r.PaymentRecordRefund.PaymentRecord
				}
				refunds = append(refunds, RefundResult{
					ID: id, Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: r.AmountRefunded,
					Time: note.IssuedAt, PaymentID: paymentOf[r.PaymentRecordRefund.PaymentRecord],
					CreditNoteID: note.ID, Reason: note.Reason,
				})
			case r.Refund != nil && r.Refund.ID != "":
				if _, ok := noteOf[r.Refund.ID]; !ok {
					noteOf[r.Refund.ID] = note
				}
				credited[r.Refund.ID] += r.AmountRefunded
				// Only the ID when Stripe didn't return the refund in full.
				if r.Refund.Object != "" {
					stripeRefunds[r.Refund.ID] = r.Refund
				} else {
					unread++
				}
			}
		}
		if n.OutOfBandAmount > 0 {
			refunds = append(refunds, RefundResult{
				ID: n.ID + OutOfBandRefundSuffix, Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded,
				Amount: n.OutOfBandAmount, Time: note.IssuedAt, CreditNoteID: note.ID, Reason: note.Reason,
			})
		}
	}

	var disputes []DisputeResult
	for _, l := range links {
		if l.chargeID == "" {
			continue
		}
		// A shared charge's refunds are read only to find one a credit
		// note lists, and its disputes not at all.
		if l.refunded && (l.wholeCharge || unread > 0) {
			params := &stripego.RefundListParams{Charge: stripego.String(l.chargeID)}
			params.Limit = stripego.Int64(100)
			for r, err := range c.api.V1Refunds.List(ctx, params).All(ctx) {
				if err != nil {
					return nil, nil, nil, fmt.Errorf("listing refunds of Stripe charge %s: %w", l.chargeID, err)
				}
				stripeRefunds[r.ID] = r
				ours[r.ID] = l.wholeCharge
			}
		}
		if l.disputed && l.wholeCharge {
			params := &stripego.DisputeListParams{Charge: stripego.String(l.chargeID)}
			params.Limit = stripego.Int64(100)
			for d, err := range c.api.V1Disputes.List(ctx, params).All(ctx) {
				if err != nil {
					return nil, nil, nil, fmt.Errorf("listing disputes of Stripe charge %s: %w", l.chargeID, err)
				}
				disputes = append(disputes, disputeResult(d, l.paymentID))
			}
		}
	}

	for _, r := range stripeRefunds {
		amount := credited[r.ID]
		if amount == 0 {
			// No credit note of this invoice's says how much of it is this
			// invoice's: it is only if the whole charge was.
			if !ours[r.ID] {
				continue
			}
			amount = r.Amount
		}
		res := RefundResult{
			ID: r.ID, Status: refundStatus(r.Status), Amount: amount, Time: unixTime(r.Created),
			Reason: stripev1alpha1.StripeInvoiceCreditReasonOther,
		}
		if r.Charge != nil {
			res.PaymentID = paymentOf[r.Charge.ID]
		}
		if res.PaymentID == "" && r.PaymentIntent != nil {
			res.PaymentID = paymentOf[r.PaymentIntent.ID]
		}
		if note := noteOf[r.ID]; note != nil {
			res.CreditNoteID, res.Reason = note.ID, note.Reason
		}
		if r.Reason != "" {
			res.Reason = creditReason(string(r.Reason))
		}
		refunds = append(refunds, res)
	}
	slices.SortFunc(refunds, func(a, b RefundResult) int {
		return cmp.Or(a.Time.Compare(b.Time), strings.Compare(a.ID, b.ID))
	})
	slices.SortFunc(disputes, func(a, b DisputeResult) int {
		return cmp.Or(a.OpenedAt.Compare(b.OpenedAt), strings.Compare(a.ID, b.ID))
	})
	return noteResults, refunds, disputes, nil
}

// creditNotes lists an invoice's credit notes, oldest first, each with its
// refunds in full.
func (c *Client) creditNotes(ctx context.Context, invoiceID string) ([]*stripego.CreditNote, error) {
	params := &stripego.CreditNoteListParams{Invoice: stripego.String(invoiceID)}
	params.Limit = stripego.Int64(100)
	params.AddExpand("data.refunds.refund")
	var notes []*stripego.CreditNote
	for n, err := range c.api.V1CreditNotes.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("listing credit notes of Stripe invoice %s: %w", invoiceID, err)
		}
		notes = append(notes, n)
	}
	slices.SortFunc(notes, func(a, b *stripego.CreditNote) int {
		return cmp.Or(cmp.Compare(a.Created, b.Created), strings.Compare(a.ID, b.ID))
	})
	return notes, nil
}

func creditNoteResult(n *stripego.CreditNote) CreditNoteResult {
	res := CreditNoteResult{
		ID: n.ID, Number: n.Number, Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued,
		Amount: n.Total, IssuedAt: unixTime(n.Created), Reason: creditReason(string(n.Reason)), Memo: n.Memo,
	}
	if n.Status == stripego.CreditNoteStatusVoid {
		res.Status = stripev1alpha1.StripeInvoiceCreditNoteStatusVoid
		res.VoidedAt = unixTime(n.VoidedAt)
	}
	return res
}

// creditReason maps Stripe's reason for a credit note or a refund. One
// Stripe gives no reason for, or a reason of its own making, is Other.
func creditReason(stripeReason string) stripev1alpha1.StripeInvoiceCreditReason {
	switch stripeReason {
	case string(stripego.CreditNoteReasonDuplicate):
		return stripev1alpha1.StripeInvoiceCreditReasonDuplicate
	case string(stripego.CreditNoteReasonFraudulent):
		return stripev1alpha1.StripeInvoiceCreditReasonFraudulent
	case string(stripego.CreditNoteReasonOrderChange):
		return stripev1alpha1.StripeInvoiceCreditReasonOrderChange
	case string(stripego.CreditNoteReasonProductUnsatisfactory):
		return stripev1alpha1.StripeInvoiceCreditReasonProductUnsatisfactory
	case string(stripego.RefundReasonRequestedByCustomer):
		return stripev1alpha1.StripeInvoiceCreditReasonRequestedByCustomer
	}
	return stripev1alpha1.StripeInvoiceCreditReasonOther
}

// refundStatus maps Stripe's refund status. A refund waiting for the
// customer to act hasn't been sent, so it's Pending.
func refundStatus(s stripego.RefundStatus) stripev1alpha1.StripeInvoiceRefundStatus {
	switch s {
	case stripego.RefundStatusSucceeded:
		return stripev1alpha1.StripeInvoiceRefundStatusSucceeded
	case stripego.RefundStatusFailed:
		return stripev1alpha1.StripeInvoiceRefundStatusFailed
	case stripego.RefundStatusCanceled:
		return stripev1alpha1.StripeInvoiceRefundStatusCanceled
	}
	return stripev1alpha1.StripeInvoiceRefundStatusPending
}

// disputeResult reads one dispute. Stripe's warning_* statuses are an
// inquiry, which moves no money; needs_response and under_review are a
// chargeback being decided.
func disputeResult(d *stripego.Dispute, paymentID string) DisputeResult {
	res := DisputeResult{
		ID: d.ID, Status: stripev1alpha1.StripeInvoiceDisputeStatusOpen, Amount: d.Amount,
		OpenedAt: unixTime(d.Created), PaymentID: paymentID, Reason: string(d.Reason),
	}
	switch d.Status {
	case stripego.DisputeStatusWon:
		res.Status, res.Closed = stripev1alpha1.StripeInvoiceDisputeStatusWon, true
		// The funds come back when the dispute is won: the one movement
		// Stripe dates.
		for _, t := range d.BalanceTransactions {
			if t != nil && t.Amount > 0 && unixTime(t.Created).After(res.ClosedAt) {
				res.ClosedAt = unixTime(t.Created)
			}
		}
	case stripego.DisputeStatusLost:
		res.Status, res.Closed = stripev1alpha1.StripeInvoiceDisputeStatusLost, true
	case stripego.DisputeStatusWarningNeedsResponse, stripego.DisputeStatusWarningUnderReview:
		res.Status = stripev1alpha1.StripeInvoiceDisputeStatusInquiry
	case stripego.DisputeStatusWarningClosed, stripego.DisputeStatusPrevented:
		// A dispute Stripe prevented was settled by a refund, which shows
		// as one: like a closed inquiry, the dispute itself moved nothing.
		res.Status, res.Closed = stripev1alpha1.StripeInvoiceDisputeStatusInquiry, true
	}
	return res
}
