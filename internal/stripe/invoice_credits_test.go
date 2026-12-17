// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"testing"

	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// The credit notes, refunds, disputes and balance transactions below are
// Stripe's, cut down to what's read.

// cardPayment is an invoice's payment by card, inpay_card, whose charge
// ch_1 carries the given fields more: what Stripe sets on a charge that's
// been refunded or disputed.
func cardPayment(chargeFields string) string {
	return `{"id":"inpay_card","object":"invoice_payment","status":"paid","is_default":true,
	  "amount_requested":61515,"amount_paid":61515,"created":1796083200,
	  "status_transitions":{"paid_at":1796086800,"canceled_at":null},
	  "payment":{"type":"payment_intent","payment_intent":{"id":"pi_1","object":"payment_intent","status":"succeeded",
	    "amount":61515,"amount_received":61515,
	    "latest_charge":{"id":"ch_1","object":"charge","status":"succeeded","created":1796086800,"payment_method":"pm_visa",
	      "amount":61515,"amount_captured":61515,
	      "payment_method_details":{"type":"card","card":{"brand":"visa","last4":"4242"}},` + chargeFields + `}}}}`
}

// sharedPayment is one invoice's payment out of a charge of 1,000.00,
// ch_1, that paid two invoices: the invoice's share is paid, of the
// 100000 the PaymentIntent received.
func sharedPayment(id string, paid int64, chargeFields string) string {
	return `{"id":"` + id + `","object":"invoice_payment","status":"paid","is_default":false,
	  "amount_requested":` + itoa(paid) + `,"amount_paid":` + itoa(paid) + `,"created":1796083200,
	  "status_transitions":{"paid_at":1796086800,"canceled_at":null},
	  "payment":{"type":"payment_intent","payment_intent":{"id":"pi_1","object":"payment_intent","status":"succeeded",
	    "amount":100000,"amount_received":100000,
	    "latest_charge":{"id":"ch_1","object":"charge","status":"succeeded","created":1796086800,"payment_method":"pm_visa",
	      "amount":100000,"amount_captured":100000,
	      "payment_method_details":{"type":"card","card":{"brand":"visa","last4":"4242"}},` + chargeFields + `}}}}`
}

const (
	notRefunded = `"amount_refunded":0,"refunded":false,"disputed":false`

	// A refund of 200.00 to the card.
	refundToCard = `{"id":"re_1","object":"refund","status":"succeeded","amount":20000,"created":1796200000,
	  "charge":"ch_1","payment_intent":"pi_1","reason":null}`

	// A credit note for a service that fell short, refunded to the card.
	creditNoteRefunded = `{"id":"cn_1","object":"credit_note","number":"1042-0003-CN-01","status":"issued","type":"post_payment",
	  "amount":20000,"total":20000,"subtotal":18605,"created":1796200000,"voided_at":null,
	  "reason":"product_unsatisfactory","memo":"Cabling finished a week late",
	  "out_of_band_amount":null,"customer_balance_transaction":null,
	  "refunds":[{"amount_refunded":20000,"type":"refund","payment_record_refund":null,"refund":` + refundToCard + `}]}`

	// One credited to the customer's balance, for their next invoice.
	creditNoteToBalance = `{"id":"cn_2","object":"credit_note","number":"1042-0003-CN-02","status":"issued","type":"post_payment",
	  "amount":5000,"total":5000,"created":1796300000,"voided_at":null,"reason":"order_change","memo":null,
	  "out_of_band_amount":null,"customer_balance_transaction":"cbtxn_1","refunds":[]}`

	// One staff settled outside Stripe, by sending a wire back.
	creditNoteOutOfBand = `{"id":"cn_3","object":"credit_note","number":"1042-0003-CN-03","status":"issued","type":"post_payment",
	  "amount":15000,"total":15000,"created":1796400000,"voided_at":null,"reason":"duplicate","memo":"Wire returned",
	  "out_of_band_amount":15000,"customer_balance_transaction":null,"refunds":[]}`

	// One issued on the open invoice, then voided. Stripe gave no reason.
	creditNoteVoided = `{"id":"cn_0","object":"credit_note","number":"1042-0003-CN-00","status":"void","type":"pre_payment",
	  "amount":1000,"total":1000,"created":1796084000,"voided_at":1796085000,"reason":null,"memo":null,
	  "out_of_band_amount":null,"customer_balance_transaction":null,"refunds":[]}`
)

func listOf(newestFirst ...string) string { return paymentList(newestFirst...) }

func retrieveCredits(t *testing.T, f *fakeInvoices) *InvoiceResult {
	t.Helper()
	if f.invoice == "" {
		f.invoice = `{"id":"in_1","object":"invoice","status":"paid","customer":"cus_1","amount_paid":61515}`
	}
	res, err := newInvoicesClient(t, f).RetrieveInvoice(context.Background(), "in_1")
	if err != nil {
		t.Fatalf("RetrieveInvoice: %v", err)
	}
	return res
}

func TestRetrieveInvoice_CreditNoteRefunded(t *testing.T) {
	f := &fakeInvoices{
		payments: listOf(cardPayment(`"amount_refunded":20000,"refunded":false,"disputed":false`)),
		gets: map[string]string{
			"/v1/credit_notes":          listOf(creditNoteRefunded),
			"/v1/refunds?charge=ch_1":   listOf(refundToCard),
			"/v1/disputes?charge=ch_1":  listOf(`{"id":"dp_unasked","object":"dispute","status":"lost","amount":1}`),
			"/v1/refunds?charge=ch_999": listOf(),
		},
	}
	res := retrieveCredits(t, f)
	wantNotes := []CreditNoteResult{{
		ID: "cn_1", Number: "1042-0003-CN-01", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued,
		Amount: 20000, IssuedAt: unix(1796200000),
		Reason: stripev1alpha1.StripeInvoiceCreditReasonProductUnsatisfactory, Memo: "Cabling finished a week late",
	}}
	if !reflect.DeepEqual(res.CreditNotes, wantNotes) {
		t.Errorf("credit notes = %+v, want %+v", res.CreditNotes, wantNotes)
	}
	wantRefunds := []RefundResult{{
		ID: "re_1", Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: 20000, Time: unix(1796200000),
		PaymentID: "inpay_card", CreditNoteID: "cn_1",
		// The refund has no reason of its own: its credit note's stands.
		Reason: stripev1alpha1.StripeInvoiceCreditReasonProductUnsatisfactory,
	}}
	if !reflect.DeepEqual(res.Refunds, wantRefunds) {
		t.Errorf("refunds = %+v, want %+v", res.Refunds, wantRefunds)
	}
	if len(res.Disputes) != 0 {
		t.Errorf("disputes = %+v, want none: the charge isn't disputed", res.Disputes)
	}

	// The invoice, its payments, its credit notes with their refunds in
	// full, and the refunds of the one charge Stripe marks as refunded.
	notes := f.find(http.MethodGet, "/v1/credit_notes")
	if len(notes) != 1 || notes[0].form.Get("invoice") != "in_1" || !slices.Contains(expands(notes[0]), "data.refunds.refund") {
		t.Errorf("credit note lists = %v, want one for in_1 with its refunds", notes)
	}
	refunds := f.find(http.MethodGet, "/v1/refunds")
	if len(refunds) != 1 || refunds[0].form.Get("charge") != "ch_1" {
		t.Errorf("refund lists = %v, want one for ch_1", refunds)
	}
	if len(f.requests) != 4 || len(f.find(http.MethodGet, "/v1/disputes")) != 0 {
		t.Errorf("made %d Stripe calls, want 4 and none for disputes: %v", len(f.requests), f.requests)
	}
}

func TestRetrieveInvoice_AChargeThatPaidTwoInvoices(t *testing.T) {
	// One charge of 1,000.00 paid two invoices, 600.00 of in_1 and 400.00
	// of in_2. Stripe keeps a refund and a dispute against the charge.
	const (
		refunded = `"amount_refunded":30000,"refunded":false,"disputed":true`
		refund   = `{"id":"re_1","object":"refund","status":"succeeded","amount":30000,"created":1796200000,
		  "charge":"ch_1","payment_intent":"pi_1","reason":"requested_by_customer"}`
		dispute = `{"id":"dp_1","object":"dispute","status":"needs_response","amount":100000,"created":1796600000,
		  "charge":"ch_1","payment_intent":"pi_1","reason":"fraudulent","balance_transactions":[]}`
	)
	// creditNote is a credit note that gives the refund the amount as its
	// part of it.
	creditNote := func(id string, amount int64) string {
		return `{"id":"` + id + `","object":"credit_note","number":"` + id + `","status":"issued","type":"post_payment",
		  "total":` + itoa(amount) + `,"created":1796200000,"reason":"order_change",
		  "refunds":[{"amount_refunded":` + itoa(amount) + `,"type":"refund","refund":` + refund + `}]}`
	}
	shared := func(creditNotes map[string]string) *fakeInvoices {
		f := &fakeInvoices{
			invoice: `{"id":"in_1","object":"invoice","status":"paid","customer":"cus_1","amount_paid":60000}`,
			gets: map[string]string{
				"/v1/invoices/in_2":                 `{"id":"in_2","object":"invoice","status":"paid","customer":"cus_1","amount_paid":40000}`,
				"/v1/invoice_payments?invoice=in_1": listOf(sharedPayment("inpay_a", 60000, refunded)),
				"/v1/invoice_payments?invoice=in_2": listOf(sharedPayment("inpay_b", 40000, refunded)),
				"/v1/refunds?charge=ch_1":           listOf(refund),
				"/v1/disputes?charge=ch_1":          listOf(dispute),
			},
		}
		for invoice, note := range creditNotes {
			f.gets["/v1/credit_notes?invoice="+invoice] = listOf(note)
		}
		return f
	}
	read := func(t *testing.T, f *fakeInvoices) (first, second *InvoiceResult) {
		t.Helper()
		client := newInvoicesClient(t, f)
		var err error
		if first, err = client.RetrieveInvoice(context.Background(), "in_1"); err != nil {
			t.Fatalf("RetrieveInvoice in_1: %v", err)
		}
		if second, err = client.RetrieveInvoice(context.Background(), "in_2"); err != nil {
			t.Fatalf("RetrieveInvoice in_2: %v", err)
		}
		if len(first.Payments) != 1 || first.Payments[0].Amount != 60000 || len(second.Payments) != 1 || second.Payments[0].Amount != 40000 {
			t.Fatalf("payments = %+v and %+v, want each invoice's share of the charge", first.Payments, second.Payments)
		}
		return first, second
	}
	refundedOn := func(invoices ...*InvoiceResult) (total int64) {
		for _, inv := range invoices {
			for _, r := range inv.Refunds {
				total += r.Amount
			}
		}
		return total
	}

	t.Run("a refund and a dispute on the charge are neither invoice's", func(t *testing.T) {
		f := shared(nil)
		first, second := read(t, f)
		// Stripe doesn't say which invoice the 300.00 was returned from,
		// or which is disputed: counting them on both would count the
		// refund twice and dispute 2,000.00 of a 1,000.00 charge.
		for _, inv := range []*InvoiceResult{first, second} {
			if len(inv.Refunds) != 0 || len(inv.Disputes) != 0 {
				t.Errorf("invoice %s reports refunds %+v and disputes %+v of a charge it shares", inv.ID, inv.Refunds, inv.Disputes)
			}
		}
		if got := refundedOn(first, second); got > 30000 {
			t.Errorf("the two invoices report %d refunded between them, of a refund of 30000", got)
		}
		// Nothing would be done with them, so they aren't read.
		if n := len(f.find(http.MethodGet, "/v1/refunds")) + len(f.find(http.MethodGet, "/v1/disputes")); n != 0 {
			t.Errorf("read a shared charge's refunds and disputes %d times", n)
		}
	})

	t.Run("a credit note says how much of the refund is its invoice's", func(t *testing.T) {
		// in_1's credit note takes 200.00 of the 300.00 refund.
		first, second := read(t, shared(map[string]string{"in_1": creditNote("cn_a", 20000)}))
		want := []RefundResult{{
			ID: "re_1", Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: 20000, Time: unix(1796200000),
			PaymentID: "inpay_a", CreditNoteID: "cn_a", Reason: stripev1alpha1.StripeInvoiceCreditReasonRequestedByCustomer,
		}}
		if !reflect.DeepEqual(first.Refunds, want) {
			t.Errorf("in_1 refunds = %+v, want %+v: the credit note's amount, not the refund's", first.Refunds, want)
		}
		if len(second.Refunds) != 0 {
			t.Errorf("in_2 refunds = %+v, want none: no credit note of its lists the refund", second.Refunds)
		}
		if len(first.Disputes) != 0 || len(second.Disputes) != 0 {
			t.Errorf("disputes = %+v and %+v, want none", first.Disputes, second.Disputes)
		}
	})

	t.Run("credit notes on both invoices split the refund between them", func(t *testing.T) {
		first, second := read(t, shared(map[string]string{"in_1": creditNote("cn_a", 20000), "in_2": creditNote("cn_b", 10000)}))
		if len(first.Refunds) != 1 || first.Refunds[0].Amount != 20000 || first.Refunds[0].PaymentID != "inpay_a" ||
			len(second.Refunds) != 1 || second.Refunds[0].Amount != 10000 || second.Refunds[0].PaymentID != "inpay_b" {
			t.Errorf("refunds = %+v and %+v, want 20000 on in_1 and 10000 on in_2", first.Refunds, second.Refunds)
		}
		if got := refundedOn(first, second); got != 30000 {
			t.Errorf("the two invoices report %d refunded between them, want the refund's 30000", got)
		}
	})
}

func TestRetrieveInvoice_AChargeForMoreThanItsInvoice(t *testing.T) {
	// One invoice, paid 400.00 out of a charge of 1,000.00: the rest of
	// the charge paid no invoice. A refund of the charge may be of that.
	f := &fakeInvoices{
		invoice:  `{"id":"in_1","object":"invoice","status":"paid","customer":"cus_1","amount_paid":40000}`,
		payments: listOf(sharedPayment("inpay_a", 40000, `"amount_refunded":30000,"refunded":false,"disputed":true`)),
		gets: map[string]string{
			"/v1/refunds?charge=ch_1":  listOf(refundToCard),
			"/v1/disputes?charge=ch_1": listOf(`{"id":"dp_1","object":"dispute","status":"lost","amount":100000,"created":1796600000}`),
		},
	}
	res := retrieveCredits(t, f)
	if len(res.Refunds) != 0 || len(res.Disputes) != 0 {
		t.Errorf("refunds %+v and disputes %+v, want none: the charge isn't this invoice's alone", res.Refunds, res.Disputes)
	}
}

func TestRetrieveInvoice_CreditNotesToBalanceOutOfBandAndVoided(t *testing.T) {
	f := &fakeInvoices{
		payments: listOf(cardPayment(notRefunded)),
		gets: map[string]string{
			// Newest first, as Stripe lists them.
			"/v1/credit_notes": listOf(creditNoteOutOfBand, creditNoteToBalance, creditNoteVoided),
		},
	}
	res := retrieveCredits(t, f)
	wantNotes := []CreditNoteResult{
		{
			ID: "cn_0", Number: "1042-0003-CN-00", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusVoid,
			Amount: 1000, IssuedAt: unix(1796084000), VoidedAt: unix(1796085000),
			Reason: stripev1alpha1.StripeInvoiceCreditReasonOther,
		},
		{
			ID: "cn_2", Number: "1042-0003-CN-02", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued,
			Amount: 5000, IssuedAt: unix(1796300000), Reason: stripev1alpha1.StripeInvoiceCreditReasonOrderChange,
		},
		{
			ID: "cn_3", Number: "1042-0003-CN-03", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued,
			Amount: 15000, IssuedAt: unix(1796400000), Reason: stripev1alpha1.StripeInvoiceCreditReasonDuplicate,
			Memo: "Wire returned",
		},
	}
	if !reflect.DeepEqual(res.CreditNotes, wantNotes) {
		t.Errorf("credit notes = %+v, want %+v", res.CreditNotes, wantNotes)
	}
	// The balance credit returns no money, so it's no refund: the
	// customer's balance shows it. The amount settled outside Stripe is
	// one, so the money that left shows.
	wantRefunds := []RefundResult{{
		ID: "cn_3-out-of-band", Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: 15000,
		Time: unix(1796400000), CreditNoteID: "cn_3", Reason: stripev1alpha1.StripeInvoiceCreditReasonDuplicate,
	}}
	if !reflect.DeepEqual(res.Refunds, wantRefunds) {
		t.Errorf("refunds = %+v, want %+v", res.Refunds, wantRefunds)
	}
	// Nothing was refunded through Stripe, so no charge's refunds are read.
	if len(f.requests) != 3 {
		t.Errorf("made %d Stripe calls, want 3: %v", len(f.requests), f.requests)
	}
}

func TestRetrieveInvoice_RefundsWithoutACreditNote(t *testing.T) {
	f := &fakeInvoices{
		payments: listOf(cardPayment(`"amount_refunded":8000,"refunded":false,"disputed":false`)),
		gets: map[string]string{
			"/v1/refunds?charge=ch_1": listOf(
				`{"id":"re_4","object":"refund","status":"requires_action","amount":1000,"created":1796500300,"charge":"ch_1","payment_intent":"pi_1","reason":null}`,
				`{"id":"re_3","object":"refund","status":"canceled","amount":2000,"created":1796500200,"charge":"ch_1","payment_intent":"pi_1","reason":"duplicate"}`,
				`{"id":"re_2","object":"refund","status":"failed","amount":3000,"created":1796500100,"charge":"ch_1","payment_intent":"pi_1","reason":"fraudulent","failure_reason":"lost_or_stolen_card"}`,
				`{"id":"re_1","object":"refund","status":"succeeded","amount":5000,"created":1796500000,"charge":"ch_1","payment_intent":"pi_1","reason":"requested_by_customer"}`,
				`{"id":"re_0","object":"refund","status":"pending","amount":3000,"created":1796499000,"charge":"ch_1","payment_intent":"pi_1","reason":"expired_uncaptured_charge"}`),
		},
	}
	res := retrieveCredits(t, f)
	refund := func(id string, status stripev1alpha1.StripeInvoiceRefundStatus, amount, at int64, reason stripev1alpha1.StripeInvoiceCreditReason) RefundResult {
		return RefundResult{ID: id, Status: status, Amount: amount, Time: unix(at), PaymentID: "inpay_card", Reason: reason}
	}
	want := []RefundResult{
		refund("re_0", stripev1alpha1.StripeInvoiceRefundStatusPending, 3000, 1796499000, stripev1alpha1.StripeInvoiceCreditReasonOther),
		refund("re_1", stripev1alpha1.StripeInvoiceRefundStatusSucceeded, 5000, 1796500000, stripev1alpha1.StripeInvoiceCreditReasonRequestedByCustomer),
		refund("re_2", stripev1alpha1.StripeInvoiceRefundStatusFailed, 3000, 1796500100, stripev1alpha1.StripeInvoiceCreditReasonFraudulent),
		refund("re_3", stripev1alpha1.StripeInvoiceRefundStatusCanceled, 2000, 1796500200, stripev1alpha1.StripeInvoiceCreditReasonDuplicate),
		refund("re_4", stripev1alpha1.StripeInvoiceRefundStatusPending, 1000, 1796500300, stripev1alpha1.StripeInvoiceCreditReasonOther),
	}
	if !reflect.DeepEqual(res.Refunds, want) {
		t.Errorf("refunds = %+v, want %+v", res.Refunds, want)
	}
	if len(res.CreditNotes) != 0 {
		t.Errorf("credit notes = %+v, want none", res.CreditNotes)
	}
}

func TestRetrieveInvoice_AFailedRefundOnACreditNoteIsStillReported(t *testing.T) {
	// The refund failed, so Stripe no longer counts the charge as refunded
	// and its refunds aren't listed. The credit note still names it.
	failed := `{"id":"re_1","object":"refund","status":"failed","amount":20000,"created":1796200000,"charge":"ch_1","payment_intent":"pi_1","reason":null}`
	f := &fakeInvoices{
		payments: listOf(cardPayment(notRefunded)),
		gets: map[string]string{"/v1/credit_notes": listOf(`{"id":"cn_1","object":"credit_note","status":"issued","total":20000,
		  "created":1796200000,"reason":null,"refunds":[{"amount_refunded":20000,"type":"refund","refund":` + failed + `}]}`)},
	}
	res := retrieveCredits(t, f)
	want := []RefundResult{{
		ID: "re_1", Status: stripev1alpha1.StripeInvoiceRefundStatusFailed, Amount: 20000, Time: unix(1796200000),
		PaymentID: "inpay_card", CreditNoteID: "cn_1", Reason: stripev1alpha1.StripeInvoiceCreditReasonOther,
	}}
	if !reflect.DeepEqual(res.Refunds, want) || len(f.find(http.MethodGet, "/v1/refunds")) != 0 {
		t.Errorf("refunds = %+v, want %+v, with no charge's refunds listed", res.Refunds, want)
	}
}

func TestRetrieveInvoice_DisputeThroughEachStatus(t *testing.T) {
	const withdrawn, reinstated = `{"id":"txn_1","object":"balance_transaction","amount":-61515,"created":1796600100,"reporting_category":"dispute"}`,
		`{"id":"txn_2","object":"balance_transaction","amount":61515,"created":1796900000,"reporting_category":"dispute_reversal"}`
	for _, tc := range []struct {
		stripeStatus, transactions string
		want                       stripev1alpha1.StripeInvoiceDisputeStatus
		closed                     bool
		closedAt                   int64
	}{
		// An inquiry: the bank asks, and no money moves.
		{"warning_needs_response", ``, stripev1alpha1.StripeInvoiceDisputeStatusInquiry, false, 0},
		{"warning_under_review", ``, stripev1alpha1.StripeInvoiceDisputeStatusInquiry, false, 0},
		{"warning_closed", ``, stripev1alpha1.StripeInvoiceDisputeStatusInquiry, true, 0},
		// A chargeback: the money is taken back when it opens.
		{"needs_response", withdrawn, stripev1alpha1.StripeInvoiceDisputeStatusOpen, false, 0},
		{"under_review", withdrawn, stripev1alpha1.StripeInvoiceDisputeStatusOpen, false, 0},
		// Won: it comes back, which is the one time Stripe keeps.
		{"won", withdrawn + "," + reinstated, stripev1alpha1.StripeInvoiceDisputeStatusWon, true, 1796900000},
		// Lost: nothing more moves, so Stripe has no time for it.
		{"lost", withdrawn, stripev1alpha1.StripeInvoiceDisputeStatusLost, true, 0},
		// Statuses the client has that Stripe's reference doesn't list.
		{"prevented", ``, stripev1alpha1.StripeInvoiceDisputeStatusInquiry, true, 0},
		{"appeal_needs_response", withdrawn, stripev1alpha1.StripeInvoiceDisputeStatusOpen, false, 0},
		{"appeal_under_review", withdrawn, stripev1alpha1.StripeInvoiceDisputeStatusOpen, false, 0},
	} {
		t.Run(tc.stripeStatus, func(t *testing.T) {
			f := &fakeInvoices{
				payments: listOf(cardPayment(`"amount_refunded":0,"refunded":false,"disputed":true`)),
				gets: map[string]string{"/v1/disputes?charge=ch_1": listOf(`{"id":"dp_1","object":"dispute","status":"` + tc.stripeStatus + `",
				  "amount":61515,"created":1796600000,"charge":"ch_1","payment_intent":"pi_1","reason":"product_not_received",
				  "balance_transactions":[` + tc.transactions + `]}`)},
			}
			res := retrieveCredits(t, f)
			want := []DisputeResult{{
				ID: "dp_1", Status: tc.want, Amount: 61515, OpenedAt: unix(1796600000), Closed: tc.closed,
				PaymentID: "inpay_card", Reason: "product_not_received",
			}}
			if tc.closedAt != 0 {
				want[0].ClosedAt = unix(tc.closedAt)
			}
			if !reflect.DeepEqual(res.Disputes, want) {
				t.Errorf("disputes = %+v, want %+v", res.Disputes, want)
			}
			disputes := f.find(http.MethodGet, "/v1/disputes")
			if len(disputes) != 1 || disputes[0].form.Get("charge") != "ch_1" || len(f.find(http.MethodGet, "/v1/refunds")) != 0 {
				t.Errorf("want the disputed charge's disputes listed once, and no refunds: %v", f.requests)
			}
		})
	}
}

// A customer's cash balance transactions, as Stripe lists them. Each is in
// one currency, and says what that currency's balance came to after it.

// cashFunded is a bank transfer onto a balance of zero.
func cashFunded(id, currency, reference string, amount, at int64) string {
	return cashFundedOnto(id, currency, reference, amount, 0, at)
}

// cashFundedOnto is a bank transfer onto a balance that already held
// before.
func cashFundedOnto(id, currency, reference string, amount, before, at int64) string {
	return `{"id":"` + id + `","object":"customer_cash_balance_transaction","type":"funded","currency":"` + currency + `",
	  "created":` + itoa(at) + `,"net_amount":` + itoa(amount) + `,"ending_balance":` + itoa(before+amount) + `,
	  "funded":{"bank_transfer":{"type":"us_bank_transfer","reference":"` + reference + `","us_bank_transfer":{"network":"ach","sender_name":"HALCYON ROBOTICS"}}}}`
}

func cashApplied(id, currency, intent string, amount, at int64) string {
	return `{"id":"` + id + `","object":"customer_cash_balance_transaction","type":"applied_to_payment","currency":"` + currency + `",
	  "created":` + itoa(at) + `,"net_amount":` + itoa(-amount) + `,"applied_to_payment":{"payment_intent":"` + intent + `"}}`
}

func cashOther(id, kind, currency string, amount, at int64) string {
	return `{"id":"` + id + `","object":"customer_cash_balance_transaction","type":"` + kind + `","currency":"` + currency + `",
	  "created":` + itoa(at) + `,"net_amount":` + itoa(amount) + `}`
}

func TestRetrieveInvoice_BankTransferReference(t *testing.T) {
	// The customer's cash balance, newest first: a later transfer for
	// another invoice, then the one that paid this invoice's part payment,
	// then an earlier one.
	f := &fakeInvoices{
		invoice:  `{"id":"in_1","object":"invoice","status":"open","customer":"cus_1","amount_paid":20000,"amount_remaining":41515}`,
		payments: listOf(partPaidByTransfer, waitingForTheRest),
		gets: map[string]string{"/v1/customers/cus_1/cash_balance_transactions": listOf(
			cashApplied("ccsbtxn_6", "usd", "pi_later", 20000, 1796190001),
			cashFunded("ccsbtxn_5", "usd", "HALCYON 1042-0004", 20000, 1796190000),
			cashApplied("ccsbtxn_4", "usd", "pi_3", 20000, 1796090000),
			// A transfer in euros, between the two: no part of this payment.
			cashFunded("ccsbtxn_3e", "eur", "HALCYON EUR", 20000, 1796089995),
			cashFunded("ccsbtxn_3", "usd", "HALCYON 1042-0002", 20000, 1796089990),
			cashApplied("ccsbtxn_2", "usd", "pi_earlier", 20000, 1796000001),
			cashFunded("ccsbtxn_1", "usd", "HALCYON 1042-0001", 20000, 1796000000),
		)},
	}
	res := retrieveCredits(t, f)
	// The invoice's own payment, for the rest, hasn't been tried.
	if len(res.Payments) != 1 {
		t.Fatalf("payments = %+v, want the transfer alone", res.Payments)
	}
	if transfer := res.Payments[0]; transfer.ID != "inpay_transfer" || transfer.Reference != "HALCYON 1042-0002" {
		t.Errorf("bank transfer = %+v, want the reference of the transfer that funded it", transfer)
	}
	if n := len(f.find(http.MethodGet, "/v1/customers/cus_1/cash_balance_transactions")); n != 1 {
		t.Errorf("cash balance read %d times, want once", n)
	}

	// An invoice paid by card never reads the cash balance.
	f = &fakeInvoices{payments: listOf(cardPayment(notRefunded))}
	retrieveCredits(t, f)
	if n := len(f.find(http.MethodGet, "/v1/customers/cus_1/cash_balance_transactions")); n != 0 {
		t.Errorf("cash balance read %d times for a card payment", n)
	}
}

// bankTransferReferences reads the references of payments made from the
// cash balance by the given PaymentIntents, with the customer's cash
// balance transactions as given, newest first.
func bankTransferReferences(t *testing.T, intents []string, newestFirst ...string) map[string]string {
	t.Helper()
	f := &fakeInvoices{gets: map[string]string{"/v1/customers/cus_1/cash_balance_transactions": listOf(newestFirst...)}}
	payments := make([]PaymentResult, len(intents))
	links := make([]paymentLink, len(intents))
	for i, intent := range intents {
		payments[i] = PaymentResult{ID: "inpay_" + intent}
		links[i] = paymentLink{paymentID: "inpay_" + intent, intentID: intent, fromCashBalance: true}
	}
	if err := newInvoicesClient(t, f).setBankTransferReferences(context.Background(), "cus_1", payments, links); err != nil {
		t.Fatalf("setBankTransferReferences: %v", err)
	}
	out := map[string]string{}
	for i, intent := range intents {
		out[intent] = payments[i].Reference
	}
	return out
}

func TestBankTransferReferences_AreMatchedWithinACurrency(t *testing.T) {
	// A customer who pays in dollars and in euros. The transfers and what
	// they paid are interleaved: read without regard to currency, the euro
	// transfer would be taken as funding the dollar payment.
	got := bankTransferReferences(t, []string{"pi_usd", "pi_eur"},
		cashFunded("ccsbtxn_6", "usd", "USD LATER", 70000, 1796000600),
		cashApplied("ccsbtxn_5", "eur", "pi_eur", 30000, 1796000500),
		cashApplied("ccsbtxn_4", "usd", "pi_usd", 50000, 1796000400),
		cashFunded("ccsbtxn_3", "eur", "EUR 1042-0007", 30000, 1796000300),
		cashFunded("ccsbtxn_2", "usd", "USD 1042-0006", 50000, 1796000200),
		cashApplied("ccsbtxn_1a", "eur", "pi_eur_earlier", 10000, 1796000150),
		cashFunded("ccsbtxn_1", "eur", "EUR EARLIER", 10000, 1796000100),
	)
	want := map[string]string{"pi_usd": "USD 1042-0006", "pi_eur": "EUR 1042-0007"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("references = %v, want %v: each from a transfer in its own currency", got, want)
	}

	// The same, with the dollar transfer further back than Stripe's records
	// go: the dollar payment has no reference, not the euro transfer's.
	got = bankTransferReferences(t, []string{"pi_usd", "pi_eur"},
		cashFunded("ccsbtxn_4", "usd", "USD LATER", 70000, 1796000600),
		cashApplied("ccsbtxn_3", "eur", "pi_eur", 30000, 1796000500),
		cashApplied("ccsbtxn_2", "usd", "pi_usd", 50000, 1796000400),
		cashFunded("ccsbtxn_1", "eur", "EUR 1042-0007", 30000, 1796000300),
	)
	want = map[string]string{"pi_usd": "", "pi_eur": "EUR 1042-0007"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("references = %v, want %v", got, want)
	}

	// Each currency's sums are its own: what was applied in euros doesn't
	// count against a dollar transfer, and euros already on the balance
	// don't cast doubt on one.
	got = bankTransferReferences(t, []string{"pi_usd"},
		cashApplied("ccsbtxn_3", "eur", "pi_other", 90000, 1796000300),
		cashApplied("ccsbtxn_2", "usd", "pi_usd", 50000, 1796000200),
		cashFunded("ccsbtxn_1", "usd", "USD 1042-0006", 50000, 1796000100),
		cashFunded("ccsbtxn_0", "eur", "EUR UNSPENT", 90000, 1796000000),
	)
	if got["pi_usd"] != "USD 1042-0006" {
		t.Errorf("reference = %q, want the dollar transfer's", got["pi_usd"])
	}
}

func TestBankTransferReferences_NeedTheTransferToBeTheOnlyMoneyThere(t *testing.T) {
	// The balance is at zero, USD 100 comes in, and USD 50 of it pays the
	// invoice: nothing else could have.
	got := bankTransferReferences(t, []string{"pi_1"},
		cashApplied("ccsbtxn_2", "usd", "pi_1", 5000, 1796000200),
		cashFunded("ccsbtxn_1", "usd", "HALCYON 1042-0002", 10000, 1796000100),
	)
	if got["pi_1"] != "HALCYON 1042-0002" {
		t.Errorf("reference = %q, want the transfer's: it was the only money on the balance", got["pi_1"])
	}

	// The customer already has USD 100 there, another USD 100 comes in,
	// and USD 50 pays the invoice. The later transfer is enough on its
	// own, but so was the money already there: Stripe spends the balance
	// as one sum, so which paid can't be told.
	got = bankTransferReferences(t, []string{"pi_1"},
		cashApplied("ccsbtxn_3", "usd", "pi_1", 5000, 1796000300),
		cashFundedOnto("ccsbtxn_2", "usd", "HALCYON LATER", 10000, 10000, 1796000200),
		cashFunded("ccsbtxn_1", "usd", "HALCYON EARLIER", 10000, 1796000100),
	)
	if got["pi_1"] != "" {
		t.Errorf("reference = %q, want none: USD 100 was already on the balance", got["pi_1"])
	}

	// The same, with the earlier money further back than is read: the
	// transfer's own ending balance says it was there.
	got = bankTransferReferences(t, []string{"pi_1"},
		cashApplied("ccsbtxn_3", "usd", "pi_1", 5000, 1796000300),
		cashFundedOnto("ccsbtxn_2", "usd", "HALCYON LATER", 10000, 10000, 1796000200),
	)
	if got["pi_1"] != "" {
		t.Errorf("reference = %q, want none: the balance wasn't at zero when the transfer came in", got["pi_1"])
	}

	// Earlier money that was all used before the transfer came in leaves
	// the balance at zero again, and the transfer the only money there.
	got = bankTransferReferences(t, []string{"pi_1"},
		cashApplied("ccsbtxn_4", "usd", "pi_1", 5000, 1796000400),
		cashFunded("ccsbtxn_3", "usd", "HALCYON LATER", 10000, 1796000300),
		cashApplied("ccsbtxn_2", "usd", "pi_earlier", 10000, 1796000200),
		cashFunded("ccsbtxn_1", "usd", "HALCYON EARLIER", 10000, 1796000100),
	)
	if got["pi_1"] != "HALCYON LATER" {
		t.Errorf("reference = %q, want the later transfer's: the earlier money was spent", got["pi_1"])
	}

	// What an overpayment leaves behind counts: the next invoice's
	// transfer comes onto it, and takes no reference.
	got = bankTransferReferences(t, []string{"pi_first", "pi_next"},
		cashApplied("ccsbtxn_4", "usd", "pi_next", 20000, 1796000400),
		cashFundedOnto("ccsbtxn_3", "usd", "HALCYON DEC", 20000, 500, 1796000300),
		cashApplied("ccsbtxn_2", "usd", "pi_first", 20000, 1796000200),
		cashFunded("ccsbtxn_1", "usd", "HALCYON NOV", 20500, 1796000100),
	)
	if want := map[string]string{"pi_first": "HALCYON NOV", "pi_next": ""}; !reflect.DeepEqual(got, want) {
		t.Errorf("references = %v, want %v", got, want)
	}
}

func TestBankTransferReferences_AreLeftOutWhenTheTransferIsUncertain(t *testing.T) {
	for _, tc := range []struct {
		name        string
		newestFirst []string
		want        string
	}{
		{
			// One transfer for two invoices: both are certainly its.
			name: "one transfer that paid this and another invoice",
			newestFirst: []string{
				cashApplied("ccsbtxn_3", "usd", "pi_other", 30000, 1796000300),
				cashApplied("ccsbtxn_2", "usd", "pi_1", 20000, 1796000200),
				cashFunded("ccsbtxn_1", "usd", "HALCYON NOV", 50000, 1796000100),
			},
			want: "HALCYON NOV",
		},
		{
			// A transfer for more than the invoice, the rest left over.
			name: "an overpayment",
			newestFirst: []string{
				cashApplied("ccsbtxn_2", "usd", "pi_1", 20000, 1796000200),
				cashFunded("ccsbtxn_1", "usd", "HALCYON NOV", 20500, 1796000100),
			},
			want: "HALCYON NOV",
		},
		{
			name: "two transfers that paid it between them",
			newestFirst: []string{
				cashApplied("ccsbtxn_3", "usd", "pi_1", 20000, 1796000300),
				cashFundedOnto("ccsbtxn_2", "usd", "SECOND HALF", 10000, 10000, 1796000200),
				cashFunded("ccsbtxn_1", "usd", "FIRST HALF", 10000, 1796000100),
			},
		},
		{
			name: "a transfer topped up from what an earlier one left",
			newestFirst: []string{
				cashApplied("ccsbtxn_4", "usd", "pi_1", 20000, 1796000400),
				cashFundedOnto("ccsbtxn_3", "usd", "SHORT BY FIVE", 19500, 500, 1796000300),
				cashApplied("ccsbtxn_2", "usd", "pi_earlier", 20000, 1796000200),
				cashFunded("ccsbtxn_1", "usd", "OVER BY FIVE", 20500, 1796000100),
			},
		},
		{
			name: "a transfer that also paid another invoice, and wasn't enough for both",
			newestFirst: []string{
				cashApplied("ccsbtxn_3", "usd", "pi_other", 15000, 1796000300),
				cashApplied("ccsbtxn_2", "usd", "pi_1", 20000, 1796000200),
				cashFunded("ccsbtxn_1", "usd", "HALCYON NOV", 20000, 1796000100),
			},
		},
		{
			name: "money back from another payment since the transfer",
			newestFirst: []string{
				cashApplied("ccsbtxn_3", "usd", "pi_1", 20000, 1796000300),
				cashOther("ccsbtxn_2", "unapplied_from_payment", "usd", 20000, 1796000200),
				cashFunded("ccsbtxn_1", "usd", "HALCYON NOV", 20000, 1796000100),
			},
		},
		{
			name: "a refund to the cash balance since the transfer",
			newestFirst: []string{
				cashApplied("ccsbtxn_3", "usd", "pi_1", 20000, 1796000300),
				cashOther("ccsbtxn_2", "refunded_from_payment", "usd", 20000, 1796000200),
				cashFunded("ccsbtxn_1", "usd", "HALCYON NOV", 20000, 1796000100),
			},
		},
		{
			name: "a transfer reversed since",
			newestFirst: []string{
				cashOther("ccsbtxn_3", "funding_reversed", "usd", -20000, 1796000300),
				cashApplied("ccsbtxn_2", "usd", "pi_1", 20000, 1796000200),
				cashFunded("ccsbtxn_1", "usd", "HALCYON NOV", 20000, 1796000100),
			},
		},
		{
			name: "funding that isn't a bank transfer",
			newestFirst: []string{
				cashApplied("ccsbtxn_2", "usd", "pi_1", 20000, 1796000200),
				`{"id":"ccsbtxn_1","object":"customer_cash_balance_transaction","type":"funded","currency":"usd","created":1796000100,"net_amount":20000,"ending_balance":20000,"funded":{"bank_transfer":null}}`,
			},
		},
		{
			// Without it, what was there before the transfer isn't known.
			name: "a transfer Stripe gives no ending balance for",
			newestFirst: []string{
				cashApplied("ccsbtxn_2", "usd", "pi_1", 20000, 1796000200),
				`{"id":"ccsbtxn_1","object":"customer_cash_balance_transaction","type":"funded","currency":"usd","created":1796000100,"net_amount":20000,
				  "funded":{"bank_transfer":{"type":"us_bank_transfer","reference":"HALCYON NOV"}}}`,
			},
		},
		{
			name: "a transaction Stripe gives no currency for",
			newestFirst: []string{
				cashApplied("ccsbtxn_3", "usd", "pi_1", 20000, 1796000300),
				cashOther("ccsbtxn_2", "funded", "", 20000, 1796000200),
				cashFunded("ccsbtxn_1", "usd", "HALCYON NOV", 20000, 1796000100),
			},
		},
		{
			// Something else in another currency doesn't cast doubt on it.
			name: "money back in another currency since the transfer",
			newestFirst: []string{
				cashApplied("ccsbtxn_3", "usd", "pi_1", 20000, 1796000300),
				cashOther("ccsbtxn_2", "unapplied_from_payment", "eur", 20000, 1796000200),
				cashFunded("ccsbtxn_1", "usd", "HALCYON NOV", 20000, 1796000100),
			},
			want: "HALCYON NOV",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := bankTransferReferences(t, []string{"pi_1"}, tc.newestFirst...)["pi_1"]; got != tc.want {
				t.Errorf("reference = %q, want %q", got, tc.want)
			}
		})
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestInvoicesPaidBy(t *testing.T) {
	f := &fakeInvoices{payments: listOf(
		`{"id":"inpay_2","object":"invoice_payment","status":"paid","invoice":"in_1"}`,
		`{"id":"inpay_1","object":"invoice_payment","status":"canceled","invoice":"in_1"}`,
		`{"id":"inpay_0","object":"invoice_payment","status":"paid","invoice":"in_0"}`)}
	got, err := newInvoicesClient(t, f).InvoicesPaidBy(context.Background(), "pi_1")
	if err != nil || !reflect.DeepEqual(got, []string{"in_1", "in_0"}) {
		t.Errorf("invoices = %v, %v; want in_1 and in_0, once each", got, err)
	}
	calls := f.find(http.MethodGet, "/v1/invoice_payments")
	if len(calls) != 1 || calls[0].form.Get("payment[type]") != "payment_intent" || calls[0].form.Get("payment[payment_intent]") != "pi_1" {
		t.Errorf("payment lists = %v, want one for PaymentIntent pi_1", calls)
	}
}

func TestCustomerBalance(t *testing.T) {
	txn := func(id, kind string, amount, at int64, more string) string {
		return `{"id":"` + id + `","object":"customer_balance_transaction","type":"` + kind + `","amount":` + itoa(amount) +
			`,"created":` + itoa(at) + `,"currency":"usd","customer":"cus_1"` + more + `}`
	}
	f := &fakeInvoices{gets: map[string]string{
		"/v1/customers/cus_1": `{"id":"cus_1","object":"customer","balance":-12500,"currency":"usd"}`,
		// Every type Stripe has, newest first.
		"/v1/customers/cus_1/balance_transactions": listOf(
			txn("cbtxn_13", "adjustment", -4000, 1796001300, `,"invoice":null,"description":"Account credit for invoice acme","metadata":{"datum_credit_for":"uid-1"}`),
			txn("cbtxn_12", "checkout_session_subscription_payment_canceled", 100, 1796001200, `,"invoice":null`),
			txn("cbtxn_11", "checkout_session_subscription_payment", -100, 1796001100, `,"invoice":null`),
			txn("cbtxn_10", "unspent_receiver_credit", -700, 1796001000, `,"invoice":null`),
			txn("cbtxn_09", "unapplied_from_invoice", -2000, 1796000900, `,"invoice":"in_3"`),
			txn("cbtxn_08", "invoice_too_large", -300, 1796000800, `,"invoice":"in_5"`),
			txn("cbtxn_07", "invoice_too_small", 23, 1796000700, `,"invoice":"in_4"`),
			txn("cbtxn_06", "invoice_overpaid", -1500, 1796000600, `,"invoice":"in_3"`),
			txn("cbtxn_05", "credit_note", -5000, 1796000500, `,"invoice":"in_2","credit_note":"cn_2","description":null`),
			txn("cbtxn_04", "applied_to_invoice", 2000, 1796000400, `,"invoice":"in_3"`),
			txn("cbtxn_03", "adjustment", -10000, 1796000300, `,"invoice":null,"description":"Goodwill credit for the March outage"`),
			txn("cbtxn_02", "migration", -400, 1796000200, `,"invoice":null`),
			txn("cbtxn_01", "initial", 4352, 1796000100, `,"invoice":null,"description":"Balance brought over"`),
		),
	}}
	got, err := newInvoicesClient(t, f).CustomerBalance(context.Background(), "cus_1")
	if err != nil {
		t.Fatalf("CustomerBalance: %v", err)
	}
	if got.Balance != -12500 {
		t.Errorf("balance = %d, want -12500: credit, signed as Stripe signs it", got.Balance)
	}
	want := []BalanceTransactionResult{
		{ID: "cbtxn_01", Type: "initial", Amount: 4352, Time: unix(1796000100), Description: "Balance brought over"},
		{ID: "cbtxn_02", Type: "migration", Amount: -400, Time: unix(1796000200)},
		{ID: "cbtxn_03", Type: "adjustment", Amount: -10000, Time: unix(1796000300), Description: "Goodwill credit for the March outage"},
		{ID: "cbtxn_04", Type: "applied_to_invoice", Amount: 2000, Time: unix(1796000400), InvoiceID: "in_3"},
		{ID: "cbtxn_05", Type: "credit_note", Amount: -5000, Time: unix(1796000500), InvoiceID: "in_2", CreditNoteID: "cn_2"},
		{ID: "cbtxn_06", Type: "invoice_overpaid", Amount: -1500, Time: unix(1796000600), InvoiceID: "in_3"},
		{ID: "cbtxn_07", Type: "invoice_too_small", Amount: 23, Time: unix(1796000700), InvoiceID: "in_4"},
		{ID: "cbtxn_08", Type: "invoice_too_large", Amount: -300, Time: unix(1796000800), InvoiceID: "in_5"},
		{ID: "cbtxn_09", Type: "unapplied_from_invoice", Amount: -2000, Time: unix(1796000900), InvoiceID: "in_3"},
		{ID: "cbtxn_10", Type: "unspent_receiver_credit", Amount: -700, Time: unix(1796001000)},
		{ID: "cbtxn_11", Type: "checkout_session_subscription_payment", Amount: -100, Time: unix(1796001100)},
		{ID: "cbtxn_12", Type: "checkout_session_subscription_payment_canceled", Amount: 100, Time: unix(1796001200)},
		{ID: "cbtxn_13", Type: "adjustment", Amount: -4000, Time: unix(1796001300), Description: "Account credit for invoice acme", AccountCredit: true},
	}
	if !reflect.DeepEqual(got.Transactions, want) {
		t.Errorf("transactions = %+v, want %+v", got.Transactions, want)
	}
	calls := f.find(http.MethodGet, "/v1/customers/cus_1/balance_transactions")
	if len(f.requests) != 2 || len(calls) != 1 || calls[0].form.Get("limit") != "100" {
		t.Errorf("want two Stripe calls, the customer and its newest 100 transactions: %v", f.requests)
	}

	// A customer with no balance and nothing done to it.
	f = &fakeInvoices{gets: map[string]string{"/v1/customers/cus_1": `{"id":"cus_1","object":"customer","balance":0}`}}
	got, err = newInvoicesClient(t, f).CustomerBalance(context.Background(), "cus_1")
	if err != nil || got.Balance != 0 || len(got.Transactions) != 0 {
		t.Errorf("empty customer = %+v, %v", got, err)
	}

	// One someone deleted in Stripe.
	f = &fakeInvoices{gets: map[string]string{"/v1/customers/cus_1": `{"id":"cus_1","object":"customer","deleted":true}`}}
	if _, err = newInvoicesClient(t, f).CustomerBalance(context.Background(), "cus_1"); !errors.Is(err, ErrCustomerDeleted) {
		t.Errorf("deleted customer: err = %v, want ErrCustomerDeleted", err)
	}
}
