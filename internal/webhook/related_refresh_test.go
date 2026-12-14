// SPDX-License-Identifier: AGPL-3.0-only

package webhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	"go.miloapis.com/stripe-provider/internal/controller"
)

func objectEventBody(eventID, kind, object string) []byte {
	return fmt.Appendf(nil, `{"object":"event","id":%q,"type":%q,"created":%d,"data":{"object":%s}}`, eventID, kind, sentAt, object)
}

// writtenInvoice is a StripeInvoice that wrote the Stripe invoice
// invoiceID.
func writtenInvoice(name, invoiceID string, purpose stripev1alpha1.StripeInvoicePurpose) *stripev1alpha1.StripeInvoice {
	return &stripev1alpha1.StripeInvoice{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "organization-acme"},
		Spec:       stripev1alpha1.StripeInvoiceSpec{Purpose: purpose},
		Status:     stripev1alpha1.StripeInvoiceStatus{InvoiceID: invoiceID},
	}
}

func refreshedBy(t *testing.T, c client.Client, obj client.Object, annotation string) string {
	t.Helper()
	got := obj.DeepCopyObject().(client.Object)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), got); err != nil {
		t.Fatalf("getting %s: %v", obj.GetName(), err)
	}
	return got.GetAnnotations()[annotation]
}

func TestCreditNoteEvents_RefreshTheInvoiceTheyAreAgainst(t *testing.T) {
	ours := writtenInvoice("acme-2026-12", "in_1", stripev1alpha1.StripeInvoicePurposeInvoice)
	other := writtenInvoice("acme-2026-11", "in_0", stripev1alpha1.StripeInvoicePurposeInvoice)
	draft := writtenInvoice("acme-preview", "in_1", stripev1alpha1.StripeInvoicePurposePreviewDraft)
	wh, c := newTestWebhook(t, nil, ours, other, draft)

	for i, kind := range []string{"credit_note.created", "credit_note.updated", "credit_note.voided"} {
		id := fmt.Sprintf("evt_cn_%d", i)
		body := objectEventBody(id, kind, `{"id":"cn_1","object":"credit_note","invoice":"in_1","status":"issued"}`)
		if code := deliver(t, wh, body); code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", kind, code)
		}
		if got := refreshedBy(t, c, ours, controller.StripeInvoiceRefreshAnnotation); got != id {
			t.Errorf("%s: refresh annotation = %q, want %q", kind, got, id)
		}
	}
	for _, untouched := range []*stripev1alpha1.StripeInvoice{other, draft} {
		if got := refreshedBy(t, c, untouched, controller.StripeInvoiceRefreshAnnotation); got != "" {
			t.Errorf("%s was refreshed by %q: it isn't the invoice the credit note is against", untouched.Name, got)
		}
	}

	// A credit note against an invoice nothing here wrote.
	if code := deliver(t, wh, objectEventBody("evt_cn_x", "credit_note.created", `{"id":"cn_9","object":"credit_note","invoice":"in_staff"}`)); code != http.StatusOK {
		t.Errorf("status = %d for someone else's credit note, want 200", code)
	}
}

func TestRefundAndDisputeEvents_RefreshTheInvoicesTheirPaymentPaid(t *testing.T) {
	ours := writtenInvoice("acme-2026-12", "in_1", stripev1alpha1.StripeInvoicePurposeInvoice)
	other := writtenInvoice("acme-2026-11", "in_0", stripev1alpha1.StripeInvoicePurposeInvoice)
	wh, c := newTestWebhook(t, nil, ours, other)
	var asked []string
	wh.invoicesPaidBy = func(_ context.Context, paymentIntentID string) ([]string, error) {
		asked = append(asked, paymentIntentID)
		if paymentIntentID == "pi_1" {
			return []string{"in_1"}, nil
		}
		return nil, nil
	}

	events := map[string]string{
		"charge.refunded":                 `{"id":"ch_1","object":"charge","payment_intent":"pi_1","amount_refunded":20000}`,
		"charge.refund.updated":           `{"id":"re_1","object":"refund","charge":"ch_1","payment_intent":"pi_1","status":"succeeded"}`,
		"refund.created":                  `{"id":"re_1","object":"refund","charge":"ch_1","payment_intent":"pi_1","status":"pending"}`,
		"refund.updated":                  `{"id":"re_1","object":"refund","charge":"ch_1","payment_intent":"pi_1","status":"succeeded"}`,
		"refund.failed":                   `{"id":"re_1","object":"refund","charge":"ch_1","payment_intent":"pi_1","status":"failed"}`,
		"charge.dispute.created":          `{"id":"dp_1","object":"dispute","charge":"ch_1","payment_intent":"pi_1","status":"needs_response"}`,
		"charge.dispute.updated":          `{"id":"dp_1","object":"dispute","charge":"ch_1","payment_intent":"pi_1","status":"under_review"}`,
		"charge.dispute.funds_withdrawn":  `{"id":"dp_1","object":"dispute","charge":"ch_1","payment_intent":"pi_1","status":"needs_response"}`,
		"charge.dispute.funds_reinstated": `{"id":"dp_1","object":"dispute","charge":"ch_1","payment_intent":"pi_1","status":"won"}`,
		"charge.dispute.closed":           `{"id":"dp_1","object":"dispute","charge":"ch_1","payment_intent":{"id":"pi_1","object":"payment_intent"},"status":"lost"}`,
	}
	for kind, object := range events {
		id := "evt_" + kind
		if code := deliver(t, wh, objectEventBody(id, kind, object)); code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", kind, code)
		}
		if got := refreshedBy(t, c, ours, controller.StripeInvoiceRefreshAnnotation); got != id {
			t.Errorf("%s: refresh annotation = %q, want %q", kind, got, id)
		}
	}
	if got := refreshedBy(t, c, other, controller.StripeInvoiceRefreshAnnotation); got != "" {
		t.Errorf("another invoice was refreshed by %q", got)
	}

	// A refund of a payment that paid no invoice of ours, and a charge
	// with no PaymentIntent to ask about.
	asked = nil
	for i, object := range []string{
		`{"id":"re_2","object":"refund","charge":"ch_2","payment_intent":"pi_other"}`,
		`{"id":"ch_3","object":"charge","payment_intent":null}`,
	} {
		if code := deliver(t, wh, objectEventBody(fmt.Sprintf("evt_other_%d", i), "refund.updated", object)); code != http.StatusOK {
			t.Errorf("status = %d for %s, want 200", code, object)
		}
	}
	if !reflect.DeepEqual(asked, []string{"pi_other"}) {
		t.Errorf("asked Stripe about %v, want only pi_other", asked)
	}

	// Stripe can't say which invoice: the event is refused, so Stripe
	// sends it again.
	wh.invoicesPaidBy = func(context.Context, string) ([]string, error) { return nil, errors.New("stripe is down") }
	if code := deliver(t, wh, objectEventBody("evt_retry", "charge.refunded", events["charge.refunded"])); code != http.StatusInternalServerError {
		t.Errorf("status = %d when the lookup failed, want 500", code)
	}
}

func TestCustomerUpdated_RefreshesABalanceThatChanged(t *testing.T) {
	sc := &stripev1alpha1.StripeCustomer{
		ObjectMeta: metav1.ObjectMeta{Name: "acme", Namespace: "organization-acme"},
		Status:     stripev1alpha1.StripeCustomerStatus{StripeCustomerID: "cus_acme", Balance: "0.00"},
	}
	unread := &stripev1alpha1.StripeCustomer{
		ObjectMeta: metav1.ObjectMeta{Name: "globex", Namespace: "organization-globex"},
		Status:     stripev1alpha1.StripeCustomerStatus{StripeCustomerID: "cus_globex"},
	}
	wh, c := newTestWebhook(t, nil, sc, unread)
	customer := func(id string, balance int64) string {
		return fmt.Sprintf(`{"id":%q,"object":"customer","balance":%d,"name":"Acme"}`, id, balance)
	}

	// Our own update of the customer's details: the balance is the one
	// status holds, so there's nothing to read.
	if code := deliver(t, wh, objectEventBody("evt_details", "customer.updated", customer("cus_acme", 0))); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if got := refreshedBy(t, c, sc, controller.StripeCustomerRefreshAnnotation); got != "" {
		t.Errorf("refreshed by %q though the balance hadn't changed", got)
	}

	// Staff give a credit: the balance changes, which is the only word
	// Stripe sends of a balance transaction.
	if code := deliver(t, wh, objectEventBody("evt_credit", "customer.updated", customer("cus_acme", -5000))); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if got := refreshedBy(t, c, sc, controller.StripeCustomerRefreshAnnotation); got != "evt_credit" {
		t.Errorf("refresh annotation = %q, want the event's id", got)
	}

	// A customer whose balance has never been read is read, even at zero.
	if code := deliver(t, wh, objectEventBody("evt_first", "customer.updated", customer("cus_globex", 0))); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if got := refreshedBy(t, c, unread, controller.StripeCustomerRefreshAnnotation); got != "evt_first" {
		t.Errorf("refresh annotation = %q, want the event's id", got)
	}

	// Someone else's customer.
	if code := deliver(t, wh, objectEventBody("evt_else", "customer.updated", customer("cus_else", -1))); code != http.StatusOK {
		t.Errorf("status = %d for a customer that isn't ours, want 200", code)
	}
}
