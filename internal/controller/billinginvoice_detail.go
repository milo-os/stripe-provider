// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/shopspring/decimal"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// projectInvoiceDetail copies the detail of an invoice Stripe has finalized
// onto a billing Invoice, after its phase is set: billing's account ledger
// is worked out from it. Nothing here calls Stripe.
//
//	issuedAt                    status.finalizedAt
//	voidedAt, voidReason        status.voidedAt or markedUncollectibleAt, by status.state
//	subtotal, discount, tax     the same in status
//	startingBalance             status.startingBalance, without account credit
//	taxes                       status.taxes, with Stripe's reason mapped (see billingTaxReasons)
//	payments                    status.payments, with the account's PaymentMethod named
//	creditNotes, refunds,       the same in status
//	disputes
//	lines                       spec.lines joined with status.lines by key (see billingStatusLines)
//
// paymentMethods are the account's PaymentMethod names by Stripe payment
// method id.
func projectInvoiceDetail(inv *billingv1alpha1.Invoice, si *stripev1alpha1.StripeInvoice, paymentMethods map[string]string) {
	if !invoiceFinalized(si) {
		return
	}
	s := &inv.Status
	if si.Status.FinalizedAt != nil {
		s.IssuedAt = si.Status.FinalizedAt.DeepCopy()
	}
	reason, at := billingv1alpha1.InvoiceVoidReasonVoided, si.Status.VoidedAt
	if si.Status.State == stripev1alpha1.StripeInvoiceStateUncollectible {
		reason, at = billingv1alpha1.InvoiceVoidReasonUncollectible, si.Status.MarkedUncollectibleAt
	}
	setInvoiceVoid(s, reason, at)

	setAmount(&s.Subtotal, si.Status.Subtotal)
	setAmount(&s.Discount, si.Status.Discount)
	setAmount(&s.Tax, si.Status.Tax)
	// Account credit goes through the customer's balance, so Stripe's
	// starting balance has it. Billing counts it in creditsApplied.
	s.StartingBalance = nonZeroAmount(si.Status.StartingBalance)
	if si.Status.BalanceBeforeCredit != "" {
		s.StartingBalance = nonZeroAmount(si.Status.BalanceBeforeCredit)
	}

	s.Taxes = billingTaxes(si.Status.Taxes)
	s.Payments = billingPayments(si.Status.Payments, paymentMethods)
	s.CreditNotes = billingCreditNotes(si.Status.CreditNotes)
	s.Refunds = billingRefunds(si.Status.Refunds)
	s.Disputes = billingDisputes(si.Status.Disputes)
	if lines, ok := billingStatusLines(inv, si); ok {
		s.Lines = lines
	}
}

// paymentMethodNames maps the id of the Stripe payment method behind each of
// the account's PaymentMethods to the PaymentMethod's name. It reads them
// only when a payment names a Stripe payment method.
func (r *BillingInvoiceReconciler) paymentMethodNames(ctx context.Context, inv *billingv1alpha1.Invoice, si *stripev1alpha1.StripeInvoice) (map[string]string, error) {
	needed := false
	for _, p := range si.Status.Payments {
		needed = needed || p.Method != nil && p.Method.StripePaymentMethodID != ""
	}
	if !needed {
		return nil, nil
	}
	var methods billingv1alpha1.PaymentMethodList
	if err := r.Client.List(ctx, &methods, client.InNamespace(inv.Namespace)); err != nil {
		return nil, fmt.Errorf("listing PaymentMethods: %w", err)
	}
	accounts := map[string]bool{}
	for i := range methods.Items {
		if methods.Items[i].Spec.BillingAccountRef.Name == inv.Spec.BillingAccountRef.Name {
			accounts[methods.Items[i].Name] = true
		}
	}
	var stripeMethods stripev1alpha1.StripePaymentMethodList
	if err := r.Client.List(ctx, &stripeMethods, client.InNamespace(inv.Namespace)); err != nil {
		return nil, fmt.Errorf("listing StripePaymentMethods: %w", err)
	}
	names := map[string]string{}
	for i := range stripeMethods.Items {
		spm := &stripeMethods.Items[i]
		if id, name := spm.Status.StripePaymentMethodID, spm.Spec.PaymentMethodRef.Name; id != "" && accounts[name] {
			names[id] = name
		}
	}
	return names, nil
}

// setInvoiceVoid sets voidedAt and voidReason on an invoice whose phase is
// already set: both on a Void invoice, neither on any other. A Void invoice
// whose time isn't known keeps the time it had for the same reason.
func setInvoiceVoid(s *billingv1alpha1.InvoiceStatus, reason billingv1alpha1.InvoiceVoidReason, at *metav1.Time) {
	if s.Phase != billingv1alpha1.InvoicePhaseVoid {
		s.VoidedAt, s.VoidReason = nil, ""
		return
	}
	switch {
	case at != nil:
		s.VoidedAt = at.DeepCopy()
	case s.VoidReason != reason:
		s.VoidedAt = nil
	}
	s.VoidReason = reason
}

// billingTaxReasons maps Stripe Tax's taxability reason, as a
// StripeInvoice has it, to billing's. It lists every value of the Stripe client's
// InvoiceTotalTaxTaxabilityReason (stripe-go v87); Stripe adds values as it
// supports new tax rules, and one that isn't here is Unknown.
var billingTaxReasons = map[string]billingv1alpha1.InvoiceTaxReason{
	"standard_rated": billingv1alpha1.InvoiceTaxReasonTaxed,
	// Shipping taxed at the weighted rate of the invoice's other lines.
	"proportionally_rated": billingv1alpha1.InvoiceTaxReasonTaxed,

	// Tax at a reduced rate, or on part of the amount.
	"reduced_rated":          billingv1alpha1.InvoiceTaxReasonReducedRate,
	"portion_reduced_rated":  billingv1alpha1.InvoiceTaxReasonReducedRate,
	"portion_standard_rated": billingv1alpha1.InvoiceTaxReasonReducedRate,
	"portion_product_exempt": billingv1alpha1.InvoiceTaxReasonReducedRate,
	"taxable_basis_reduced":  billingv1alpha1.InvoiceTaxReasonReducedRate,

	"zero_rated":             billingv1alpha1.InvoiceTaxReasonZeroRated,
	"reverse_charge":         billingv1alpha1.InvoiceTaxReasonReverseCharge,
	"customer_exempt":        billingv1alpha1.InvoiceTaxReasonCustomerExempt,
	"product_exempt":         billingv1alpha1.InvoiceTaxReasonProductExempt,
	"product_exempt_holiday": billingv1alpha1.InvoiceTaxReasonProductExempt,
	"not_collecting":         billingv1alpha1.InvoiceTaxReasonNotCollecting,
	"not_subject_to_tax":     billingv1alpha1.InvoiceTaxReasonNotSubjectToTax,

	// Stripe Tax has no answer for the place or the product.
	"not_available": billingv1alpha1.InvoiceTaxReasonUnknown,
	"not_supported": billingv1alpha1.InvoiceTaxReasonUnknown,
}

// billingTaxReason is billing's reason for Stripe's. Stripe giving none
// leaves it unset.
func billingTaxReason(stripeReason string) billingv1alpha1.InvoiceTaxReason {
	if stripeReason == "" {
		return ""
	}
	if reason, ok := billingTaxReasons[stripeReason]; ok {
		return reason
	}
	return billingv1alpha1.InvoiceTaxReasonUnknown
}

// The most entries Invoice.status takes.
const (
	maxInvoiceTaxes       = 50
	maxInvoicePayments    = 50
	maxInvoiceCreditNotes = 50
	maxInvoiceRefunds     = 50
	maxInvoiceDisputes    = 20
)

// What billing's schema takes for an amount, an amount that can't be
// negative, and a country.
var (
	amountPattern   = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)
	unsignedPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	countryPattern  = regexp.MustCompile(`^[A-Z]{2}$`)
)

// billingTaxes is the StripeInvoice's tax breakdown as an Invoice's. An
// entry without a usable amount is left out, and a field billing's schema
// would refuse is left off: one bad value mustn't stop the invoice's status
// being written.
func billingTaxes(taxes []stripev1alpha1.StripeInvoiceTax) []billingv1alpha1.InvoiceTax {
	var out []billingv1alpha1.InvoiceTax
	for _, t := range taxes {
		if !amountPattern.MatchString(t.Amount) || len(out) == maxInvoiceTaxes {
			continue
		}
		tax := billingv1alpha1.InvoiceTax{
			Name:         truncate(t.Name, 128),
			Jurisdiction: truncate(t.Jurisdiction, 128),
			Amount:       t.Amount,
			Reason:       billingTaxReason(t.TaxabilityReason),
		}
		if country := strings.ToUpper(t.Country); countryPattern.MatchString(country) {
			tax.Country = country
		}
		if len(t.State) <= 8 {
			tax.State = t.State
		}
		if unsignedPattern.MatchString(t.Rate) {
			tax.Rate = t.Rate
		}
		setAmount(&tax.TaxableAmount, t.TaxableAmount)
		out = append(out, tax)
	}
	return out
}

// billingPayments is the StripeInvoice's payments as an Invoice's, oldest
// first as it lists them. A payment made with one of the
// account's PaymentMethods names it, through paymentMethods (PaymentMethod
// name by Stripe payment method id).
//
// There's one entry per Stripe invoice payment: a charge that fails and is
// then retried successfully is one entry that goes from Failed to Succeeded.
func billingPayments(payments []stripev1alpha1.StripeInvoicePayment, paymentMethods map[string]string) []billingv1alpha1.InvoicePayment {
	if len(payments) > maxInvoicePayments {
		payments = payments[len(payments)-maxInvoicePayments:]
	}
	var out []billingv1alpha1.InvoicePayment
	for _, p := range payments {
		status, ok := invoicePaymentStatuses[p.Status]
		if !ok || p.ID == "" || p.Time.IsZero() || !unsignedPattern.MatchString(p.Amount) {
			continue
		}
		payment := billingv1alpha1.InvoicePayment{
			ID:     truncate(p.ID, 253),
			Status: status,
			Amount: p.Amount,
			Time:   p.Time,
			// What the payer quoted with a bank transfer, or staff gave
			// when recording a payment made outside Stripe.
			Reference: truncate(p.Reference, 253),
		}
		if status == billingv1alpha1.InvoicePaymentStatusFailed {
			payment.FailureReason = billingv1alpha1.DeclineReason(p.FailureReason)
		}
		if m := p.Method; m != nil {
			method := &billingv1alpha1.InvoicePaymentMethod{
				Type:     billingPaymentMethodType(m.Type),
				Brand:    truncate(m.Brand, 64),
				BankName: truncate(m.BankName, 128),
			}
			if len(m.Last4) <= 4 {
				method.Last4 = m.Last4
			}
			if name := paymentMethods[m.StripePaymentMethodID]; name != "" && m.StripePaymentMethodID != "" {
				method.PaymentMethodRef = &billingv1alpha1.InvoicePaymentMethodRef{Name: name}
			}
			payment.Method = method
		}
		out = append(out, payment)
	}
	return out
}

// invoicePaymentStatuses maps a StripeInvoice's payment status to
// billing's. They share their names.
var invoicePaymentStatuses = map[stripev1alpha1.StripeInvoicePaymentStatus]billingv1alpha1.InvoicePaymentStatus{
	stripev1alpha1.StripeInvoicePaymentStatusSucceeded: billingv1alpha1.InvoicePaymentStatusSucceeded,
	stripev1alpha1.StripeInvoicePaymentStatusFailed:    billingv1alpha1.InvoicePaymentStatusFailed,
	stripev1alpha1.StripeInvoicePaymentStatusPending:   billingv1alpha1.InvoicePaymentStatusPending,
	stripev1alpha1.StripeInvoicePaymentStatusCanceled:  billingv1alpha1.InvoicePaymentStatusCanceled,
}

// billingCreditNotes are the StripeInvoice's credit notes as an Invoice's,
// oldest first, voided ones included: the ledger takes a voided credit
// note off again. An entry billing's schema would refuse is left out.
func billingCreditNotes(notes []stripev1alpha1.StripeInvoiceCreditNote) []billingv1alpha1.InvoiceCreditNote {
	if len(notes) > maxInvoiceCreditNotes {
		notes = notes[len(notes)-maxInvoiceCreditNotes:]
	}
	var out []billingv1alpha1.InvoiceCreditNote
	for _, n := range notes {
		status, ok := invoiceCreditNoteStatuses[n.Status]
		if !ok || n.ID == "" || n.IssuedAt.IsZero() || !unsignedPattern.MatchString(n.Amount) {
			continue
		}
		note := billingv1alpha1.InvoiceCreditNote{
			ID:       truncate(n.ID, 253),
			Status:   status,
			Amount:   n.Amount,
			IssuedAt: n.IssuedAt,
			Reason:   billingCreditReason(n.Reason),
			Memo:     truncate(n.Memo, 500),
		}
		if len(n.Number) <= 64 {
			note.Number = n.Number
		}
		if status == billingv1alpha1.InvoiceCreditNoteStatusVoid {
			note.VoidedAt = n.VoidedAt.DeepCopy()
		}
		out = append(out, note)
	}
	return out
}

// billingRefunds are the StripeInvoice's refunds as an Invoice's, oldest
// first. creditNoteId is what tells the ledger a refund came with a credit
// note: one without leaves the invoice charged in full in Stripe, and the
// ledger takes it off the invoice itself.
func billingRefunds(refunds []stripev1alpha1.StripeInvoiceRefund) []billingv1alpha1.InvoiceRefund {
	if len(refunds) > maxInvoiceRefunds {
		refunds = refunds[len(refunds)-maxInvoiceRefunds:]
	}
	var out []billingv1alpha1.InvoiceRefund
	for _, r := range refunds {
		status, ok := invoiceRefundStatuses[r.Status]
		if !ok || r.ID == "" || r.Time.IsZero() || !unsignedPattern.MatchString(r.Amount) {
			continue
		}
		out = append(out, billingv1alpha1.InvoiceRefund{
			ID:           truncate(r.ID, 253),
			Status:       status,
			Amount:       r.Amount,
			Time:         r.Time,
			PaymentID:    truncate(r.PaymentID, 253),
			CreditNoteID: truncate(r.CreditNoteID, 253),
			Reason:       billingCreditReason(r.Reason),
		})
	}
	return out
}

// billingDisputes are the StripeInvoice's disputes as an Invoice's, oldest
// first: chargebacks, and inquiries that may become one.
func billingDisputes(disputes []stripev1alpha1.StripeInvoiceDispute) []billingv1alpha1.InvoiceDispute {
	if len(disputes) > maxInvoiceDisputes {
		disputes = disputes[len(disputes)-maxInvoiceDisputes:]
	}
	var out []billingv1alpha1.InvoiceDispute
	for _, d := range disputes {
		status, ok := invoiceDisputeStatuses[d.Status]
		if !ok || d.ID == "" || d.OpenedAt.IsZero() || !unsignedPattern.MatchString(d.Amount) {
			continue
		}
		out = append(out, billingv1alpha1.InvoiceDispute{
			ID:        truncate(d.ID, 253),
			Status:    status,
			Amount:    d.Amount,
			OpenedAt:  d.OpenedAt,
			ClosedAt:  d.ClosedAt.DeepCopy(),
			PaymentID: truncate(d.PaymentID, 253),
			// The bank's reason in Stripe's words: a display string.
			Reason: truncate(d.Reason, 64),
		})
	}
	return out
}

// A StripeInvoice's statuses for a credit note, a refund and a dispute, as
// billing's. They share their names.
var (
	invoiceCreditNoteStatuses = map[stripev1alpha1.StripeInvoiceCreditNoteStatus]billingv1alpha1.InvoiceCreditNoteStatus{
		stripev1alpha1.StripeInvoiceCreditNoteStatusIssued: billingv1alpha1.InvoiceCreditNoteStatusIssued,
		stripev1alpha1.StripeInvoiceCreditNoteStatusVoid:   billingv1alpha1.InvoiceCreditNoteStatusVoid,
	}
	invoiceRefundStatuses = map[stripev1alpha1.StripeInvoiceRefundStatus]billingv1alpha1.InvoiceRefundStatus{
		stripev1alpha1.StripeInvoiceRefundStatusSucceeded: billingv1alpha1.InvoiceRefundStatusSucceeded,
		stripev1alpha1.StripeInvoiceRefundStatusPending:   billingv1alpha1.InvoiceRefundStatusPending,
		stripev1alpha1.StripeInvoiceRefundStatusFailed:    billingv1alpha1.InvoiceRefundStatusFailed,
		stripev1alpha1.StripeInvoiceRefundStatusCanceled:  billingv1alpha1.InvoiceRefundStatusCanceled,
	}
	invoiceDisputeStatuses = map[stripev1alpha1.StripeInvoiceDisputeStatus]billingv1alpha1.InvoiceDisputeStatus{
		stripev1alpha1.StripeInvoiceDisputeStatusInquiry: billingv1alpha1.InvoiceDisputeStatusInquiry,
		stripev1alpha1.StripeInvoiceDisputeStatusOpen:    billingv1alpha1.InvoiceDisputeStatusOpen,
		stripev1alpha1.StripeInvoiceDisputeStatusWon:     billingv1alpha1.InvoiceDisputeStatusWon,
		stripev1alpha1.StripeInvoiceDisputeStatusLost:    billingv1alpha1.InvoiceDisputeStatusLost,
	}
	billingCreditReasons = map[stripev1alpha1.StripeInvoiceCreditReason]billingv1alpha1.InvoiceCreditReason{
		stripev1alpha1.StripeInvoiceCreditReasonDuplicate:             billingv1alpha1.InvoiceCreditReasonDuplicate,
		stripev1alpha1.StripeInvoiceCreditReasonFraudulent:            billingv1alpha1.InvoiceCreditReasonFraudulent,
		stripev1alpha1.StripeInvoiceCreditReasonOrderChange:           billingv1alpha1.InvoiceCreditReasonOrderChange,
		stripev1alpha1.StripeInvoiceCreditReasonProductUnsatisfactory: billingv1alpha1.InvoiceCreditReasonProductUnsatisfactory,
		stripev1alpha1.StripeInvoiceCreditReasonRequestedByCustomer:   billingv1alpha1.InvoiceCreditReasonRequestedByCustomer,
		stripev1alpha1.StripeInvoiceCreditReasonOther:                 billingv1alpha1.InvoiceCreditReasonOther,
	}
)

// billingCreditReason is billing's reason for a credit note or a refund. A
// reason billing doesn't have is Other, and none stays none.
func billingCreditReason(reason stripev1alpha1.StripeInvoiceCreditReason) billingv1alpha1.InvoiceCreditReason {
	if reason == "" {
		return ""
	}
	if mapped, ok := billingCreditReasons[reason]; ok {
		return mapped
	}
	return billingv1alpha1.InvoiceCreditReasonOther
}

// billingPaymentMethodType maps a StripeInvoice's payment method type to
// billing's; one billing doesn't have is Other.
func billingPaymentMethodType(t stripev1alpha1.StripeInvoicePaymentMethodType) billingv1alpha1.InvoicePaymentMethodType {
	switch t {
	case stripev1alpha1.StripeInvoicePaymentMethodCard:
		return billingv1alpha1.InvoicePaymentMethodCard
	case stripev1alpha1.StripeInvoicePaymentMethodBankAccount:
		return billingv1alpha1.InvoicePaymentMethodBankAccount
	case stripev1alpha1.StripeInvoicePaymentMethodBankTransfer:
		return billingv1alpha1.InvoicePaymentMethodBankTransfer
	case stripev1alpha1.StripeInvoicePaymentMethodOutOfBand:
		return billingv1alpha1.InvoicePaymentMethodOutOfBand
	}
	return billingv1alpha1.InvoicePaymentMethodOther
}

// billingStatusLines are the invoice's lines as Stripe issued them: each of the
// StripeInvoice's spec lines, in order, with Stripe's amounts for it from the
// status line with the same key.
//
//	description, quantity, unitAmount, period   the spec line
//	amount                                      Stripe's amount less its discount
//	discount, tax                               the status line
//	taxCode                                     the status line's, else the spec line's own
//	source                                      the Invoice's line with the same key
//
// A StripeInvoice line's amount is before discounts and tax; billing's is
// after discounts and before tax.
//
// ok is false when Stripe's amounts for a line are missing: the lines are
// then left as they were, rather than listed short of the subtotal.
func billingStatusLines(inv *billingv1alpha1.Invoice, si *stripev1alpha1.StripeInvoice) ([]billingv1alpha1.InvoiceStatusLine, bool) {
	amounts := make(map[string]stripev1alpha1.StripeInvoiceLineStatus, len(si.Status.Lines))
	for _, l := range si.Status.Lines {
		amounts[l.Key] = l
	}
	billed := make(map[string]billingv1alpha1.InvoiceLine, len(inv.Spec.Lines))
	for i, l := range inv.Spec.Lines {
		billed[billingLineKey(i)] = l
	}

	out := make([]billingv1alpha1.InvoiceStatusLine, 0, len(si.Spec.Lines))
	for _, l := range si.Spec.Lines {
		got, ok := amounts[l.Key]
		if !ok {
			return nil, false
		}
		amount, err := decimal.NewFromString(got.Amount)
		if err != nil {
			return nil, false
		}
		discount := decimal.Zero
		if got.Discount != "" {
			if discount, err = decimal.NewFromString(got.Discount); err != nil {
				return nil, false
			}
		}
		line := billingv1alpha1.InvoiceStatusLine{
			Key: l.Key,
			InvoiceRequestLine: billingv1alpha1.InvoiceRequestLine{
				Description: truncate(l.Description, 512),
				Amount:      amount.Sub(discount).StringFixed(2),
			},
			Source:  billingLineSource(billed[l.Key]),
			TaxCode: got.TaxCode,
		}
		if l.Period.End.After(l.Period.Start.Time) {
			line.Period = &billingv1alpha1.InvoicePeriod{Start: l.Period.Start, End: l.Period.End}
		}
		if unsignedPattern.MatchString(l.Quantity) {
			line.Quantity = l.Quantity
		}
		setAmount(&line.UnitAmount, l.UnitAmount)
		setAmount(&line.Discount, got.Discount)
		setAmount(&line.Tax, got.Tax)
		if line.TaxCode == "" && l.Tax != nil {
			line.TaxCode = l.Tax.Code
		}
		if len(line.TaxCode) > 64 {
			line.TaxCode = ""
		}
		out = append(out, line)
	}
	return out, true
}

// billingLineSource is what a billing line bills. A credit gives back part
// of a fee or of usage and doesn't say which, so it has none.
func billingLineSource(l billingv1alpha1.InvoiceLine) *billingv1alpha1.InvoiceStatusLineSource {
	source := &billingv1alpha1.InvoiceStatusLineSource{}
	switch l.Source {
	case billingv1alpha1.InvoiceLineSourceService:
		source.Type = billingv1alpha1.InvoiceStatusLineSourceFee
	case billingv1alpha1.InvoiceLineSourceUsage:
		source.Type = billingv1alpha1.InvoiceStatusLineSourceUsage
	case billingv1alpha1.InvoiceLineSourceStaff:
		source.Type = billingv1alpha1.InvoiceStatusLineSourceStaff
	default:
		return nil
	}
	if l.ServicePricing != "" {
		source.ServicePricingRef = &billingv1alpha1.InvoiceServicePricingRef{
			Name: l.ServicePricing, Namespace: billingv1alpha1.DefaultServicePricingNamespace,
		}
	}
	return source
}

// setAmount sets *field to a decimal string billing's schema takes, and
// leaves it as it is for anything else.
func setAmount(field *string, amount string) {
	if amountPattern.MatchString(amount) {
		*field = amount
	}
}

// nonZeroAmount is amount when it's a decimal string other than zero, and
// "" otherwise, for a field that's left unset when there's nothing to say.
func nonZeroAmount(amount string) string {
	if !amountPattern.MatchString(amount) || amountOf(amount).IsZero() {
		return ""
	}
	return amount
}

// truncate is s cut to at most n characters.
func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
