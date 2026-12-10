// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestCreateSetupCheckoutSession_SendsSetupModeWithAddressAndMetadata(t *testing.T) {
	var form url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/checkout/sessions" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		form, _ = url.ParseQuery(string(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cs_test_1","object":"checkout.session","url":"https://checkout.stripe.com/c/pay/cs_test_1","status":"open","expires_at":1765450000}`))
	}))
	t.Cleanup(srv.Close)

	expires := time.Unix(1765450000, 0)
	got, err := newClientForBackend(t, srv.URL).CreateSetupCheckoutSession(context.Background(), SetupCheckoutSessionParams{
		CustomerID:                   "cus_123",
		StripePaymentMethodNamespace: "organization-acme",
		StripePaymentMethodName:      "pm-card",
		SuccessURL:                   "https://cloud.example.com/card-added?session={CHECKOUT_SESSION_ID}",
		CancelURL:                    "https://cloud.example.com/card-added?cancelled=true",
		ExpiresAt:                    expires,
	})
	if err != nil {
		t.Fatalf("CreateSetupCheckoutSession: %v", err)
	}

	want := map[string]string{
		"mode":                            "setup",
		"customer":                        "cus_123",
		"allowed_payment_method_types[0]": "card",
		"billing_address_collection":      "required",
		"success_url":                     "https://cloud.example.com/card-added?session={CHECKOUT_SESSION_ID}",
		"cancel_url":                      "https://cloud.example.com/card-added?cancelled=true",
		"expires_at":                      "1765450000",
		"setup_intent_data[metadata][stripe_payment_method_namespace]": "organization-acme",
		"setup_intent_data[metadata][stripe_payment_method_name]":      "pm-card",
	}
	for k, v := range want {
		if form.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, form.Get(k), v)
		}
	}
	if got.ID != "cs_test_1" || got.URL != "https://checkout.stripe.com/c/pay/cs_test_1" || got.Status != "open" {
		t.Errorf("result = %+v", got)
	}
	if !got.ExpiresAt.Equal(expires) {
		t.Errorf("ExpiresAt = %v, want %v", got.ExpiresAt, expires)
	}
}

func TestExpireCheckoutSession_ToleratesSessionsThatAreNotOpen(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		body    string
		wantErr bool
	}{
		"open":       {status: 200, body: `{"id":"cs_test_1","object":"checkout.session","status":"expired"}`},
		"not open":   {status: 400, body: `{"error":{"type":"invalid_request_error","message":"Only Checkout Sessions with a status in [\"open\"] can be expired."}}`},
		"missing":    {status: 404, body: `{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such checkout.session"}}`},
		"stripe 500": {status: 500, body: `{"error":{"type":"api_error","message":"boom"}}`, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/checkout/sessions/cs_test_1/expire" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)

			err := newClientForBackend(t, srv.URL).ExpireCheckoutSession(context.Background(), "cs_test_1")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
