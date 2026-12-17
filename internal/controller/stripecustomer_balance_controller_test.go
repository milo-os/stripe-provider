// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeBalances stands in for Stripe's customer balance.
type fakeBalances struct {
	balance *stripeinternal.CustomerBalance
	err     error
	asked   []string
}

func (f *fakeBalances) CustomerBalance(_ context.Context, customerID string) (*stripeinternal.CustomerBalance, error) {
	f.asked = append(f.asked, customerID)
	if f.err != nil {
		return nil, f.err
	}
	return f.balance, nil
}

var _ = Describe("StripeCustomer balance", func() {
	const ns = "stripe-customer-balances"
	var stripe *fakeBalances

	reconcileBalance := func(sc *stripev1alpha1.StripeCustomer) (reconcile.Result, error) {
		r := &StripeCustomerBalanceReconciler{Client: k8sClient, stripeClientFactory: func() stripeBalanceReader { return stripe }}
		return r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(sc)})
	}
	get := func(sc *stripev1alpha1.StripeCustomer) *stripev1alpha1.StripeCustomer {
		out := &stripev1alpha1.StripeCustomer{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(sc), out)).To(Succeed())
		return out
	}
	// customer makes the account's StripeCustomer, as StripeCustomers
	// leaves it once the Stripe customer exists.
	customer := func(account, customerID string) *stripev1alpha1.StripeCustomer {
		sc := &stripev1alpha1.StripeCustomer{
			ObjectMeta: metav1.ObjectMeta{Name: account, Namespace: ns},
			Spec:       stripev1alpha1.StripeCustomerSpec{BillingAccountRef: stripev1alpha1.BillingAccountLocalRef{Name: account}},
		}
		Expect(k8sClient.Create(ctx, sc)).To(Succeed())
		sc.Status.StripeCustomerID = customerID
		apimeta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{
			Type: stripev1alpha1.StripeCustomerConditionReady, Status: metav1.ConditionTrue, Reason: "CustomerSynced",
		})
		Expect(k8sClient.Status().Update(ctx, sc)).To(Succeed())
		return sc
	}

	BeforeEach(func() {
		err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
		stripe = &fakeBalances{balance: &stripeinternal.CustomerBalance{}}
	})

	It("publishes the balance and the changes to it, and reads them again every few hours", func() {
		sc := customer("halcyon", "cus_halcyon")
		at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		stripe.balance = &stripeinternal.CustomerBalance{
			Balance: -12500,
			Transactions: []stripeinternal.BalanceTransactionResult{
				{ID: "cbtxn_1", Type: "adjustment", Amount: -10000, Time: at, Description: "Goodwill credit for the March outage"},
				{ID: "cbtxn_2", Type: "invoice_too_small", Amount: 23, Time: at.Add(time.Hour), InvoiceID: "in_4"},
				{ID: "cbtxn_3", Type: "invoice_overpaid", Amount: -2523, Time: at.Add(2 * time.Hour), InvoiceID: "in_5"},
			},
		}
		res, err := reconcileBalance(sc)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(customerBalanceRefreshInterval))
		Expect(stripe.asked).To(Equal([]string{"cus_halcyon"}))

		got := get(sc)
		Expect(got.Status.Balance).To(Equal("-125.00"), "credit, signed as Stripe signs it")
		Expect(got.Status.BalanceTransactions).To(BeComparableTo([]stripev1alpha1.StripeCustomerBalanceTransaction{
			{ID: "cbtxn_1", Type: "adjustment", Amount: "-100.00", Time: metav1.NewTime(at), Description: "Goodwill credit for the March outage"},
			{ID: "cbtxn_2", Type: "invoice_too_small", Amount: "0.23", Time: metav1.NewTime(at.Add(time.Hour)), Invoice: "in_4"},
			{ID: "cbtxn_3", Type: "invoice_overpaid", Amount: "-25.23", Time: metav1.NewTime(at.Add(2 * time.Hour)), Invoice: "in_5"},
		}))
		// The rest of the status is someone else's, and left as it was.
		Expect(got.Status.StripeCustomerID).To(Equal("cus_halcyon"))
		Expect(apimeta.IsStatusConditionTrue(got.Status.Conditions, stripev1alpha1.StripeCustomerConditionReady)).To(BeTrue())

		// The credit is used up on the next invoice.
		stripe.balance.Balance = 0
		stripe.balance.Transactions = append(stripe.balance.Transactions, stripeinternal.BalanceTransactionResult{
			ID: "cbtxn_4", Type: "applied_to_invoice", Amount: 12500, Time: at.Add(30 * 24 * time.Hour), InvoiceID: "in_6",
		}, stripeinternal.BalanceTransactionResult{
			ID: "cbtxn_5", Type: "adjustment", Amount: -4000, Time: at.Add(31 * 24 * time.Hour), AccountCredit: true,
		}, stripeinternal.BalanceTransactionResult{
			ID: "cbtxn_6", Type: "credit_note", Amount: -2000, Time: at.Add(32 * 24 * time.Hour), InvoiceID: "in_5", CreditNoteID: "cn_1",
		})
		_, err = reconcileBalance(sc)
		Expect(err).NotTo(HaveOccurred())
		got = get(sc)
		Expect(got.Status.Balance).To(Equal("0.00"), "read, and nothing owed either way")
		Expect(got.Status.BalanceTransactions).To(HaveLen(6))
		Expect(got.Status.BalanceTransactions[3].Amount).To(Equal("125.00"))
		Expect(got.Status.BalanceTransactions[3].AccountCredit).To(BeFalse())
		Expect(got.Status.BalanceTransactions[4].AccountCredit).To(BeTrue(), "account credit for an invoice")
		Expect(got.Status.BalanceTransactions[5].CreditNote).To(Equal("cn_1"))

		// Unchanged in Stripe: nothing is written.
		version := got.ResourceVersion
		_, err = reconcileBalance(sc)
		Expect(err).NotTo(HaveOccurred())
		Expect(get(sc).ResourceVersion).To(Equal(version))
	})

	It("waits for the Stripe customer, and leaves one deleted in Stripe alone", func() {
		sc := &stripev1alpha1.StripeCustomer{
			ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: ns},
			Spec:       stripev1alpha1.StripeCustomerSpec{BillingAccountRef: stripev1alpha1.BillingAccountLocalRef{Name: "pending"}},
		}
		Expect(k8sClient.Create(ctx, sc)).To(Succeed())
		res, err := reconcileBalance(sc)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())
		Expect(stripe.asked).To(BeEmpty(), "no Stripe customer to ask about")
		Expect(get(sc).Status.Balance).To(BeEmpty(), "not read yet")

		gone := customer("gone", "cus_gone")
		stripe.err = fmt.Errorf("%w: cus_gone", stripeinternal.ErrCustomerDeleted)
		res, err = reconcileBalance(gone)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())

		stripe.err = errors.New("stripe is down")
		_, err = reconcileBalance(gone)
		Expect(err).To(HaveOccurred(), "retried")
	})

	It("reads the balance when the customer is published or the webhook asks, and not for its own writes", func() {
		sc := &stripev1alpha1.StripeCustomer{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
		passes := func(change func(*stripev1alpha1.StripeCustomer)) bool {
			changed := sc.DeepCopy()
			change(changed)
			return customerBalanceStale.Update(event.UpdateEvent{ObjectOld: sc, ObjectNew: changed})
		}
		Expect(customerBalanceStale.Create(event.CreateEvent{Object: sc})).To(BeTrue())
		Expect(passes(func(c *stripev1alpha1.StripeCustomer) { c.Status.StripeCustomerID = "cus_acme" })).To(BeTrue())
		Expect(passes(func(c *stripev1alpha1.StripeCustomer) {
			c.Annotations = map[string]string{StripeCustomerRefreshAnnotation: "evt_1"}
		})).To(BeTrue())
		Expect(passes(func(c *stripev1alpha1.StripeCustomer) { c.Status.Balance = "-125.00" })).To(BeFalse())
		Expect(passes(func(c *stripev1alpha1.StripeCustomer) { c.Status.CustomerNumber = 7 })).To(BeFalse())

		sc.Status.Balance = "-125.00"
		Expect(StripeCustomerBalanceIs(sc, -12500)).To(BeTrue())
		Expect(StripeCustomerBalanceIs(sc, 0)).To(BeFalse())
		Expect(StripeCustomerBalanceIs(&stripev1alpha1.StripeCustomer{}, 0)).To(BeFalse(), "a balance never read isn't known to be zero")
	})
})
