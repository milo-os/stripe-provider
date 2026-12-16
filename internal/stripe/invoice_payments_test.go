// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// The invoice payments below are Stripe's, cut down to what's read. Stripe
// lists the newest first.
const (
	// A card charged for the whole invoice.
	paidByCard = `{"id":"inpay_card","object":"invoice_payment","status":"paid","is_default":true,
	  "amount_requested":61515,"amount_paid":61515,"created":1796083200,
	  "status_transitions":{"paid_at":1796086800,"canceled_at":null},
	  "payment":{"type":"payment_intent","payment_intent":{"id":"pi_1","object":"payment_intent","status":"succeeded",
	    "payment_method":{"id":"pm_visa","object":"payment_method","type":"card","card":{"brand":"visa","last4":"4242"}},
	    "latest_charge":{"id":"ch_1","object":"charge","status":"succeeded","created":1796086800,"payment_method":"pm_visa",
	      "payment_method_details":{"type":"card","card":{"brand":"visa","last4":"4242"}}}}}}`

	// The same payment while its card is being declined: Stripe keeps it
	// open, takes the card off the PaymentIntent and leaves it on the error.
	declinedCard = `{"id":"inpay_card","object":"invoice_payment","status":"open","is_default":true,
	  "amount_requested":61515,"amount_paid":null,"created":1796083200,
	  "status_transitions":{"paid_at":null,"canceled_at":null},
	  "payment":{"type":"payment_intent","payment_intent":{"id":"pi_1","object":"payment_intent","status":"requires_payment_method",
	    "payment_method":null,
	    "last_payment_error":{"type":"card_error","code":"card_declined","decline_code":"insufficient_funds","charge":"ch_0",
	      "message":"Your card has insufficient funds.",
	      "payment_method":{"id":"pm_visa","object":"payment_method","type":"card","card":{"brand":"visa","last4":"4242"}}},
	    "latest_charge":{"id":"ch_0","object":"charge","status":"failed","created":1796084100,"payment_method":"pm_visa",
	      "failure_code":"card_declined","outcome":{"type":"issuer_declined","reason":"insufficient_funds"},
	      "payment_method_details":{"type":"card","card":{"brand":"visa","last4":"4242"}}}}}}`

	// A second payment, by bank debit, made after the card was declined.
	paidByBankDebit = `{"id":"inpay_ach","object":"invoice_payment","status":"paid","is_default":false,
	  "amount_requested":61515,"amount_paid":61515,"created":1796170000,
	  "status_transitions":{"paid_at":1796173600,"canceled_at":null},
	  "payment":{"type":"payment_intent","payment_intent":{"id":"pi_2","object":"payment_intent","status":"succeeded",
	    "latest_charge":{"id":"py_1","object":"charge","status":"succeeded","created":1796170000,"payment_method":"pm_bank",
	      "payment_method_details":{"type":"us_bank_account","us_bank_account":{"bank_name":"STRIPE TEST BANK","last4":"6789"}}}}}}`

	// A bank transfer the customer sent for part of the invoice, paid from
	// their cash balance.
	partPaidByTransfer = `{"id":"inpay_transfer","object":"invoice_payment","status":"paid","is_default":false,
	  "amount_requested":20000,"amount_paid":20000,"created":1796090000,
	  "status_transitions":{"paid_at":1796090000,"canceled_at":null},
	  "payment":{"type":"payment_intent","payment_intent":{"id":"pi_3","object":"payment_intent","status":"succeeded",
	    "latest_charge":{"id":"py_2","object":"charge","status":"succeeded","created":1796090000,"payment_method":"pm_balance",
	      "payment_method_details":{"type":"customer_balance","customer_balance":{}}}}}}`

	// The invoice's own payment, for the rest: nothing has been tried on
	// it.
	waitingForTheRest = `{"id":"inpay_default","object":"invoice_payment","status":"open","is_default":true,
	  "amount_requested":41515,"amount_paid":null,"created":1796083200,
	  "status_transitions":{"paid_at":null,"canceled_at":null},
	  "payment":{"type":"payment_intent","payment_intent":{"id":"pi_4","object":"payment_intent","status":"requires_payment_method",
	    "payment_method":null,"last_payment_error":null,"latest_charge":null}}}`

	// A wire that staff recorded on the invoice.
	paidOutOfBand = `{"id":"inpay_wire","object":"invoice_payment","status":"paid","is_default":false,
	  "amount_requested":61515,"amount_paid":61515,"created":1796100000,
	  "status_transitions":{"paid_at":1796100000,"canceled_at":null},
	  "payment":{"type":"payment_record","payment_record":{"id":"prec_1","object":"payment_record","reported_by":"self",
	    "payment_method_details":{"type":"custom","custom":{"display_name":"Wire","type":"cpmt_1"}},
	    "processor_details":{"type":"custom","custom":{"payment_reference":"WIRE-2291"}}}}}`

	// The invoice's own payment, canceled when the wire paid it.
	canceledByTheWire = `{"id":"inpay_default","object":"invoice_payment","status":"canceled","is_default":true,
	  "amount_requested":61515,"amount_paid":null,"created":1796083200,
	  "status_transitions":{"paid_at":null,"canceled_at":1796100001},
	  "payment":{"type":"payment_intent","payment_intent":{"id":"pi_5","object":"payment_intent","status":"canceled",
	    "canceled_at":1796100001,"payment_method":null,"last_payment_error":null,"latest_charge":null}}}`
)

func paymentList(newestFirst ...string) string {
	out := `{"object":"list","has_more":false,"data":[`
	for i, p := range newestFirst {
		if i > 0 {
			out += ","
		}
		out += p
	}
	return out + `]}`
}

func retrievePayments(t *testing.T, invoice string, newestFirst ...string) (*InvoiceResult, *fakeInvoices) {
	t.Helper()
	f := &fakeInvoices{invoice: invoice, payments: paymentList(newestFirst...)}
	res, err := newInvoicesClient(t, f).RetrieveInvoice(context.Background(), "in_1")
	if err != nil {
		t.Fatalf("RetrieveInvoice: %v", err)
	}
	return res, f
}

func unix(sec int64) time.Time { return time.Unix(sec, 0).UTC() }

// expands are the fields a request asked Stripe to return in full.
func expands(r fakeRequest) []string {
	var out []string
	for k, v := range r.form {
		if strings.HasPrefix(k, "expand[") {
			out = append(out, v...)
		}
	}
	return out
}

func TestRetrieveInvoice_OneCardPayment(t *testing.T) {
	res, f := retrievePayments(t, `{"id":"in_1","object":"invoice","status":"paid","amount_paid":61515}`, paidByCard)
	want := []PaymentResult{{
		ID: "inpay_card", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: 61515, Time: unix(1796086800),
		Method: &PaymentMethodResult{
			Type: stripev1alpha1.StripeInvoicePaymentMethodCard, Brand: "visa", Last4: "4242", PaymentMethodID: "pm_visa",
		},
	}}
	if !reflect.DeepEqual(res.Payments, want) {
		t.Errorf("payments = %+v, want %+v", res.Payments, want)
	}

	// Reading a paid invoice nobody has refunded or disputed is three
	// calls: the invoice, its payments with what each was paid by, and its
	// credit notes.
	if len(f.requests) != 3 || len(f.find(http.MethodGet, "/v1/credit_notes")) != 1 {
		t.Fatalf("made %d Stripe calls, want 3: %v", len(f.requests), f.requests)
	}
	list := f.find(http.MethodGet, "/v1/invoice_payments")
	if len(list) != 1 || list[0].form.Get("invoice") != "in_1" {
		t.Fatalf("payment lists = %v, want one for in_1", list)
	}
	for _, field := range []string{
		"data.payment.payment_intent.latest_charge", "data.payment.payment_intent.payment_method",
		"data.payment.charge", "data.payment.payment_record",
	} {
		if !slices.Contains(expands(list[0]), field) {
			t.Errorf("payments listed without expanding %s: %v", field, list[0].form)
		}
	}
}

func TestRetrieveInvoice_FailedThenSucceededPayment(t *testing.T) {
	// The card is declined: the invoice's payment is still open in Stripe.
	res, _ := retrievePayments(t, `{"id":"in_1","object":"invoice","status":"open","attempt_count":1}`, declinedCard)
	want := []PaymentResult{{
		ID: "inpay_card", Status: stripev1alpha1.StripeInvoicePaymentStatusFailed, Amount: 61515,
		// When the declined charge was made, not when the payment was.
		Time: unix(1796084100),
		Method: &PaymentMethodResult{
			Type: stripev1alpha1.StripeInvoicePaymentMethodCard, Brand: "visa", Last4: "4242", PaymentMethodID: "pm_visa",
		},
		FailureReason: billingv1alpha1.DeclineReasonInsufficientFunds,
	}}
	if !reflect.DeepEqual(res.Payments, want) {
		t.Errorf("after the decline: payments = %+v, want %+v", res.Payments, want)
	}

	// Stripe's retry succeeds: the same payment, now paid.
	res, _ = retrievePayments(t, `{"id":"in_1","object":"invoice","status":"paid"}`, paidByCard)
	if len(res.Payments) != 1 || res.Payments[0].ID != "inpay_card" ||
		res.Payments[0].Status != stripev1alpha1.StripeInvoicePaymentStatusSucceeded || res.Payments[0].FailureReason != "" {
		t.Errorf("after the retry: payments = %+v, want the one payment Succeeded", res.Payments)
	}

	// The customer pays another way instead: the failed payment stays, and
	// the one that paid follows it, oldest first.
	res, _ = retrievePayments(t, `{"id":"in_1","object":"invoice","status":"paid"}`, paidByBankDebit, declinedCard)
	if len(res.Payments) != 2 {
		t.Fatalf("payments = %+v, want two", res.Payments)
	}
	failed, paid := res.Payments[0], res.Payments[1]
	if failed.ID != "inpay_card" || failed.Status != stripev1alpha1.StripeInvoicePaymentStatusFailed {
		t.Errorf("first payment = %+v, want the declined card", failed)
	}
	wantMethod := &PaymentMethodResult{
		Type: stripev1alpha1.StripeInvoicePaymentMethodBankAccount, BankName: "STRIPE TEST BANK", Last4: "6789", PaymentMethodID: "pm_bank",
	}
	if paid.ID != "inpay_ach" || paid.Status != stripev1alpha1.StripeInvoicePaymentStatusSucceeded ||
		!paid.Time.Equal(unix(1796173600)) || !reflect.DeepEqual(paid.Method, wantMethod) {
		t.Errorf("second payment = %+v (method %+v), want the bank debit", paid, paid.Method)
	}
}

func TestRetrieveInvoice_PartPayment(t *testing.T) {
	res, _ := retrievePayments(t,
		`{"id":"in_1","object":"invoice","status":"open","amount_paid":20000,"amount_remaining":41515}`,
		partPaidByTransfer, waitingForTheRest)
	if res.Status != "open" || res.AmountPaid != 20000 || res.AmountRemaining != 41515 {
		t.Errorf("invoice = %+v, want it open with 200.00 paid", res)
	}
	// The invoice's own payment, for the rest, is left out: nobody has
	// tried to pay it yet.
	want := []PaymentResult{
		{
			ID: "inpay_transfer", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: 20000, Time: unix(1796090000),
			Method: &PaymentMethodResult{Type: stripev1alpha1.StripeInvoicePaymentMethodBankTransfer, PaymentMethodID: "pm_balance"},
		},
	}
	if !reflect.DeepEqual(res.Payments, want) {
		t.Errorf("payments = %+v, want %+v", res.Payments, want)
	}
}

// openPayment is the payment Stripe makes for an invoice when it's
// finalized, still open, with its PaymentIntent as given.
func openPayment(intent string) string {
	return `{"id":"inpay_default","object":"invoice_payment","status":"open","is_default":true,
	  "amount_requested":250000,"amount_paid":null,"created":1796083200,
	  "status_transitions":{"paid_at":null,"canceled_at":null},
	  "payment":{"type":"payment_intent","payment_intent":` + intent + `}}`
}

const defaultCard = `{"id":"pm_visa","object":"payment_method","type":"card","card":{"brand":"visa","last4":"4242"}}`

func TestRetrieveInvoice_OpenPayments(t *testing.T) {
	card := &PaymentMethodResult{
		Type: stripev1alpha1.StripeInvoicePaymentMethodCard, Brand: "visa", Last4: "4242", PaymentMethodID: "pm_visa",
	}
	pending := func(method *PaymentMethodResult) []PaymentResult {
		return []PaymentResult{{
			ID: "inpay_default", Status: stripev1alpha1.StripeInvoicePaymentStatusPending, Amount: 250000,
			Time: unix(1796083200), Method: method,
		}}
	}
	actionRequired := func(payments []PaymentResult) []PaymentResult {
		payments[0].ActionRequired = true
		return payments
	}
	for _, tc := range []struct {
		name, payment string
		want          []PaymentResult
	}{
		{
			// As Stripe has an invoice sent for payment: its PaymentIntent
			// holds the customer's default card, and nothing is charged.
			name: "sent for payment, never attempted",
			payment: openPayment(`{"id":"pi_1","object":"payment_intent","status":"requires_confirmation",
			  "latest_charge":null,"last_payment_error":null,"payment_method":` + defaultCard + `}`),
		},
		{
			name: "never attempted, with no payment method",
			payment: openPayment(`{"id":"pi_1","object":"payment_intent","status":"requires_payment_method",
			  "latest_charge":null,"last_payment_error":null,"payment_method":null}`),
		},
		{
			name: "no PaymentIntent and no payment record",
			payment: `{"id":"inpay_default","object":"invoice_payment","status":"open","amount_requested":250000,"created":1796083200,
			  "payment":{"type":"payment_intent","payment_intent":null}}`,
		},
		{
			// The card's bank wants the customer to authenticate.
			name: "waiting on the customer to authenticate",
			payment: openPayment(`{"id":"pi_1","object":"payment_intent","status":"requires_action",
			  "latest_charge":null,"last_payment_error":null,"payment_method":` + defaultCard + `,
			  "next_action":{"type":"use_stripe_sdk"}}`),
			want: actionRequired(pending(card)),
		},
		{
			// The customer chose to pay by bank transfer and hasn't sent it.
			name: "waiting on the customer's bank transfer",
			payment: openPayment(`{"id":"pi_1","object":"payment_intent","status":"requires_action",
			  "latest_charge":null,"last_payment_error":null,
			  "payment_method":{"id":"pm_balance","object":"payment_method","type":"customer_balance","customer_balance":{}},
			  "next_action":{"type":"display_bank_transfer_instructions"}}`),
			want: pending(&PaymentMethodResult{Type: stripev1alpha1.StripeInvoicePaymentMethodBankTransfer, PaymentMethodID: "pm_balance"}),
		},
		{
			// A bank debit takes days to clear.
			name: "processing",
			payment: openPayment(`{"id":"pi_1","object":"payment_intent","status":"processing","last_payment_error":null,
			  "latest_charge":{"id":"py_1","object":"charge","status":"pending","created":1796084000,"payment_method":"pm_bank",
			    "payment_method_details":{"type":"us_bank_account","us_bank_account":{"bank_name":"STRIPE TEST BANK","last4":"6789"}}}}`),
			want: pending(&PaymentMethodResult{
				Type: stripev1alpha1.StripeInvoicePaymentMethodBankAccount, BankName: "STRIPE TEST BANK", Last4: "6789", PaymentMethodID: "pm_bank",
			}),
		},
		{
			name: "processing, before Stripe has made the charge",
			payment: openPayment(`{"id":"pi_1","object":"payment_intent","status":"processing",
			  "latest_charge":null,"last_payment_error":null,"payment_method":` + defaultCard + `}`),
			want: pending(card),
		},
		{
			// Authorized and not yet captured: a charge exists.
			name: "charged, whatever the PaymentIntent is waiting for",
			payment: openPayment(`{"id":"pi_1","object":"payment_intent","status":"requires_capture","last_payment_error":null,
			  "latest_charge":{"id":"ch_1","object":"charge","status":"succeeded","created":1796084000,"payment_method":"pm_visa",
			    "payment_method_details":{"type":"card","card":{"brand":"visa","last4":"4242"}}}}`),
			want: pending(card),
		},
		{
			name: "a failed attempt",
			payment: openPayment(`{"id":"pi_1","object":"payment_intent","status":"requires_payment_method","payment_method":null,
			  "last_payment_error":{"type":"card_error","code":"card_declined","decline_code":"insufficient_funds","charge":"ch_0",
			    "payment_method":` + defaultCard + `},
			  "latest_charge":{"id":"ch_0","object":"charge","status":"failed","created":1796084100,"payment_method":"pm_visa",
			    "failure_code":"card_declined","payment_method_details":{"type":"card","card":{"brand":"visa","last4":"4242"}}}}`),
			want: []PaymentResult{{
				ID: "inpay_default", Status: stripev1alpha1.StripeInvoicePaymentStatusFailed, Amount: 250000,
				Time: unix(1796084100), Method: card, FailureReason: billingv1alpha1.DeclineReasonInsufficientFunds,
			}},
		},
		{
			// Declined before any charge was made.
			name: "a failed attempt with no charge",
			payment: openPayment(`{"id":"pi_1","object":"payment_intent","status":"requires_payment_method","payment_method":null,
			  "latest_charge":null,
			  "last_payment_error":{"type":"card_error","code":"expired_card","payment_method":` + defaultCard + `}}`),
			want: []PaymentResult{{
				ID: "inpay_default", Status: stripev1alpha1.StripeInvoicePaymentStatusFailed, Amount: 250000,
				Time: unix(1796083200), Method: card, FailureReason: billingv1alpha1.DeclineReasonExpiredCard,
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, f := retrievePayments(t, `{"id":"in_1","object":"invoice","status":"open","customer":"cus_1",
			  "collection_method":"send_invoice","amount_remaining":250000}`, tc.payment)
			if len(res.Payments) != len(tc.want) || (len(tc.want) > 0 && !reflect.DeepEqual(res.Payments, tc.want)) {
				t.Errorf("payments = %+v, want %+v", res.Payments, tc.want)
			}
			// A transfer that hasn't come has no reference to look for.
			if n := len(f.find(http.MethodGet, "/v1/customers/cus_1/cash_balance_transactions")); n != 0 {
				t.Errorf("cash balance read %d times for a payment that isn't paid", n)
			}
		})
	}
}

func TestRetrieveInvoice_APaymentLeftOutAppearsOnceItIsAttempted(t *testing.T) {
	sent := `{"id":"in_1","object":"invoice","status":"open","collection_method":"send_invoice","amount_remaining":61515}`
	never := `{"id":"inpay_card","object":"invoice_payment","status":"open","is_default":true,
	  "amount_requested":61515,"amount_paid":null,"created":1796083200,
	  "payment":{"type":"payment_intent","payment_intent":{"id":"pi_1","object":"payment_intent","status":"requires_confirmation",
	    "latest_charge":null,"last_payment_error":null,"payment_method":` + defaultCard + `}}}`
	res, _ := retrievePayments(t, sent, never)
	if len(res.Payments) != 0 {
		t.Fatalf("payments = %+v, want none while the invoice waits to be paid", res.Payments)
	}

	// The customer's card is declined, then goes through: the same Stripe
	// payment, read again on each of Stripe's events.
	res, _ = retrievePayments(t, sent, declinedCard)
	if len(res.Payments) != 1 || res.Payments[0].ID != "inpay_card" || res.Payments[0].Status != stripev1alpha1.StripeInvoicePaymentStatusFailed {
		t.Errorf("after a decline: payments = %+v, want the one payment Failed", res.Payments)
	}
	res, _ = retrievePayments(t, `{"id":"in_1","object":"invoice","status":"paid","amount_paid":61515}`, paidByCard)
	if len(res.Payments) != 1 || res.Payments[0].ID != "inpay_card" || res.Payments[0].Status != stripev1alpha1.StripeInvoicePaymentStatusSucceeded {
		t.Errorf("once paid: payments = %+v, want the one payment Succeeded", res.Payments)
	}
}

func TestRetrieveInvoice_OutOfBandPayment(t *testing.T) {
	res, _ := retrievePayments(t, `{"id":"in_1","object":"invoice","status":"paid","amount_paid":61515}`,
		canceledByTheWire, paidOutOfBand)
	want := []PaymentResult{
		{ID: "inpay_default", Status: stripev1alpha1.StripeInvoicePaymentStatusCanceled, Amount: 61515, Time: unix(1796100001)},
		{
			ID: "inpay_wire", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: 61515, Time: unix(1796100000),
			Method: &PaymentMethodResult{Type: stripev1alpha1.StripeInvoicePaymentMethodOutOfBand},
			// What staff gave when they recorded the wire.
			Reference: "WIRE-2291",
		},
	}
	if !reflect.DeepEqual(res.Payments, want) {
		t.Errorf("payments = %+v, want %+v", res.Payments, want)
	}
}

func TestInvoiceResult_NoPaymentsBeforeAnInvoiceIsFinalized(t *testing.T) {
	// A draft that somehow had payments listed would still not be asked.
	f := &fakeInvoices{invoice: `{"id":"in_1","object":"invoice","status":"draft"}`, payments: paymentList(paidByCard)}
	res, err := newInvoicesClient(t, f).RetrieveInvoice(context.Background(), "in_1")
	if err != nil {
		t.Fatalf("RetrieveInvoice: %v", err)
	}
	if len(res.Payments) != 0 || len(f.find(http.MethodGet, "/v1/invoice_payments")) != 0 || len(f.requests) != 1 {
		t.Errorf("a draft's payments were read: %+v, %v", res.Payments, f.requests)
	}

	f = &fakeInvoices{coupons: map[string]bool{}}
	if _, err := newInvoicesClient(t, f).PreviewInvoice(context.Background(), rackDraft()); err != nil {
		t.Fatalf("PreviewInvoice: %v", err)
	}
	if n := len(f.find(http.MethodGet, "/v1/invoice_payments")); n != 0 {
		t.Errorf("a preview listed payments %d times", n)
	}
}

func TestRetrieveInvoice_VoidAndUncollectibleTimes(t *testing.T) {
	res, _ := retrievePayments(t, `{"id":"in_1","object":"invoice","status":"void",
	  "status_transitions":{"finalized_at":1796083200,"voided_at":1796169600,"marked_uncollectible_at":null,"paid_at":null}}`)
	if !res.VoidedAt.Equal(unix(1796169600)) || !res.MarkedUncollectibleAt.IsZero() || !res.PaidAt.IsZero() {
		t.Errorf("void invoice: voided %v, uncollectible %v, paid %v", res.VoidedAt, res.MarkedUncollectibleAt, res.PaidAt)
	}

	res, _ = retrievePayments(t, `{"id":"in_1","object":"invoice","status":"uncollectible",
	  "status_transitions":{"finalized_at":1796083200,"voided_at":null,"marked_uncollectible_at":1798675200,"paid_at":null}}`)
	if !res.MarkedUncollectibleAt.Equal(unix(1798675200)) || !res.VoidedAt.IsZero() {
		t.Errorf("uncollectible invoice: voided %v, uncollectible %v", res.VoidedAt, res.MarkedUncollectibleAt)
	}
}

func TestRetrieveInvoice_Taxes(t *testing.T) {
	// Stripe Tax's taxes for three customers: one in California, charged
	// sales tax; a German business, whose VAT is reverse-charged; and one
	// in a state we aren't registered in, where the rate's own percentage
	// is still the state's.
	for _, tc := range []struct {
		name, totalTaxes string
		wantTax          int64
		want             []TaxResult
	}{
		{
			name: "charged",
			totalTaxes: `[
			  {"amount":3713,"taxable_amount":49500,"taxability_reason":"standard_rated","tax_behavior":"exclusive","type":"tax_rate_details",
			   "tax_rate_details":{"tax_rate":{"id":"txr_ca","object":"tax_rate","display_name":"Sales Tax","jurisdiction":"California",
			     "country":"US","state":"CA","percentage":7.5,"effective_percentage":7.5,"rate_type":"percentage","tax_type":"sales_tax"}}},
			  {"amount":0,"taxable_amount":0,"taxability_reason":"product_exempt","tax_behavior":"exclusive","type":"tax_rate_details",
			   "tax_rate_details":{"tax_rate":{"id":"txr_ca_0","object":"tax_rate","display_name":"Sales Tax","jurisdiction":"California",
			     "country":"US","state":"CA","percentage":0,"effective_percentage":0,"rate_type":"percentage","tax_type":"sales_tax"}}}]`,
			wantTax: 3713,
			want: []TaxResult{
				{Name: "Sales Tax", Jurisdiction: "California", Country: "US", State: "CA", Rate: "7.5",
					TaxableAmount: 49500, Amount: 3713, TaxabilityReason: "standard_rated"},
				{Name: "Sales Tax", Jurisdiction: "California", Country: "US", State: "CA", Rate: "0",
					TaxabilityReason: "product_exempt"},
			},
		},
		{
			name: "reverse-charged",
			totalTaxes: `[
			  {"amount":0,"taxable_amount":63000,"taxability_reason":"reverse_charge","tax_behavior":"exclusive","type":"tax_rate_details",
			   "tax_rate_details":{"tax_rate":{"id":"txr_de","object":"tax_rate","display_name":"VAT","jurisdiction":"Germany",
			     "country":"DE","state":null,"percentage":0,"effective_percentage":0,"rate_type":"percentage","tax_type":"vat"}}}]`,
			want: []TaxResult{
				{Name: "VAT", Jurisdiction: "Germany", Country: "DE", Rate: "0", TaxableAmount: 63000, TaxabilityReason: "reverse_charge"},
			},
		},
		{
			name: "not collected",
			totalTaxes: `[
			  {"amount":0,"taxable_amount":0,"taxability_reason":"not_collecting","tax_behavior":"exclusive","type":"tax_rate_details",
			   "tax_rate_details":{"tax_rate":{"id":"txr_tx","object":"tax_rate","display_name":"Sales Tax","jurisdiction":"Texas",
			     "country":"US","state":"TX","percentage":6.25,"effective_percentage":0,"rate_type":"percentage","tax_type":"sales_tax"}}}]`,
			want: []TaxResult{
				{Name: "Sales Tax", Jurisdiction: "Texas", Country: "US", State: "TX", Rate: "0", TaxabilityReason: "not_collecting"},
			},
		},
		{
			// As Stripe gives a tax when its rate isn't asked for in full.
			name: "a rate Stripe gave only the ID of",
			totalTaxes: `[{"amount":3713,"taxable_amount":49500,"taxability_reason":"standard_rated","type":"tax_rate_details",
			  "tax_rate_details":{"tax_rate":"txr_ca"}}]`,
			wantTax: 3713,
			want:    []TaxResult{{TaxableAmount: 49500, Amount: 3713, TaxabilityReason: "standard_rated"}},
		},
		{
			// A rate made by hand has no effective percentage.
			name: "a rate Stripe Tax didn't make",
			totalTaxes: `[{"amount":1000,"taxable_amount":10000,"taxability_reason":null,"type":"tax_rate_details",
			  "tax_rate_details":{"tax_rate":{"id":"txr_manual","object":"tax_rate","display_name":"GST","jurisdiction":"Canada",
			    "country":"CA","percentage":10,"effective_percentage":null}}}]`,
			wantTax: 1000,
			want:    []TaxResult{{Name: "GST", Jurisdiction: "Canada", Country: "CA", Rate: "10", TaxableAmount: 10000, Amount: 1000}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, f := retrievePayments(t, `{"id":"in_1","object":"invoice","status":"open","total_taxes":`+tc.totalTaxes+`}`)
			if res.Tax != tc.wantTax || !reflect.DeepEqual(res.Taxes, tc.want) {
				t.Errorf("tax %d, taxes %+v; want %d, %+v", res.Tax, res.Taxes, tc.wantTax, tc.want)
			}
			// The rates come back on the invoice itself, with no call more.
			got := f.find(http.MethodGet, "/v1/invoices/in_1")
			if len(got) != 1 || !slices.Contains(expands(got[0]), "total_taxes.tax_rate_details.tax_rate") {
				t.Errorf("invoice read without its tax rates: %v", got)
			}
		})
	}
}

func TestPreviewInvoice_AsksForItsTaxRates(t *testing.T) {
	f := &fakeInvoices{coupons: map[string]bool{}}
	if _, err := newInvoicesClient(t, f).PreviewInvoice(context.Background(), rackDraft()); err != nil {
		t.Fatalf("PreviewInvoice: %v", err)
	}
	calls := f.find(http.MethodPost, "/v1/invoices/create_preview")
	if len(calls) != 1 || !slices.Contains(expands(calls[0]), "total_taxes.tax_rate_details.tax_rate") {
		t.Errorf("preview made without its tax rates: %v", calls)
	}
}

// taxCodeDraft has a line with a tax code of its own, one taxed as its
// Product is, and one whose Product has no code.
func taxCodeDraft() InvoiceDraft {
	line := func(key, taxCode, productTaxCode string) InvoiceLine {
		return InvoiceLine{
			Key: key, Description: key, ProductID: "datum_" + key,
			Quantity: decimal.NewFromInt(1), UnitAmount: decimal.RequireFromString("10.00"),
			Start: periodStart, End: periodEnd, TaxCode: taxCode, ProductTaxCode: productTaxCode,
		}
	}
	return InvoiceDraft{
		CustomerID: "cus_1", Currency: "USD", IdempotencyKey: "stripeinvoice-uid-2",
		Metadata: map[string]string{MetadataStripeInvoiceUID: "uid-2", MetadataPurpose: "Invoice"},
		Lines: []InvoiceLine{
			line("override", "txcd_10103001", "txcd_20030000"),
			line("product", "", "txcd_20030000"),
			line("default", "", ""),
			line("untaxed", NontaxableTaxCode, "txcd_20030000"),
		},
	}
}

const taxCodeLines = `"lines":{"object":"list","has_more":false,"data":[
  {"id":"il_1","object":"line_item","amount":1000,"metadata":{"datum_line_key":"override"}},
  {"id":"il_2","object":"line_item","amount":1000,"metadata":{"datum_line_key":"product"}},
  {"id":"il_3","object":"line_item","amount":1000,"metadata":{"datum_line_key":"default"}},
  {"id":"il_4","object":"line_item","amount":1000,"metadata":{"datum_line_key":"untaxed"}}]}`

func TestEnsureDraftInvoice_SaysWhichTaxCodeEachLineWasWrittenWith(t *testing.T) {
	want := map[string]string{
		"override": "txcd_10103001", "product": "txcd_20030000", "default": "", "untaxed": NontaxableTaxCode,
	}
	f := &fakeInvoices{
		lines:   `{"object":"list","data":[],"has_more":false}`,
		invoice: `{"id":"in_1","object":"invoice","status":"draft","collection_method":"charge_automatically",` + taxCodeLines + `}`,
	}
	client := newInvoicesClient(t, f)
	res, err := client.EnsureDraftInvoice(context.Background(), "in_1", taxCodeDraft())
	if err != nil {
		t.Fatalf("EnsureDraftInvoice: %v", err)
	}
	if !res.TaxCodesKnown || len(res.Lines) != len(want) {
		t.Fatalf("result = %+v, want four lines with their tax codes", res)
	}
	for _, l := range res.Lines {
		if l.TaxCode != want[l.Key] {
			t.Errorf("line %s was written with %q, result says %q", l.Key, want[l.Key], l.TaxCode)
		}
	}

	// Stripe doesn't return a line's tax code, so an invoice that's only
	// read can't say: the caller keeps what it recorded.
	res, err = client.RetrieveInvoice(context.Background(), "in_1")
	if err != nil {
		t.Fatalf("RetrieveInvoice: %v", err)
	}
	if res.TaxCodesKnown || len(res.Lines) != len(want) {
		t.Fatalf("read result = %+v, want four lines and no tax codes", res)
	}
	for _, l := range res.Lines {
		if l.TaxCode != "" {
			t.Errorf("line %s read back with tax code %q", l.Key, l.TaxCode)
		}
	}

	// An invoice someone finalized in Stripe wasn't written from this
	// draft, so the draft's codes aren't claimed for it.
	f.invoice = `{"id":"in_1","object":"invoice","status":"open",` + taxCodeLines + `}`
	res, err = client.EnsureDraftInvoice(context.Background(), "in_1", taxCodeDraft())
	if err != nil {
		t.Fatalf("EnsureDraftInvoice on a finalized invoice: %v", err)
	}
	if res.TaxCodesKnown {
		t.Errorf("a finalized invoice's lines were given the draft's tax codes: %+v", res.Lines)
	}
}

func TestPreviewInvoice_SaysWhichTaxCodeEachLineWasWrittenWith(t *testing.T) {
	f := &fakeInvoices{coupons: map[string]bool{"datum-pct-10": true}}
	res, err := newInvoicesClient(t, f).PreviewInvoice(context.Background(), rackDraft())
	if err != nil {
		t.Fatalf("PreviewInvoice: %v", err)
	}
	got := map[string]string{}
	for _, l := range res.Lines {
		got[l.Key] = l.TaxCode
	}
	want := map[string]string{"rack": "txcd_20030000", "setup": NontaxableTaxCode}
	if !res.TaxCodesKnown || !reflect.DeepEqual(got, want) {
		t.Errorf("tax codes = %v, want %v", got, want)
	}
}
