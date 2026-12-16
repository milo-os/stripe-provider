// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	stripego "github.com/stripe/stripe-go/v87"
)

// fakeInvoices serves the Stripe invoice, invoice item and coupon calls the
// client makes, recording each request's form.
type fakeInvoices struct {
	mu       sync.Mutex
	requests []fakeRequest
	// drafts are the customer's drafts listed by GET /v1/invoices.
	drafts string
	// lines are the draft's lines listed by GET /v1/invoices/in_1/lines.
	lines string
	// invoice is the draft returned by GET /v1/invoices/in_1.
	invoice string
	// payments are the invoice's payments listed by GET
	// /v1/invoice_payments, newest first as Stripe lists them. Empty is an
	// invoice with none.
	payments string
	// gets are the bodies of other GETs, by path: a list's by its path
	// alone, or by its path and the charge or invoice it's asked for, as
	// in "/v1/refunds?charge=ch_1" and "/v1/credit_notes?invoice=in_2". A
	// list that isn't here is empty.
	gets map[string]string
	// coupons are the coupon IDs that exist.
	coupons map[string]bool
}

type fakeRequest struct {
	method, path string
	form         url.Values
	idempotency  string
}

const previewResponse = `{"id":"upcoming_in_1","object":"invoice","status":"draft","subtotal":58050,"total":61515,
  "starting_balance":23,"amount_due":61538,"total_taxes":[{"amount":3465}],"total_discount_amounts":[{"amount":4950}],
  "lines":{"object":"list","has_more":false,"data":[
    {"id":"il_1","object":"line_item","amount":49500,"metadata":{"datum_line_key":"rack"},
     "discount_amounts":[{"amount":4950}],"taxes":[{"amount":3465}]},
    {"id":"il_2","object":"line_item","amount":13500,"metadata":{"datum_line_key":"setup"},"taxes":[]}]}}`

func (f *fakeInvoices) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))
	if r.Method == http.MethodGet {
		form = r.URL.Query()
	}
	f.requests = append(f.requests, fakeRequest{r.Method, r.URL.Path, form, r.Header.Get("Idempotency-Key")})
	w.Header().Set("Content-Type", "application/json")
	missing := func() {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"resource_missing","type":"invalid_request_error"}}`))
	}
	// As Stripe does: an invoice item takes a tax code or price_data, not
	// both.
	for k := range form {
		item, ok := strings.CutSuffix(k, "tax_code")
		if ok && form.Get(item+"price_data[product]") != "" || ok && form.Get(strings.TrimSuffix(item, "[")+"[price_data][product]") != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"You may only specify one of these parameters: price_data, tax_code.","param":"price_data"}}`))
			return
		}
	}
	if r.Method == http.MethodGet {
		var keys []string
		if charge := form.Get("charge"); charge != "" {
			keys = append(keys, r.URL.Path+"?charge="+charge)
		} else {
			if invoice := form.Get("invoice"); invoice != "" {
				keys = append(keys, r.URL.Path+"?invoice="+invoice)
			}
			keys = append(keys, r.URL.Path)
		}
		for _, key := range keys {
			if body, ok := f.gets[key]; ok {
				_, _ = w.Write([]byte(body))
				return
			}
		}
		switch path := r.URL.Path; {
		case path == "/v1/credit_notes", path == "/v1/refunds", path == "/v1/disputes",
			strings.HasSuffix(path, "/cash_balance_transactions"), strings.HasSuffix(path, "/balance_transactions"):
			_, _ = w.Write([]byte(`{"object":"list","data":[],"has_more":false}`))
			return
		}
	}
	switch {
	case r.URL.Path == "/v1/invoices/create_preview":
		_, _ = w.Write([]byte(previewResponse))
	case strings.HasPrefix(r.URL.Path, "/v1/coupons/") && r.Method == http.MethodGet:
		if f.coupons[strings.TrimPrefix(r.URL.Path, "/v1/coupons/")] {
			_, _ = w.Write([]byte(`{"id":"x","object":"coupon"}`))
			return
		}
		missing()
	case r.URL.Path == "/v1/coupons":
		_, _ = w.Write([]byte(`{"id":"x","object":"coupon"}`))
	case r.URL.Path == "/v1/invoices" && r.Method == http.MethodGet:
		_, _ = w.Write([]byte(f.drafts))
	case r.URL.Path == "/v1/invoices" && r.Method == http.MethodPost:
		_, _ = w.Write([]byte(`{"id":"in_1","object":"invoice","status":"draft"}`))
	case r.URL.Path == "/v1/invoices/in_1/lines":
		_, _ = w.Write([]byte(f.lines))
	case strings.HasSuffix(r.URL.Path, "/balance_transactions"):
		_, _ = w.Write([]byte(`{"id":"cbtxn_1","object":"customer_balance_transaction"}`))
	case r.URL.Path == "/v1/invoiceitems":
		_, _ = w.Write([]byte(`{"id":"ii_1","object":"invoiceitem"}`))
	case strings.HasPrefix(r.URL.Path, "/v1/invoiceitems/") && r.Method == http.MethodDelete:
		_, _ = w.Write([]byte(`{"id":"x","object":"invoiceitem","deleted":true}`))
	case r.URL.Path == "/v1/invoices/in_1/finalize":
		_, _ = w.Write([]byte(`{"id":"in_1","object":"invoice","status":"open","number":"DATUM-0042",
		  "hosted_invoice_url":"https://invoice.stripe.com/i/in_1","amount_remaining":63000,
		  "status_transitions":{"finalized_at":1796083200}}`))
	case r.URL.Path == "/v1/invoices/in_1" && r.Method == http.MethodPost:
		_, _ = w.Write([]byte(`{"id":"in_1","object":"invoice","status":"draft"}`))
	case r.URL.Path == "/v1/invoices/in_1" && r.Method == http.MethodGet:
		if f.invoice == "" {
			missing()
			return
		}
		_, _ = w.Write([]byte(f.invoice))
	case r.URL.Path == "/v1/invoice_payments" && r.Method == http.MethodGet:
		if f.payments == "" {
			_, _ = w.Write([]byte(`{"object":"list","data":[],"has_more":false}`))
			return
		}
		_, _ = w.Write([]byte(f.payments))
	case r.URL.Path == "/v1/invoices/in_1" && r.Method == http.MethodDelete:
		_, _ = w.Write([]byte(`{"id":"in_1","object":"invoice","deleted":true}`))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"unexpected ` + r.Method + ` ` + r.URL.Path + `"}}`))
	}
}

func (f *fakeInvoices) find(method, path string) []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeRequest
	for _, r := range f.requests {
		if r.method == method && r.path == path {
			out = append(out, r)
		}
	}
	return out
}

func newInvoicesClient(t *testing.T, f *fakeInvoices) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return newClientForBackend(t, srv.URL)
}

var (
	periodStart = time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	periodEnd   = time.Date(2027, 1, 14, 23, 59, 59, 0, time.UTC)
)

func rackDraft() InvoiceDraft {
	return InvoiceDraft{
		CustomerID:     "cus_1",
		Currency:       "USD",
		Description:    "Preview only",
		IdempotencyKey: "stripeinvoice-uid-1",
		Metadata:       map[string]string{MetadataStripeInvoiceUID: "uid-1", MetadataPurpose: "PreviewDraft"},
		Lines: []InvoiceLine{
			{
				Key: "rack", Description: "Rack space", ProductID: "datum_rack",
				Quantity: decimal.RequireFromString("1.5"), UnitAmount: decimal.RequireFromString("330.00"),
				Start: periodStart, End: periodEnd, TaxCode: "txcd_20030000", ProductTaxCode: "txcd_20030000",
				DiscountPercent: decimal.RequireFromString("10"), Note: "Install delayed a week",
				Metadata: map[string]string{"service_pricing": "rack-v1"},
			},
			{
				Key: "setup", Description: "Setup", ProductID: "datum_setup",
				Quantity: decimal.NewFromInt(1), UnitAmount: decimal.RequireFromString("135.00"),
				Start: periodStart, End: periodStart, TaxCode: NontaxableTaxCode,
			},
		},
	}
}

func TestPreviewInvoice(t *testing.T) {
	f := &fakeInvoices{coupons: map[string]bool{}}
	res, err := newInvoicesClient(t, f).PreviewInvoice(context.Background(), rackDraft())
	if err != nil {
		t.Fatalf("PreviewInvoice: %v", err)
	}

	previews := f.find(http.MethodPost, "/v1/invoices/create_preview")
	if len(previews) != 1 {
		t.Fatalf("want one preview, got %d", len(previews))
	}
	form := previews[0].form
	for k, want := range map[string]string{
		"customer":                              "cus_1",
		"currency":                              "usd",
		"automatic_tax[enabled]":                "true",
		"invoice_items[0][price_data][product]": "datum_rack",
		"invoice_items[0][price_data][unit_amount_decimal]": "33000",
		"invoice_items[0][price_data][tax_behavior]":        "exclusive",
		"invoice_items[0][quantity_decimal]":                "1.5",
		"invoice_items[0][period][start]":                   "1797292800",
		"invoice_items[0][discounts][0][coupon]":            "datum-pct-10",
		"invoice_items[0][metadata][datum_line_key]":        "rack",
		"invoice_items[0][metadata][datum_note]":            "Install delayed a week",
		"invoice_items[0][metadata][datum_service_pricing]": "rack-v1",
		"invoice_items[1][tax_code]":                        NontaxableTaxCode,
		"invoice_items[1][currency]":                        "usd",
		"invoice_items[1][unit_amount_decimal]":             "13500",
		"invoice_items[1][tax_behavior]":                    "exclusive",
		"invoice_items[1][metadata][datum_product]":         "datum_setup",
	} {
		if got := form.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	// Taxed as its Product: no code of its own. Taxed otherwise: no Product.
	if form.Get("invoice_items[0][tax_code]") != "" || form.Get("invoice_items[1][price_data][product]") != "" {
		t.Errorf("a line has both a tax code and price_data: %v", form)
	}
	if len(f.find(http.MethodPost, "/v1/coupons")) != 1 {
		t.Error("the 10% coupon should be created on first use")
	}
	if len(f.find(http.MethodPost, "/v1/invoices")) != 0 || len(f.find(http.MethodPost, "/v1/invoiceitems")) != 0 {
		t.Error("a preview must create nothing")
	}

	if res.Subtotal != 63000 || res.Discount != 4950 || res.Tax != 3465 || res.Total != 61515 {
		t.Errorf("totals = %+v", res)
	}
	if res.StartingBalance != 23 || res.AmountDue != 61538 {
		t.Errorf("starting balance %d, amount due %d", res.StartingBalance, res.AmountDue)
	}
	if len(res.Lines) != 2 || res.Lines[0] != (LineResult{Key: "rack", Amount: 49500, Discount: 4950, Tax: 3465, TaxCode: "txcd_20030000"}) ||
		res.Lines[1].Key != "setup" {
		t.Errorf("lines = %+v", res.Lines)
	}
}

func TestEnsureDraftInvoice_CreatesTheDraftWithItsLines(t *testing.T) {
	f := &fakeInvoices{
		coupons: map[string]bool{"datum-pct-10": true},
		drafts:  `{"object":"list","data":[{"id":"in_other","object":"invoice","metadata":{"datum_stripe_invoice_uid":"someone-else"}}],"has_more":false}`,
		lines:   `{"object":"list","data":[],"has_more":false}`,
		invoice: `{"id":"in_1","object":"invoice","status":"draft","subtotal":63000,"total":63000,"lines":{"object":"list","data":[],"has_more":false}}`,
	}
	res, err := newInvoicesClient(t, f).EnsureDraftInvoice(context.Background(), "", rackDraft())
	if err != nil {
		t.Fatalf("EnsureDraftInvoice: %v", err)
	}
	if res.ID != "in_1" {
		t.Errorf("id = %q", res.ID)
	}

	creates := f.find(http.MethodPost, "/v1/invoices")
	if len(creates) != 1 {
		t.Fatalf("want one invoice created, got %d", len(creates))
	}
	for k, want := range map[string]string{
		"customer":                       "cus_1",
		"auto_advance":                   "false",
		"pending_invoice_items_behavior": "exclude",
		"automatic_tax[enabled]":         "true",
		"description":                    "Preview only",
		"metadata[datum_purpose]":        "PreviewDraft",
	} {
		if got := creates[0].form.Get(k); got != want {
			t.Errorf("invoice %s = %q, want %q", k, got, want)
		}
	}
	if creates[0].idempotency != "stripeinvoice-uid-1-invoice" {
		t.Errorf("idempotency key = %q", creates[0].idempotency)
	}

	items := f.find(http.MethodPost, "/v1/invoiceitems")
	if len(items) != 2 {
		t.Fatalf("want two items, got %d", len(items))
	}
	for _, item := range items {
		// Never left pending on the customer, where a real invoice could
		// pick it up.
		if item.form.Get("invoice") != "in_1" {
			t.Errorf("item not on the draft: %v", item.form)
		}
	}
	if !strings.HasPrefix(items[0].idempotency, "stripeinvoice-uid-1-line-rack-") {
		t.Errorf("item idempotency key = %q, want the line's key and hash", items[0].idempotency)
	}
	if items[0].form.Get("metadata[datum_line_hash]") == "" {
		t.Errorf("item has no line hash: %v", items[0].form)
	}
}

func invoiceDraft() InvoiceDraft {
	d := rackDraft()
	d.Description = ""
	d.Metadata = map[string]string{MetadataStripeInvoiceUID: "uid-1", MetadataPurpose: "Invoice"}
	d.CollectionMethod = CollectionSendInvoice
	d.DaysUntilDue = 45
	return d
}

func TestEnsureDraftInvoice_WritesALineAddedBackAgain(t *testing.T) {
	// The rack line was written at revision 1, removed at 2 and is back,
	// unchanged, at 3. Stripe would replay a reused key with the item it
	// already deleted, so the key has to be new.
	keys := map[string]bool{}
	for _, rev := range []string{"1", "3", "3"} {
		f := &fakeInvoices{
			coupons: map[string]bool{"datum-pct-10": true},
			lines:   `{"object":"list","data":[],"has_more":false}`,
			invoice: `{"id":"in_1","object":"invoice","status":"draft","collection_method":"charge_automatically"}`,
		}
		d := rackDraft()
		d.Revision = rev
		if _, err := newInvoicesClient(t, f).EnsureDraftInvoice(context.Background(), "in_1", d); err != nil {
			t.Fatalf("EnsureDraftInvoice: %v", err)
		}
		for _, item := range f.find(http.MethodPost, "/v1/invoiceitems") {
			if item.form.Get("metadata[datum_line_key]") == "rack" {
				keys[item.idempotency] = true
			}
		}
	}
	if len(keys) != 2 {
		t.Errorf("want one key per revision, so a retry reuses it and a re-add doesn't; got %v", keys)
	}
}

func TestEnsureDraftInvoice_SendsAnInvoiceOnPaymentTerms(t *testing.T) {
	f := &fakeInvoices{
		coupons: map[string]bool{"datum-pct-10": true},
		drafts:  `{"object":"list","data":[],"has_more":false}`,
		lines:   `{"object":"list","data":[],"has_more":false}`,
		invoice: `{"id":"in_1","object":"invoice","status":"draft","collection_method":"send_invoice","created":1796083200,"due_date":1799971200}`,
	}
	if _, err := newInvoicesClient(t, f).EnsureDraftInvoice(context.Background(), "", invoiceDraft()); err != nil {
		t.Fatalf("EnsureDraftInvoice: %v", err)
	}
	create := f.find(http.MethodPost, "/v1/invoices")[0]
	if create.form.Get("collection_method") != "send_invoice" || create.form.Get("days_until_due") != "45" {
		t.Errorf("collection = %q due in %q days, want send_invoice in 45", create.form.Get("collection_method"), create.form.Get("days_until_due"))
	}
	if create.form.Has("description") {
		t.Errorf("a real invoice has no preview memo: %q", create.form.Get("description"))
	}
	if n := len(f.find(http.MethodPost, "/v1/invoices/in_1")); n != 0 {
		t.Errorf("collection already right, but updated %d times", n)
	}
}

func TestEnsureDraftInvoice_UpdatesADraftWhoseDueDaysChanged(t *testing.T) {
	// The draft was written due in 45 days; the invoice now wants 14.
	f := &fakeInvoices{
		coupons: map[string]bool{"datum-pct-10": true},
		lines:   `{"object":"list","data":[],"has_more":false}`,
		invoice: `{"id":"in_1","object":"invoice","status":"draft","collection_method":"send_invoice","created":1796083200,"due_date":1799971200}`,
	}
	d := invoiceDraft()
	d.DaysUntilDue = 14
	if _, err := newInvoicesClient(t, f).EnsureDraftInvoice(context.Background(), "in_1", d); err != nil {
		t.Fatalf("EnsureDraftInvoice: %v", err)
	}
	updates := f.find(http.MethodPost, "/v1/invoices/in_1")
	if len(updates) != 1 {
		t.Fatalf("want the draft updated once, got %d", len(updates))
	}
	if got := updates[0].form.Get("days_until_due"); got != "14" {
		t.Errorf("days_until_due = %q, want 14", got)
	}
	if got := updates[0].form.Get("collection_method"); got != "send_invoice" {
		t.Errorf("collection_method = %q, want send_invoice", got)
	}
}

func TestEnsureDraftInvoice_WritesTheMemo(t *testing.T) {
	f := &fakeInvoices{
		coupons: map[string]bool{"datum-pct-10": true},
		drafts:  `{"object":"list","data":[],"has_more":false}`,
		lines:   `{"object":"list","data":[],"has_more":false}`,
		invoice: `{"id":"in_1","object":"invoice","status":"draft","collection_method":"send_invoice","created":1796083200,"due_date":1799971200,"description":"Year 1 of 3","metadata":{"datum_memo":"true"}}`,
	}
	d := invoiceDraft()
	d.Description = "Year 1 of 3"
	if _, err := newInvoicesClient(t, f).EnsureDraftInvoice(context.Background(), "", d); err != nil {
		t.Fatalf("EnsureDraftInvoice: %v", err)
	}
	create := f.find(http.MethodPost, "/v1/invoices")[0]
	if create.form.Get("description") != "Year 1 of 3" || create.form.Get("metadata[datum_memo]") != "true" {
		t.Errorf("created with description %q, datum_memo %q; want the memo, marked ours",
			create.form.Get("description"), create.form.Get("metadata[datum_memo]"))
	}
	if d.Metadata[MetadataMemo] != "" {
		t.Errorf("the draft's own metadata was changed: %v", d.Metadata)
	}
	if n := len(f.find(http.MethodPost, "/v1/invoices/in_1")); n != 0 {
		t.Errorf("memo already right, but updated %d times", n)
	}
}

func TestEnsureDraftInvoice_SyncsTheMemoOnADraft(t *testing.T) {
	for _, tt := range []struct {
		name string
		// have is the draft's description and whether we wrote it.
		have     string
		ours     bool
		want     string
		wantSent bool
		wantMemo string
		wantMark string
	}{
		{name: "memo changed", have: "Year 1 of 3", ours: true, want: "Year 2 of 3", wantSent: true, wantMemo: "Year 2 of 3", wantMark: "true"},
		{name: "memo added", want: "Year 1 of 3", wantSent: true, wantMemo: "Year 1 of 3", wantMark: "true"},
		{name: "our memo removed", have: "Year 1 of 3", ours: true, wantSent: true, wantMemo: "", wantMark: ""},
		{name: "Stripe's default memo kept", have: "Pay by wire to account 123"},
		{name: "memo unchanged", have: "Year 1 of 3", ours: true, want: "Year 1 of 3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			metadata := `{}`
			if tt.ours {
				metadata = `{"datum_memo":"true"}`
			}
			f := &fakeInvoices{
				coupons: map[string]bool{"datum-pct-10": true},
				lines:   `{"object":"list","data":[],"has_more":false}`,
				invoice: `{"id":"in_1","object":"invoice","status":"draft","collection_method":"send_invoice","created":1796083200,"due_date":1799971200,"description":"` + tt.have + `","metadata":` + metadata + `}`,
			}
			d := invoiceDraft()
			d.Description = tt.want
			if _, err := newInvoicesClient(t, f).EnsureDraftInvoice(context.Background(), "in_1", d); err != nil {
				t.Fatalf("EnsureDraftInvoice: %v", err)
			}
			updates := f.find(http.MethodPost, "/v1/invoices/in_1")
			if !tt.wantSent {
				if len(updates) != 0 {
					t.Errorf("want the draft left alone, got %d updates", len(updates))
				}
				return
			}
			if len(updates) != 1 {
				t.Fatalf("want one update, got %d", len(updates))
			}
			form := updates[0].form
			if !form.Has("description") || form.Get("description") != tt.wantMemo {
				t.Errorf("description = %q (sent %v), want %q", form.Get("description"), form.Has("description"), tt.wantMemo)
			}
			if !form.Has("metadata[datum_memo]") || form.Get("metadata[datum_memo]") != tt.wantMark {
				t.Errorf("metadata[datum_memo] = %q, want %q", form.Get("metadata[datum_memo]"), tt.wantMark)
			}
		})
	}
}

func TestEnsureDraftInvoice_RewritesChangedLinesAndRemovesOldOnes(t *testing.T) {
	d := invoiceDraft()
	rackHash := d.Lines[0].hash()
	f := &fakeInvoices{
		coupons: map[string]bool{"datum-pct-10": true},
		lines: `{"object":"list","has_more":false,"data":[
		  {"id":"il_1","object":"line_item","metadata":{"datum_line_key":"rack","datum_line_hash":"` + rackHash + `"},
		   "parent":{"type":"invoice_item_details","invoice_item_details":{"invoice_item":"ii_rack"}}},
		  {"id":"il_2","object":"line_item","metadata":{"datum_line_key":"setup","datum_line_hash":"stale"},
		   "parent":{"type":"invoice_item_details","invoice_item_details":{"invoice_item":"ii_setup"}}},
		  {"id":"il_3","object":"line_item","metadata":{"datum_line_key":"gone","datum_line_hash":"x"},
		   "parent":{"type":"invoice_item_details","invoice_item_details":{"invoice_item":"ii_gone"}}}]}`,
		invoice: `{"id":"in_1","object":"invoice","status":"draft","collection_method":"charge_automatically"}`,
	}
	if _, err := newInvoicesClient(t, f).EnsureDraftInvoice(context.Background(), "in_1", d); err != nil {
		t.Fatalf("EnsureDraftInvoice: %v", err)
	}
	var deleted []string
	for _, r := range f.requests {
		if r.method == http.MethodDelete {
			deleted = append(deleted, r.path)
		}
	}
	if strings.Join(deleted, ",") != "/v1/invoiceitems/ii_setup,/v1/invoiceitems/ii_gone" {
		t.Errorf("deleted %v, want the changed and the removed line", deleted)
	}
	items := f.find(http.MethodPost, "/v1/invoiceitems")
	if len(items) != 1 || items[0].form.Get("metadata[datum_line_key]") != "setup" {
		t.Errorf("want only the changed line written again, got %v", items)
	}
	update := f.find(http.MethodPost, "/v1/invoices/in_1")
	if len(update) != 1 || update[0].form.Get("collection_method") != "send_invoice" || update[0].form.Get("days_until_due") != "45" {
		t.Errorf("collection not moved to payment terms: %v", update)
	}
}

func TestFinalizeInvoice(t *testing.T) {
	f := &fakeInvoices{invoice: `{"id":"in_1","object":"invoice","status":"draft"}`}
	res, err := newInvoicesClient(t, f).FinalizeInvoice(context.Background(), "in_1")
	if err != nil {
		t.Fatalf("FinalizeInvoice: %v", err)
	}
	calls := f.find(http.MethodPost, "/v1/invoices/in_1/finalize")
	if len(calls) != 1 || calls[0].form.Get("auto_advance") != "true" {
		t.Fatalf("finalize calls = %v, want one with auto_advance so Stripe charges or sends it", calls)
	}
	// Not keyed by the invoice: Stripe would replay a refusal for 24 hours,
	// after its cause was put right. stripe-go's own per-call key, for its
	// retries within the call, is new each time.
	if strings.HasPrefix(calls[0].idempotency, "stripeinvoice-") {
		t.Errorf("finalize sent idempotency key %q, which repeats across attempts", calls[0].idempotency)
	}
	// The draft is updated first, so Stripe works its tax out again: a
	// customer may have gained an address since it was written.
	updates := f.find(http.MethodPost, "/v1/invoices/in_1")
	if len(updates) != 1 || updates[0].form.Get("automatic_tax[enabled]") != "true" {
		t.Errorf("updates before finalizing = %v, want one turning automatic tax on", updates)
	}
	finalize := slices.IndexFunc(f.requests, func(r fakeRequest) bool { return r.path == "/v1/invoices/in_1/finalize" })
	if finalize < 1 || f.requests[finalize-1].path != "/v1/invoices/in_1" || f.requests[finalize-1].method != http.MethodPost {
		t.Errorf("the tax update should come just before finalizing: %v", f.requests)
	}
	// The invoice is open now, so its payments are read, the one Stripe
	// makes for it when it's finalized, and its credit notes.
	if finalize != len(f.requests)-3 || f.requests[finalize+1].path != "/v1/invoice_payments" ||
		f.requests[finalize+2].path != "/v1/credit_notes" {
		t.Errorf("only reading the payments and credit notes should follow finalizing: %v", f.requests)
	}
	if res.Status != "open" || res.Number != "DATUM-0042" || res.HostedInvoiceURL == "" || res.FinalizedAt.IsZero() {
		t.Errorf("result = %+v", res)
	}

	// Already finalized: just read.
	f = &fakeInvoices{invoice: `{"id":"in_1","object":"invoice","status":"paid","number":"DATUM-0042"}`}
	res, err = newInvoicesClient(t, f).FinalizeInvoice(context.Background(), "in_1")
	if err != nil || res.Status != "paid" || len(f.find(http.MethodPost, "/v1/invoices/in_1/finalize")) != 0 ||
		len(f.find(http.MethodPost, "/v1/invoices/in_1")) != 0 {
		t.Errorf("finalizing a paid invoice: %+v, %v", res, err)
	}
}

func TestRetrieveInvoice_Missing(t *testing.T) {
	_, err := newInvoicesClient(t, &fakeInvoices{}).RetrieveInvoice(context.Background(), "in_1")
	if !errors.Is(err, ErrInvoiceMissing) {
		t.Errorf("err = %v, want ErrInvoiceMissing", err)
	}
}

func TestEnsureDraftInvoice_FinishesADraftAnEarlierAttemptMade(t *testing.T) {
	f := &fakeInvoices{
		coupons: map[string]bool{"datum-pct-10": true},
		drafts:  `{"object":"list","data":[{"id":"in_1","object":"invoice","metadata":{"datum_stripe_invoice_uid":"uid-1"}}],"has_more":false}`,
		lines:   `{"object":"list","data":[{"id":"il_1","object":"line_item","metadata":{"datum_line_key":"rack"}}],"has_more":false}`,
		invoice: `{"id":"in_1","object":"invoice","status":"draft","lines":{"object":"list","data":[],"has_more":false}}`,
	}
	if _, err := newInvoicesClient(t, f).EnsureDraftInvoice(context.Background(), "", rackDraft()); err != nil {
		t.Fatalf("EnsureDraftInvoice: %v", err)
	}
	if n := len(f.find(http.MethodPost, "/v1/invoices")); n != 0 {
		t.Errorf("adopted draft re-created %d times", n)
	}
	items := f.find(http.MethodPost, "/v1/invoiceitems")
	if len(items) != 1 || items[0].form.Get("metadata[datum_line_key]") != "setup" {
		t.Errorf("only the missing line should be added, got %v", items)
	}
}

func TestDeleteDraftInvoice(t *testing.T) {
	t.Run("deletes a draft", func(t *testing.T) {
		f := &fakeInvoices{invoice: `{"id":"in_1","object":"invoice","status":"draft"}`}
		if err := newInvoicesClient(t, f).DeleteDraftInvoice(context.Background(), "in_1"); err != nil {
			t.Fatalf("DeleteDraftInvoice: %v", err)
		}
		if len(f.find(http.MethodDelete, "/v1/invoices/in_1")) != 1 {
			t.Error("draft not deleted")
		}
	})
	t.Run("one already gone is fine", func(t *testing.T) {
		if err := newInvoicesClient(t, &fakeInvoices{}).DeleteDraftInvoice(context.Background(), "in_1"); err != nil {
			t.Fatalf("DeleteDraftInvoice: %v", err)
		}
	})
	t.Run("a finalized one is reported, not deleted", func(t *testing.T) {
		f := &fakeInvoices{invoice: `{"id":"in_1","object":"invoice","status":"open"}`}
		err := newInvoicesClient(t, f).DeleteDraftInvoice(context.Background(), "in_1")
		if !errors.Is(err, ErrInvoiceNotDraft) {
			t.Fatalf("err = %v, want ErrInvoiceNotDraft", err)
		}
		if len(f.find(http.MethodDelete, "/v1/invoices/in_1")) != 0 {
			t.Error("a finalized invoice must not be deleted")
		}
	})
}

func TestDashboardInvoiceURL(t *testing.T) {
	if got := (&Client{testMode: true}).DashboardInvoiceURL("in_1"); got != "https://dashboard.stripe.com/test/invoices/in_1" {
		t.Errorf("test mode url = %s", got)
	}
	if got := (&Client{}).DashboardInvoiceURL("in_1"); got != "https://dashboard.stripe.com/invoices/in_1" {
		t.Errorf("live url = %s", got)
	}
}

func TestErrorMessage_DropsWhatChangesEachAttempt(t *testing.T) {
	se := &stripego.Error{Msg: "You may only specify one of these parameters: price_data, tax_code.",
		RequestID: "req_123", RequestLogURL: "https://dashboard.stripe.com/logs?object=req_123"}
	err := fmt.Errorf("adding line %q to Stripe draft in_1: %w", "rack", se)
	if got, want := ErrorMessage(err), `adding line "rack" to Stripe draft in_1: You may only specify one of these parameters: price_data, tax_code.`; got != want {
		t.Errorf("ErrorMessage = %q, want %q", got, want)
	}
	if got := ErrorMessage(errors.New("plain")); got != "plain" {
		t.Errorf("ErrorMessage(plain) = %q", got)
	}
}

func TestStripeDecimal(t *testing.T) {
	for in, want := range map[string]string{
		"89693.5900763180106878": "89693.590076318011",
		"1.5":                    "1.5",
		"33000":                  "33000",
		"0.0000000000004":        "0.000000000001",
		"0":                      "0",
	} {
		if got := stripeDecimal(decimal.RequireFromString(in)).String(); got != want {
			t.Errorf("stripeDecimal(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestEnsureDraftInvoice_RoundsUsageToStripesDecimalPlaces(t *testing.T) {
	f := &fakeInvoices{
		coupons: map[string]bool{"datum-pct-10": true},
		lines:   `{"object":"list","data":[],"has_more":false}`,
		invoice: `{"id":"in_1","object":"invoice","status":"draft","collection_method":"charge_automatically"}`,
	}
	d := rackDraft()
	d.Lines[0].Quantity = decimal.RequireFromString("89693.5900763180106878")
	d.Lines[0].UnitAmount = decimal.RequireFromString("0.00000000012345678")
	if _, err := newInvoicesClient(t, f).EnsureDraftInvoice(context.Background(), "in_1", d); err != nil {
		t.Fatalf("EnsureDraftInvoice: %v", err)
	}
	for _, item := range f.find(http.MethodPost, "/v1/invoiceitems") {
		if item.form.Get("metadata[datum_line_key]") != "rack" {
			continue
		}
		if got := item.form.Get("quantity_decimal"); got != "89693.590076318011" {
			t.Errorf("quantity_decimal = %q", got)
		}
		if got := item.form.Get("price_data[unit_amount_decimal]"); got != "0.000000012346" {
			t.Errorf("unit_amount_decimal = %q", got)
		}
		return
	}
	t.Fatal("the rack line wasn't written")
}

func precisionLossDraft() InvoiceDraft {
	d := rackDraft()
	d.Lines[0].DiscountPercent = decimal.Zero
	d.Lines[0].Quantity = decimal.RequireFromString("10000000000000")
	d.Lines[0].UnitAmount = decimal.RequireFromString("0.000000000000004")
	return d
}

func TestPreviewInvoice_RefusesALineRoundingWouldChange(t *testing.T) {
	f := &fakeInvoices{coupons: map[string]bool{}}
	_, err := newInvoicesClient(t, f).PreviewInvoice(context.Background(), precisionLossDraft())
	if !errors.Is(err, ErrLinePrecision) {
		t.Fatalf("err = %v, want ErrLinePrecision", err)
	}
	if len(f.requests) != 0 {
		t.Errorf("nothing should reach Stripe, got %d requests", len(f.requests))
	}
}

func TestEnsureDraftInvoice_RefusesALineRoundingWouldChange(t *testing.T) {
	f := &fakeInvoices{
		coupons: map[string]bool{},
		lines:   `{"object":"list","data":[],"has_more":false}`,
		invoice: `{"id":"in_1","object":"invoice","status":"draft","collection_method":"charge_automatically"}`,
	}
	_, err := newInvoicesClient(t, f).EnsureDraftInvoice(context.Background(), "in_1", precisionLossDraft())
	if !errors.Is(err, ErrLinePrecision) {
		t.Fatalf("err = %v, want ErrLinePrecision", err)
	}
	if len(f.requests) != 0 {
		t.Errorf("nothing should reach Stripe, got %d requests", len(f.requests))
	}
}

func TestEnsureDraftInvoice_SubtotalIsBeforeDiscounts(t *testing.T) {
	f := &fakeInvoices{
		coupons: map[string]bool{"datum-pct-10": true},
		lines:   `{"object":"list","data":[],"has_more":false}`,
		invoice: `{"id":"in_1","object":"invoice","status":"draft","collection_method":"charge_automatically",
		  "subtotal":58050,"total":58050,"total_discount_amounts":[{"amount":4950}],
		  "lines":{"object":"list","has_more":false,"data":[
		    {"id":"il_1","object":"line_item","amount":49500,"metadata":{"datum_line_key":"rack"},"discount_amounts":[{"amount":4950}]},
		    {"id":"il_2","object":"line_item","amount":13500,"metadata":{"datum_line_key":"setup"}}]}}`,
	}
	res, err := newInvoicesClient(t, f).EnsureDraftInvoice(context.Background(), "in_1", rackDraft())
	if err != nil {
		t.Fatalf("EnsureDraftInvoice: %v", err)
	}
	// Stripe's 58050 has the rack line's 4950 off already.
	if res.Subtotal != 63000 || res.Discount != 4950 {
		t.Errorf("subtotal %d, discount %d; want 63000 before the 4950 discount", res.Subtotal, res.Discount)
	}
}

func TestEnsureDraftInvoice_CreditsAndAmountsOff(t *testing.T) {
	f := &fakeInvoices{
		coupons: map[string]bool{},
		drafts:  `{"object":"list","data":[],"has_more":false}`,
		lines:   `{"object":"list","data":[],"has_more":false}`,
		invoice: `{"id":"in_1","object":"invoice","status":"draft","lines":{"object":"list","data":[],"has_more":false}}`,
	}
	d := rackDraft()
	d.Lines = []InvoiceLine{
		{
			Key: "usage", Description: "Compute", ProductID: "datum_cpu", ProductTaxCode: "txcd_10000000",
			Quantity: decimal.NewFromInt(3), UnitAmount: decimal.RequireFromString("3.3333333333"),
			Start: periodStart, End: periodEnd, DiscountAmount: decimal.RequireFromString("1.00"),
		},
		{
			Key: "credit", Description: "Cross Connect (credit)", ProductID: "datum_xc", ProductTaxCode: "txcd_20030000",
			Quantity: decimal.NewFromInt(1), UnitAmount: decimal.RequireFromString("-270.00"),
			Start: periodStart, End: periodEnd,
		},
	}
	if _, err := newInvoicesClient(t, f).EnsureDraftInvoice(context.Background(), "", d); err != nil {
		t.Fatalf("EnsureDraftInvoice: %v", err)
	}

	coupons := f.find(http.MethodPost, "/v1/coupons")
	if len(coupons) != 1 {
		t.Fatalf("want the amount-off coupon created, got %d coupons", len(coupons))
	}
	for k, want := range map[string]string{"id": "datum-off-usd-100", "amount_off": "100", "currency": "usd"} {
		if got := coupons[0].form.Get(k); got != want {
			t.Errorf("coupon %s = %q, want %q", k, got, want)
		}
	}

	items := f.find(http.MethodPost, "/v1/invoiceitems")
	if len(items) != 2 {
		t.Fatalf("want two items, got %d", len(items))
	}
	byKey := map[string]url.Values{}
	for _, item := range items {
		byKey[item.form.Get("metadata[datum_line_key]")] = item.form
	}
	usage, credit := byKey["usage"], byKey["credit"]
	if usage.Get("discounts[0][coupon]") != "datum-off-usd-100" || usage.Get("price_data[product]") != "datum_cpu" {
		t.Errorf("usage item = %v", usage)
	}
	// A credit can't be a Product's price: it's written without one, taxed
	// by the Product's code, with the Product in its metadata.
	for k, want := range map[string]string{
		"unit_amount_decimal":     "-27000",
		"tax_code":                "txcd_20030000",
		"tax_behavior":            "exclusive",
		"metadata[datum_product]": "datum_xc",
		"price_data[product]":     "",
		"discounts[0][coupon]":    "",
	} {
		if got := credit.Get(k); got != want {
			t.Errorf("credit item %s = %q, want %q", k, got, want)
		}
	}
}
