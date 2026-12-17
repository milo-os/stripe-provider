// SPDX-License-Identifier: AGPL-3.0-only

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// StripeTaxLocationConditionReady says whether Stripe has the address.
const StripeTaxLocationConditionReady = "Ready"

// StripeTaxLocationSpec is the address charges at a Location are taxed at.
type StripeTaxLocationSpec struct {
	// Address is the street address of the facility behind the Location.
	// It's internal: it's sent to Stripe to work out tax, and never printed
	// on an invoice. Changing it taxes invoices from then on at the new
	// address.
	//
	// +kubebuilder:validation:Required
	Address StripeTaxLocationAddress `json:"address"`
}

// StripeTaxLocationAddress is a street address. Local tax rates depend on
// all of it.
//
// +kubebuilder:validation:XValidation:rule="!(self.country in ['US', 'CA']) || (has(self.state) && has(self.postalCode))",message="an address in the US or Canada needs a state or province, and a postal code"
type StripeTaxLocationAddress struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	Line1 string `json:"line1"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=200
	Line2 string `json:"line2,omitempty"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	City string `json:"city"`

	// State is the state or province, as its two-letter code in the US and
	// Canada (e.g. "TX").
	//
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=100
	State string `json:"state,omitempty"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=20
	PostalCode string `json:"postalCode,omitempty"`

	// Country is the two-letter ISO 3166-1 code (e.g. "US").
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[A-Z]{2}$`
	Country string `json:"country"`
}

// StripeTaxLocationStatus is the Stripe tax location made from the address.
type StripeTaxLocationStatus struct {
	// TaxLocationID is the Stripe tax location for the address. Products
	// taxed here name it as their performance location.
	//
	// +kubebuilder:validation:Optional
	TaxLocationID string `json:"taxLocationId,omitempty"`

	// Address is the one taxLocationId was made from. Stripe can't change
	// or delete a tax location, so another address makes another.
	//
	// +kubebuilder:validation:Optional
	Address *StripeTaxLocationAddress `json:"address,omitempty"`

	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// +kubebuilder:validation:Optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// StripeTaxLocation is the Schema for the stripetaxlocations API.
//
// StripeTaxLocation holds the address that charges taxed at their facility
// are taxed at, for one Milo Location, whose name it has. It lives in the
// ServicePricings' namespace. Operators write it: the address decides the
// tax, so it's declared with the platform's configuration and reviewed.
// Customers can't read it.
//
// A charge whose ServicePricing has tax.location Facility isn't invoiced
// until its Location has one.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Tax location",type=string,JSONPath=`.status.taxLocationId`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type StripeTaxLocation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   StripeTaxLocationSpec   `json:"spec,omitempty"`
	Status StripeTaxLocationStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// StripeTaxLocationList contains a list of StripeTaxLocation.
type StripeTaxLocationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StripeTaxLocation `json:"items"`
}

func init() {
	SchemeBuilder.Register(&StripeTaxLocation{}, &StripeTaxLocationList{})
}
