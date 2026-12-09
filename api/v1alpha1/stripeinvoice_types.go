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

// StripeInvoiceSourceSystem names the system that made an invoice.
//
// +kubebuilder:validation:Enum=OpenMeter
type StripeInvoiceSourceSystem string

// StripeInvoiceSourceOpenMeter is an invoice OpenMeter assembled. Its ID is
// written to the Stripe invoice's "om_invoice_id" metadata.
const StripeInvoiceSourceOpenMeter StripeInvoiceSourceSystem = "OpenMeter"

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

	// Quantity is how many are charged, as a positive decimal string.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^([1-9][0-9]*(\.[0-9]+)?|0\.[0-9]*[1-9][0-9]*)$`
	Quantity string `json:"quantity"`

	// UnitAmount is the price of one, before discounts, as a decimal
	// string in the currency (e.g. "300.00").
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^(0|[1-9][0-9]*)(\.[0-9]+)?$`
	UnitAmount string `json:"unitAmount"`

	// Amount is what the line should come to before discounts: what the
	// source charged. Stripe's amount is checked against it.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^(0|[1-9][0-9]*)(\.[0-9]+)?$`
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
