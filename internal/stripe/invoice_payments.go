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
// every payment was made, and why one failed.
func (c *Client) invoicePayments(ctx context.Context, id string) ([]PaymentResult, error) {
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
			return nil, fmt.Errorf("listing payments of Stripe invoice %s: %w", id, err)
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
	for _, p := range payments {
		out = append(out, paymentResult(p))
	}
	return out, nil
}

// paymentResult reads one invoice payment. Stripe has an invoice payment
// open, paid or canceled: an open one whose PaymentIntent's last attempt
// failed is Failed, and any other open one is Pending.
func paymentResult(p *stripego.InvoicePayment) PaymentResult {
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
			break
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
	return res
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
