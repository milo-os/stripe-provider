// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeTaxLocations records the addresses Stripe is given, each with its own ID.
type fakeTaxLocations struct {
	made []stripeinternal.TaxLocationDetails
	err  error
}

func (f *fakeTaxLocations) CreateTaxLocation(_ context.Context, d stripeinternal.TaxLocationDetails) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.made = append(f.made, d)
	return "taxloc_" + d.City, nil
}

var _ = Describe("Tax at the facility", func() {
	const ns = "tax-locations"
	var (
		stripe   *fakeTaxLocations
		products *fakeProductEnsurer
	)

	BeforeEach(func() {
		err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
		stripe, products = &fakeTaxLocations{}, &fakeProductEnsurer{}
	})

	address := func(city string) stripev1alpha1.StripeTaxLocationAddress {
		return stripev1alpha1.StripeTaxLocationAddress{Line1: "1 Main St", City: city, State: "TX", PostalCode: "75001", Country: "US"}
	}
	syncLocation := func(name string) (*stripev1alpha1.StripeTaxLocation, error) {
		key := types.NamespacedName{Namespace: ns, Name: name}
		r := &StripeTaxLocationReconciler{Client: k8sClient, stripeClientFactory: func() stripeTaxLocationCreator { return stripe }}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		var loc stripev1alpha1.StripeTaxLocation
		Expect(k8sClient.Get(ctx, key, &loc)).To(Succeed())
		return &loc, err
	}
	syncProduct := func(name string) *stripev1alpha1.StripeProduct {
		key := types.NamespacedName{Namespace: ns, Name: name}
		r := &StripeProductReconciler{Client: k8sClient, stripeClientFactory: func() stripeProductEnsurer { return products }}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		var product stripev1alpha1.StripeProduct
		Expect(k8sClient.Get(ctx, key, &product)).To(Succeed())
		return &product
	}
	rack := func(name, sku string, at billingv1alpha1.TaxLocation, locations ...string) *billingv1alpha1.ServicePricing {
		sp := &billingv1alpha1.ServicePricing{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: billingv1alpha1.ServicePricingSpec{
				ChargeType: billingv1alpha1.ChargeTypeRecurring, Currency: "USD", Amount: "1000",
				Interval: billingv1alpha1.ChargeIntervalMonthly, SKU: sku, DisplayName: "Colocation Rack",
				Tax: &billingv1alpha1.PricingTax{Code: "txcd_20030000", Location: at},
			},
		}
		for _, l := range locations {
			sp.Spec.Locations = append(sp.Spec.Locations, billingv1alpha1.PricingLocation{Name: l})
		}
		Expect(k8sClient.Create(ctx, sp)).To(Succeed())
		r := &ServicePricingProductReconciler{Client: k8sClient}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(sp)})
		Expect(err).NotTo(HaveOccurred())
		return sp
	}

	It("gives Stripe an address once, and again when it changes", func() {
		Expect(k8sClient.Create(ctx, &stripev1alpha1.StripeTaxLocation{
			ObjectMeta: metav1.ObjectMeta{Name: "moves", Namespace: ns},
			Spec:       stripev1alpha1.StripeTaxLocationSpec{Address: address("Dallas")},
		})).To(Succeed())
		loc, err := syncLocation("moves")
		Expect(err).NotTo(HaveOccurred())
		Expect(loc.Status.TaxLocationID).To(Equal("taxloc_Dallas"))
		Expect(stripe.made[0].Description).To(Equal("moves"))
		_, err = syncLocation("moves")
		Expect(err).NotTo(HaveOccurred())
		Expect(stripe.made).To(HaveLen(1))

		loc.Spec.Address = address("Plano")
		Expect(k8sClient.Update(ctx, loc)).To(Succeed())
		Expect(taxLocationReady(loc)).To(BeFalse(), "the old address isn't used meanwhile")
		loc, err = syncLocation("moves")
		Expect(err).NotTo(HaveOccurred())
		Expect(loc.Status.TaxLocationID).To(Equal("taxloc_Plano"))
		Expect(stripe.made[1].IdempotencyKey).NotTo(Equal(stripe.made[0].IdempotencyKey))
	})

	It("says when Stripe refuses an address", func() {
		Expect(k8sClient.Create(ctx, &stripev1alpha1.StripeTaxLocation{
			ObjectMeta: metav1.ObjectMeta{Name: "refused", Namespace: ns},
			Spec:       stripev1alpha1.StripeTaxLocationSpec{Address: address("Nowhere")},
		})).To(Succeed())
		stripe.err = errors.New("no such address")
		loc, err := syncLocation("refused")
		Expect(err).To(HaveOccurred())
		cond := apimeta.FindStatusCondition(loc.Status.Conditions, stripev1alpha1.StripeTaxLocationConditionReady)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Message).To(ContainSubstring("no such address"))
	})

	It("needs all of a US address", func() {
		bad := address("Dallas")
		bad.PostalCode = ""
		err := k8sClient.Create(ctx, &stripev1alpha1.StripeTaxLocation{
			ObjectMeta: metav1.ObjectMeta{Name: "partial", Namespace: ns}, Spec: stripev1alpha1.StripeTaxLocationSpec{Address: bad}})
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
	})

	It("makes a Product for each place, once it has an address to tax it at", func() {
		sp := rack("rack-v2", "COLO-RACK", billingv1alpha1.TaxLocationFacility, "dal-1", "chi-1")
		dallas := stripeProductNameAt(sp, "dal-1")
		Expect(dallas).NotTo(Equal(stripeProductNameAt(sp, "chi-1")))

		product := syncProduct(dallas)
		Expect(products.calls).To(BeEmpty(), "it would be taxed at the customer's address")
		cond := apimeta.FindStatusCondition(product.Status.Conditions, stripev1alpha1.StripeProductConditionReady)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Message).To(ContainSubstring("Location dal-1 has no StripeTaxLocation"))
		Expect(productNotReady(product)).To(ContainSubstring("no StripeTaxLocation"))

		Expect(k8sClient.Create(ctx, &stripev1alpha1.StripeTaxLocation{
			ObjectMeta: metav1.ObjectMeta{Name: "dal-1", Namespace: ns},
			Spec:       stripev1alpha1.StripeTaxLocationSpec{Address: address("Dallas")},
		})).To(Succeed())
		_, err := syncLocation("dal-1")
		Expect(err).NotTo(HaveOccurred())
		product = syncProduct(dallas)
		Expect(apimeta.IsStatusConditionTrue(product.Status.Conditions, stripev1alpha1.StripeProductConditionReady)).To(BeTrue())
		sent := products.last()
		Expect(sent.TaxLocationID).To(Equal("taxloc_Dallas"))
		Expect(sent.TaxCode).To(Equal("txcd_20030000"))
		Expect(sent.Name).To(Equal("Colocation Rack · dal-1"))
		Expect(sent.Metadata).To(HaveKeyWithValue("datum_location", "dal-1"))
		Expect(product.Status.TaxLocationID).To(Equal("taxloc_Dallas"))

		r := &StripeProductReconciler{Client: k8sClient}
		Expect(r.productsAt(ctx, &stripev1alpha1.StripeTaxLocation{ObjectMeta: metav1.ObjectMeta{Name: "dal-1", Namespace: ns}})).
			To(ConsistOf(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: dallas}}))
	})

	It("keeps an older version taxed at the customer's address apart", func() {
		v1 := rack("power-v1", "PWR-COMMIT", "")
		v2 := rack("power-v2", "PWR-COMMIT", billingv1alpha1.TaxLocationFacility, "dal-1")
		product := syncProduct(stripeProductName(v1))
		Expect(products.last().TaxLocationID).To(BeEmpty())
		Expect(product.Status.Pricings).To(Equal([]string{"power-v1"}))
		Expect(stripeProductNameAt(v2, "dal-1")).NotTo(Equal(product.Name))
	})
})
