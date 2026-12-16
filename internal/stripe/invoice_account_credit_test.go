// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"strconv"
	"testing"
	"time"
)

func TestSetInvoiceCredit(t *testing.T) {
	const path = "/v1/customers/cus_1/balance_transactions"
	txn := func(id string, amount int64, forUID string) string {
		return `{"id":"` + id + `","object":"customer_balance_transaction","type":"adjustment","amount":` + itoa(amount) +
			`,"created":1796000100,"currency":"usd","metadata":{"datum_credit_for":"` + forUID + `"}}`
	}
	credit := InvoiceCredit{CustomerID: "cus_1", For: "uid-1", Since: time.Unix(1796003600, 0), Description: "Account credit for invoice acme-2027-01-15"}
	for _, tc := range []struct {
		name   string
		has    string
		amount int64
		want   string
	}{
		{"gives it", listOf(txn("a", -900, "uid-2")), 10000, "-10000"},
		{"gives the rest", listOf(txn("b", -4000, "uid-1"), txn("a", -900, "uid-2")), 10000, "-6000"},
		{"takes some back", listOf(txn("b", -10000, "uid-1")), 7000, "3000"},
		{"takes it all back", listOf(txn("c", 3000, "uid-1"), txn("b", -10000, "uid-1")), 0, "7000"},
		{"already given", listOf(txn("b", -10000, "uid-1")), 10000, ""},
		{"nothing to give", listOf(), 0, ""},
	} {
		f := &fakeInvoices{gets: map[string]string{path: tc.has}}
		if err := newInvoicesClient(t, f).SetInvoiceCredit(context.Background(), credit, tc.amount); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got := ""
		for _, r := range f.requests {
			if r.method == "GET" {
				if since := r.form.Get("created[gte]"); since != strconv.Itoa(1796000000) {
					t.Errorf("%s: listed from %q, want an hour before the invoice was made", tc.name, since)
				}
				continue
			}
			got = r.form.Get("amount")
			if r.path != path || r.form.Get("currency") != "usd" || r.form.Get("metadata[datum_credit_for]") != "uid-1" || r.form.Get("description") != credit.Description {
				t.Errorf("%s: posted %s %v", tc.name, r.path, r.form)
			}
		}
		if got != tc.want {
			t.Errorf("%s: changed the balance by %q, want %q", tc.name, got, tc.want)
		}
	}
}
