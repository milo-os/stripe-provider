// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	"testing"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
)

func TestDeclineReason(t *testing.T) {
	for _, tc := range []struct {
		code, declineCode string
		want              billingv1alpha1.DeclineReason
	}{
		{"card_declined", "insufficient_funds", billingv1alpha1.DeclineReasonInsufficientFunds},
		{"expired_card", "", billingv1alpha1.DeclineReasonExpiredCard},
		{"card_declined", "expired_card", billingv1alpha1.DeclineReasonExpiredCard},
		{"setup_intent_authentication_failure", "", billingv1alpha1.DeclineReasonAuthenticationRequired},
		{"payment_intent_authentication_failure", "", billingv1alpha1.DeclineReasonAuthenticationRequired},
		{"card_declined", "authentication_required", billingv1alpha1.DeclineReasonAuthenticationRequired},
		{"processing_error", "", billingv1alpha1.DeclineReasonProcessingError},
		{"card_declined", "try_again_later", billingv1alpha1.DeclineReasonProcessingError},
		{"card_declined", "do_not_honor", billingv1alpha1.DeclineReasonDeclined},
		{"incorrect_cvc", "", billingv1alpha1.DeclineReasonDeclined},
		{"", "", billingv1alpha1.DeclineReasonDeclined},
	} {
		if got := DeclineReason(tc.code, tc.declineCode); got != tc.want {
			t.Errorf("DeclineReason(%q, %q) = %s, want %s", tc.code, tc.declineCode, got, tc.want)
		}
	}
}
