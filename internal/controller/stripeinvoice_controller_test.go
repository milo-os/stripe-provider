// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeInvoicer stands in for Stripe's invoice calls.
type fakeInvoicer struct {
	mu        sync.Mutex
	previews  []stripeinternal.InvoiceDraft
	drafts    []stripeinternal.InvoiceDraft
	finalized []string
	deleted   []string
	result    stripeinternal.InvoiceResult
	// stored is the invoice as Stripe has it, for RetrieveInvoice; nil is
	// one Stripe doesn't have.
	stored *stripeinternal.InvoiceResult
	err    error
	delErr error

	// prefixes is each customer's invoice_prefix in Stripe; taken holds
	// prefixes Stripe refuses; prefixSets records each prefix written, as
	// "customer=prefix"; prefixErr fails reading a prefix.
	prefixes   map[string]string
	taken      map[string]bool
	prefixSets []string
	prefixErr  error

	// balance is the customer's balance, and given what it was given for
	// each StripeInvoice. recalculated is how much tax changes by when a
	// draft is worked out again, and beforeFinalize runs as one is
	// finalized.
	balance        int64
	given          map[string]int64
	recalculated   int64
	beforeFinalize func()
	creditErr      error
	finalizeErr    error
}

func (f *fakeInvoicer) RecalculateInvoice(_ context.Context, _ string) (*stripeinternal.InvoiceResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stored == nil {
		return nil, errors.Join(stripeinternal.ErrInvoiceMissing)
	}
	if f.recalculated != 0 && f.stored.Status == "draft" {
		f.result = read(f.result)
		f.result.Lines[0].Tax += f.recalculated
		f.result.Tax += f.recalculated
		f.result.Total += f.recalculated
		f.result.AmountDue += f.recalculated
		f.recalculated = 0
		stored := read(f.result)
		stored.ID, stored.Status = f.stored.ID, f.stored.Status
		f.stored = &stored
	}
	res := read(*f.stored)
	if res.Status == "draft" {
		res.StartingBalance = f.balance
	}
	return &res, nil
}

func (f *fakeInvoicer) InvoiceCreditGiven(_ context.Context, credit stripeinternal.InvoiceCredit) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.given[credit.For], f.creditErr
}

func (f *fakeInvoicer) SetInvoiceCredit(_ context.Context, credit stripeinternal.InvoiceCredit, amount int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.creditErr != nil {
		return f.creditErr
	}
	if f.given == nil {
		f.given = map[string]int64{}
	}
	f.balance -= amount - f.given[credit.For]
	f.given[credit.For] = amount
	return nil
}

// applyBalance takes the customer's balance off an invoice as Stripe does
// when it's finalized.
func (f *fakeInvoicer) applyBalance(res *stripeinternal.InvoiceResult) {
	res.StartingBalance = f.balance
	res.AmountDue = max(res.Total+f.balance, 0)
	f.balance = min(res.Total+f.balance, 0)
	res.EndingBalance = f.balance
	if res.AmountDue == 0 {
		res.Status = "paid"
	}
}

// void voids the invoice, which gives back the balance it used.
func (f *fakeInvoicer) void() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.balance -= f.stored.EndingBalance - f.stored.StartingBalance
	f.stored.Status = "void"
}

// written is res as the client returns an invoice it just wrote or
// previewed from d: each line says which tax code it was written with.
func written(res stripeinternal.InvoiceResult, d stripeinternal.InvoiceDraft) stripeinternal.InvoiceResult {
	codes := map[string]string{}
	for _, l := range d.Lines {
		codes[l.Key] = l.TaxCode
		if l.TaxCode == "" {
			codes[l.Key] = l.ProductTaxCode
		}
	}
	res.Lines = append([]stripeinternal.LineResult(nil), res.Lines...)
	for i := range res.Lines {
		res.Lines[i].TaxCode = codes[res.Lines[i].Key]
	}
	res.TaxCodesKnown = true
	return res
}

// read is res as the client returns an invoice it only read: Stripe
// doesn't say which tax code a line was written with.
func read(res stripeinternal.InvoiceResult) stripeinternal.InvoiceResult {
	res.Lines = append([]stripeinternal.LineResult(nil), res.Lines...)
	for i := range res.Lines {
		res.Lines[i].TaxCode = ""
	}
	res.TaxCodesKnown = false
	return res
}

func (f *fakeInvoicer) CustomerInvoicePrefix(_ context.Context, customerID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prefixErr != nil {
		return "", f.prefixErr
	}
	if p, ok := f.prefixes[customerID]; ok {
		return p, nil
	}
	return "RANDOM01", nil
}

func (f *fakeInvoicer) SetCustomerInvoicePrefix(_ context.Context, customerID, prefix string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.taken[prefix] {
		return fmt.Errorf("%w: %s", stripeinternal.ErrInvoicePrefixTaken, prefix)
	}
	f.prefixSets = append(f.prefixSets, customerID+"="+prefix)
	if f.prefixes == nil {
		f.prefixes = map[string]string{}
	}
	f.prefixes[customerID] = prefix
	return nil
}

func (f *fakeInvoicer) FinalizeInvoice(_ context.Context, id string) (*stripeinternal.InvoiceResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.finalized = append(f.finalized, id)
	if err := cmp.Or(f.err, f.finalizeErr); err != nil {
		return nil, err
	}
	if f.beforeFinalize != nil {
		f.beforeFinalize()
	}
	res := read(f.result)
	res.ID, res.Status, res.Number = id, "open", "DATUM-0042"
	if f.balance != 0 {
		f.applyBalance(&res)
	}
	res.HostedInvoiceURL = "https://invoice.stripe.com/i/" + id
	res.FinalizedAt = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	// As Stripe does, a sent invoice is due its draft's days after it's
	// finalized; a charged one has no due date.
	if n := len(f.drafts); n > 0 && f.drafts[n-1].CollectionMethod == stripeinternal.CollectionSendInvoice {
		res.DueDate = res.FinalizedAt.AddDate(0, 0, int(f.drafts[n-1].DaysUntilDue))
	}
	res.AmountRemaining = res.AmountDue
	f.stored = &res
	return &res, nil
}

func (f *fakeInvoicer) RetrieveInvoice(_ context.Context, id string) (*stripeinternal.InvoiceResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stored == nil {
		return nil, errors.Join(stripeinternal.ErrInvoiceMissing)
	}
	res := read(*f.stored)
	return &res, nil
}

func (f *fakeInvoicer) PreviewInvoice(_ context.Context, d stripeinternal.InvoiceDraft) (*stripeinternal.InvoiceResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.previews = append(f.previews, d)
	if f.err != nil {
		return nil, f.err
	}
	res := written(f.result, d)
	return &res, nil
}

func (f *fakeInvoicer) EnsureDraftInvoice(_ context.Context, _ string, d stripeinternal.InvoiceDraft) (*stripeinternal.InvoiceResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drafts = append(f.drafts, d)
	if f.err != nil {
		return &stripeinternal.InvoiceResult{ID: "in_partial"}, f.err
	}
	res := written(f.result, d)
	res.ID, res.Status = "in_draft", "draft"
	f.stored = &res
	return &res, nil
}

func (f *fakeInvoicer) DeleteDraftInvoice(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	return f.delErr
}

func (f *fakeInvoicer) DashboardInvoiceURL(id string) string {
	return "https://dashboard.stripe.com/test/invoices/" + id
}

var _ = Describe("StripeInvoice", func() {
	const ns = "stripe-invoices"
	const pricingNS = "stripe-invoices-pricing"
	var (
		stripe *fakeInvoicer
		now    time.Time
	)

	reconciler := func() *StripeInvoiceReconciler {
		return &StripeInvoiceReconciler{
			Client:              k8sClient,
			Now:                 func() time.Time { return now },
			stripeClientFactory: func() stripeInvoicer { return stripe },
		}
	}
	reconcileInvoice := func(inv *stripev1alpha1.StripeInvoice) (reconcile.Result, error) {
		return reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(inv)})
	}
	get := func(inv *stripev1alpha1.StripeInvoice) *stripev1alpha1.StripeInvoice {
		out := &stripev1alpha1.StripeInvoice{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(inv), out)).To(Succeed())
		return out
	}

	// readyCustomer and readyProduct give the account a Stripe customer and
	// the pricing a ready Stripe Product, as stripe-provider would.
	readyCustomer := func(account string) {
		sc := &stripev1alpha1.StripeCustomer{
			ObjectMeta: metav1.ObjectMeta{Name: account, Namespace: ns},
			Spec:       stripev1alpha1.StripeCustomerSpec{BillingAccountRef: stripev1alpha1.BillingAccountLocalRef{Name: account}},
		}
		Expect(k8sClient.Create(ctx, sc)).To(Succeed())
		sc.Status.StripeCustomerID = "cus_" + account
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
	}
	readyProduct := func(pricing string) {
		sp := &billingv1alpha1.ServicePricing{
			ObjectMeta: metav1.ObjectMeta{Name: pricing, Namespace: pricingNS},
			Spec: billingv1alpha1.ServicePricingSpec{
				ChargeType: billingv1alpha1.ChargeTypeRecurring, Currency: "USD", Amount: "330.00",
				Interval: billingv1alpha1.ChargeIntervalMonthly,
			},
		}
		Expect(k8sClient.Create(ctx, sp)).To(Succeed())
		product := &stripev1alpha1.StripeProduct{
			ObjectMeta: metav1.ObjectMeta{Name: stripeProductName(sp), Namespace: pricingNS},
			Spec:       stripev1alpha1.StripeProductSpec{PricingRef: &stripev1alpha1.ServicePricingLocalRef{Name: pricing}},
		}
		Expect(k8sClient.Create(ctx, product)).To(Succeed())
		product.Status.ProductID = "datum_" + pricing
		apimeta.SetStatusCondition(&product.Status.Conditions, metav1.Condition{
			Type: stripev1alpha1.StripeProductConditionReady, Status: metav1.ConditionTrue, Reason: "Synced",
		})
		Expect(k8sClient.Status().Update(ctx, product)).To(Succeed())
	}

	invoice := func(name, account, pricing string, purpose stripev1alpha1.StripeInvoicePurpose) *stripev1alpha1.StripeInvoice {
		start := metav1.NewTime(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
		end := metav1.NewTime(time.Date(2027, 1, 14, 23, 59, 59, 0, time.UTC))
		return &stripev1alpha1.StripeInvoice{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: stripev1alpha1.StripeInvoiceSpec{
				BillingAccountRef: stripev1alpha1.BillingAccountLocalRef{Name: account},
				Purpose:           purpose,
				Lines: []stripev1alpha1.StripeInvoiceLine{{
					Key: "rack", Description: "Rack space",
					ServicePricingRef: stripev1alpha1.ServicePricingRef{Namespace: pricingNS, Name: pricing},
					Quantity:          "1.5", UnitAmount: "330.00", Amount: "495.00",
					Period:          stripev1alpha1.StripeInvoiceLinePeriod{Start: start, End: end},
					Tax:             &stripev1alpha1.StripeInvoiceLineTax{Taxable: ptr.To(false)},
					DiscountPercent: "10",
					Note:            "Install delayed a week",
				}},
			},
		}
	}

	BeforeEach(func() {
		for _, n := range []string{ns, pricingNS} {
			err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: n}})
			if err != nil && !apierrors.IsAlreadyExists(err) {
				Expect(err).NotTo(HaveOccurred())
			}
		}
		stripe = &fakeInvoicer{result: stripeinternal.InvoiceResult{
			ID: "upcoming_in_1", Subtotal: 49500, Discount: 4950, Tax: 0, Total: 44550,
			StartingBalance: 23, AmountDue: 44573,
			Lines: []stripeinternal.LineResult{{Key: "rack", Amount: 49500, Discount: 4950}},
		}}
		now = time.Now()
	})

	It("previews through Stripe and records its amounts", func() {
		readyCustomer("acme")
		readyProduct("rack-v1")
		inv := invoice("preview", "acme", "rack-v1", stripev1alpha1.StripeInvoicePurposePreview)
		Expect(k8sClient.Create(ctx, inv)).To(Succeed())

		res, err := reconcileInvoice(inv)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically("~", previewLifetime, time.Minute), "requeued for its expiry")

		Expect(stripe.previews).To(HaveLen(1))
		Expect(stripe.drafts).To(BeEmpty())
		sent := stripe.previews[0]
		Expect(sent.CustomerID).To(Equal("cus_acme"))
		Expect(sent.Lines).To(HaveLen(1))
		Expect(sent.Lines[0].ProductID).To(Equal("datum_rack-v1"))
		Expect(sent.Lines[0].TaxCode).To(Equal(stripeinternal.NontaxableTaxCode))
		Expect(sent.Lines[0].Quantity.String()).To(Equal("1.5"))
		Expect(sent.Lines[0].DiscountPercent.String()).To(Equal("10"))
		Expect(sent.Lines[0].Note).To(Equal("Install delayed a week"))

		got := get(inv)
		Expect(got.Status.Subtotal).To(Equal("495.00"))
		Expect(got.Status.Discount).To(Equal("49.50"))
		Expect(got.Status.Total).To(Equal("445.50"))
		Expect(got.Status.StartingBalance).To(Equal("0.23"), "an earlier invoice below Stripe's minimum")
		Expect(got.Status.AmountDue).To(Equal("445.73"))
		Expect(got.Status.InvoiceID).To(BeEmpty(), "a preview creates nothing")
		Expect(got.Status.Lines).To(ConsistOf(stripev1alpha1.StripeInvoiceLineStatus{
			Key: "rack", Amount: "495.00", Discount: "49.50", Tax: "0.00",
			TaxCode: stripeinternal.NontaxableTaxCode,
		}))
		Expect(got.Status.ExpiresAt).NotTo(BeNil())
		Expect(apimeta.IsStatusConditionTrue(got.Status.Conditions, stripev1alpha1.StripeInvoiceConditionReady)).To(BeTrue())
		Expect(apimeta.IsStatusConditionTrue(got.Status.Conditions, stripev1alpha1.StripeInvoiceConditionAmountsMatch)).To(BeTrue())

		// Done: a second pass doesn't ask Stripe again.
		_, err = reconcileInvoice(inv)
		Expect(err).NotTo(HaveOccurred())
		Expect(stripe.previews).To(HaveLen(1))
	})

	It("taxes a line where its facility is, or doesn't write it", func() {
		readyCustomer("racks-co")
		sp := &billingv1alpha1.ServicePricing{
			ObjectMeta: metav1.ObjectMeta{Name: "facility-rack-v1", Namespace: pricingNS},
			Spec: billingv1alpha1.ServicePricingSpec{
				ChargeType: billingv1alpha1.ChargeTypeRecurring, Currency: "USD", Amount: "330.00",
				Interval: billingv1alpha1.ChargeIntervalMonthly, SKU: "COLO-RACK",
				Tax:       &billingv1alpha1.PricingTax{Code: "txcd_20030000", Location: billingv1alpha1.TaxLocationFacility},
				Locations: []billingv1alpha1.PricingLocation{{Name: "dal-1"}},
			},
		}
		Expect(k8sClient.Create(ctx, sp)).To(Succeed())
		line := func(name, location, code, unit string) *stripev1alpha1.StripeInvoice {
			inv := invoice(name, "racks-co", sp.Name, stripev1alpha1.StripeInvoicePurposePreview)
			l := &inv.Spec.Lines[0]
			l.Location, l.DiscountPercent, l.Tax = location, "", &stripev1alpha1.StripeInvoiceLineTax{Code: code}
			l.Quantity, l.UnitAmount, l.Amount = "1", unit, unit
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			return get(inv)
		}
		waiting := func(inv *stripev1alpha1.StripeInvoice) string {
			c := apimeta.FindStatusCondition(inv.Status.Conditions, stripev1alpha1.StripeInvoiceConditionReady)
			Expect(c).NotTo(BeNil())
			Expect(c.Status).To(Equal(metav1.ConditionFalse))
			return c.Message
		}
		Expect(waiting(line("facility-no-place", "", "txcd_20030000", "330.00"))).To(ContainSubstring("isn't one it's sold at"))
		Expect(waiting(line("facility-no-product", "dal-1", "txcd_20030000", "330.00"))).To(ContainSubstring("has no StripeProduct yet"))
		Expect(stripe.previews).To(BeEmpty())

		product := &stripev1alpha1.StripeProduct{
			ObjectMeta: metav1.ObjectMeta{Name: stripeProductNameAt(sp, "dal-1"), Namespace: pricingNS},
			Spec:       stripev1alpha1.StripeProductSpec{SKU: "COLO-RACK", Location: "dal-1"},
		}
		Expect(k8sClient.Create(ctx, product)).To(Succeed())
		product.Status.ProductID, product.Status.TaxCode = "datum_rack_dal", "txcd_20030000"
		apimeta.SetStatusCondition(&product.Status.Conditions, metav1.Condition{
			Type: stripev1alpha1.StripeProductConditionReady, Status: metav1.ConditionTrue, Reason: "Synced",
		})
		Expect(k8sClient.Status().Update(ctx, product)).To(Succeed())

		line("facility-there", "dal-1", "txcd_20030000", "330.00")
		Expect(stripe.previews).To(HaveLen(1))
		sent := stripe.previews[0].Lines[0]
		Expect(sent.ProductID).To(Equal("datum_rack_dal"))
		Expect(sent.TaxCode).To(Equal(sent.ProductTaxCode), "or it'd be written without its Product")
		Expect(sent.Metadata).To(HaveKeyWithValue("location", "dal-1"))

		Expect(waiting(line("facility-own-code", "dal-1", "txcd_10000000", "330.00"))).To(ContainSubstring("isn't its product's"))

		// A credit can't name its Product, so it can't give back tax there.
		line("facility-credit", "dal-1", "txcd_20030000", "-330.00")
		Expect(stripe.previews).To(HaveLen(2))
		Expect(stripe.previews[1].Lines[0].TaxCode).To(Equal(stripeinternal.NontaxableTaxCode))
		Expect(stripe.previews[1].Lines[0].Metadata).To(HaveKeyWithValue("facility_credit", "untaxed"))
	})

	It("keeps the pricing's SKU in the line's metadata, not its description", func() {
		readyCustomer("cyberdyne")
		sp := &billingv1alpha1.ServicePricing{
			ObjectMeta: metav1.ObjectMeta{Name: "cabling-v1", Namespace: pricingNS},
			Spec: billingv1alpha1.ServicePricingSpec{
				ChargeType: billingv1alpha1.ChargeTypeRecurring, Currency: "USD", Amount: "330.00",
				Interval: billingv1alpha1.ChargeIntervalMonthly, SKU: "DC-CAB-01",
			},
		}
		Expect(k8sClient.Create(ctx, sp)).To(Succeed())
		product := &stripev1alpha1.StripeProduct{
			ObjectMeta: metav1.ObjectMeta{Name: stripeProductName(sp), Namespace: pricingNS},
			Spec:       stripev1alpha1.StripeProductSpec{SKU: "DC-CAB-01"},
		}
		Expect(k8sClient.Create(ctx, product)).To(Succeed())
		product.Status.ProductID = "datum_cabling"
		apimeta.SetStatusCondition(&product.Status.Conditions, metav1.Condition{
			Type: stripev1alpha1.StripeProductConditionReady, Status: metav1.ConditionTrue, Reason: "Synced",
		})
		Expect(k8sClient.Status().Update(ctx, product)).To(Succeed())

		inv := invoice("with-sku", "cyberdyne", "cabling-v1", stripev1alpha1.StripeInvoicePurposePreview)
		inv.Spec.Lines[0].Metadata = map[string]string{"billing_entitlement": "cyberdyne"}
		Expect(k8sClient.Create(ctx, inv)).To(Succeed())
		_, err := reconcileInvoice(inv)
		Expect(err).NotTo(HaveOccurred())

		line := stripe.previews[0].Lines[0]
		Expect(line.Description).To(Equal("Rack space"))
		Expect(line.Metadata).To(Equal(map[string]string{"sku": "DC-CAB-01", "billing_entitlement": "cyberdyne"}))
	})

	It("reports a line Stripe doesn't come to", func() {
		readyCustomer("globex")
		readyProduct("rack-v2")
		stripe.result.Lines[0].Amount = 49499
		inv := invoice("mismatch", "globex", "rack-v2", stripev1alpha1.StripeInvoicePurposePreview)
		Expect(k8sClient.Create(ctx, inv)).To(Succeed())
		_, err := reconcileInvoice(inv)
		Expect(err).NotTo(HaveOccurred())

		cond := apimeta.FindStatusCondition(get(inv).Status.Conditions, stripev1alpha1.StripeInvoiceConditionAmountsMatch)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Message).To(ContainSubstring("494.99"))
	})

	It("waits for the account's Stripe customer and the line's Product", func() {
		inv := invoice("waiting", "initech", "rack-missing", stripev1alpha1.StripeInvoicePurposePreview)
		Expect(k8sClient.Create(ctx, inv)).To(Succeed())

		res, err := reconcileInvoice(inv)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(stripeInvoiceWaitRequeue))
		Expect(apimeta.FindStatusCondition(get(inv).Status.Conditions, stripev1alpha1.StripeInvoiceConditionReady).Reason).
			To(Equal("WaitingForCustomer"))

		readyCustomer("initech")
		_, err = reconcileInvoice(inv)
		Expect(err).NotTo(HaveOccurred())
		Expect(apimeta.FindStatusCondition(get(inv).Status.Conditions, stripev1alpha1.StripeInvoiceConditionReady).Reason).
			To(Equal("WaitingForProduct"))
		Expect(stripe.previews).To(BeEmpty())
	})

	It("makes a draft for the dashboard, and deletes it with the StripeInvoice", func() {
		readyCustomer("hooli")
		readyProduct("rack-v3")
		inv := invoice("draft", "hooli", "rack-v3", stripev1alpha1.StripeInvoicePurposePreviewDraft)
		Expect(k8sClient.Create(ctx, inv)).To(Succeed())

		res, err := reconcileInvoice(inv)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically("~", previewDraftLifetime, time.Minute))
		Expect(stripe.drafts).To(HaveLen(1))
		Expect(stripe.drafts[0].Metadata).To(HaveKeyWithValue(stripeinternal.MetadataPurpose, "PreviewDraft"))
		Expect(stripe.drafts[0].Description).To(ContainSubstring("Don't send"))

		got := get(inv)
		Expect(got.Status.InvoiceID).To(Equal("in_draft"))
		Expect(got.Status.DashboardURL).To(Equal("https://dashboard.stripe.com/test/invoices/in_draft"))
		Expect(controllerutil.ContainsFinalizer(got, StripeInvoiceDraftFinalizer)).To(BeTrue())

		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		_, err = reconcileInvoice(inv)
		Expect(err).NotTo(HaveOccurred())
		Expect(stripe.deleted).To(Equal([]string{"in_draft"}))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(inv), &stripev1alpha1.StripeInvoice{}))).To(BeTrue())
	})

	It("lets a StripeInvoice go when its draft was finalized in Stripe", func() {
		readyCustomer("umbrella")
		readyProduct("rack-v4")
		inv := invoice("finalized", "umbrella", "rack-v4", stripev1alpha1.StripeInvoicePurposePreviewDraft)
		Expect(k8sClient.Create(ctx, inv)).To(Succeed())
		_, err := reconcileInvoice(inv)
		Expect(err).NotTo(HaveOccurred())

		stripe.delErr = errors.Join(stripeinternal.ErrInvoiceNotDraft)
		Expect(k8sClient.Delete(ctx, get(inv))).To(Succeed())
		_, err = reconcileInvoice(inv)
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(inv), &stripev1alpha1.StripeInvoice{}))).To(BeTrue())
	})

	It("keeps a half-made draft's ID so it's deleted later", func() {
		readyCustomer("stark")
		readyProduct("rack-v5")
		stripe.err = errors.New("stripe is down")
		inv := invoice("half-made", "stark", "rack-v5", stripev1alpha1.StripeInvoicePurposePreviewDraft)
		Expect(k8sClient.Create(ctx, inv)).To(Succeed())

		_, err := reconcileInvoice(inv)
		Expect(err).To(HaveOccurred())
		got := get(inv)
		Expect(got.Status.InvoiceID).To(Equal("in_partial"))
		cond := apimeta.FindStatusCondition(got.Status.Conditions, stripev1alpha1.StripeInvoiceConditionReady)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("StripeError"))
	})

	It("deletes itself once it expires", func() {
		readyCustomer("wayne")
		readyProduct("rack-v6")
		inv := invoice("expired", "wayne", "rack-v6", stripev1alpha1.StripeInvoicePurposePreview)
		Expect(k8sClient.Create(ctx, inv)).To(Succeed())
		now = get(inv).CreationTimestamp.Add(previewLifetime + time.Second)

		_, err := reconcileInvoice(inv)
		Expect(err).NotTo(HaveOccurred())
		Expect(stripe.previews).To(BeEmpty())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(inv), &stripev1alpha1.StripeInvoice{}))).To(BeTrue())
	})

	It("refuses lines that can't be invoiced", func() {
		bad := invoice("bad-period", "acme", "rack-v1", stripev1alpha1.StripeInvoicePurposePreview)
		bad.Spec.Lines[0].Period.End = metav1.NewTime(bad.Spec.Lines[0].Period.Start.Add(-time.Hour))
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, bad))).To(BeTrue(), "end before start")

		bad = invoice("bad-tax", "acme", "rack-v1", stripev1alpha1.StripeInvoicePurposePreview)
		bad.Spec.Lines[0].Tax = &stripev1alpha1.StripeInvoiceLineTax{Code: "txcd_10000000", Taxable: ptr.To(false)}
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, bad))).To(BeTrue(), "a code on a line that isn't taxable")

		bad = invoice("both-discounts", "acme", "rack-v1", stripev1alpha1.StripeInvoicePurposePreview)
		bad.Spec.Lines[0].DiscountPercent, bad.Spec.Lines[0].DiscountAmount = "10", "1.00"
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, bad))).To(BeTrue(), "a percentage and an amount off")

		bad = invoice("discounted-credit", "acme", "rack-v1", stripev1alpha1.StripeInvoicePurposePreview)
		bad.Spec.Lines[0].UnitAmount, bad.Spec.Lines[0].Amount = "-10.00", "-10.00"
		bad.Spec.Lines[0].DiscountPercent, bad.Spec.Lines[0].DiscountAmount = "", "1.00"
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, bad))).To(BeTrue(), "a discounted credit")

		bad = invoice("half-negative", "acme", "rack-v1", stripev1alpha1.StripeInvoicePurposePreview)
		bad.Spec.Lines[0].UnitAmount, bad.Spec.Lines[0].Amount = "10.00", "-10.00"
		bad.Spec.Lines[0].DiscountPercent = ""
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, bad))).To(BeTrue(), "a negative amount at a positive unit price")

		credit := invoice("credit", "acme", "rack-v1", stripev1alpha1.StripeInvoicePurposePreview)
		credit.Spec.Lines[0].UnitAmount, credit.Spec.Lines[0].Amount = "-10.00", "-10.00"
		credit.Spec.Lines[0].DiscountPercent = ""
		Expect(k8sClient.Create(ctx, credit)).To(Succeed(), "a credit")

		amountOff := invoice("amount-off", "acme", "rack-v1", stripev1alpha1.StripeInvoicePurposePreview)
		amountOff.Spec.Lines[0].DiscountPercent, amountOff.Spec.Lines[0].DiscountAmount = "", "1.25"
		Expect(k8sClient.Create(ctx, amountOff)).To(Succeed(), "an amount off")

		ok := invoice("immutable", "acme", "rack-v1", stripev1alpha1.StripeInvoicePurposePreview)
		Expect(k8sClient.Create(ctx, ok)).To(Succeed())
		ok.Spec.Lines[0].Quantity = "2"
		Expect(apierrors.IsInvalid(k8sClient.Update(ctx, ok))).To(BeTrue(), "spec is immutable")
	})
	Context("writing a real invoice", func() {
		realInvoice := func(name, account, pricing string) *stripev1alpha1.StripeInvoice {
			inv := invoice(name, account, pricing, stripev1alpha1.StripeInvoicePurposeInvoice)
			inv.Spec.Lines[0].Tax = nil
			return inv
		}
		condition := func(inv *stripev1alpha1.StripeInvoice, kind string) *metav1.Condition {
			return apimeta.FindStatusCondition(get(inv).Status.Conditions, kind)
		}

		It("keeps a draft in step with its lines, then finalizes it", func() {
			readyCustomer("tyrell")
			readyProduct("rack-w1")
			inv := realInvoice("writer", "tyrell", "rack-w1")
			inv.Spec.Source = &stripev1alpha1.StripeInvoiceSource{System: stripev1alpha1.StripeInvoiceSourceOpenMeter, InvoiceID: "01JDOM"}
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())

			res, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(invoiceRefreshInterval))
			Expect(stripe.drafts).To(HaveLen(1))
			Expect(stripe.drafts[0].Description).To(BeEmpty(), "no preview memo on a real invoice")
			Expect(stripe.drafts[0].CollectionMethod).To(Equal(stripeinternal.CollectionChargeAutomatically))
			Expect(stripe.drafts[0].Metadata).To(HaveKeyWithValue(stripeinternal.MetadataPurpose, "Invoice"))
			Expect(stripe.drafts[0].Metadata).To(HaveKeyWithValue(stripeinternal.MetadataOpenMeterInvoiceID, "01JDOM"))
			got := get(inv)
			Expect(got.Status.InvoiceID).To(Equal("in_draft"))
			Expect(got.Status.State).To(Equal(stripev1alpha1.StripeInvoiceStateDraft))
			Expect(got.Status.ExpiresAt).To(BeNil(), "an invoice never expires")
			Expect(controllerutil.ContainsFinalizer(got, StripeInvoiceDraftFinalizer)).To(BeTrue())
			Expect(condition(inv, stripev1alpha1.StripeInvoiceConditionSynced).Status).To(Equal(metav1.ConditionTrue))
			Expect(stripe.finalized).To(BeEmpty(), "not until asked")

			// Unchanged: not written again.
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(stripe.drafts).To(HaveLen(1))

			// OpenMeter changed the draft: the lines are written again.
			got.Spec.Lines[0].Quantity, got.Spec.Lines[0].Amount = "2", "660.00"
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			stripe.result.Lines[0].Amount = 66000
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(stripe.drafts).To(HaveLen(2))
			Expect(stripe.drafts[1].Lines[0].Quantity.String()).To(Equal("2"))
			Expect(stripe.drafts[1].Revision).NotTo(Equal(stripe.drafts[0].Revision), "a rewrite isn't a retry")
			Expect(condition(inv, stripev1alpha1.StripeInvoiceConditionSynced).Status).To(Equal(metav1.ConditionTrue))

			got = get(inv)
			got.Spec.Finalize = true
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			res, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(stripe.drafts).To(HaveLen(3), "the draft is checked again just before it's finalized")
			Expect(stripe.finalized).To(Equal([]string{"in_draft"}))
			Expect(res.RequeueAfter).To(Equal(invoiceRefreshInterval))
			got = get(inv)
			Expect(got.Status.State).To(Equal(stripev1alpha1.StripeInvoiceStateOpen))
			Expect(got.Status.Number).To(Equal("DATUM-0042"))
			Expect(got.Status.HostedInvoiceURL).To(Equal("https://invoice.stripe.com/i/in_draft"))
			Expect(got.Status.FinalizedAt).NotTo(BeNil())
			Expect(condition(inv, stripev1alpha1.StripeInvoiceConditionFinalized).Status).To(Equal(metav1.ConditionTrue))

			// Stripe reports it paid: read on the next pass, and done.
			stripe.stored.Status, stripe.stored.PaidAt = "paid", time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
			stripe.stored.AmountPaid, stripe.stored.AmountRemaining = stripe.stored.AmountDue, 0
			res, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero())
			got = get(inv)
			Expect(got.Status.State).To(Equal(stripev1alpha1.StripeInvoiceStatePaid))
			Expect(got.Status.PaidAt).NotTo(BeNil())
			Expect(got.Status.AmountRemaining).To(Equal("0.00"))
			Expect(stripe.drafts).To(HaveLen(3), "a finalized invoice's lines are never written again")
			Expect(stripe.finalized).To(HaveLen(1))

			// Deleting it leaves the bill in Stripe alone.
			stripe.delErr = errors.Join(stripeinternal.ErrInvoiceNotDraft)
			Expect(k8sClient.Delete(ctx, got)).To(Succeed())
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(inv), &stripev1alpha1.StripeInvoice{}))).To(BeTrue())
		})

		It("sends the invoice, due its net days later, on payment terms", func() {
			readyCustomer("soylent")
			readyProduct("rack-w2")
			ba := &billingv1alpha1.BillingAccount{
				ObjectMeta: metav1.ObjectMeta{Name: "soylent", Namespace: ns},
				Spec:       billingv1alpha1.BillingAccountSpec{CurrencyCode: "USD"},
			}
			Expect(k8sClient.Create(ctx, ba)).To(Succeed())
			ba.Status.PaymentArrangement = &billingv1alpha1.BillingAccountPaymentArrangement{
				Name: "soylent-terms", Type: billingv1alpha1.BillingArrangementTypeInvoice,
				Invoice: &billingv1alpha1.InvoiceArrangementTerms{NetDays: 45},
			}
			Expect(k8sClient.Status().Update(ctx, ba)).To(Succeed())

			inv := realInvoice("terms", "soylent", "rack-w2")
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(stripe.drafts[0].CollectionMethod).To(Equal(stripeinternal.CollectionSendInvoice))
			Expect(stripe.drafts[0].DaysUntilDue).To(Equal(int64(45)))
		})

		It("sends an invoice due its own days later, in place of the net days", func() {
			readyCustomer("vandelay")
			readyProduct("rack-w7")
			ba := &billingv1alpha1.BillingAccount{
				ObjectMeta: metav1.ObjectMeta{Name: "vandelay", Namespace: ns},
				Spec:       billingv1alpha1.BillingAccountSpec{CurrencyCode: "USD"},
			}
			Expect(k8sClient.Create(ctx, ba)).To(Succeed())
			ba.Status.PaymentArrangement = &billingv1alpha1.BillingAccountPaymentArrangement{
				Name: "vandelay-terms", Type: billingv1alpha1.BillingArrangementTypeInvoice,
				Invoice: &billingv1alpha1.InvoiceArrangementTerms{NetDays: 45},
			}
			Expect(k8sClient.Status().Update(ctx, ba)).To(Succeed())

			inv := realInvoice("own-terms", "vandelay", "rack-w7")
			inv.Spec.DaysUntilDue = ptr.To(int32(14))
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(stripe.drafts).To(HaveLen(1))
			Expect(stripe.drafts[0].CollectionMethod).To(Equal(stripeinternal.CollectionSendInvoice))
			Expect(stripe.drafts[0].DaysUntilDue).To(Equal(int64(14)))

			// Unchanged: not written again.
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(stripe.drafts).To(HaveLen(1))

			// Only the due days change: the draft is written again, before
			// anyone asks for it to be finalized.
			got := get(inv)
			got.Spec.DaysUntilDue = ptr.To(int32(7))
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(stripe.drafts).To(HaveLen(2))
			Expect(stripe.drafts[1].DaysUntilDue).To(Equal(int64(7)))

			// Cleared: back to the account's net days.
			got = get(inv)
			got.Spec.DaysUntilDue = nil
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(stripe.drafts).To(HaveLen(3))
			Expect(stripe.drafts[2].DaysUntilDue).To(Equal(int64(45)))
		})

		It("issues an invoice due on its own days, or the account's net days without them", func() {
			readyCustomer("massive-dynamic")
			readyProduct("rack-z9")
			ba := &billingv1alpha1.BillingAccount{
				ObjectMeta: metav1.ObjectMeta{Name: "massive-dynamic", Namespace: ns},
				Spec:       billingv1alpha1.BillingAccountSpec{CurrencyCode: "USD"},
			}
			Expect(k8sClient.Create(ctx, ba)).To(Succeed())
			ba.Status.PaymentArrangement = &billingv1alpha1.BillingAccountPaymentArrangement{
				Name: "massive-dynamic-terms", Type: billingv1alpha1.BillingArrangementTypeInvoice,
				Invoice: &billingv1alpha1.InvoiceArrangementTerms{NetDays: 30},
			}
			Expect(k8sClient.Status().Update(ctx, ba)).To(Succeed())

			issue := func(name string, days *int32) *stripev1alpha1.StripeInvoice {
				inv := realInvoice(name, "massive-dynamic", "rack-z9")
				inv.Spec.DaysUntilDue = days
				Expect(k8sClient.Create(ctx, inv)).To(Succeed())
				_, err := reconcileInvoice(inv)
				Expect(err).NotTo(HaveOccurred())
				got := get(inv)
				got.Spec.Finalize = true
				Expect(k8sClient.Update(ctx, got)).To(Succeed())
				_, err = reconcileInvoice(inv)
				Expect(err).NotTo(HaveOccurred())
				return get(inv)
			}

			// Finalized on 1 January 2027: due 15 days later, not the
			// account's 30.
			own := issue("issued-own-days", ptr.To(int32(15)))
			Expect(own.Status.State).To(Equal(stripev1alpha1.StripeInvoiceStateOpen))
			Expect(stripe.drafts[len(stripe.drafts)-1].DaysUntilDue).To(Equal(int64(15)), "the draft finalized is the one due in 15 days")
			Expect(own.Status.DueDate).NotTo(BeNil())
			Expect(own.Status.DueDate.UTC()).To(Equal(time.Date(2027, 1, 16, 0, 0, 0, 0, time.UTC)))

			terms := issue("issued-net-days", nil)
			Expect(terms.Status.DueDate).NotTo(BeNil())
			Expect(terms.Status.DueDate.UTC()).To(Equal(time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)))
		})

		It("charges an account paying by card, whatever the invoice's due days", func() {
			readyCustomer("pied-piper")
			readyProduct("rack-w8")
			ba := &billingv1alpha1.BillingAccount{
				ObjectMeta: metav1.ObjectMeta{Name: "pied-piper", Namespace: ns},
				Spec:       billingv1alpha1.BillingAccountSpec{CurrencyCode: "USD"},
			}
			Expect(k8sClient.Create(ctx, ba)).To(Succeed())

			inv := realInvoice("card", "pied-piper", "rack-w8")
			inv.Spec.DaysUntilDue = ptr.To(int32(14))
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(stripe.drafts).To(HaveLen(1))
			Expect(stripe.drafts[0].CollectionMethod).To(Equal(stripeinternal.CollectionChargeAutomatically))
			Expect(stripe.drafts[0].DaysUntilDue).To(BeZero())
		})

		It("prints the invoice's memo, and keeps it in step until it's finalized", func() {
			readyCustomer("aperture")
			readyProduct("rack-m1")
			inv := realInvoice("memo", "aperture", "rack-m1")
			inv.Spec.Memo = "Year 1 of 3, per order form 2026-118"
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(stripe.drafts).To(HaveLen(1))
			Expect(stripe.drafts[0].Description).To(Equal("Year 1 of 3, per order form 2026-118"))

			got := get(inv)
			got.Spec.Memo = "Year 2 of 3"
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(stripe.drafts).To(HaveLen(2))
			Expect(stripe.drafts[1].Description).To(Equal("Year 2 of 3"))
		})

		It("refuses a memo longer than Stripe takes", func() {
			bad := realInvoice("long-memo", "aperture", "rack-m1")
			bad.Spec.Memo = strings.Repeat("x", 501)
			Expect(k8sClient.Create(ctx, bad)).NotTo(Succeed())
		})

		It("refuses due days outside 1 to 365", func() {
			for _, days := range []int32{0, 366} {
				bad := realInvoice(fmt.Sprintf("bad-days-%d", days), "acme", "rack-v1")
				bad.Spec.DaysUntilDue = ptr.To(days)
				Expect(apierrors.IsInvalid(k8sClient.Create(ctx, bad))).To(BeTrue(), "%d days", days)
			}
		})

		It("doesn't finalize an invoice whose amounts differ", func() {
			readyCustomer("oscorp")
			readyProduct("rack-w3")
			stripe.result.Lines[0].Amount = 49499
			inv := realInvoice("differ", "oscorp", "rack-w3")
			inv.Spec.Finalize = true
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			cond := condition(inv, stripev1alpha1.StripeInvoiceConditionSynced)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("AmountsDiffer"))
			Expect(stripe.finalized).To(BeEmpty())
		})

		It("doesn't finalize a draft that changed in Stripe after it was synced", func() {
			readyCustomer("massive")
			readyProduct("rack-w6")
			inv := realInvoice("tampered", "massive", "rack-w6")
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(condition(inv, stripev1alpha1.StripeInvoiceConditionSynced).Status).To(Equal(metav1.ConditionTrue))

			// Someone edits the draft in the Stripe dashboard, and the
			// rewrite can't put it right.
			stripe.result.Lines[0].Amount = 49499
			got := get(inv)
			got.Spec.Finalize = true
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(stripe.drafts).To(HaveLen(2))
			Expect(condition(inv, stripev1alpha1.StripeInvoiceConditionSynced).Reason).To(Equal("AmountsDiffer"))
			Expect(stripe.finalized).To(BeEmpty())
		})

		It("says when payment failed, and when its draft was deleted in Stripe", func() {
			readyCustomer("cyber")
			readyProduct("rack-w4")
			inv := realInvoice("failing", "cyber", "rack-w4")
			inv.Spec.Finalize = true
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			stripe.stored.AttemptCount = 1
			stripe.stored.NextPaymentAttempt = time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			cond := condition(inv, stripev1alpha1.StripeInvoiceConditionPaymentFailed)
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Message).To(ContainSubstring("2027-01-04"))

			readyCustomer("deleted")
			readyProduct("rack-w5")
			gone := realInvoice("gone", "deleted", "rack-w5")
			Expect(k8sClient.Create(ctx, gone)).To(Succeed())
			_, err = reconcileInvoice(gone)
			Expect(err).NotTo(HaveOccurred())
			stripe.stored = nil
			_, err = reconcileInvoice(gone)
			Expect(err).NotTo(HaveOccurred())
			Expect(get(gone).Status.State).To(Equal(stripev1alpha1.StripeInvoiceStateDeleted))
			Expect(condition(gone, stripev1alpha1.StripeInvoiceConditionSynced).Reason).To(Equal("Deleted"))
		})

		It("records each payment, and how it was made", func() {
			readyCustomer("weyland")
			readyProduct("rack-p1")
			inv := realInvoice("paying", "weyland", "rack-p1")
			inv.Spec.Finalize = true
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(get(inv).Status.Payments).To(BeEmpty())

			// The card is declined.
			created := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
			card := &stripeinternal.PaymentMethodResult{
				Type: stripev1alpha1.StripeInvoicePaymentMethodCard, Brand: "visa", Last4: "4242", PaymentMethodID: "pm_visa",
			}
			stripe.stored.AttemptCount = 1
			stripe.stored.Payments = []stripeinternal.PaymentResult{{
				ID: "inpay_card", Status: stripev1alpha1.StripeInvoicePaymentStatusFailed, Amount: 44573,
				Time: created.Add(time.Hour), Method: card, FailureReason: billingv1alpha1.DeclineReasonInsufficientFunds,
			}}
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(get(inv).Status.Payments).To(BeComparableTo([]stripev1alpha1.StripeInvoicePayment{{
				ID: "inpay_card", Status: stripev1alpha1.StripeInvoicePaymentStatusFailed, Amount: "445.73",
				Time: metav1.NewTime(created.Add(time.Hour)), FailureReason: "InsufficientFunds",
				Method: &stripev1alpha1.StripeInvoicePaymentMethod{
					Type: stripev1alpha1.StripeInvoicePaymentMethodCard, Brand: "visa", Last4: "4242", StripePaymentMethodID: "pm_visa",
				},
			}}))

			// The customer wires part of it, which staff record; the rest is
			// then charged to the card.
			wired := created.Add(48 * time.Hour)
			paid := created.Add(72 * time.Hour)
			stripe.stored.Status, stripe.stored.PaidAt = "paid", paid
			stripe.stored.AmountPaid, stripe.stored.AmountRemaining = 44573, 0
			stripe.stored.Payments = []stripeinternal.PaymentResult{
				{ID: "inpay_card", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: 24573, Time: paid, Method: card},
				{
					ID: "inpay_wire", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: 20000, Time: wired,
					Method: &stripeinternal.PaymentMethodResult{Type: stripev1alpha1.StripeInvoicePaymentMethodOutOfBand},
				},
			}
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			got := get(inv)
			Expect(got.Status.State).To(Equal(stripev1alpha1.StripeInvoiceStatePaid))
			Expect(got.Status.AmountPaid).To(Equal("445.73"))
			Expect(got.Status.Payments).To(BeComparableTo([]stripev1alpha1.StripeInvoicePayment{
				{
					ID: "inpay_card", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: "245.73",
					Time: metav1.NewTime(paid),
					Method: &stripev1alpha1.StripeInvoicePaymentMethod{
						Type: stripev1alpha1.StripeInvoicePaymentMethodCard, Brand: "visa", Last4: "4242", StripePaymentMethodID: "pm_visa",
					},
				},
				{
					ID: "inpay_wire", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: "200.00",
					Time:   metav1.NewTime(wired),
					Method: &stripev1alpha1.StripeInvoicePaymentMethod{Type: stripev1alpha1.StripeInvoicePaymentMethodOutOfBand},
				},
			}), "the failure is gone from the payment that then succeeded")
		})

		// credited is an invoice for $445.50 that may use credits, each
		// "name amount", finalized in Stripe. Its account and pricing are
		// named after it.
		credited := func(name string, may ...string) *stripev1alpha1.StripeInvoice {
			readyCustomer(name)
			readyProduct("rack-" + name)
			inv := realInvoice(name, name, "rack-"+name)
			inv.Spec.Finalize = true
			for _, c := range may {
				grant, amount, _ := strings.Cut(c, " ")
				inv.Spec.Credits = append(inv.Spec.Credits, stripev1alpha1.StripeInvoiceCredit{Name: grant, Amount: amount})
			}
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			return inv
		}
		// credit is what an invoice used: its total, then each credit's part.
		credit := func(inv *stripev1alpha1.StripeInvoice) string {
			s := get(inv).Status
			out := s.CreditsApplied
			for _, c := range s.Credits {
				out += " " + c.Name + "=" + c.Amount
			}
			return out
		}
		reconciled := func(inv *stripev1alpha1.StripeInvoice) {
			GinkgoHelper()
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
		}

		It("takes credit off after tax, worked out as it's finalized", func() {
			inv := credited("credit-part", "goodwill 100.00", "welcome 50.00")
			inv = get(inv)
			// Stripe finds $44.55 of tax as it works the draft out again.
			stripe.recalculated = 4455
			reconciled(inv)
			Expect(credit(inv)).To(Equal("150.00 goodwill=100.00 welcome=50.00"))
			got := get(inv).Status
			Expect(got.State).To(Equal(stripev1alpha1.StripeInvoiceStateOpen))
			Expect(got.Number).NotTo(BeEmpty())
			Expect(stripe.stored.Total).To(BeEquivalentTo(49005))
			Expect(stripe.stored.AmountDue).To(BeEquivalentTo(34005))
			Expect(stripe.balance).To(BeZero())

			// Read again, nothing more is given.
			reconciled(inv)
			Expect(credit(inv)).To(Equal("150.00 goodwill=100.00 welcome=50.00"))
			Expect(stripe.given[string(inv.UID)]).To(BeEquivalentTo(15000))

			// Voided, Stripe gives the balance back, and it's taken off there.
			stripe.void()
			Expect(stripe.balance).To(BeEquivalentTo(-15000))
			reconciled(inv)
			Expect(credit(inv)).To(Equal("0.00"))
			Expect(stripe.balance).To(BeZero())
			reconciled(inv)
			Expect(stripe.balance).To(BeZero())
		})

		It("pays an invoice in full with credit, tax included, and keeps the rest", func() {
			inv := credited("credit-full", "goodwill 400.00", "welcome 500.00")
			stripe.recalculated = 4455
			reconciled(inv)
			Expect(credit(inv)).To(Equal("490.05 goodwill=400.00 welcome=90.05"))
			Expect(get(inv).Status.State).To(Equal(stripev1alpha1.StripeInvoiceStatePaid))
			Expect(stripe.balance).To(BeZero())
		})

		It("only pays for the lines a credit is for", func() {
			inv := credited("credit-lines", "other 100.00", "rack 100.00")
			inv = get(inv)
			Expect(planCredit([]stripev1alpha1.StripeInvoiceCredit{
				{Name: "other", Amount: "100.00", LineKeys: []string{"setup"}}, {Name: "rack", Amount: "100.00", LineKeys: []string{"rack"}},
			}, &stripe.result, 0)).To(HaveExactElements(HaveField("Name", "rack")))
			Expect(inv.Spec.Credits).To(HaveLen(2))
		})

		It("leaves the customer's own Stripe balance as it found it", func() {
			// Staff gave them $100.00 in Stripe, which comes off first.
			stripe.balance = -10000
			inv := credited("credit-balance", "goodwill 1000.00")
			reconciled(inv)
			Expect(credit(inv)).To(Equal("345.50 goodwill=345.50"))
			Expect(stripe.balance).To(BeZero())

			// They owe $0.23 from an invoice too small to charge, which
			// credit for this one doesn't pay.
			stripe.balance = 23
			inv = credited("credit-owing", "goodwill 1000.00")
			reconciled(inv)
			Expect(credit(inv)).To(Equal("445.50 goodwill=445.50"))
			Expect(stripe.stored.AmountDue).To(BeEquivalentTo(23))
			Expect(stripe.balance).To(BeZero(), "the $0.23 is on this invoice, and only there")
		})

		It("says so when another invoice took some of the credit", func() {
			inv := credited("credit-taken", "goodwill 100.00", "welcome 50.00")
			// Someone finalizes an invoice for $80.00 in Stripe just before.
			stripe.beforeFinalize = func() { stripe.balance += 8000 }
			reconciled(inv)
			Expect(credit(inv)).To(Equal("70.00 goodwill=70.00"))
			Expect(stripe.stored.AmountDue).To(BeEquivalentTo(44550 - 7000))
		})

		It("takes back what an invoice turned out not to use", func() {
			inv := credited("credit-less", "goodwill 400.00", "welcome 500.00")
			stripe.beforeFinalize = func() { stripe.result.Total = 41000 }
			reconciled(inv)
			Expect(credit(inv)).To(Equal("410.00 goodwill=400.00 welcome=10.00"))
			Expect(stripe.balance).To(BeZero())
		})

		It("gives credit once when finalizing has to be tried again", func() {
			inv := credited("credit-retry", "goodwill 100.00")
			stripe.finalizeErr = errors.New("no tax location")
			for range 3 {
				_, err := reconcileInvoice(inv)
				Expect(err).To(HaveOccurred())
			}
			Expect(stripe.balance).To(BeEquivalentTo(-10000))
			Expect(get(inv).Status.CreditsApplied).To(BeEmpty(), "not settled until it's finalized")

			// Finalized, but Stripe can't be asked what it used.
			stripe.finalizeErr = nil
			stripe.beforeFinalize = func() { stripe.creditErr = errors.New("Stripe is down") }
			_, err := reconcileInvoice(inv)
			Expect(err).To(HaveOccurred())
			Expect(get(inv).Status.CreditsApplied).To(BeEmpty())
			stripe.creditErr = nil
			reconciled(inv)
			Expect(credit(inv)).To(Equal("100.00 goodwill=100.00"))
			Expect(stripe.balance).To(BeZero())
		})

		It("doesn't finalize an invoice it couldn't give credit", func() {
			inv := credited("credit-down", "goodwill 100.00")
			stripe.creditErr = errors.New("Stripe is down")
			_, err := reconcileInvoice(inv)
			Expect(err).To(HaveOccurred())
			Expect(stripe.finalized).To(BeEmpty())
			Expect(condition(inv, stripev1alpha1.StripeInvoiceConditionFinalized).Reason).To(Equal("CreditFailed"))
		})

		It("takes credit back from an invoice deleted before it's finalized", func() {
			inv := credited("credit-deleted", "goodwill 100.00")
			stripe.finalizeErr = errors.New("no tax location")
			_, err := reconcileInvoice(inv)
			Expect(err).To(HaveOccurred())
			Expect(stripe.balance).To(BeEquivalentTo(-10000))
			Expect(k8sClient.Delete(ctx, inv)).To(Succeed())
			reconciled(inv)
			Expect(stripe.balance).To(BeZero())
		})

		It("settles at nothing for a draft deleted in Stripe", func() {
			inv := credited("credit-gone", "goodwill 100.00")
			inv = get(inv)
			inv.Status.State = stripev1alpha1.StripeInvoiceStateDeleted
			inv.Status.InvoiceID = "in_draft"
			Expect(k8sClient.Status().Update(ctx, inv)).To(Succeed())
			reconciled(inv)
			Expect(credit(inv)).To(Equal("0.00"))
		})

		It("keeps the newest payments when an invoice has more than status holds", func() {
			start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
			result := &stripeinternal.InvoiceResult{}
			for i := range maxStatusPayments + 3 {
				result.Payments = append(result.Payments, stripeinternal.PaymentResult{
					ID: fmt.Sprintf("inpay_%02d", i), Status: stripev1alpha1.StripeInvoicePaymentStatusCanceled,
					Amount: 100, Time: start.Add(time.Duration(i) * time.Hour),
				})
			}
			got := invoicePayments(result)
			Expect(got).To(HaveLen(maxStatusPayments))
			Expect(got[0].ID).To(Equal("inpay_03"))
			Expect(got[len(got)-1].ID).To(Equal(fmt.Sprintf("inpay_%02d", maxStatusPayments+2)))
		})

		It("records the tax Stripe charged, and why none was", func() {
			readyCustomer("tessier")
			readyProduct("rack-p2")
			inv := realInvoice("taxed", "tessier", "rack-p2")
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())

			// Sales tax is charged on the draft.
			stripe.result.Tax, stripe.result.Total = 3341, 47891
			stripe.result.Taxes = []stripeinternal.TaxResult{{
				Name: "Sales Tax", Jurisdiction: "California", Country: "US", State: "CA", Rate: "7.5",
				TaxableAmount: 44550, Amount: 3341, TaxabilityReason: "standard_rated",
			}}
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			got := get(inv)
			Expect(got.Status.Tax).To(Equal("33.41"))
			Expect(got.Status.Taxes).To(Equal([]stripev1alpha1.StripeInvoiceTax{{
				Name: "Sales Tax", Jurisdiction: "California", Country: "US", State: "CA", Rate: "7.5",
				TaxableAmount: "445.50", Amount: "33.41", TaxabilityReason: "standard_rated",
			}}))

			// The customer turns out to be a German business, and somewhere
			// we don't collect: Stripe works the tax out again, to nothing.
			stripe.stored.Tax, stripe.stored.Total = 0, 44550
			stripe.stored.Taxes = []stripeinternal.TaxResult{
				{Name: "VAT", Jurisdiction: "Germany", Country: "DE", Rate: "0", TaxableAmount: 44550, TaxabilityReason: "reverse_charge"},
				{Name: "Sales Tax", Jurisdiction: "Texas", Country: "US", State: "TX", Rate: "0", TaxabilityReason: "not_collecting"},
			}
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			got = get(inv)
			Expect(got.Status.Tax).To(Equal("0.00"))
			Expect(got.Status.Taxes).To(Equal([]stripev1alpha1.StripeInvoiceTax{
				{Name: "VAT", Jurisdiction: "Germany", Country: "DE", Rate: "0", TaxableAmount: "445.50", Amount: "0.00", TaxabilityReason: "reverse_charge"},
				{Name: "Sales Tax", Jurisdiction: "Texas", Country: "US", State: "TX", Rate: "0", TaxableAmount: "0.00", Amount: "0.00", TaxabilityReason: "not_collecting"},
			}))

			// A preview says the same.
			preview := invoice("taxed-preview", "tessier", "rack-p2", stripev1alpha1.StripeInvoicePurposePreview)
			Expect(k8sClient.Create(ctx, preview)).To(Succeed())
			_, err = reconcileInvoice(preview)
			Expect(err).NotTo(HaveOccurred())
			Expect(get(preview).Status.Taxes).To(HaveLen(1))
			Expect(get(preview).Status.Taxes[0].TaxabilityReason).To(Equal("standard_rated"))
			Expect(get(preview).Status.Payments).To(BeEmpty())
		})

		It("says when an invoice was voided or marked uncollectible", func() {
			readyCustomer("nakatomi")
			readyProduct("rack-p3")
			inv := realInvoice("written-off", "nakatomi", "rack-p3")
			inv.Spec.Finalize = true
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			got := get(inv)
			Expect(got.Status.VoidedAt).To(BeNil())
			Expect(got.Status.MarkedUncollectibleAt).To(BeNil())

			uncollectible := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
			stripe.stored.Status, stripe.stored.MarkedUncollectibleAt = "uncollectible", uncollectible
			res, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(invoiceRefreshInterval), "an uncollectible invoice can still be paid")
			got = get(inv)
			Expect(got.Status.State).To(Equal(stripev1alpha1.StripeInvoiceStateUncollectible))
			Expect(got.Status.MarkedUncollectibleAt.Time).To(BeTemporally("==", uncollectible))
			Expect(got.Status.VoidedAt).To(BeNil())

			// Staff then void it. Stripe keeps both times.
			voided := time.Date(2027, 3, 8, 0, 0, 0, 0, time.UTC)
			stripe.stored.Status, stripe.stored.VoidedAt = "void", voided
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			got = get(inv)
			Expect(got.Status.State).To(Equal(stripev1alpha1.StripeInvoiceStateVoid))
			Expect(got.Status.VoidedAt.Time).To(BeTemporally("==", voided))
			Expect(got.Status.MarkedUncollectibleAt.Time).To(BeTemporally("==", uncollectible))
		})

		It("records the tax code each line was written with", func() {
			readyCustomer("black-mesa")
			readyProduct("rack-p4")
			// The pricing's Product has a tax code.
			var sp billingv1alpha1.ServicePricing
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: pricingNS, Name: "rack-p4"}, &sp)).To(Succeed())
			var product stripev1alpha1.StripeProduct
			productKey := client.ObjectKey{Namespace: pricingNS, Name: stripeProductName(&sp)}
			Expect(k8sClient.Get(ctx, productKey, &product)).To(Succeed())
			product.Status.TaxCode = "txcd_20030000"
			Expect(k8sClient.Status().Update(ctx, &product)).To(Succeed())

			// One line is taxed as its Product, one has a code of its own,
			// and one is never taxed.
			inv := realInvoice("coded", "black-mesa", "rack-p4")
			own := *inv.Spec.Lines[0].DeepCopy()
			own.Key, own.Tax = "own", &stripev1alpha1.StripeInvoiceLineTax{Code: "txcd_10103001"}
			untaxed := *inv.Spec.Lines[0].DeepCopy()
			untaxed.Key, untaxed.Tax = "untaxed", &stripev1alpha1.StripeInvoiceLineTax{Taxable: ptr.To(false)}
			inv.Spec.Lines = append(inv.Spec.Lines, own, untaxed)
			stripe.result.Lines = []stripeinternal.LineResult{
				{Key: "rack", Amount: 49500}, {Key: "own", Amount: 49500}, {Key: "untaxed", Amount: 49500},
			}
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			taxCodes := func() map[string]string {
				out := map[string]string{}
				for _, l := range get(inv).Status.Lines {
					out[l.Key] = l.TaxCode
				}
				return out
			}
			want := map[string]string{
				"rack": "txcd_20030000", "own": "txcd_10103001", "untaxed": stripeinternal.NontaxableTaxCode,
			}
			Expect(taxCodes()).To(Equal(want))

			// Finalizing and reading the invoice, which don't write its
			// lines, keep the codes they were written with, even after the
			// Product's has changed.
			got := get(inv)
			got.Spec.Finalize = true
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(get(inv).Status.State).To(Equal(stripev1alpha1.StripeInvoiceStateOpen))
			Expect(taxCodes()).To(Equal(want))

			Expect(k8sClient.Get(ctx, productKey, &product)).To(Succeed())
			product.Status.TaxCode = "txcd_99999999"
			Expect(k8sClient.Status().Update(ctx, &product)).To(Succeed())
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(taxCodes()).To(Equal(want))

			// A draft's line follows its Product until then: with no code on
			// the Product, the account's default applies and none is recorded.
			product.Status.TaxCode = ""
			Expect(k8sClient.Status().Update(ctx, &product)).To(Succeed())
			stripe.result.Lines = []stripeinternal.LineResult{{Key: "rack", Amount: 49500}}
			draft := realInvoice("coded-draft", "black-mesa", "rack-p4")
			Expect(k8sClient.Create(ctx, draft)).To(Succeed())
			_, err = reconcileInvoice(draft)
			Expect(err).NotTo(HaveOccurred())
			Expect(get(draft).Status.Lines).To(HaveLen(1))
			Expect(get(draft).Status.Lines[0].TaxCode).To(BeEmpty())
		})

		It("reads a paid invoice again until its other payments settle", func() {
			readyCustomer("two-payments")
			readyProduct("rack-p6")
			inv := realInvoice("overpaid", "two-payments", "rack-p6")
			inv.Spec.Finalize = true
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())

			// Two payments went through together, for more than was owed.
			// Stripe says the invoice is paid before it settles the second.
			paid := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
			stripe.stored.Status, stripe.stored.PaidAt = "paid", paid
			stripe.stored.Payments = []stripeinternal.PaymentResult{
				{ID: "inpay_first", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: 20000, Time: paid},
				{ID: "inpay_second", Status: stripev1alpha1.StripeInvoicePaymentStatusPending, Amount: 30000, Time: paid},
			}
			now = paid.Add(10 * time.Second)
			res, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(paymentSettleInterval))

			// One that takes longer, such as a bank debit, is read less often.
			now = paid.Add(time.Hour)
			res, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(invoiceRefreshInterval))

			stripe.stored.Payments[1].Status, stripe.stored.Payments[1].Amount = stripev1alpha1.StripeInvoicePaymentStatusSucceeded, 24573
			res, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero())
			got := get(inv)
			Expect(got.Status.Payments[1].Status).To(Equal(stripev1alpha1.StripeInvoicePaymentStatusSucceeded))
			Expect(got.Status.Payments[1].Amount).To(Equal("245.73"), "without what went on the customer's balance")
		})

		It("records credit notes, refunds and disputes, and a payment's reference", func() {
			readyCustomer("ingen")
			readyProduct("rack-p5")
			inv := realInvoice("credited", "ingen", "rack-p5")
			inv.Spec.Finalize = true
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			_, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())

			// Paid by a bank transfer the customer sent.
			paid := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
			stripe.stored.Status, stripe.stored.PaidAt = "paid", paid
			stripe.stored.Payments = []stripeinternal.PaymentResult{{
				ID: "inpay_transfer", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: 44573, Time: paid,
				Method:    &stripeinternal.PaymentMethodResult{Type: stripev1alpha1.StripeInvoicePaymentMethodBankTransfer},
				Reference: "INGEN 1042-0003",
			}}
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			got := get(inv)
			Expect(got.Status.Payments).To(HaveLen(1))
			Expect(got.Status.Payments[0].Reference).To(Equal("INGEN 1042-0003"))
			Expect(got.Status.CreditNotes).To(BeEmpty())
			Expect(got.Status.Refunds).To(BeEmpty())
			Expect(got.Status.Disputes).To(BeEmpty())

			// Staff credit part of it, refunded; refund some more with no
			// credit note; and the customer's bank opens a dispute.
			credited := paid.Add(24 * time.Hour)
			stripe.stored.CreditNotes = []stripeinternal.CreditNoteResult{
				{
					ID: "cn_0", Number: "1042-0003-CN-00", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusVoid,
					Amount: 1000, IssuedAt: paid.Add(-time.Hour), VoidedAt: paid.Add(-time.Minute),
					Reason: stripev1alpha1.StripeInvoiceCreditReasonOther,
				},
				{
					ID: "cn_1", Number: "1042-0003-CN-01", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued,
					Amount: 20000, IssuedAt: credited, Reason: stripev1alpha1.StripeInvoiceCreditReasonProductUnsatisfactory,
					Memo: "Cabling finished a week late",
				},
			}
			stripe.stored.Refunds = []stripeinternal.RefundResult{
				{
					ID: "re_1", Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: 20000, Time: credited,
					PaymentID: "inpay_transfer", CreditNoteID: "cn_1", Reason: stripev1alpha1.StripeInvoiceCreditReasonProductUnsatisfactory,
				},
				{
					ID: "re_2", Status: stripev1alpha1.StripeInvoiceRefundStatusPending, Amount: 500, Time: credited.Add(time.Hour),
					PaymentID: "inpay_transfer", Reason: stripev1alpha1.StripeInvoiceCreditReasonRequestedByCustomer,
				},
			}
			opened := paid.Add(72 * time.Hour)
			stripe.stored.Disputes = []stripeinternal.DisputeResult{{
				ID: "dp_1", Status: stripev1alpha1.StripeInvoiceDisputeStatusOpen, Amount: 24073, OpenedAt: opened,
				PaymentID: "inpay_transfer", Reason: "product_not_received",
			}}
			now = opened.Add(time.Minute)
			res, err := reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(invoiceRefreshInterval), "a paid invoice is read again while a refund or dispute is undecided")
			got = get(inv)
			Expect(got.Status.CreditNotes).To(BeComparableTo([]stripev1alpha1.StripeInvoiceCreditNote{
				{
					ID: "cn_0", Number: "1042-0003-CN-00", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusVoid,
					Amount: "10.00", IssuedAt: metav1.NewTime(paid.Add(-time.Hour)), VoidedAt: ptr.To(metav1.NewTime(paid.Add(-time.Minute))),
					Reason: stripev1alpha1.StripeInvoiceCreditReasonOther,
				},
				{
					ID: "cn_1", Number: "1042-0003-CN-01", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued,
					Amount: "200.00", IssuedAt: metav1.NewTime(credited),
					Reason: stripev1alpha1.StripeInvoiceCreditReasonProductUnsatisfactory, Memo: "Cabling finished a week late",
				},
			}))
			Expect(got.Status.Refunds).To(BeComparableTo([]stripev1alpha1.StripeInvoiceRefund{
				{
					ID: "re_1", Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: "200.00", Time: metav1.NewTime(credited),
					PaymentID: "inpay_transfer", CreditNoteID: "cn_1", Reason: stripev1alpha1.StripeInvoiceCreditReasonProductUnsatisfactory,
				},
				{
					ID: "re_2", Status: stripev1alpha1.StripeInvoiceRefundStatusPending, Amount: "5.00", Time: metav1.NewTime(credited.Add(time.Hour)),
					PaymentID: "inpay_transfer", Reason: stripev1alpha1.StripeInvoiceCreditReasonRequestedByCustomer,
				},
			}))
			Expect(got.Status.Disputes).To(BeComparableTo([]stripev1alpha1.StripeInvoiceDispute{{
				ID: "dp_1", Status: stripev1alpha1.StripeInvoiceDisputeStatusOpen, Amount: "240.73", OpenedAt: metav1.NewTime(opened),
				PaymentID: "inpay_transfer", Reason: "product_not_received",
			}}))

			// The dispute is lost. Stripe keeps no time for that, so it's
			// when the controller first reads it lost, and stays that.
			lost := opened.Add(30 * 24 * time.Hour)
			stripe.stored.Disputes[0].Status, stripe.stored.Disputes[0].Closed = stripev1alpha1.StripeInvoiceDisputeStatusLost, true
			now = lost
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			got = get(inv)
			Expect(got.Status.Disputes[0].Status).To(Equal(stripev1alpha1.StripeInvoiceDisputeStatusLost))
			Expect(got.Status.Disputes[0].ClosedAt.Time).To(BeTemporally("==", lost))
			now = lost.Add(6 * time.Hour)
			_, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(get(inv).Status.Disputes[0].ClosedAt.Time).To(BeTemporally("==", lost), "read again later, it closed when it closed")

			// A second dispute is won: Stripe says when the funds came back.
			won := lost.Add(48 * time.Hour)
			stripe.stored.Disputes = append(stripe.stored.Disputes, stripeinternal.DisputeResult{
				ID: "dp_2", Status: stripev1alpha1.StripeInvoiceDisputeStatusWon, Amount: 500, OpenedAt: lost.Add(time.Hour),
				Closed: true, ClosedAt: won, PaymentID: "inpay_transfer", Reason: "duplicate",
			})
			now = won.Add(24 * time.Hour)
			res, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(invoiceRefreshInterval), "the second refund is still on its way")
			got = get(inv)
			Expect(got.Status.Disputes).To(HaveLen(2))
			Expect(got.Status.Disputes[0].ClosedAt.Time).To(BeTemporally("==", lost))
			Expect(got.Status.Disputes[1].ClosedAt.Time).To(BeTemporally("==", won))

			// Once the refund lands nothing is undecided, and it's done.
			stripe.stored.Refunds[1].Status = stripev1alpha1.StripeInvoiceRefundStatusSucceeded
			res, err = reconcileInvoice(inv)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero())
		})

		It("keeps the newest credit notes, refunds and disputes that status holds", func() {
			start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
			result := &stripeinternal.InvoiceResult{}
			for i := range 55 {
				at := start.Add(time.Duration(i) * time.Hour)
				result.CreditNotes = append(result.CreditNotes, stripeinternal.CreditNoteResult{ID: fmt.Sprintf("cn_%02d", i), IssuedAt: at})
				result.Refunds = append(result.Refunds, stripeinternal.RefundResult{ID: fmt.Sprintf("re_%02d", i), Time: at})
				result.Disputes = append(result.Disputes, stripeinternal.DisputeResult{ID: fmt.Sprintf("dp_%02d", i), OpenedAt: at})
			}
			notes, refunds, disputes := invoiceCreditNotes(result), invoiceRefunds(result), invoiceDisputes(result, nil, start)
			Expect(notes).To(HaveLen(maxStatusCreditNotes))
			Expect(notes[0].ID).To(Equal("cn_05"))
			Expect(refunds).To(HaveLen(maxStatusRefunds))
			Expect(refunds[0].ID).To(Equal("re_05"))
			Expect(disputes).To(HaveLen(maxStatusDisputes))
			Expect(disputes[0].ID).To(Equal("dp_35"))
			Expect(disputes[len(disputes)-1].ID).To(Equal("dp_54"))
		})

		It("lets an invoice's lines change until it's finalized", func() {
			inv := realInvoice("rules", "acme", "rack-v1")
			Expect(k8sClient.Create(ctx, inv)).To(Succeed())
			inv.Spec.Lines[0].Quantity = "2"
			Expect(k8sClient.Update(ctx, inv)).To(Succeed())
			inv.Spec.Finalize = true
			Expect(k8sClient.Update(ctx, inv)).To(Succeed())
			inv.Spec.Finalize = false
			Expect(apierrors.IsInvalid(k8sClient.Update(ctx, inv))).To(BeTrue(), "finalize can't be undone")
			inv.Spec.Finalize = true
			inv.Spec.Lines[0].Quantity = "3"
			Expect(apierrors.IsInvalid(k8sClient.Update(ctx, inv))).To(BeTrue(), "lines can't change once finalize is set")

			preview := invoice("finalize-preview", "acme", "rack-v1", stripev1alpha1.StripeInvoicePurposePreview)
			preview.Spec.Finalize = true
			Expect(apierrors.IsInvalid(k8sClient.Create(ctx, preview))).To(BeTrue(), "only an Invoice is finalized")
		})
	})
})
