// SPDX-License-Identifier: AGPL-3.0-only

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// StripeCustomerConditionReady is True once the Stripe customer exists
	// and status.stripeCustomerId names it.
	StripeCustomerConditionReady = "Ready"

	// StripeCustomerConditionTaxIDsApplied reports whether Stripe accepted
	// the billing account's tax IDs. A rejected tax ID does not stop the
	// customer from being Ready.
	StripeCustomerConditionTaxIDsApplied = "TaxIDsApplied"

	// StripeCustomerConditionInvoicePrefixSet is True once the Stripe
	// customer's invoice_prefix has been set to status.customerNumber, so
	// invoices may carry the number. Once True it stays True.
	StripeCustomerConditionInvoicePrefixSet = "InvoicePrefixSet"
)

// StripeCustomerSpec defines the desired state of a StripeCustomer.
//
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type StripeCustomerSpec struct {
	// BillingAccountRef names the billing.miloapis.com BillingAccount in
	// the same namespace that this Stripe customer pays for.
	//
	// +kubebuilder:validation:Required
	BillingAccountRef BillingAccountLocalRef `json:"billingAccountRef"`
}

// BillingAccountLocalRef is an in-namespace reference to a billing
// BillingAccount.
type BillingAccountLocalRef struct {
	// Name is the name of the BillingAccount.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// StripeCustomerStatus defines the observed state of a StripeCustomer.
type StripeCustomerStatus struct {
	// StripeCustomerID is the Stripe customer ID (`cus_…`) for the billing
	// account. Every StripePaymentMethod for the account uses this
	// customer, and invoicing providers bill it.
	//
	// +kubebuilder:validation:Optional
	StripeCustomerID string `json:"stripeCustomerId,omitempty"`

	// CustomerNumber is the account's customer number, the first half of
	// its invoice numbers. It's handed out just before the account's
	// first invoice is finalized, when the StripeProviderConfig has
	// spec.invoiceNumbers set.
	//
	// +kubebuilder:validation:Optional
	CustomerNumber int64 `json:"customerNumber,omitempty"`

	// Balance is the Stripe customer's balance, which Stripe carries onto
	// their next invoice, as a signed decimal string in the customer's
	// currency. It's signed as Stripe signs it: positive for what the
	// customer owes, negative for credit. Unset until it's been read.
	//
	// +kubebuilder:validation:Optional
	Balance string `json:"balance,omitempty"`

	// BalanceTransactions are the changes Stripe made to the balance, the
	// newest 100, oldest first.
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=100
	// +listType=map
	// +listMapKey=id
	BalanceTransactions []StripeCustomerBalanceTransaction `json:"balanceTransactions,omitempty"`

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

// StripeCustomerBalanceTransaction is one change to a Stripe customer's
// balance.
type StripeCustomerBalanceTransaction struct {
	// ID is Stripe's customer balance transaction ID.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ID string `json:"id"`

	// Type is Stripe's type for the change, in Stripe's own words, such
	// as "adjustment", "applied_to_invoice", "credit_note",
	// "invoice_overpaid" or "invoice_too_small".
	//
	// +kubebuilder:validation:Required
	Type string `json:"type"`

	// Amount is the change, as a signed decimal string: negative for
	// credit given to the customer, positive for a debit.
	//
	// +kubebuilder:validation:Required
	Amount string `json:"amount"`

	// Time is when the change was made.
	//
	// +kubebuilder:validation:Required
	Time metav1.Time `json:"time"`

	// Description is the note staff or Stripe gave the change.
	//
	// +kubebuilder:validation:Optional
	Description string `json:"description,omitempty"`

	// Invoice is the Stripe invoice the change belongs to, if any.
	//
	// +kubebuilder:validation:Optional
	Invoice string `json:"invoice,omitempty"`

	// CreditNote is the Stripe credit note that was credited to the balance,
	// on a "credit_note" change. It's on its invoice too, when the invoice
	// has a StripeInvoice.
	//
	// +kubebuilder:validation:Optional
	CreditNote string `json:"creditNote,omitempty"`

	// AccountCredit is true for a change stripe-provider made to put account
	// credit on the balance for an invoice to use, or to take it back. It's
	// counted in that invoice's creditsApplied.
	//
	// +kubebuilder:validation:Optional
	AccountCredit bool `json:"accountCredit,omitempty"`
}

// StripeCustomer is the Schema for the stripecustomers API.
//
// StripeCustomer publishes the Stripe customer for a billing
// BillingAccount, independent of any payment method. The stripe-provider
// creates one, named after the BillingAccount and owned by it, as soon
// as the account needs a Stripe customer: when a payment method is added
// or when the account is billed by invoice. Invoicing providers read
// status.stripeCustomerId from here, so an account with payment terms
// can be invoiced without ever adding a card.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="BillingAccount",type=string,JSONPath=`.spec.billingAccountRef.name`
// +kubebuilder:printcolumn:name="Customer",type=string,JSONPath=`.status.stripeCustomerId`
// +kubebuilder:printcolumn:name="Number",type=integer,JSONPath=`.status.customerNumber`,priority=1
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type StripeCustomer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StripeCustomerSpec   `json:"spec,omitempty"`
	Status StripeCustomerStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// StripeCustomerList contains a list of StripeCustomer.
type StripeCustomerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StripeCustomer `json:"items"`
}

func init() {
	SchemeBuilder.Register(&StripeCustomer{}, &StripeCustomerList{})
}
