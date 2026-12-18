// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"
)

const (
	madeNS       = "organization-acme"
	madeAccount  = "acme-account"
	madeCustomer = "cus_acme"
)

// fakeCustomerInvoices stands in for Stripe.
type fakeCustomerInvoices struct {
	invoices []stripeinternal.CustomerInvoice
	listErr  error
	listed   int
	metadata map[string]map[string]string
	payments map[string][]stripeinternal.PaymentResult
}

func (f *fakeCustomerInvoices) ListCustomerInvoices(_ context.Context, customerID string) ([]stripeinternal.CustomerInvoice, error) {
	f.listed++
	if f.listErr != nil {
		return nil, f.listErr
	}
	if customerID != madeCustomer {
		return nil, nil
	}
	return slices.Clone(f.invoices), nil
}

func (f *fakeCustomerInvoices) SetInvoiceMetadata(_ context.Context, invoiceID string, metadata map[string]string) error {
	if f.metadata == nil {
		f.metadata = map[string]map[string]string{}
	}
	f.metadata[invoiceID] = metadata
	// Stripe has it from now on.
	for i := range f.invoices {
		if f.invoices[i].ID == invoiceID {
			md := map[string]string{}
			for k, v := range f.invoices[i].Metadata {
				md[k] = v
			}
			for k, v := range metadata {
				md[k] = v
			}
			f.invoices[i].Metadata = md
		}
	}
	return nil
}

func (f *fakeCustomerInvoices) InvoicePayments(_ context.Context, invoiceID string) ([]stripeinternal.PaymentResult, error) {
	return f.payments[invoiceID], nil
}

// customerInvoice is a Stripe invoice of acme's, created on 3 November
// 2026, as Stripe lists it.
func customerInvoice(id, status string, total int64) stripeinternal.CustomerInvoice {
	created := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	inv := stripeinternal.CustomerInvoice{
		ID:               id,
		Number:           "ACME-" + strings.TrimPrefix(id, "in_"),
		Status:           status,
		Currency:         "USD",
		Total:            total,
		AmountDue:        total,
		AmountRemaining:  total,
		Created:          created,
		PeriodStart:      created,
		PeriodEnd:        created,
		HostedInvoiceURL: "https://invoice.stripe.com/i/" + id,
	}
	switch status {
	case stripeinternal.InvoiceStatusPaid:
		inv.AmountPaid, inv.AmountRemaining = total, 0
		paidAt := created.Add(time.Hour)
		inv.PaidAt = &paidAt
	case stripeinternal.InvoiceStatusDraft:
		inv.Number, inv.HostedInvoiceURL = "", ""
	}
	return inv
}

func madeBillingAccount() *billingv1alpha1.BillingAccount {
	return &billingv1alpha1.BillingAccount{
		ObjectMeta: metav1.ObjectMeta{Name: madeAccount, Namespace: madeNS, UID: "acme-uid"},
		Spec:       billingv1alpha1.BillingAccountSpec{CurrencyCode: "USD"},
	}
}

// madeStripeCustomer is the account's StripeCustomer, controlled by the
// account with uid.
func madeStripeCustomer(uid types.UID) *stripev1alpha1.StripeCustomer {
	return &stripev1alpha1.StripeCustomer{
		ObjectMeta: metav1.ObjectMeta{
			Name: madeAccount, Namespace: madeNS,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: billingv1alpha1.GroupVersion.String(), Kind: "BillingAccount",
				Name: madeAccount, UID: uid, Controller: ptr.To(true),
			}},
		},
		Spec:   stripev1alpha1.StripeCustomerSpec{BillingAccountRef: stripev1alpha1.BillingAccountLocalRef{Name: madeAccount}},
		Status: stripev1alpha1.StripeCustomerStatus{StripeCustomerID: madeCustomer},
	}
}

// openMeterInvoiceFor is the Invoice openmeter-provider made for OpenMeter's
// invoice omID, issued in Stripe as stripeID, as it last left it: open.
func openMeterInvoiceFor(omID, stripeID string) *billingv1alpha1.Invoice {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	return &billingv1alpha1.Invoice{
		ObjectMeta: metav1.ObjectMeta{
			Name: madeAccount + "-2026-10-0123456789", Namespace: madeNS,
			Annotations: map[string]string{
				OpenMeterInvoiceKeyAnnotation: omID,
				StripeInvoiceKeyAnnotation:    stripeID,
			},
		},
		Spec: billingv1alpha1.InvoiceSpec{
			BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: madeAccount},
			Period:            billingv1alpha1.InvoicePeriod{Start: metav1.NewTime(start), End: metav1.NewTime(start.AddDate(0, 1, 0).Add(-time.Second))},
		},
		Status: billingv1alpha1.InvoiceStatus{
			Phase: billingv1alpha1.InvoicePhaseOpen, CurrencyCode: "USD", Total: "2000.00", AmountPaid: "0", AmountDue: "2000.00",
			Conditions: []metav1.Condition{{
				Type: billingv1alpha1.InvoiceConditionReady, Status: metav1.ConditionTrue, Reason: "Open",
				Message: "Invoice projected from OpenMeter with status issued", LastTransitionTime: metav1.Now(),
			}},
		},
	}
}

type madeWorld struct {
	r       *StripeMadeInvoiceReconciler
	client  client.Client
	stripe  *fakeCustomerInvoices
	events  *record.FakeRecorder
	account *billingv1alpha1.BillingAccount
}

func newMadeWorld(t *testing.T, invoices []stripeinternal.CustomerInvoice, objs ...client.Object) *madeWorld {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := billingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := stripev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	account := madeBillingAccount()
	objs = append(objs, account, madeStripeCustomer(account.UID))
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&billingv1alpha1.Invoice{}, &stripev1alpha1.StripeInvoice{}, &stripev1alpha1.StripeCustomer{}).
		Build()
	stripe := &fakeCustomerInvoices{invoices: invoices}
	events := record.NewFakeRecorder(50)
	r := &StripeMadeInvoiceReconciler{
		Client:                cl,
		Recorder:              events,
		KeepOpenMeterInvoices: true,
		stripeClientFactory:   func() stripeMadeInvoicesAPI { return stripe },
	}
	return &madeWorld{r: r, client: cl, stripe: stripe, events: events, account: account}
}

func (w *madeWorld) reconcile(t *testing.T, passes int) reconcile.Result {
	t.Helper()
	var res reconcile.Result
	for pass := 1; pass <= passes; pass++ {
		var err error
		res, err = w.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: madeNS, Name: madeAccount}})
		if err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	return res
}

// byStripeID lists the Invoices by the Stripe invoice id on them.
func (w *madeWorld) byStripeID(t *testing.T) map[string]billingv1alpha1.Invoice {
	t.Helper()
	var list billingv1alpha1.InvoiceList
	if err := w.client.List(context.Background(), &list); err != nil {
		t.Fatalf("list Invoices: %v", err)
	}
	out := map[string]billingv1alpha1.Invoice{}
	for _, inv := range list.Items {
		if id := inv.Annotations[StripeInvoiceKeyAnnotation]; id != "" {
			out[id] = inv
		}
	}
	return out
}

// recorded drains the events recorded so far, as "type reason".
func (w *madeWorld) recorded() []string {
	var out []string
	for {
		select {
		case e := <-w.events.Events:
			fields := strings.Fields(e)
			out = append(out, fields[0]+" "+fields[1])
		default:
			return out
		}
	}
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Staff correct an invoice by voiding OpenMeter's in Stripe and creating a
// replacement there. Milo shows both, and the replacement is what's owed.
func TestStripeMadeInvoices_VoidAndReissueInStripe(t *testing.T) {
	original := openMeterInvoiceFor("01ORIGINAL", "in_original")
	voided := customerInvoice("in_original", stripeinternal.InvoiceStatusVoid, 200000)
	voided.AmountRemaining = 0
	voided.Metadata = map[string]string{stripeinternal.MetadataOpenMeterInvoiceID: "01ORIGINAL"}
	replacement := customerInvoice("in_replacement", stripeinternal.InvoiceStatusOpen, 180000)
	due := time.Now().UTC().AddDate(0, 0, 30).Truncate(time.Second)
	replacement.DueDate = &due

	w := newMadeWorld(t, []stripeinternal.CustomerInvoice{voided, replacement}, original)
	if res := w.reconcile(t, 2); res.RequeueAfter != stripeMadeInvoicesResync {
		t.Errorf("requeue after %s, want %s", res.RequeueAfter, stripeMadeInvoicesResync)
	}

	got := w.byStripeID(t)
	if len(got) != 2 {
		t.Fatalf("Invoices for Stripe invoices %v, want the original and its replacement", keys(got))
	}
	if obj := got["in_original"]; obj.Name != original.Name || obj.Annotations[OpenMeterInvoiceKeyAnnotation] != "01ORIGINAL" ||
		obj.Status.Phase != billingv1alpha1.InvoicePhaseVoid || obj.Status.AmountDue != "0" || obj.Status.Total != "2000.00" {
		t.Errorf("original: %s annotations %v phase %s due %s total %s, want OpenMeter's, Void, nothing owed, OpenMeter's total",
			obj.Name, obj.Annotations, obj.Status.Phase, obj.Status.AmountDue, obj.Status.Total)
	}

	obj := got["in_replacement"]
	// openmeter-provider's name for it, so one it made is found, not
	// made again.
	if obj.Name != madeAccount+"-2026-11-6032c3983d" {
		t.Errorf("replacement named %q, want %s-2026-11-6032c3983d", obj.Name, madeAccount)
	}
	if obj.Annotations[OpenMeterInvoiceKeyAnnotation] != "" || obj.Annotations[StripeInvoiceNumberAnnotation] != "ACME-replacement" {
		t.Errorf("replacement annotations = %v, want only Stripe's id and number", obj.Annotations)
	}
	if len(obj.OwnerReferences) != 1 || obj.OwnerReferences[0].UID != w.account.UID || *obj.OwnerReferences[0].Controller {
		t.Errorf("owners = %+v, want the account, not as controller", obj.OwnerReferences)
	}
	if obj.Status.Phase != billingv1alpha1.InvoicePhaseOpen || obj.Status.Total != "1800.00" ||
		obj.Status.AmountDue != "1800.00" || obj.Status.AmountPaid != "0.00" ||
		obj.Status.DueDate == nil || !obj.Status.DueDate.Time.Equal(due) ||
		obj.Status.DocumentURI != "https://invoice.stripe.com/i/in_replacement" ||
		obj.Status.Number != "ACME-replacement" || obj.Status.CurrencyCode != "USD" {
		t.Errorf("replacement status = %+v", obj.Status)
	}
	if !obj.Spec.Period.Start.Time.Equal(replacement.Created) || !obj.Spec.Period.End.Time.Equal(replacement.Created) {
		t.Errorf("replacement period %s..%s, want its creation", obj.Spec.Period.Start.Time, obj.Spec.Period.End.Time)
	}
	cond := apimeta.FindStatusCondition(obj.Status.Conditions, billingv1alpha1.InvoiceConditionReady)
	if cond == nil || cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, "created in Stripe (ACME-replacement") {
		t.Errorf("Ready = %+v", cond)
	}

	// Both Stripe invoices name their Invoice.
	for id, want := range map[string]string{"in_original": original.Name, "in_replacement": obj.Name} {
		md := w.stripe.metadata[id]
		if md[stripeinternal.MetadataMiloInvoice] != want || md[stripeinternal.MetadataMiloBillingAccount] != madeAccount {
			t.Errorf("metadata written onto %s = %v, want milo_invoice %s", id, md, want)
		}
	}
	if got, want := w.recorded(), []string{"Normal InvoiceVoided", "Normal InvoiceIssued"}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}

func TestStripeMadeInvoices_KeepsOpenMetersInvoiceInStep(t *testing.T) {
	original := openMeterInvoiceFor("01OPEN", "in_om")
	credited := customerInvoice("in_om", stripeinternal.InvoiceStatusOpen, 200000)
	// A $500 credit note and a $300 payment.
	credited.AmountDue, credited.AmountPaid, credited.AmountRemaining = 150000, 30000, 120000
	credited.Metadata = map[string]string{stripeinternal.MetadataOpenMeterInvoiceID: "01OPEN"}

	w := newMadeWorld(t, []stripeinternal.CustomerInvoice{credited}, original)
	w.reconcile(t, 2)

	got := w.byStripeID(t)
	if len(got) != 1 {
		t.Fatalf("Invoices %v, want only OpenMeter's: its Stripe invoice isn't another one", keys(got))
	}
	obj := got["in_om"]
	if obj.Status.Total != "2000.00" || obj.Status.AmountPaid != "300.00" || obj.Status.AmountDue != "1200.00" {
		t.Errorf("total/paid/due = %s/%s/%s, want 2000.00/300.00/1200.00", obj.Status.Total, obj.Status.AmountPaid, obj.Status.AmountDue)
	}
	if obj.Annotations[StripeInvoiceNumberAnnotation] != "ACME-om" || obj.Status.Number != "ACME-om" {
		t.Errorf("number annotation %q, status %q, want the Stripe invoice's", obj.Annotations[StripeInvoiceNumberAnnotation], obj.Status.Number)
	}
	if cond := apimeta.FindStatusCondition(obj.Status.Conditions, billingv1alpha1.InvoiceConditionReady); cond.Message != original.Status.Conditions[0].Message {
		t.Errorf("Ready message = %q, want openmeter-provider's left alone while the phase is the same", cond.Message)
	}
	if got, want := w.recorded(), []string{"Normal InvoicePartiallyPaid"}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}

	// Then paid.
	paid := customerInvoice("in_om", stripeinternal.InvoiceStatusPaid, 200000)
	paid.AmountPaid = 150000
	paid.Metadata = credited.Metadata
	w.stripe.invoices = []stripeinternal.CustomerInvoice{paid}
	w.reconcile(t, 1)
	obj = w.byStripeID(t)["in_om"]
	cond := apimeta.FindStatusCondition(obj.Status.Conditions, billingv1alpha1.InvoiceConditionReady)
	if obj.Status.Phase != billingv1alpha1.InvoicePhasePaid || obj.Status.AmountDue != "0" || obj.Status.AmountPaid != "1500.00" ||
		obj.Status.PaidAt == nil || !obj.Status.PaidAt.Time.Equal(*paid.PaidAt) || cond.Reason != "Paid" {
		t.Errorf("status = %+v, want Paid when Stripe says, nothing due", obj.Status)
	}
	if got, want := w.recorded(), []string{"Normal InvoicePaymentSucceeded"}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}

// Until openmeter-provider stops keeping OpenMeter's invoices, theirs are
// left to it, and still never taken for invoices made in Stripe.
func TestStripeMadeInvoices_OpenMetersInvoicesLeftToOpenMeterProvider(t *testing.T) {
	original := openMeterInvoiceFor("01OPEN", "in_om")
	paid := customerInvoice("in_om", stripeinternal.InvoiceStatusPaid, 200000)
	paid.Metadata = map[string]string{stripeinternal.MetadataOpenMeterInvoiceID: "01OPEN"}
	staffs := customerInvoice("in_staff", stripeinternal.InvoiceStatusOpen, 5000)

	w := newMadeWorld(t, []stripeinternal.CustomerInvoice{paid, staffs}, original)
	w.r.KeepOpenMeterInvoices = false
	before := w.byStripeID(t)["in_om"]
	w.reconcile(t, 1)

	got := w.byStripeID(t)
	if got, want := keys(got), []string{"in_om", "in_staff"}; !slices.Equal(got, want) {
		t.Errorf("Invoices for Stripe invoices %v, want %v", got, want)
	}
	if after := got["in_om"]; after.ResourceVersion != before.ResourceVersion || after.Status.Phase != billingv1alpha1.InvoicePhaseOpen {
		t.Errorf("OpenMeter's Invoice written (%s, phase %s), want it left to openmeter-provider", after.ResourceVersion, after.Status.Phase)
	}
}

func TestStripeMadeInvoices_WhichStripeInvoicesAreStaffs(t *testing.T) {
	// OpenMeter is still issuing this one: its Stripe invoice exists, but
	// no Invoice names it yet.
	issuing := customerInvoice("in_issuing", stripeinternal.InvoiceStatusOpen, 5000)
	issuing.Metadata = map[string]string{stripeinternal.MetadataOpenMeterInvoiceID: "01ISSUING"}
	// A revision staff made of OpenMeter's invoice carries its metadata.
	original := openMeterInvoiceFor("01ORIGINAL", "in_original")
	original.Status.Phase = billingv1alpha1.InvoicePhaseVoid
	voided := customerInvoice("in_original", stripeinternal.InvoiceStatusVoid, 5000)
	voided.Metadata = map[string]string{stripeinternal.MetadataOpenMeterInvoiceID: "01ORIGINAL"}
	revision := customerInvoice("in_revision", stripeinternal.InvoiceStatusOpen, 4000)
	revision.Metadata = voided.Metadata
	draft := customerInvoice("in_draft", stripeinternal.InvoiceStatusDraft, 9900)

	w := newMadeWorld(t, []stripeinternal.CustomerInvoice{issuing, voided, revision, draft}, original)
	w.reconcile(t, 1)

	got := w.byStripeID(t)
	if got, want := keys(got), []string{"in_original", "in_revision"}; !slices.Equal(got, want) {
		t.Errorf("Invoices for Stripe invoices %v, want %v: OpenMeter's own and the revision", got, want)
	}
	if _, ok := w.stripe.metadata["in_draft"]; ok {
		t.Error("wrote metadata onto a draft")
	}
	if _, ok := w.stripe.metadata["in_issuing"]; ok {
		t.Error("wrote metadata onto OpenMeter's invoice that has no Invoice")
	}
}

// billingWrote is the StripeInvoice stripe-provider wrote for an invoice
// billing built, as Stripe invoice id.
func billingWrote(id string) *stripev1alpha1.StripeInvoice {
	return &stripev1alpha1.StripeInvoice{
		ObjectMeta: metav1.ObjectMeta{Name: "billing-acme-2027-01-15", Namespace: madeNS},
		Spec: stripev1alpha1.StripeInvoiceSpec{
			BillingAccountRef: stripev1alpha1.BillingAccountLocalRef{Name: madeAccount},
			Purpose:           stripev1alpha1.StripeInvoicePurposeInvoice,
			Source:            &stripev1alpha1.StripeInvoiceSource{System: stripev1alpha1.StripeInvoiceSourceBilling, InvoiceID: "acme-2027-01-15"},
		},
		Status: stripev1alpha1.StripeInvoiceStatus{InvoiceID: id},
	}
}

func TestStripeMadeInvoices_SkipsBillingsInvoices(t *testing.T) {
	written := customerInvoice("in_billing", stripeinternal.InvoiceStatusOpen, 190900)
	written.Metadata = map[string]string{stripeinternal.MetadataMiloInvoice: "acme-2027-01-15"}
	// A revision staff made of it is theirs, and gets an Invoice.
	revision := customerInvoice("in_billing_revision", stripeinternal.InvoiceStatusOpen, 180000)
	revision.Metadata = written.Metadata

	w := newMadeWorld(t, []stripeinternal.CustomerInvoice{written, revision}, billingWrote("in_billing"))
	w.reconcile(t, 1)

	got := w.byStripeID(t)
	if got, want := keys(got), []string{"in_billing_revision"}; !slices.Equal(got, want) {
		t.Errorf("Invoices for Stripe invoices %v, want %v", got, want)
	}
	if _, ok := w.stripe.metadata["in_billing"]; ok {
		t.Error("rewrote the metadata of billing's invoice")
	}
}

func TestStripeMadeInvoices_StripeInvoicesUnreadable(t *testing.T) {
	// Listing StripeInvoices fails: nothing new is made, since it might be
	// billing's, but what's already there is kept up to date.
	projected := customerInvoice("in_projected", stripeinternal.InvoiceStatusOpen, 5000)
	unknown := customerInvoice("in_unknown", stripeinternal.InvoiceStatusOpen, 7000)
	w := newMadeWorld(t, []stripeinternal.CustomerInvoice{projected})
	w.reconcile(t, 1)
	name := w.byStripeID(t)["in_projected"].Name

	paid := customerInvoice("in_projected", stripeinternal.InvoiceStatusPaid, 5000)
	w.stripe.invoices = []stripeinternal.CustomerInvoice{paid, unknown}
	w.r.Client = interceptor.NewClient(w.client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*stripev1alpha1.StripeInvoiceList); ok {
				return errors.New("etcd is having a moment")
			}
			return c.List(ctx, list, opts...)
		},
	})
	_, err := w.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: madeNS, Name: madeAccount}})
	if err == nil || !strings.Contains(err.Error(), "list StripeInvoices") {
		t.Errorf("err = %v, want the list failure", err)
	}
	got := w.byStripeID(t)
	if _, ok := got["in_unknown"]; ok || got["in_projected"].Name != name || got["in_projected"].Status.Phase != billingv1alpha1.InvoicePhasePaid {
		t.Errorf("Invoices for Stripe invoices %v (in_projected %s), want only in_projected, paid", keys(got), got["in_projected"].Status.Phase)
	}
}

func TestProjectStripeInvoiceStatus(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	pastDue := customerInvoice("in_1", stripeinternal.InvoiceStatusOpen, 1000)
	due := now.AddDate(0, 0, -1)
	pastDue.DueDate = &due
	paid := customerInvoice("in_1", stripeinternal.InvoiceStatusPaid, 1000)
	void := customerInvoice("in_1", stripeinternal.InvoiceStatusVoid, 1000)
	uncollectible := customerInvoice("in_1", stripeinternal.InvoiceStatusUncollectible, 1000)
	uncollectible.AmountPaid, uncollectible.AmountRemaining = 250, 750
	charged := customerInvoice("in_1", stripeinternal.InvoiceStatusOpen, 1000) // charged to a card: no due date

	for _, tc := range []struct {
		name             string
		inv              stripeinternal.CustomerInvoice
		phase            billingv1alpha1.InvoicePhase
		paid, due        string
		paidAtFromStripe bool
	}{
		{"past its due date", pastDue, billingv1alpha1.InvoicePhasePastDue, "0.00", "10.00", false},
		{"no due date", charged, billingv1alpha1.InvoicePhaseOpen, "0.00", "10.00", false},
		{"paid", paid, billingv1alpha1.InvoicePhasePaid, "10.00", "0", true},
		{"void", void, billingv1alpha1.InvoicePhaseVoid, "0.00", "0", false},
		{"uncollectible keeps the balance", uncollectible, billingv1alpha1.InvoicePhaseVoid, "2.50", "7.50", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &billingv1alpha1.Invoice{}
			projectStripeInvoiceStatus(obj, madeBillingAccount(), &tc.inv, now)
			if obj.Status.Phase != tc.phase || obj.Status.AmountPaid != tc.paid || obj.Status.AmountDue != tc.due || obj.Status.Total != "10.00" {
				t.Errorf("phase/paid/due/total = %s/%s/%s/%s, want %s/%s/%s/10.00",
					obj.Status.Phase, obj.Status.AmountPaid, obj.Status.AmountDue, obj.Status.Total, tc.phase, tc.paid, tc.due)
			}
			if tc.paidAtFromStripe && (obj.Status.PaidAt == nil || !obj.Status.PaidAt.Time.Equal(*tc.inv.PaidAt)) {
				t.Errorf("paidAt = %v, want Stripe's %v", obj.Status.PaidAt, tc.inv.PaidAt)
			}
			if !tc.paidAtFromStripe && obj.Status.PaidAt != nil {
				t.Errorf("paidAt = %v, want none", obj.Status.PaidAt)
			}
		})
	}

	t.Run("a draft is left alone", func(t *testing.T) {
		obj := &billingv1alpha1.Invoice{}
		draft := customerInvoice("in_1", stripeinternal.InvoiceStatusDraft, 1000)
		projectStripeInvoiceStatus(obj, madeBillingAccount(), &draft, now)
		if obj.Status.Phase != "" {
			t.Errorf("phase = %s, want none", obj.Status.Phase)
		}
	})

	t.Run("another currency", func(t *testing.T) {
		inv := customerInvoice("in_1", stripeinternal.InvoiceStatusOpen, 1000)
		inv.Currency = "EUR"
		obj := &billingv1alpha1.Invoice{}
		projectStripeInvoiceStatus(obj, madeBillingAccount(), &inv, now)
		cond := apimeta.FindStatusCondition(obj.Status.Conditions, billingv1alpha1.InvoiceConditionReady)
		if cond == nil || cond.Reason != invoiceReasonCurrencyMismatch {
			t.Errorf("Ready = %+v, want CurrencyMismatch", cond)
		}
		if events := currencyMismatchEvents(obj, billingv1alpha1.InvoiceStatus{}); len(events) != 1 || !events[0].staffOnly {
			t.Errorf("events = %+v, want one, for staff", events)
		}
	})
}

func TestStripeMadeInvoices_PaidVoidedAndGoneMissing(t *testing.T) {
	inv := customerInvoice("in_manual", stripeinternal.InvoiceStatusOpen, 5000)
	w := newMadeWorld(t, []stripeinternal.CustomerInvoice{inv})
	w.reconcile(t, 1)
	if got, want := w.recorded(), []string{"Normal InvoiceIssued"}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}

	// Paid in Stripe.
	w.stripe.invoices[0] = customerInvoice("in_manual", stripeinternal.InvoiceStatusPaid, 5000)
	w.reconcile(t, 2)
	obj := w.byStripeID(t)["in_manual"]
	if obj.Status.Phase != billingv1alpha1.InvoicePhasePaid || obj.Status.AmountDue != "0" || obj.Status.AmountPaid != "50.00" {
		t.Errorf("phase %s paid %s due %s, want Paid with nothing owed", obj.Status.Phase, obj.Status.AmountPaid, obj.Status.AmountDue)
	}
	if got, want := w.recorded(), []string{"Normal InvoicePaymentSucceeded"}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v, once", got, want)
	}

	// No longer listed for the customer: flagged, phase kept.
	w.stripe.invoices = nil
	w.reconcile(t, 1)
	obj = w.byStripeID(t)["in_manual"]
	cond := apimeta.FindStatusCondition(obj.Status.Conditions, billingv1alpha1.InvoiceConditionReady)
	if obj.Status.Phase != billingv1alpha1.InvoicePhasePaid || cond == nil || cond.Reason != invoiceReasonNotFoundInStripe {
		t.Errorf("phase %s, Ready %+v; want Paid kept and NotFoundInStripe", obj.Status.Phase, cond)
	}
}

func TestStripeMadeInvoices_Voided(t *testing.T) {
	inv := customerInvoice("in_manual", stripeinternal.InvoiceStatusOpen, 5000)
	w := newMadeWorld(t, []stripeinternal.CustomerInvoice{inv})
	w.reconcile(t, 1)
	w.recorded()

	voided := customerInvoice("in_manual", stripeinternal.InvoiceStatusVoid, 5000)
	voided.AmountRemaining = 0
	w.stripe.invoices = []stripeinternal.CustomerInvoice{voided}
	w.reconcile(t, 1)
	obj := w.byStripeID(t)["in_manual"]
	if obj.Status.Phase != billingv1alpha1.InvoicePhaseVoid || obj.Status.AmountDue != "0" {
		t.Errorf("phase %s due %s, want Void with nothing owed", obj.Status.Phase, obj.Status.AmountDue)
	}
	if got, want := w.recorded(), []string{"Normal InvoiceVoided"}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}

func TestStripeMadeInvoices_FailedPaymentRecordedOnce(t *testing.T) {
	inv := customerInvoice("in_manual", stripeinternal.InvoiceStatusOpen, 5000)
	w := newMadeWorld(t, []stripeinternal.CustomerInvoice{inv})
	w.reconcile(t, 1)
	w.recorded()
	if got := w.byStripeID(t)["in_manual"].Annotations[InvoicePaymentAttemptsReportedAnnotation]; got != "0" {
		t.Errorf("attempts reported = %q, want counting from 0", got)
	}

	// Stripe tried the card and it was declined.
	next := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	w.stripe.invoices[0].AttemptCount, w.stripe.invoices[0].NextPaymentAttempt = 1, &next
	w.stripe.payments = map[string][]stripeinternal.PaymentResult{"in_manual": {{
		ID: "inpay_1", Status: stripev1alpha1.StripeInvoicePaymentStatusFailed, Amount: 5000,
		Time: time.Date(2026, 11, 3, 13, 0, 0, 0, time.UTC), FailureReason: billingv1alpha1.DeclineReasonInsufficientFunds,
	}}}
	w.reconcile(t, 2)
	if got, want := w.recorded(), []string{"Warning InvoicePaymentFailed"}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v, once", got, want)
	}
	if got := w.byStripeID(t)["in_manual"].Annotations[InvoicePaymentAttemptsReportedAnnotation]; got != "1" {
		t.Errorf("attempts reported = %q, want 1", got)
	}
}

// An Invoice openmeter-provider already made and keeps is found by the
// same name and annotations: nothing is made again, and an Invoice it
// already brought up to date is left as it is.
func TestStripeMadeInvoices_TakesOverOpenMeterProvidersInvoices(t *testing.T) {
	inv := customerInvoice("in_replacement", stripeinternal.InvoiceStatusPaid, 180000)
	inv.Metadata = map[string]string{
		stripeinternal.MetadataMiloInvoice:        madeAccount + "-2026-11-6032c3983d",
		stripeinternal.MetadataMiloBillingAccount: madeAccount,
	}
	now := time.Now()
	existing := &billingv1alpha1.Invoice{
		ObjectMeta: metav1.ObjectMeta{
			Name: madeAccount + "-2026-11-6032c3983d", Namespace: madeNS,
			Annotations: map[string]string{
				StripeInvoiceKeyAnnotation:               "in_replacement",
				StripeInvoiceNumberAnnotation:            "ACME-replacement",
				InvoiceDocumentFetchedAtAnnotation:       now.UTC().Format(time.RFC3339),
				InvoicePaymentAttemptsReportedAnnotation: "0",
			},
		},
		Spec: billingv1alpha1.InvoiceSpec{
			BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: madeAccount},
			Period:            stripeInvoicePeriod(&inv),
		},
	}
	projectStripeInvoiceStatus(existing, madeBillingAccount(), &inv, now)
	existing.Status.DocumentURI = inv.HostedInvoiceURL

	w := newMadeWorld(t, []stripeinternal.CustomerInvoice{inv}, existing)
	before := w.byStripeID(t)["in_replacement"]
	w.reconcile(t, 1)

	got := w.byStripeID(t)
	if len(got) != 1 {
		t.Fatalf("Invoices for Stripe invoices %v, want the one already there", keys(got))
	}
	if after := got["in_replacement"]; after.ResourceVersion != before.ResourceVersion {
		t.Errorf("Invoice written again (resource version %s → %s), want it left as it is", before.ResourceVersion, after.ResourceVersion)
	}
	if events := w.recorded(); len(events) != 0 {
		t.Errorf("events = %v, want none", events)
	}
	if len(w.stripe.metadata) != 0 {
		t.Errorf("metadata written = %v, want none: Stripe has it", w.stripe.metadata)
	}
}

func TestStripeMadeInvoices_OnlyTheAccountsOwnCustomer(t *testing.T) {
	inv := customerInvoice("in_manual", stripeinternal.InvoiceStatusOpen, 5000)
	w := newMadeWorld(t, []stripeinternal.CustomerInvoice{inv})
	// The StripeCustomer was left by an earlier account with the same name.
	var sc stripev1alpha1.StripeCustomer
	if err := w.client.Get(context.Background(), types.NamespacedName{Namespace: madeNS, Name: madeAccount}, &sc); err != nil {
		t.Fatal(err)
	}
	sc.OwnerReferences[0].UID = "earlier-acme"
	if err := w.client.Update(context.Background(), &sc); err != nil {
		t.Fatal(err)
	}
	w.reconcile(t, 1)
	if w.stripe.listed != 0 || len(w.byStripeID(t)) != 0 {
		t.Errorf("listed Stripe %d times, made %v; want nothing", w.stripe.listed, keys(w.byStripeID(t)))
	}
}

func TestInvoiceObjectName_Long(t *testing.T) {
	account := strings.Repeat("a", 260)
	name := invoiceObjectName(account, time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC), "in_replacement")
	if len(name) != maxInvoiceNameLength || !strings.HasSuffix(name, "-2026-11-6032c3983d") {
		t.Errorf("name %q (%d), want %d characters ending -2026-11-6032c3983d", name, len(name), maxInvoiceNameLength)
	}
}

func TestStripeMadeInvoicesStale(t *testing.T) {
	sc := madeStripeCustomer("acme-uid")
	balance := sc.DeepCopy()
	balance.Status.Balance = "-10.00"
	refreshed := sc.DeepCopy()
	refreshed.Annotations = map[string]string{StripeCustomerInvoicesRefreshAnnotation: "evt_1"}
	newCustomer := sc.DeepCopy()
	newCustomer.Status.StripeCustomerID = "cus_new"

	for _, tc := range []struct {
		name string
		new  *stripev1alpha1.StripeCustomer
		want bool
	}{
		{"its balance", balance, false},
		{"the webhook", refreshed, true},
		{"a new customer", newCustomer, true},
	} {
		if got := stripeMadeInvoicesStale.Update(updateEvent(sc, tc.new)); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func updateEvent(old, new *stripev1alpha1.StripeCustomer) event.UpdateEvent {
	return event.UpdateEvent{ObjectOld: old, ObjectNew: new}
}
