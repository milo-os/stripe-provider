// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestListCustomerInvoices(t *testing.T) {
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/invoices" || r.URL.Query().Get("customer") != "cus_acme" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		pages = append(pages, r.URL.Query().Get("starting_after"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("starting_after") == "" {
			_, _ = w.Write([]byte(`{"object":"list","has_more":true,"data":[{"id":"in_staff","object":"invoice",
				"number":"ACME-0002","status":"paid","currency":"usd","total":180000,"amount_due":180000,
				"amount_paid":180000,"amount_remaining":0,"created":1793793600,"period_start":1793793600,
				"period_end":1793793600,"due_date":1796385600,"hosted_invoice_url":"https://invoice.stripe.com/i/in_staff",
				"metadata":{"milo_invoice":"acme-2026-11-6032c3983d"},"status_transitions":{"paid_at":1793797200},
				"attempt_count":1,"next_payment_attempt":null}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","has_more":false,"data":[{"id":"in_draft","object":"invoice","status":"draft",
			"currency":"usd","created":1793700000}]}`))
	}))
	defer srv.Close()

	got, err := newClientForBackend(t, srv.URL).ListCustomerInvoices(context.Background(), "cus_acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || len(pages) != 2 || pages[1] != "in_staff" {
		t.Fatalf("got %d invoices over pages %v, want 2 over two pages", len(got), pages)
	}
	inv := got[0]
	if inv.ID != "in_staff" || inv.Number != "ACME-0002" || inv.Status != InvoiceStatusPaid || inv.Currency != "USD" ||
		inv.Total != 180000 || inv.AmountPaid != 180000 || inv.AmountRemaining != 0 || inv.AttemptCount != 1 ||
		inv.HostedInvoiceURL != "https://invoice.stripe.com/i/in_staff" || inv.Metadata["milo_invoice"] != "acme-2026-11-6032c3983d" {
		t.Errorf("invoice = %+v", inv)
	}
	if !inv.Created.Equal(time.Unix(1793793600, 0)) || inv.DueDate == nil || !inv.DueDate.Equal(time.Unix(1796385600, 0)) ||
		inv.PaidAt == nil || !inv.PaidAt.Equal(time.Unix(1793797200, 0)) || inv.NextPaymentAttempt != nil {
		t.Errorf("times = created %s due %v paid %v next %v", inv.Created, inv.DueDate, inv.PaidAt, inv.NextPaymentAttempt)
	}
	if d := got[1]; d.Status != InvoiceStatusDraft || d.DueDate != nil || d.PaidAt != nil || d.HostedInvoiceURL != "" {
		t.Errorf("draft = %+v", d)
	}
}

func TestSetInvoiceMetadata(t *testing.T) {
	var form map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/invoices/in_staff" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		form = map[string]string{}
		for k := range r.PostForm {
			form[k] = r.PostForm.Get(k)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"in_staff","object":"invoice"}`))
	}))
	defer srv.Close()

	err := newClientForBackend(t, srv.URL).SetInvoiceMetadata(context.Background(), "in_staff",
		map[string]string{"milo_invoice": "acme-2026-11-6032c3983d", "milo_billing_account": "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if len(form) != 2 || form["metadata[milo_invoice]"] != "acme-2026-11-6032c3983d" || form["metadata[milo_billing_account]"] != "acme" {
		t.Errorf("form = %v, want only the two metadata keys", form)
	}
}

func TestFormatAmount(t *testing.T) {
	for _, tc := range []struct {
		minor    int64
		currency string
		want     string
	}{
		{123456, "USD", "1234.56"},
		{5, "usd", "0.05"},
		{0, "USD", "0.00"},
		{-250, "USD", "-2.50"},
		{1200, "JPY", "1200"},
	} {
		if got := FormatAmount(tc.minor, tc.currency); got != tc.want {
			t.Errorf("FormatAmount(%d, %s) = %q, want %q", tc.minor, tc.currency, got, tc.want)
		}
	}
}
