// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"
)

// fakeHostedStripe stands in for Stripe's customer and Checkout APIs.
type fakeHostedStripe struct {
	mu       sync.Mutex
	created  []stripeinternal.SetupCheckoutSessionParams
	expired  []string
	sessions map[string]*stripeinternal.CheckoutSessionResult
}

func (f *fakeHostedStripe) EnsureCustomer(_ context.Context, _ string, _ stripeinternal.BillingAccountKey, _ stripeinternal.CustomerDetails) (string, error) {
	return "cus_hosted", nil
}

func (f *fakeHostedStripe) CreateSetupCheckoutSession(_ context.Context, p stripeinternal.SetupCheckoutSessionParams) (*stripeinternal.CheckoutSessionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, p)
	id := fmt.Sprintf("cs_test_%d", len(f.created))
	s := &stripeinternal.CheckoutSessionResult{
		ID:        id,
		URL:       "https://checkout.stripe.com/c/pay/" + id,
		Status:    "open",
		ExpiresAt: p.ExpiresAt.Truncate(time.Second).UTC(),
	}
	if f.sessions == nil {
		f.sessions = map[string]*stripeinternal.CheckoutSessionResult{}
	}
	f.sessions[id] = s
	return s, nil
}

func (f *fakeHostedStripe) GetCheckoutSession(_ context.Context, id string) (*stripeinternal.CheckoutSessionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[id]
	if !ok {
		return nil, fmt.Errorf("no session %q", id)
	}
	return s, nil
}

func (f *fakeHostedStripe) ExpireCheckoutSession(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expired = append(f.expired, id)
	if s, ok := f.sessions[id]; ok {
		s.Status = "expired"
	}
	return nil
}

var _ = Describe("StripePaymentMethodReconciler hosted setup", func() {
	const (
		configName = "hosted-setup-config"
		successURL = "https://cloud.example.com/billing/card-added?session={CHECKOUT_SESSION_ID}"
		cancelURL  = "https://cloud.example.com/billing/card-added?cancelled=true"
	)
	var (
		ns     string
		now    time.Time
		stripe *fakeHostedStripe
		r      *StripePaymentMethodReconciler
	)

	BeforeEach(func() {
		GinkgoT().Setenv(stripeinternal.SecretKeyEnv, "sk_test_hosted")
		GinkgoT().Setenv(stripeinternal.WebhookSecretEnv, "whsec_hosted")

		ns = fmt.Sprintf("hosted-%d", time.Now().UnixNano())
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())

		now = time.Now().Truncate(time.Second)
		stripe = &fakeHostedStripe{}
		r = &StripePaymentMethodReconciler{
			Client:             k8sClient,
			Scheme:             k8sClient.Scheme(),
			ProviderConfigName: configName,
			Customers:          NewStripeCustomers(k8sClient, k8sClient),
			HostedStripe:       func(*stripeinternal.ResolvedConfig) hostedSetupStripe { return stripe },
			Now:                func() time.Time { return now },
		}
	})

	providerConfig := func(hosted bool) {
		cfg := &stripev1alpha1.StripeProviderConfig{
			ObjectMeta: metav1.ObjectMeta{Name: configName},
			Spec:       stripev1alpha1.StripeProviderConfigSpec{PublishableKey: "pk_test_hosted"},
		}
		if hosted {
			cfg.Spec.HostedSetup = &stripev1alpha1.HostedSetupConfig{SuccessURL: successURL, CancelURL: cancelURL}
		}
		Expect(k8sClient.Create(ctx, cfg)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cfg) })
	}

	// hostedPaymentMethod creates a billing account, a Hosted payment
	// method and its StripePaymentMethod with the cleanup finalizer
	// already on, as the watcher and first reconcile leave them.
	hostedPaymentMethod := func() (*billingv1alpha1.PaymentMethod, *stripev1alpha1.StripePaymentMethod) {
		ba := &billingv1alpha1.BillingAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "acme", Namespace: ns},
			Spec: billingv1alpha1.BillingAccountSpec{
				CurrencyCode: "USD",
				ContactInfo:  &billingv1alpha1.BillingContactInfo{Email: "billing@example.com"},
			},
		}
		Expect(k8sClient.Create(ctx, ba)).To(Succeed())

		pm := &billingv1alpha1.PaymentMethod{
			ObjectMeta: metav1.ObjectMeta{Name: "pm-card", Namespace: ns},
			Spec: billingv1alpha1.PaymentMethodSpec{
				BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: "acme"},
				DisplayName:       "Card",
				Collection:        billingv1alpha1.PaymentMethodCollectionHosted,
			},
		}
		Expect(k8sClient.Create(ctx, pm)).To(Succeed())
		pm.Status.Phase = billingv1alpha1.PaymentMethodPhasePending
		Expect(k8sClient.Status().Update(ctx, pm)).To(Succeed())

		spm := &stripev1alpha1.StripePaymentMethod{
			ObjectMeta: metav1.ObjectMeta{
				Name: pm.Name, Namespace: ns,
				Finalizers: []string{stripePaymentMethodFinalizer},
			},
			Spec: stripev1alpha1.StripePaymentMethodSpec{
				PaymentMethodRef: stripev1alpha1.PaymentMethodLocalRef{Name: pm.Name},
			},
		}
		Expect(k8sClient.Create(ctx, spm)).To(Succeed())
		return pm, spm
	}

	// setupLink creates the PaymentMethodSetupLink billing would create.
	setupLink := func(pm *billingv1alpha1.PaymentMethod) *billingv1alpha1.PaymentMethodSetupLink {
		link := &billingv1alpha1.PaymentMethodSetupLink{
			ObjectMeta: metav1.ObjectMeta{Name: pm.Name, Namespace: pm.Namespace},
			Spec: billingv1alpha1.PaymentMethodSetupLinkSpec{
				PaymentMethodRef: billingv1alpha1.PaymentMethodSetupLinkPaymentMethodRef{Name: pm.Name},
			},
		}
		Expect(k8sClient.Create(ctx, link)).To(Succeed())
		return link
	}

	reconcileSPM := func(spm *stripev1alpha1.StripePaymentMethod) reconcile.Result {
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(spm)})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	get := func(obj client.Object) {
		ExpectWithOffset(1, k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
	}

	It("opens a Checkout session and puts its link on the setup link", func() {
		providerConfig(true)
		pm, spm := hostedPaymentMethod()
		link := setupLink(pm)

		res := reconcileSPM(spm)
		Expect(res.RequeueAfter).To(Equal(checkoutSessionTTL - checkoutSessionRenewBefore))

		Expect(stripe.created).To(HaveLen(1))
		p := stripe.created[0]
		Expect(p.CustomerID).To(Equal("cus_hosted"))
		Expect(p.StripePaymentMethodNamespace).To(Equal(ns))
		Expect(p.StripePaymentMethodName).To(Equal(spm.Name))
		Expect(p.SuccessURL).To(Equal(successURL))
		Expect(p.CancelURL).To(Equal(cancelURL))
		Expect(p.ExpiresAt).To(Equal(now.Add(checkoutSessionTTL)))

		get(link)
		Expect(link.Status.URL).To(Equal("https://checkout.stripe.com/c/pay/cs_test_1"))
		Expect(link.Status.ExpiresAt).NotTo(BeNil())
		Expect(link.Status.ExpiresAt.Time).To(BeTemporally("==", now.Add(checkoutSessionTTL)))

		get(spm)
		Expect(spm.Status.Phase).To(Equal(stripev1alpha1.StripePaymentMethodPhaseAwaitingConfirmation))
		Expect(spm.Status.StripeCustomerID).To(Equal("cus_hosted"))
		Expect(spm.Status.CheckoutSession).NotTo(BeNil())
		Expect(spm.Status.CheckoutSession.ID).To(Equal("cs_test_1"))
		Expect(spm.Status.SetupIntent).To(BeNil(), "a hosted payment method has no SetupIntent until the card is added")

		get(pm)
		Expect(pm.Status.Phase).To(Equal(billingv1alpha1.PaymentMethodPhaseAwaitingConfirmation))
	})

	It("waits for billing to create the setup link", func() {
		providerConfig(true)
		_, spm := hostedPaymentMethod()

		res := reconcileSPM(spm)
		Expect(res.RequeueAfter).To(Equal(setupLinkWait))
		Expect(stripe.created).To(BeEmpty())
	})

	It("keeps handing out an open session", func() {
		providerConfig(true)
		pm, spm := hostedPaymentMethod()
		setupLink(pm)
		reconcileSPM(spm)

		now = now.Add(time.Hour)
		get(spm)
		res := reconcileSPM(spm)
		Expect(stripe.created).To(HaveLen(1), "no new session while the first is open")
		Expect(stripe.expired).To(BeEmpty())
		Expect(res.RequeueAfter).To(Equal(checkoutSessionTTL - checkoutSessionRenewBefore - time.Hour))
	})

	It("puts the open session's link back on a setup link that lost it", func() {
		providerConfig(true)
		pm, spm := hostedPaymentMethod()
		link := setupLink(pm)
		reconcileSPM(spm)

		get(link)
		link.Status = billingv1alpha1.PaymentMethodSetupLinkStatus{}
		Expect(k8sClient.Status().Update(ctx, link)).To(Succeed())

		get(spm)
		reconcileSPM(spm)
		Expect(stripe.created).To(HaveLen(1))
		get(link)
		Expect(link.Status.URL).To(Equal("https://checkout.stripe.com/c/pay/cs_test_1"))
	})

	It("replaces a session that's about to expire", func() {
		providerConfig(true)
		pm, spm := hostedPaymentMethod()
		link := setupLink(pm)
		reconcileSPM(spm)

		now = now.Add(checkoutSessionTTL - checkoutSessionRenewBefore + time.Second)
		get(spm)
		reconcileSPM(spm)

		Expect(stripe.expired).To(Equal([]string{"cs_test_1"}))
		Expect(stripe.created).To(HaveLen(2))
		get(link)
		Expect(link.Status.URL).To(Equal("https://checkout.stripe.com/c/pay/cs_test_2"))
		get(spm)
		Expect(spm.Status.CheckoutSession.ID).To(Equal("cs_test_2"))
	})

	It("doesn't open another session once the card has been added", func() {
		providerConfig(true)
		pm, spm := hostedPaymentMethod()
		link := setupLink(pm)
		reconcileSPM(spm)

		// The person finished the page, but the webhook hasn't arrived
		// and the link lost its URL meanwhile.
		stripe.sessions["cs_test_1"].Status = "complete"
		get(link)
		link.Status = billingv1alpha1.PaymentMethodSetupLinkStatus{}
		Expect(k8sClient.Status().Update(ctx, link)).To(Succeed())

		get(spm)
		reconcileSPM(spm)
		Expect(stripe.created).To(HaveLen(1))
		Expect(stripe.expired).To(BeEmpty())
	})

	It("fails the payment method when no hosted page is configured", func() {
		providerConfig(false)
		pm, spm := hostedPaymentMethod()
		setupLink(pm)

		reconcileSPM(spm)
		Expect(stripe.created).To(BeEmpty())

		get(spm)
		Expect(spm.Status.Phase).To(Equal(stripev1alpha1.StripePaymentMethodPhaseFailed))
		Expect(spm.Status.FailureReason).To(Equal(reasonHostedCollectionUnsupported))
		get(pm)
		Expect(pm.Status.Phase).To(Equal(billingv1alpha1.PaymentMethodPhaseFailed))
		Expect(pm.Status.FailureReason).To(Equal(reasonHostedCollectionUnsupported))
	})
})
