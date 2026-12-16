// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"fmt"
	"slices"
	"time"

	stripego "github.com/stripe/stripe-go/v87"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// Stripe's statuses for an invoice payment. The client has no constants for
// them.
const (
	invoicePaymentPaid     = "paid"
	invoicePaymentCanceled = "canceled"
)

// PaymentResult is one Stripe invoice payment, in minor units.
type PaymentResult struct {
	// ID is the invoice payment's ID.
	ID     string
	Status stripev1alpha1.StripeInvoicePaymentStatus
	// Amount is what was paid, for a Succeeded payment, and otherwise what
	// the payment asks for.
	Amount int64
	// Time is when the payment reached Status.
	Time time.Time
	// Method is how it was made or attempted, nil when Stripe doesn't say.
	Method *PaymentMethodResult
	// FailureReason is why a Failed payment failed.
	FailureReason billingv1alpha1.DeclineReason
	// ActionRequired is true for a Pending card payment the card holder has
	// to authenticate.
	ActionRequired bool
	// Reference is what the payer quoted with a bank transfer, or what was
	// given when a payment made outside Stripe was recorded.
	Reference string
}

// paymentLink is what ties one of an invoice's payments to the Stripe
// objects its refunds, disputes and bank transfer are found by.
type paymentLink struct {
	// paymentID is the invoice payment's ID.
	paymentID string
	// intentID, chargeID and recordID are its PaymentIntent, the charge
	// that paid it and its payment record, where it has them.
	intentID, chargeID, recordID string
	// refunded and disputed say whether the charge has been refunded at
	// all, and whether a dispute was opened on it.
	refunded, disputed bool
	// wholeCharge is true when everything the charge took went to this
	// invoice, so what's refunded or disputed on the charge is this
	// invoice's alone. A PaymentIntent can pay several invoices, each
	// taking a share: then it's false for all of them.
	wholeCharge bool
	// fromCashBalance is a paid payment taken from the customer's cash
	// balance.
	fromCashBalance bool
}

// PaymentMethodResult is how a payment was made.
type PaymentMethodResult struct {
	Type stripev1alpha1.StripeInvoicePaymentMethodType
	// Brand and Last4 are a card's; BankName and Last4 a bank account's.
	Brand, Last4, BankName string
	// PaymentMethodID is the Stripe PaymentMethod charged, when it was one.
	PaymentMethodID string
}

// invoicePayments lists an invoice's payments, oldest first. Each comes
// with what it was paid by in full: its PaymentIntent with its last charge
// and payment method, or its charge or payment record. So one call says how
// every payment was made, and why one failed. A payment nobody has tried
// is left out: see paymentResult. The links, one per payment in the same
// order, are for finding what happened to each payment since.
func (c *Client) invoicePayments(ctx context.Context, id string) ([]PaymentResult, []paymentLink, error) {
	params := &stripego.InvoicePaymentListParams{Invoice: stripego.String(id)}
	params.Limit = stripego.Int64(100)
	// Four levels is as deep as Stripe expands.
	params.AddExpand("data.payment.payment_intent.latest_charge")
	params.AddExpand("data.payment.payment_intent.payment_method")
	params.AddExpand("data.payment.charge")
	params.AddExpand("data.payment.payment_record")
	var payments []*stripego.InvoicePayment
	for p, err := range c.api.V1InvoicePayments.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, nil, fmt.Errorf("listing payments of Stripe invoice %s: %w", id, err)
		}
		payments = append(payments, p)
	}
	// Stripe lists the newest first. Payments made in the same second keep
	// the order Stripe gave them, reversed.
	slices.Reverse(payments)
	slices.SortStableFunc(payments, func(a, b *stripego.InvoicePayment) int {
		return int(a.Created - b.Created)
	})
	out := make([]PaymentResult, 0, len(payments))
	links := make([]paymentLink, 0, len(payments))
	for _, p := range payments {
		res, ok := paymentResult(p)
		if !ok {
			continue
		}
		out = append(out, res)
		links = append(links, linkPayment(p, res))
	}
	return out, links, nil
}

// linkPayment reads the Stripe objects behind one invoice payment.
func linkPayment(p *stripego.InvoicePayment, res PaymentResult) paymentLink {
	link := paymentLink{paymentID: p.ID}
	if p.Payment == nil {
		return link
	}
	charge := p.Payment.Charge
	// received is all the money the payment took, for whatever it paid.
	var received int64
	if charge != nil {
		received = charge.AmountCaptured
	}
	if intent := p.Payment.PaymentIntent; intent != nil {
		link.intentID = intent.ID
		received = intent.AmountReceived
		if intent.LatestCharge != nil {
			charge = intent.LatestCharge
		}
	}
	if rec := p.Payment.PaymentRecord; rec != nil {
		link.recordID = rec.ID
	}
	// Only a charge that took money can be refunded or disputed.
	if charge != nil && charge.Status == stripego.ChargeStatusSucceeded {
		link.chargeID = charge.ID
		link.refunded = charge.AmountRefunded > 0 || charge.Refunded
		link.disputed = charge.Disputed
		// The invoice payment's amount paid is this invoice's share of
		// what was received. Anything less than all of it went somewhere
		// else: to another invoice, or to none.
		link.wholeCharge = p.Status == invoicePaymentPaid && p.AmountPaid > 0 && p.AmountPaid == received
	}
	link.fromCashBalance = res.Status == stripev1alpha1.StripeInvoicePaymentStatusSucceeded &&
		res.Method != nil && res.Method.Type == stripev1alpha1.StripeInvoicePaymentMethodBankTransfer
	return link
}

// maxCashBalanceTransactions is how far back a customer's cash balance is
// read for the bank transfers behind an invoice's payments.
const maxCashBalanceTransactions = 300

// cashStretch is what has happened to one currency of a customer's cash
// balance since the last bank transfer into it, reading back from now.
type cashStretch struct {
	// payments are this invoice's payments applied from the balance in the
	// stretch, whose transfer is still to come, further back.
	payments []int
	// applied is everything applied from the balance in the stretch, to
	// any payment.
	applied int64
	// reversed is true when a transfer in was reversed in the stretch: it
	// may be the one the stretch began with.
	reversed bool
}

// setBankTransferReferences gives each payment made from the customer's
// cash balance the reference on the bank transfer that funded it, where
// Stripe's records leave no doubt which transfer that was.
//
// Stripe doesn't tie a payment to a transfer: the cash balance is a pot of
// money per currency. Its transactions say when money came in (funded, with
// the transfer's reference) and when it was applied to a payment. They're
// read newest first, each currency on its own, by the currency Stripe gives
// each transaction: a transfer in one currency never funds a payment in
// another.
//
// A payment takes a transfer's reference only when the transfer is the
// only money that could have paid it. Within the payment's currency:
//
//   - the transfer is the last thing that happened to the balance before
//     money was applied to the payment, other than money applied to other
//     payments;
//   - the balance was at zero when the transfer came in, by the ending
//     balance Stripe gives the transaction, so nothing already there could
//     have paid instead;
//   - the transfer covers everything applied from the balance before the
//     next transfer;
//   - no transfer was reversed since; and
//   - the funding is a bank transfer.
//
// Anything else leaves the payment without a reference rather than with a
// guess: a transfer onto money already on the balance, even when the
// transfer alone would have been enough; two transfers that paid one
// invoice between them; money returned to the balance from another payment
// or a refund; a transaction Stripe gives no currency for; or a transfer
// further back than maxCashBalanceTransactions.
func (c *Client) setBankTransferReferences(ctx context.Context, customerID string, payments []PaymentResult, links []paymentLink) error {
	waiting := map[string]int{}
	for i, l := range links {
		if l.fromCashBalance && l.intentID != "" {
			waiting[l.intentID] = i
		}
	}
	if len(waiting) == 0 || customerID == "" {
		return nil
	}
	params := &stripego.CustomerCashBalanceTransactionListParams{Customer: stripego.String(customerID)}
	params.Limit = stripego.Int64(100)
	stretches := map[stripego.Currency]*cashStretch{}
	unmatched := func() bool {
		for _, s := range stretches {
			if len(s.payments) > 0 {
				return true
			}
		}
		return len(waiting) > 0
	}
	read := 0
	for txn, err := range c.api.V1CustomerCashBalanceTransactions.List(ctx, params).All(ctx) {
		if err != nil {
			return fmt.Errorf("listing cash balance transactions of Stripe customer %s: %w", customerID, err)
		}
		if txn.Currency == "" {
			// It could belong to any currency's balance, so nothing further
			// back can be matched with certainty.
			break
		}
		stretch := stretches[txn.Currency]
		if stretch == nil {
			stretch = &cashStretch{}
			stretches[txn.Currency] = stretch
		}
		switch txn.Type {
		case stripego.CustomerCashBalanceTransactionTypeAppliedToPayment:
			stretch.applied -= txn.NetAmount
			if a := txn.AppliedToPayment; a != nil && a.PaymentIntent != nil {
				if i, ok := waiting[a.PaymentIntent.ID]; ok {
					stretch.payments = append(stretch.payments, i)
					delete(waiting, a.PaymentIntent.ID)
				}
			}
		case stripego.CustomerCashBalanceTransactionTypeFunded:
			// What was on the balance before the transfer came in. Stripe
			// spends the balance as one sum, so with anything there the
			// transfer isn't the only money that could have paid.
			before := txn.EndingBalance - txn.NetAmount
			if f := txn.Funded; f != nil && f.BankTransfer != nil && !stretch.reversed &&
				before == 0 && txn.NetAmount >= stretch.applied {
				for _, i := range stretch.payments {
					payments[i].Reference = f.BankTransfer.Reference
				}
			}
			*stretch = cashStretch{}
		case stripego.CustomerCashBalanceTransactionTypeFundingReversed:
			stretch.reversed = true
			stretch.payments = nil
		default:
			// Something else moved the balance between the transfer and
			// the payments applied since: money back from another payment
			// or a refund, or money sent back to the customer. Those
			// payments may not have been funded by the transfer.
			stretch.payments = nil
		}
		read++
		if !unmatched() || read >= maxCashBalanceTransactions {
			break
		}
	}
	return nil
}

// InvoicesPaidBy returns the IDs of the invoices a PaymentIntent paid, or
// was to pay: Stripe's refunds and disputes name the PaymentIntent, not
// the invoice.
func (c *Client) InvoicesPaidBy(ctx context.Context, paymentIntentID string) ([]string, error) {
	params := &stripego.InvoicePaymentListParams{Payment: &stripego.InvoicePaymentListPaymentParams{
		Type:          stripego.String(string(stripego.InvoicePaymentPaymentTypePaymentIntent)),
		PaymentIntent: stripego.String(paymentIntentID),
	}}
	params.Limit = stripego.Int64(100)
	var ids []string
	for p, err := range c.api.V1InvoicePayments.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, fmt.Errorf("listing invoice payments of PaymentIntent %s: %w", paymentIntentID, err)
		}
		if p.Invoice != nil && p.Invoice.ID != "" && !slices.Contains(ids, p.Invoice.ID) {
			ids = append(ids, p.Invoice.ID)
		}
	}
	return ids, nil
}

// paymentResult reads one invoice payment, and reports false for one to
// leave out. Stripe has an invoice payment open, paid or canceled.
//
// Stripe makes an invoice its payment the moment it's finalized, open,
// before anyone has tried to pay: an invoice sent for payment has one, with
// the customer's default card on its PaymentIntent, though nothing will be
// charged. So an open payment is reported only once it's been tried or is
// under way: Failed when its PaymentIntent's last attempt failed, Pending
// when the PaymentIntent is processing, is waiting on the customer, or has
// a charge. One that was never attempted is left out, and appears when it
// is: Stripe's events have the invoice read again.
func paymentResult(p *stripego.InvoicePayment) (PaymentResult, bool) {
	res := PaymentResult{
		ID:     p.ID,
		Status: stripev1alpha1.StripeInvoicePaymentStatusPending,
		Amount: p.AmountRequested,
		Time:   unixTime(p.Created),
	}
	var intent *stripego.PaymentIntent
	var charge *stripego.Charge
	if p.Payment != nil {
		intent, charge = p.Payment.PaymentIntent, p.Payment.Charge
		if intent != nil && intent.LatestCharge != nil {
			charge = intent.LatestCharge
		}
		res.Method = paymentMethodResult(p.Payment, charge)
		res.Reference = paymentRecordReference(p.Payment.PaymentRecord)
	}
	transitions := p.StatusTransitions
	if transitions == nil {
		transitions = &stripego.InvoicePaymentStatusTransitions{}
	}
	switch p.Status {
	case invoicePaymentPaid:
		res.Status = stripev1alpha1.StripeInvoicePaymentStatusSucceeded
		res.Amount = p.AmountPaid
		if transitions.PaidAt != 0 {
			res.Time = unixTime(transitions.PaidAt)
		}
	case invoicePaymentCanceled:
		res.Status = stripev1alpha1.StripeInvoicePaymentStatusCanceled
		switch {
		case transitions.CanceledAt != 0:
			res.Time = unixTime(transitions.CanceledAt)
		case intent != nil && intent.CanceledAt != 0:
			res.Time = unixTime(intent.CanceledAt)
		}
	default:
		if !lastAttemptFailed(intent) {
			// A bank transfer still to come requires action too, but there's
			// nothing for a card holder to confirm.
			res.ActionRequired = intent != nil && intent.Status == stripego.PaymentIntentStatusRequiresAction &&
				res.Method != nil && res.Method.Type == stripev1alpha1.StripeInvoicePaymentMethodCard
			return res, underWay(p.Payment, intent, charge)
		}
		res.Status = stripev1alpha1.StripeInvoicePaymentStatusFailed
		failed := charge != nil && charge.Status == stripego.ChargeStatusFailed
		var code, declineCode string
		switch {
		case intent.LastPaymentError != nil:
			code, declineCode = string(intent.LastPaymentError.Code), string(intent.LastPaymentError.DeclineCode)
		case failed:
			code = charge.FailureCode
			if charge.Outcome != nil {
				declineCode = charge.Outcome.Reason
			}
		}
		res.FailureReason = DeclineReason(code, declineCode)
		// The failed charge was made when the attempt was. An attempt that
		// failed before a charge leaves only the payment's own time.
		if failed && charge.Created != 0 {
			res.Time = unixTime(charge.Created)
		}
	}
	return res, true
}

// underWay reports whether an open payment whose last attempt didn't fail
// has been tried or is in flight: it has a charge, its PaymentIntent is
// processing or waiting on the customer (to authenticate, or to send a
// bank transfer), or it's a payment record. A PaymentIntent still waiting
// for a payment method, or to be confirmed, with no charge, is one Stripe
// made for the invoice and nobody has tried.
func underWay(pay *stripego.InvoicePaymentPayment, intent *stripego.PaymentIntent, charge *stripego.Charge) bool {
	if charge != nil {
		return true
	}
	if intent == nil {
		return pay != nil && pay.PaymentRecord != nil
	}
	switch intent.Status {
	case stripego.PaymentIntentStatusProcessing, stripego.PaymentIntentStatusRequiresAction:
		return true
	}
	return false
}

// paymentRecordReference is the reference given when a payment made outside
// Stripe was recorded, such as a wire's or a check number, else the
// record's description.
func paymentRecordReference(rec *stripego.PaymentRecord) string {
	if rec == nil {
		return ""
	}
	if d := rec.ProcessorDetails; d != nil && d.Custom != nil && d.Custom.PaymentReference != "" {
		return d.Custom.PaymentReference
	}
	return rec.Description
}

// lastAttemptFailed reports whether a PaymentIntent is waiting for a
// payment method again because its last attempt failed. One that hasn't
// been attempted is waiting for one too, with no error and no charge.
func lastAttemptFailed(intent *stripego.PaymentIntent) bool {
	if intent == nil || intent.Status != stripego.PaymentIntentStatusRequiresPaymentMethod {
		return false
	}
	return intent.LastPaymentError != nil ||
		(intent.LatestCharge != nil && intent.LatestCharge.Status == stripego.ChargeStatusFailed)
}

// paymentMethodResult is how a payment was made: from its payment record
// for one made outside Stripe, else from the charge, which holds what was
// actually charged, else from the PaymentIntent's failed or current payment
// method.
func paymentMethodResult(pay *stripego.InvoicePaymentPayment, charge *stripego.Charge) *PaymentMethodResult {
	if pay.Type == stripego.InvoicePaymentPaymentTypePaymentRecord {
		res := &PaymentMethodResult{Type: stripev1alpha1.StripeInvoicePaymentMethodOutOfBand}
		if rec := pay.PaymentRecord; rec != nil && rec.PaymentMethodDetails != nil {
			d := rec.PaymentMethodDetails
			res.PaymentMethodID = d.PaymentMethod
			switch {
			case d.Card != nil:
				res.Brand, res.Last4 = string(d.Card.Brand), d.Card.Last4
			case d.USBankAccount != nil:
				res.BankName, res.Last4 = d.USBankAccount.BankName, d.USBankAccount.Last4
			}
		}
		return res
	}
	if charge != nil && charge.PaymentMethodDetails != nil {
		d := charge.PaymentMethodDetails
		res := &PaymentMethodResult{Type: paymentMethodType(string(d.Type)), PaymentMethodID: charge.PaymentMethod}
		switch {
		case d.Card != nil:
			res.Brand, res.Last4 = string(d.Card.Brand), d.Card.Last4
		case d.USBankAccount != nil:
			res.BankName, res.Last4 = d.USBankAccount.BankName, d.USBankAccount.Last4
		}
		return res
	}
	intent := pay.PaymentIntent
	if intent == nil {
		return nil
	}
	// A failed attempt takes the payment method off the PaymentIntent and
	// leaves it on the error.
	pm := intent.PaymentMethod
	if e := intent.LastPaymentError; e != nil && e.PaymentMethod != nil {
		pm = e.PaymentMethod
	}
	if pm == nil || pm.Type == "" {
		return nil
	}
	res := &PaymentMethodResult{Type: paymentMethodType(string(pm.Type)), PaymentMethodID: pm.ID}
	switch {
	case pm.Card != nil:
		res.Brand, res.Last4 = string(pm.Card.Brand), pm.Card.Last4
	case pm.USBankAccount != nil:
		res.BankName, res.Last4 = pm.USBankAccount.BankName, pm.USBankAccount.Last4
	}
	return res
}

// paymentMethodType maps Stripe's payment method type. A payment from the
// customer's cash balance is a bank transfer they sent.
func paymentMethodType(stripeType string) stripev1alpha1.StripeInvoicePaymentMethodType {
	switch stripeType {
	case string(stripego.PaymentMethodTypeCard):
		return stripev1alpha1.StripeInvoicePaymentMethodCard
	case string(stripego.PaymentMethodTypeUSBankAccount):
		return stripev1alpha1.StripeInvoicePaymentMethodBankAccount
	case string(stripego.PaymentMethodTypeCustomerBalance):
		return stripev1alpha1.StripeInvoicePaymentMethodBankTransfer
	}
	return stripev1alpha1.StripeInvoicePaymentMethodOther
}
