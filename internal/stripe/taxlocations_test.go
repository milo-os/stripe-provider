// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestCreateTaxLocation(t *testing.T) {
	var form url.Values
	var key string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/tax/locations" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		_ = r.ParseForm()
		form, key = r.PostForm, r.Header.Get("Idempotency-Key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"taxloc_1","object":"tax.location","type":"performance"}`))
	}))
	defer srv.Close()
	id, err := newClientForBackend(t, srv.URL).CreateTaxLocation(context.Background(), TaxLocationDetails{
		IdempotencyKey: "loc-1", Description: "dal-1", Line1: "1 Main St", City: "Dallas", State: "TX", PostalCode: "75001", Country: "US",
	})
	if err != nil || id != "taxloc_1" {
		t.Fatalf("id = %q, %v", id, err)
	}
	for field, want := range map[string]string{
		"type": "performance", "description": "dal-1", "address[line1]": "1 Main St", "address[city]": "Dallas",
		"address[state]": "TX", "address[postal_code]": "75001", "address[country]": "US",
	} {
		if got := form.Get(field); got != want {
			t.Errorf("%s = %q, want %q", field, got, want)
		}
	}
	if _, sent := form["address[line2]"]; sent || key != "loc-1" {
		t.Errorf("sent line2 %v with key %q", sent, key)
	}
}

// A Product's tax code goes with its performance location, and is only sent
// again when either differs.
func TestEnsureProduct_TaxLocation(t *testing.T) {
	there := cabling
	there.TaxLocationID = "taxloc_1"
	const at = `{"id":"prod_datum_1","object":"product","name":"Structured cabling","active":true,"tax_code":"txcd_20030000",` +
		`"tax_details":{"performance_location":"%s","tax_code":"txcd_20030000"},` +
		`"metadata":{"datum_stripe_product":"milo-system/sku-dc-cab-01-abc123","datum_managed_by":"stripe-provider","datum_sku":"DC-CAB-01"}}`
	ensure := func(f *fakeProducts) {
		t.Helper()
		if err := newProductsClient(t, f).EnsureProduct(context.Background(), there); err != nil {
			t.Fatal(err)
		}
	}
	check := func(form url.Values) {
		t.Helper()
		if form.Get("tax_details[performance_location]") != "taxloc_1" || form.Get("tax_details[tax_code]") != "txcd_20030000" || form.Has("tax_code") {
			t.Errorf("sent %v", form)
		}
	}

	f := &fakeProducts{}
	ensure(f)
	check(f.creates[0])

	f = &fakeProducts{existing: fmt.Sprintf(at, "taxloc_old")}
	ensure(f)
	if len(f.updates) != 1 {
		t.Fatalf("%d updates, want one to move it", len(f.updates))
	}
	check(f.updates[0])

	f = &fakeProducts{existing: fmt.Sprintf(at, "taxloc_1")}
	ensure(f)
	if len(f.updates) != 0 {
		t.Errorf("updated a Product that matches: %v", f.updates)
	}
}
