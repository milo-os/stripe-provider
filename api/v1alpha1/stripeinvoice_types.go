// SPDX-License-Identifier: AGPL-3.0-only

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// StripeInvoicePurpose says what a StripeInvoice is for.
//
// +kubebuilder:validation:Enum=Preview;PreviewDraft;Invoice
type StripeInvoicePurpose string

const (
	// StripeInvoicePurposePreview asks Stripe what the invoice would be,
	// tax included, without creating anything in Stripe.
	StripeInvoicePurposePreview StripeInvoicePurpose = "Preview"
	// StripeInvoicePurposePreviewDraft creates a real draft invoice on the
	// customer, for staff to open in the Stripe dashboard. It's never
	// finalized or sent, and it's deleted with the StripeInvoice.
	StripeInvoicePurposePreviewDraft StripeInvoicePurpose = "PreviewDraft"
	// StripeInvoicePurposeInvoice is a real invoice. Its draft is kept in
	// step with the lines until spec.finalize, then finalized, and Stripe
	// charges or sends it by the account's payment arrangement.
	StripeInvoicePurposeInvoice StripeInvoicePurpose = "Invoice"
)

// StripeInvoiceState is where a real invoice stands in Stripe.
//
// +kubebuilder:validation:Enum=Draft;Open;Paid;Void;Uncollectible;Deleted
type StripeInvoiceState string

const (
	StripeInvoiceStateDraft         StripeInvoiceState = "Draft"
	StripeInvoiceStateOpen          StripeInvoiceState = "Open"
	StripeInvoiceStatePaid          StripeInvoiceState = "Paid"
	StripeInvoiceStateVoid          StripeInvoiceState = "Void"
	StripeInvoiceStateUncollectible StripeInvoiceState = "Uncollectible"
	// StripeInvoiceStateDeleted is a draft someone deleted in Stripe.
	StripeInvoiceStateDeleted StripeInvoiceState = "Deleted"
)

const (
	// StripeInvoiceConditionReady is True once Stripe has worked out the
	// invoice and status holds its amounts. Reasons: Previewed, Drafted,
	// WaitingForCustomer, WaitingForProduct, StripeError.
	StripeInvoiceConditionReady = "Ready"
	// StripeInvoiceConditionAmountsMatch is False when Stripe's amount for
	// a line, before discounts, differs from the line's amount: its
	// quantity times unit price doesn't come to it.
	StripeInvoiceConditionAmountsMatch = "AmountsMatch"
	// StripeInvoiceConditionSynced is True when a real invoice's Stripe
	// draft holds exactly the spec's lines and their amounts match. Reasons:
	// Synced, WaitingForCustomer, WaitingForProduct, AmountsDiffer,
	// StripeError, Finalized (the lines can no longer change).
	StripeInvoiceConditionSynced = "Synced"
	// StripeInvoiceConditionFinalized is True once Stripe has finalized a
	// real invoice: it has its number and is being charged or sent.
	StripeInvoiceConditionFinalized = "Finalized"
	// StripeInvoiceConditionPaymentFailed is True after Stripe's last
	// attempt to charge the invoice failed, with Stripe's reason, until it's
	// paid.
	StripeInvoiceConditionPaymentFailed = "PaymentFailed"
)

// StripeInvoiceSpec defines the desired state of a StripeInvoice.
//
// +kubebuilder:validation:XValidation:rule="oldSelf.purpose == 'Invoice' || self == oldSelf",message="a preview's spec is immutable; create a new StripeInvoice"
// +kubebuilder:validation:XValidation:rule="self.purpose == oldSelf.purpose && self.billingAccountRef == oldSelf.billingAccountRef",message="purpose and billingAccountRef can't change"
// +kubebuilder:validation:XValidation:rule="!has(self.finalize) || !self.finalize || self.purpose == 'Invoice'",message="only an Invoice can be finalized"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.finalize) || !oldSelf.finalize || self == oldSelf",message="the spec is immutable once finalize is true"
type StripeInvoiceSpec struct {
	// BillingAccountRef names the BillingAccount, in this namespace, whose
	// Stripe customer is invoiced. Its StripeCustomer must be Ready.
	//
	// +kubebuilder:validation:Required
	BillingAccountRef BillingAccountLocalRef `json:"billingAccountRef"`

	// Purpose is Preview, PreviewDraft or Invoice.
	//
	// +kubebuilder:validation:Required
	Purpose StripeInvoicePurpose `json:"purpose"`

	// Currency is the ISO 4217 currency of the amounts. USD only.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Pattern=`^USD$`
	// +kubebuilder:default=USD
	Currency string `json:"currency,omitempty"`

	// Lines are the invoice's charges, in order.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=250
	// +listType=map
	// +listMapKey=key
	Lines []StripeInvoiceLine `json:"lines"`

	// Credits, on an Invoice, are the account's credits it may use, in the
	// order to use them. They come off after tax, through the customer's
	// balance in Stripe, as it's finalized.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=50
	// +listType=map
	// +listMapKey=name
	Credits []StripeInvoiceCredit `json:"credits,omitempty"`

	// Source is where a real invoice came from. Its ID goes on the Stripe
	// invoice's metadata, so the source's own records find it.
	//
	// +kubebuilder:validation:Optional
	Source *StripeInvoiceSource `json:"source,omitempty"`

	// DaysUntilDue, on an Invoice, is how many days the sent invoice gives
	// the customer to pay, in place of the account's payment-terms net
	// days. It's ignored for an account that isn't on payment terms, whose
	// invoice is charged to its payment method.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=365
	DaysUntilDue *int32 `json:"daysUntilDue,omitempty"`

	// Memo, on an Invoice, is printed in the Stripe invoice's memo (its
	// description), for the customer to read: the invoice memos of its
	// contract and charges. Changing it updates the draft until the
	// invoice is finalized. A preview draft has a memo of its own, saying
	// it's a preview.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=500
	Memo string `json:"memo,omitempty"`

	// Finalize, on an Invoice, finalizes it in Stripe once it's synced.
	// Stripe then charges the default payment method, or sends the invoice
	// for an account on payment terms. It can't be undone, and the lines
	// can't change after it.
	//
	// +kubebuilder:validation:Optional
	Finalize bool `json:"finalize,omitempty"`
}

// StripeInvoiceCredit is account credit an invoice may use.
type StripeInvoiceCredit struct {
	// Name is the credit's, in the system the invoice came from.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Amount is the most the invoice may use of it.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]{1,2})?$`
	// +kubebuilder:validation:MaxLength=32
	Amount string `json:"amount"`

	// LineKeys limits it to these lines. Unset, it pays for any line.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=250
	// +listType=atomic
	LineKeys []string `json:"lineKeys,omitempty"`
}

// StripeInvoiceCreditUsed is what an invoice used of a credit.
type StripeInvoiceCreditUsed struct {
	// Name is the credit's.
	//
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// Amount is how much of it came off the invoice.
	//
	// +kubebuilder:validation:Required
	Amount string `json:"amount"`
}

// StripeInvoiceSourceSystem names the system that made an invoice.
//
// +kubebuilder:validation:Enum=OpenMeter;Billing
type StripeInvoiceSourceSystem string

const (
	// StripeInvoiceSourceOpenMeter is an invoice OpenMeter assembled. Its
	// ID is written to the Stripe invoice's "om_invoice_id" metadata.
	StripeInvoiceSourceOpenMeter StripeInvoiceSourceSystem = "OpenMeter"
	// StripeInvoiceSourceBilling is an invoice billing built: a billing
	// Invoice with lines, in the same namespace. Its ID is the Invoice's
	// name, written to the Stripe invoice's "milo_invoice" metadata.
	StripeInvoiceSourceBilling StripeInvoiceSourceSystem = "Billing"
)

// StripeInvoiceSource is where an invoice came from.
type StripeInvoiceSource struct {
	// System is the source.
	//
	// +kubebuilder:validation:Required
	System StripeInvoiceSourceSystem `json:"system"`

	// InvoiceID is the source's ID for the invoice.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	InvoiceID string `json:"invoiceId"`
}

// StripeInvoiceLine is one charge: an invoice item in Stripe.
//
// +kubebuilder:validation:XValidation:rule="!has(self.tax) || !has(self.tax.taxable) || self.tax.taxable || !has(self.tax.code)",message="tax.code can't be set on a line that isn't taxable"
// +kubebuilder:validation:XValidation:rule="!has(self.discountPercent) || !has(self.discountAmount)",message="a line has a discountPercent or a discountAmount, not both"
// +kubebuilder:validation:XValidation:rule="!self.amount.startsWith('-') || (!has(self.discountPercent) && !has(self.discountAmount))",message="a negative line can't be discounted"
// +kubebuilder:validation:XValidation:rule="self.amount.startsWith('-') == self.unitAmount.startsWith('-')",message="a negative line has a negative unitAmount"
type StripeInvoiceLine struct {
	// Key identifies the line within the invoice, and is kept on the
	// Stripe line's metadata.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Key string `json:"key"`

	// Description is what the invoice calls the charge.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=500
	Description string `json:"description"`

	// ServicePricingRef names the price charged. Its StripeProduct is the
	// line's Product, so it must be Ready.
	//
	// +kubebuilder:validation:Required
	ServicePricingRef ServicePricingRef `json:"servicePricingRef"`

	// Location is the Milo Location the line's service is supplied at, when
	// it's at one. It's kept in the line's metadata. A line whose pricing is
	// taxed at its facility needs one: it's written with the Product for
	// that Location, and taxed at its address.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=63
	Location string `json:"location,omitempty"`

	// Quantity is how many are charged, as a positive decimal string.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^([1-9][0-9]*(\.[0-9]+)?|0\.[0-9]*[1-9][0-9]*)$`
	Quantity string `json:"quantity"`

	// UnitAmount is the price of one, before discounts, as a decimal
	// string in the currency (e.g. "300.00"). Negative for a credit.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`
	UnitAmount string `json:"unitAmount"`

	// Amount is what the line should come to before discounts: what the
	// source charged. Stripe's amount is checked against it. Negative for
	// a credit, which reduces what the invoice charges. Stripe won't put a
	// negative amount on a Product's price, so a negative line is written
	// without its Product, taxed by its Product's tax code and with the
	// Product in its metadata, and can't be discounted.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`
	Amount string `json:"amount"`

	// Period is the service period the charge is for. Revenue Recognition
	// spreads the line over it.
	//
	// +kubebuilder:validation:Required
	Period StripeInvoiceLinePeriod `json:"period"`

	// Tax overrides the Product's tax code for this line.
	//
	// +kubebuilder:validation:Optional
	Tax *StripeInvoiceLineTax `json:"tax,omitempty"`

	// DiscountPercent is a percentage taken off the line, as a decimal
	// string (e.g. "10"). It's a Stripe coupon on the line.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Pattern=`^(100|[1-9]?[0-9])(\.[0-9]{1,2})?$`
	DiscountPercent string `json:"discountPercent,omitempty"`

	// DiscountAmount is an amount taken off the line, as a decimal string
	// in the currency, at most two decimal places (e.g. "12.50"). It's a
	// Stripe coupon for that amount off on the line. A line has a
	// discountPercent or a discountAmount, not both.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Pattern=`^(0|[1-9][0-9]*)(\.[0-9]{1,2})?$`
	DiscountAmount string `json:"discountAmount,omitempty"`

	// Note is for staff and finance, kept in the line's metadata. It's
	// never printed on the invoice.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=500
	Note string `json:"note,omitempty"`

	// Metadata is copied onto the Stripe line, each key prefixed "datum_".
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxProperties=20
	Metadata map[string]string `json:"metadata,omitempty"`
}

// ServicePricingRef names a billing ServicePricing.
type ServicePricingRef struct {
	// Namespace of the ServicePricing.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=milo-system
	Namespace string `json:"namespace,omitempty"`

	// Name of the ServicePricing.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// StripeInvoiceLinePeriod is a line's service period. Both ends are
// included.
//
// +kubebuilder:validation:XValidation:rule="self.end >= self.start",message="end can't be before start"
type StripeInvoiceLinePeriod struct {
	// +kubebuilder:validation:Required
	Start metav1.Time `json:"start"`
	// +kubebuilder:validation:Required
	End metav1.Time `json:"end"`
}

// StripeInvoiceLineTax is how one line is taxed.
//
// +kubebuilder:validation:MinProperties=1
type StripeInvoiceLineTax struct {
	// Code is the line's Stripe tax code, in place of its Product's.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9_.-]*$`
	Code string `json:"code,omitempty"`

	// Taxable is false for a line that's never taxed.
	//
	// +kubebuilder:validation:Optional
	Taxable *bool `json:"taxable,omitempty"`
}

// StripeInvoiceStatus defines the observed state of a StripeInvoice.
// Amounts are decimal strings in the currency.
type StripeInvoiceStatus struct {
	// InvoiceID is the Stripe invoice: the draft for PreviewDraft, the
	// invoice for Invoice. A Preview creates nothing, so it has none.
	//
	// +kubebuilder:validation:Optional
	InvoiceID string `json:"invoiceId,omitempty"`

	// DashboardURL opens the draft in the Stripe dashboard.
	//
	// +kubebuilder:validation:Optional
	DashboardURL string `json:"dashboardUrl,omitempty"`

	// State is where an Invoice stands in Stripe.
	//
	// +kubebuilder:validation:Optional
	State StripeInvoiceState `json:"state,omitempty"`

	// Number is the number Stripe gives an Invoice when it's finalized,
	// such as "DATUM-0042".
	//
	// +kubebuilder:validation:Optional
	Number string `json:"number,omitempty"`

	// HostedInvoiceURL is the invoice's page in Stripe, where the customer
	// reads, downloads and pays it. Set once it's finalized.
	//
	// +kubebuilder:validation:Optional
	HostedInvoiceURL string `json:"hostedInvoiceUrl,omitempty"`

	// FinalizedAt is when Stripe finalized the invoice.
	//
	// +kubebuilder:validation:Optional
	FinalizedAt *metav1.Time `json:"finalizedAt,omitempty"`

	// DueDate is when payment is due, for an invoice that's sent.
	//
	// +kubebuilder:validation:Optional
	DueDate *metav1.Time `json:"dueDate,omitempty"`

	// PaidAt is when the invoice was paid.
	//
	// +kubebuilder:validation:Optional
	PaidAt *metav1.Time `json:"paidAt,omitempty"`

	// AmountPaid is what's been paid so far.
	//
	// +kubebuilder:validation:Optional
	AmountPaid string `json:"amountPaid,omitempty"`

	// AmountRemaining is what's still owed.
	//
	// +kubebuilder:validation:Optional
	AmountRemaining string `json:"amountRemaining,omitempty"`

	// PaymentAttempts is how many times Stripe has tried to charge the
	// invoice.
	//
	// +kubebuilder:validation:Optional
	PaymentAttempts int64 `json:"paymentAttempts,omitempty"`

	// NextPaymentAttempt is when Stripe tries to charge the invoice again,
	// unset when it won't.
	//
	// +kubebuilder:validation:Optional
	NextPaymentAttempt *metav1.Time `json:"nextPaymentAttempt,omitempty"`

	// VoidedAt is when Stripe voided the invoice.
	//
	// +kubebuilder:validation:Optional
	VoidedAt *metav1.Time `json:"voidedAt,omitempty"`

	// MarkedUncollectibleAt is when the invoice was marked uncollectible.
	//
	// +kubebuilder:validation:Optional
	MarkedUncollectibleAt *metav1.Time `json:"markedUncollectibleAt,omitempty"`

	// Payments are the invoice's payments in Stripe, oldest first: one per
	// Stripe invoice payment that's been tried, whatever came of it. Stripe
	// retries a failed charge as the same payment, so one that fails and
	// later succeeds is one entry whose status changes. The payment Stripe
	// makes for an invoice when it's finalized isn't listed until someone
	// tries to pay it, so an invoice sent for payment has none while it
	// waits. Only an Invoice has them. The newest 50 are kept.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=50
	// +listType=map
	// +listMapKey=id
	Payments []StripeInvoicePayment `json:"payments,omitempty"`

	// CreditNotes are the credit notes issued against the invoice, oldest
	// first, voided ones included. The newest 50 are kept.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=50
	// +listType=map
	// +listMapKey=id
	CreditNotes []StripeInvoiceCreditNote `json:"creditNotes,omitempty"`

	// Refunds are the refunds of the invoice's payments, oldest first,
	// whether or not a credit note was issued with them. A credit note
	// settled outside Stripe is listed as a refund too, so the money that
	// left shows. A refund of a charge that paid more than this invoice is
	// listed only if one of the invoice's credit notes names it, at the
	// amount that credit note gives it. The newest 50 are kept.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=50
	// +listType=map
	// +listMapKey=id
	Refunds []StripeInvoiceRefund `json:"refunds,omitempty"`

	// Disputes are the disputes and inquiries the customer's bank opened
	// against the invoice's payments, oldest first. A dispute of a charge
	// that paid more than this invoice isn't listed: Stripe doesn't say
	// how much of it is this invoice's. The newest 20 are kept.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=20
	// +listType=map
	// +listMapKey=id
	Disputes []StripeInvoiceDispute `json:"disputes,omitempty"`

	// LinesHash is a hash of the spec lines last written to Stripe, so a
	// change to them is seen.
	//
	// +kubebuilder:validation:Optional
	LinesHash string `json:"linesHash,omitempty"`

	// Lines are Stripe's amounts for each spec line, by key.
	//
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=key
	Lines []StripeInvoiceLineStatus `json:"lines,omitempty"`

	// Subtotal is the sum of the lines before discounts and tax.
	//
	// +kubebuilder:validation:Optional
	Subtotal string `json:"subtotal,omitempty"`

	// Discount is the sum of the discounts.
	//
	// +kubebuilder:validation:Optional
	Discount string `json:"discount,omitempty"`

	// Tax is the tax Stripe Tax charges, from the customer's address, tax
	// IDs and exemptions and each line's tax code.
	//
	// +kubebuilder:validation:Optional
	Tax string `json:"tax,omitempty"`

	// Taxes split Tax by what Stripe Tax charged, one per tax it reports on
	// the invoice. A tax of zero is listed too, with why in its
	// taxabilityReason.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=50
	// +listType=atomic
	Taxes []StripeInvoiceTax `json:"taxes,omitempty"`

	// Total is the invoice's total: its lines after discounts, plus tax.
	//
	// +kubebuilder:validation:Optional
	Total string `json:"total,omitempty"`

	// StartingBalance is the customer's balance that Stripe carries onto
	// the invoice: positive for what they already owe, such as an earlier
	// invoice below Stripe's minimum charge, negative for credit.
	//
	// +kubebuilder:validation:Optional
	StartingBalance string `json:"startingBalance,omitempty"`

	// AmountDue is what the customer would be charged: Total with the
	// starting balance applied.
	//
	// +kubebuilder:validation:Optional
	AmountDue string `json:"amountDue,omitempty"`

	// CreditsApplied is how much of spec.credits came off the invoice. It's
	// set once that's settled: when the invoice is finalized, or its draft
	// is deleted. It goes back to "0.00" if the invoice is voided.
	//
	// +kubebuilder:validation:Optional
	CreditsApplied string `json:"creditsApplied,omitempty"`

	// BalanceBeforeCredit is what the customer's balance in Stripe was
	// before it was given credit for this invoice, signed as Stripe signs
	// it: positive for what they owe. What the invoice used of the credit is
	// told apart from it.
	//
	// +kubebuilder:validation:Optional
	BalanceBeforeCredit string `json:"balanceBeforeCredit,omitempty"`

	// Credits are what the invoice used of each credit, or will as it's
	// finalized, while creditsApplied is unset.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=50
	// +listType=map
	// +listMapKey=name
	Credits []StripeInvoiceCreditUsed `json:"credits,omitempty"`

	// ExpiresAt is when the StripeInvoice deletes itself: an hour after
	// it's created for a Preview, a day for a PreviewDraft, which takes
	// its draft with it. An Invoice never expires.
	//
	// +kubebuilder:validation:Optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// Conditions represent the latest available observations.
	//
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedGeneration is the most recent generation observed by the
	// controller.
	//
	// +kubebuilder:validation:Optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// StripeInvoiceLineStatus is Stripe's amounts for one line.
type StripeInvoiceLineStatus struct {
	// Key is the spec line's key.
	//
	// +kubebuilder:validation:Required
	Key string `json:"key"`
	// InvoiceItemID is the Stripe invoice item behind the line.
	InvoiceItemID string `json:"invoiceItemId,omitempty"`
	// Amount is Stripe's amount for the line, before discounts and tax.
	Amount string `json:"amount,omitempty"`
	// Discount is the line's discount.
	Discount string `json:"discount,omitempty"`
	// Tax is the line's tax.
	Tax string `json:"tax,omitempty"`
	// TaxCode is the Stripe tax code the line was written with: its own,
	// else its Product's. Empty when neither has one, so the account's
	// default applied.
	TaxCode string `json:"taxCode,omitempty"`
}

// StripeInvoicePaymentStatus is where one payment of an invoice stands.
//
// +kubebuilder:validation:Enum=Succeeded;Failed;Pending;Canceled
type StripeInvoicePaymentStatus string

const (
	// StripeInvoicePaymentStatusSucceeded is a payment Stripe has as paid.
	StripeInvoicePaymentStatusSucceeded StripeInvoicePaymentStatus = "Succeeded"
	// StripeInvoicePaymentStatusFailed is an open payment whose last attempt
	// failed. Stripe may try it again.
	StripeInvoicePaymentStatusFailed StripeInvoicePaymentStatus = "Failed"
	// StripeInvoicePaymentStatusPending is an open payment that's under
	// way: it's processing, or it's waiting on the customer to authenticate
	// it or to send a bank transfer.
	StripeInvoicePaymentStatusPending StripeInvoicePaymentStatus = "Pending"
	// StripeInvoicePaymentStatusCanceled is a payment Stripe canceled.
	StripeInvoicePaymentStatusCanceled StripeInvoicePaymentStatus = "Canceled"
)

// StripeInvoicePaymentMethodType is the means of one payment.
//
// +kubebuilder:validation:Enum=Card;BankAccount;BankTransfer;OutOfBand;Other
type StripeInvoicePaymentMethodType string

const (
	// StripeInvoicePaymentMethodCard is a card.
	StripeInvoicePaymentMethodCard StripeInvoicePaymentMethodType = "Card"
	// StripeInvoicePaymentMethodBankAccount is a debit from a US bank
	// account.
	StripeInvoicePaymentMethodBankAccount StripeInvoicePaymentMethodType = "BankAccount"
	// StripeInvoicePaymentMethodBankTransfer is money the customer sent to
	// their Stripe cash balance, which paid the invoice.
	StripeInvoicePaymentMethodBankTransfer StripeInvoicePaymentMethodType = "BankTransfer"
	// StripeInvoicePaymentMethodOutOfBand is a payment made outside Stripe
	// and recorded on the invoice.
	StripeInvoicePaymentMethodOutOfBand StripeInvoicePaymentMethodType = "OutOfBand"
	// StripeInvoicePaymentMethodOther is any other means.
	StripeInvoicePaymentMethodOther StripeInvoicePaymentMethodType = "Other"
)

// StripeInvoicePayment is one Stripe invoice payment.
type StripeInvoicePayment struct {
	// ID is Stripe's invoice payment ID.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ID string `json:"id"`

	// Status is Succeeded, Failed, Pending or Canceled.
	//
	// +kubebuilder:validation:Required
	Status StripeInvoicePaymentStatus `json:"status"`

	// Amount is what was paid, for a Succeeded payment, and otherwise what
	// the payment asks for.
	//
	// +kubebuilder:validation:Required
	Amount string `json:"amount"`

	// Time is when the payment reached its status: when it was paid or
	// canceled, when its last attempt failed, or when it was created.
	//
	// +kubebuilder:validation:Required
	Time metav1.Time `json:"time"`

	// Method is how the payment was made or attempted. Unset when Stripe
	// doesn't say.
	//
	// +kubebuilder:validation:Optional
	Method *StripeInvoicePaymentMethod `json:"method,omitempty"`

	// FailureReason is why a Failed payment failed, as one of billing's
	// decline reasons. Stripe's own codes aren't kept.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Enum=Declined;InsufficientFunds;ExpiredCard;AuthenticationRequired;ProcessingError
	FailureReason string `json:"failureReason,omitempty"`

	// ActionRequired is true while a Pending card payment waits for the
	// card holder to authenticate it.
	//
	// +kubebuilder:validation:Optional
	ActionRequired bool `json:"actionRequired,omitempty"`

	// Reference is what the payer quoted with the payment, to match it to
	// a bank statement: the reference on the bank transfer that funded a
	// BankTransfer payment, or the reference given when an OutOfBand
	// payment was recorded, else its description. Unset for a card or
	// debit, or when none was given. A BankTransfer payment has one only
	// when the transfer was the only money on the customer's cash balance
	// that could have paid it: it's unset when money was already there
	// when the transfer came in.
	//
	// +kubebuilder:validation:Optional
	Reference string `json:"reference,omitempty"`
}

// StripeInvoicePaymentMethod is how one payment was made.
type StripeInvoicePaymentMethod struct {
	// Type is Card, BankAccount, BankTransfer, OutOfBand or Other.
	//
	// +kubebuilder:validation:Required
	Type StripeInvoicePaymentMethodType `json:"type"`

	// Brand is a card's network, as Stripe names it (e.g. "visa").
	//
	// +kubebuilder:validation:Optional
	Brand string `json:"brand,omitempty"`

	// Last4 is the last four digits of the card or bank account.
	//
	// +kubebuilder:validation:Optional
	Last4 string `json:"last4,omitempty"`

	// BankName is the bank a bank account is with.
	//
	// +kubebuilder:validation:Optional
	BankName string `json:"bankName,omitempty"`

	// StripePaymentMethodID is the Stripe PaymentMethod that was charged,
	// when it was one.
	//
	// +kubebuilder:validation:Optional
	StripePaymentMethodID string `json:"stripePaymentMethodId,omitempty"`
}

// StripeInvoiceCreditNoteStatus is where a credit note stands.
//
// +kubebuilder:validation:Enum=Issued;Void
type StripeInvoiceCreditNoteStatus string

const (
	// StripeInvoiceCreditNoteStatusIssued is a credit note in effect.
	StripeInvoiceCreditNoteStatusIssued StripeInvoiceCreditNoteStatus = "Issued"
	// StripeInvoiceCreditNoteStatusVoid is a credit note that was voided.
	StripeInvoiceCreditNoteStatusVoid StripeInvoiceCreditNoteStatus = "Void"
)

// StripeInvoiceCreditReason is why a credit note was issued or a refund
// made.
//
// +kubebuilder:validation:Enum=Duplicate;Fraudulent;OrderChange;ProductUnsatisfactory;RequestedByCustomer;Other
type StripeInvoiceCreditReason string

const (
	StripeInvoiceCreditReasonDuplicate             StripeInvoiceCreditReason = "Duplicate"
	StripeInvoiceCreditReasonFraudulent            StripeInvoiceCreditReason = "Fraudulent"
	StripeInvoiceCreditReasonOrderChange           StripeInvoiceCreditReason = "OrderChange"
	StripeInvoiceCreditReasonProductUnsatisfactory StripeInvoiceCreditReason = "ProductUnsatisfactory"
	StripeInvoiceCreditReasonRequestedByCustomer   StripeInvoiceCreditReason = "RequestedByCustomer"
	// StripeInvoiceCreditReasonOther is any other reason, or none given.
	StripeInvoiceCreditReasonOther StripeInvoiceCreditReason = "Other"
)

// StripeInvoiceCreditNote is one Stripe credit note against an invoice.
type StripeInvoiceCreditNote struct {
	// ID is Stripe's credit note ID.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ID string `json:"id"`

	// Number is the credit note's number, as the customer sees it.
	//
	// +kubebuilder:validation:Optional
	Number string `json:"number,omitempty"`

	// Status is Issued or Void.
	//
	// +kubebuilder:validation:Required
	Status StripeInvoiceCreditNoteStatus `json:"status"`

	// Amount is the credit note's total, tax included.
	//
	// +kubebuilder:validation:Required
	Amount string `json:"amount"`

	// IssuedAt is when it was created.
	//
	// +kubebuilder:validation:Required
	IssuedAt metav1.Time `json:"issuedAt"`

	// VoidedAt is when a Void credit note was voided.
	//
	// +kubebuilder:validation:Optional
	VoidedAt *metav1.Time `json:"voidedAt,omitempty"`

	// Reason is why it was issued: Other when Stripe has none.
	//
	// +kubebuilder:validation:Optional
	Reason StripeInvoiceCreditReason `json:"reason,omitempty"`

	// Memo is the note printed on the credit note.
	//
	// +kubebuilder:validation:Optional
	Memo string `json:"memo,omitempty"`
}

// StripeInvoiceRefundStatus is where a refund stands.
//
// +kubebuilder:validation:Enum=Succeeded;Pending;Failed;Canceled
type StripeInvoiceRefundStatus string

const (
	// StripeInvoiceRefundStatusSucceeded is a refund Stripe sent.
	StripeInvoiceRefundStatusSucceeded StripeInvoiceRefundStatus = "Succeeded"
	// StripeInvoiceRefundStatusPending is a refund on its way, or one
	// waiting for the customer to act.
	StripeInvoiceRefundStatusPending StripeInvoiceRefundStatus = "Pending"
	// StripeInvoiceRefundStatusFailed is a refund the customer's bank or
	// card turned back.
	StripeInvoiceRefundStatusFailed StripeInvoiceRefundStatus = "Failed"
	// StripeInvoiceRefundStatusCanceled is a refund called off before it
	// was sent.
	StripeInvoiceRefundStatusCanceled StripeInvoiceRefundStatus = "Canceled"
)

// StripeInvoiceRefund is money returned to the customer from one of the
// invoice's payments.
type StripeInvoiceRefund struct {
	// ID is Stripe's refund ID. A credit note's amount settled outside
	// Stripe has no refund in Stripe: its entry's ID is the credit note's,
	// followed by "-out-of-band".
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ID string `json:"id"`

	// Status is Succeeded, Pending, Failed or Canceled.
	//
	// +kubebuilder:validation:Required
	Status StripeInvoiceRefundStatus `json:"status"`

	// Amount is what was returned from this invoice: the part of the
	// refund its credit notes give it, else the whole refund when the
	// charge paid this invoice alone.
	//
	// +kubebuilder:validation:Required
	Amount string `json:"amount"`

	// Time is when the refund was made. Stripe doesn't say when it reached
	// its status.
	//
	// +kubebuilder:validation:Required
	Time metav1.Time `json:"time"`

	// PaymentID is the id, in payments, of the payment refunded. Unset for
	// an amount settled outside Stripe.
	//
	// +kubebuilder:validation:Optional
	PaymentID string `json:"paymentId,omitempty"`

	// CreditNoteID is the id, in creditNotes, of the credit note that
	// lists the refund. Unset for a refund made without one, which leaves
	// the invoice as charged.
	//
	// +kubebuilder:validation:Optional
	CreditNoteID string `json:"creditNoteId,omitempty"`

	// Reason is why the money was returned: the refund's own reason, else
	// its credit note's, else Other.
	//
	// +kubebuilder:validation:Optional
	Reason StripeInvoiceCreditReason `json:"reason,omitempty"`
}

// StripeInvoiceDisputeStatus is where a dispute stands.
//
// +kubebuilder:validation:Enum=Inquiry;Open;Won;Lost
type StripeInvoiceDisputeStatus string

const (
	// StripeInvoiceDisputeStatusInquiry is a question from the customer's
	// bank before a chargeback. No money has moved.
	StripeInvoiceDisputeStatusInquiry StripeInvoiceDisputeStatus = "Inquiry"
	// StripeInvoiceDisputeStatusOpen is a chargeback being decided.
	StripeInvoiceDisputeStatusOpen StripeInvoiceDisputeStatus = "Open"
	// StripeInvoiceDisputeStatusWon is a chargeback decided for us.
	StripeInvoiceDisputeStatusWon StripeInvoiceDisputeStatus = "Won"
	// StripeInvoiceDisputeStatusLost is a chargeback decided for the
	// customer.
	StripeInvoiceDisputeStatusLost StripeInvoiceDisputeStatus = "Lost"
)

// StripeInvoiceDispute is a dispute, or an inquiry that may become one,
// against one of the invoice's payments.
type StripeInvoiceDispute struct {
	// ID is Stripe's dispute ID.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ID string `json:"id"`

	// Status is Inquiry, Open, Won or Lost. An inquiry closed without a
	// chargeback stays Inquiry, with closedAt set.
	//
	// +kubebuilder:validation:Required
	Status StripeInvoiceDisputeStatus `json:"status"`

	// Amount is what's disputed.
	//
	// +kubebuilder:validation:Required
	Amount string `json:"amount"`

	// OpenedAt is when Stripe created the dispute.
	//
	// +kubebuilder:validation:Required
	OpenedAt metav1.Time `json:"openedAt"`

	// ClosedAt is when the dispute was won or lost, or the inquiry closed.
	// Stripe gives no such time: for a dispute that's won it's when the
	// funds came back, and otherwise when this controller first read it
	// closed, which Stripe's event makes moments after.
	//
	// +kubebuilder:validation:Optional
	ClosedAt *metav1.Time `json:"closedAt,omitempty"`

	// PaymentID is the id, in payments, of the disputed payment.
	//
	// +kubebuilder:validation:Optional
	PaymentID string `json:"paymentId,omitempty"`

	// Reason is the bank's reason, in Stripe's own words, such as
	// "fraudulent" or "product_not_received".
	//
	// +kubebuilder:validation:Optional
	Reason string `json:"reason,omitempty"`
}

// StripeInvoiceTax is one tax Stripe Tax reports on an invoice.
type StripeInvoiceTax struct {
	// Name is the tax rate's display name, such as "Sales Tax" or "VAT".
	//
	// +kubebuilder:validation:Optional
	Name string `json:"name,omitempty"`

	// Jurisdiction is where the tax is charged, as the invoice shows it,
	// such as "California".
	//
	// +kubebuilder:validation:Optional
	Jurisdiction string `json:"jurisdiction,omitempty"`

	// Country is the jurisdiction's ISO 3166-1 alpha-2 country code.
	//
	// +kubebuilder:validation:Optional
	Country string `json:"country,omitempty"`

	// State is the jurisdiction's ISO 3166-2 subdivision code, without the
	// country, such as "CA".
	//
	// +kubebuilder:validation:Optional
	State string `json:"state,omitempty"`

	// Rate is the percentage Stripe applied, as a decimal string (e.g.
	// "8.25"): "0" for a tax that wasn't charged. Unset when the tax isn't
	// a percentage.
	//
	// +kubebuilder:validation:Optional
	Rate string `json:"rate,omitempty"`

	// TaxableAmount is what the rate was applied to.
	//
	// +kubebuilder:validation:Optional
	TaxableAmount string `json:"taxableAmount,omitempty"`

	// Amount is the tax.
	//
	// +kubebuilder:validation:Required
	Amount string `json:"amount"`

	// TaxabilityReason is Stripe's reason for the amount, in Stripe's own
	// words, such as "standard_rated", "reverse_charge", "not_collecting"
	// or "customer_exempt".
	//
	// +kubebuilder:validation:Optional
	TaxabilityReason string `json:"taxabilityReason,omitempty"`
}

// StripeInvoice is the Schema for the stripeinvoices API.
//
// A StripeInvoice is an invoice for Stripe to work out, as lines with a
// Product, quantity, unit price, service period and tax. It previews
// (Stripe's own preview with nothing created, or a draft that staff open in
// the Stripe dashboard and that's deleted after a day) or writes a real
// invoice: a draft kept in step with the lines, finalized on request, whose
// payment Stripe's events keep current. Previews and invoices share the same
// lines, so a preview can't drift from what's billed.
//
// Other controllers create StripeInvoices, in the billing account's
// namespace; staff don't. See docs/architecture/invoicing.md.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="BillingAccount",type=string,JSONPath=`.spec.billingAccountRef.name`
// +kubebuilder:printcolumn:name="Purpose",type=string,JSONPath=`.spec.purpose`
// +kubebuilder:printcolumn:name="Number",type=string,JSONPath=`.status.number`
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.status.state`
// +kubebuilder:printcolumn:name="Total",type=string,JSONPath=`.status.total`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type StripeInvoice struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StripeInvoiceSpec   `json:"spec,omitempty"`
	Status StripeInvoiceStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// StripeInvoiceList contains a list of StripeInvoice.
type StripeInvoiceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StripeInvoice `json:"items"`
}

func init() {
	SchemeBuilder.Register(&StripeInvoice{}, &StripeInvoiceList{})
}
