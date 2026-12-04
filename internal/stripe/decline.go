// SPDX-License-Identifier: AGPL-3.0-only

package stripe

import (
	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
)

// DeclineReason maps the error Stripe gave for a failed SetupIntent or
// payment onto billing's normalized DeclineReason. Stripe's own codes never
// reach the activity timeline or a status.
func DeclineReason(code, declineCode string) billingv1alpha1.DeclineReason {
	is := func(codes ...string) bool {
		for _, c := range codes {
			if code == c || declineCode == c {
				return true
			}
		}
		return false
	}
	switch {
	case is("insufficient_funds"):
		return billingv1alpha1.DeclineReasonInsufficientFunds
	case is("expired_card"):
		return billingv1alpha1.DeclineReasonExpiredCard
	case is("authentication_required", "setup_intent_authentication_failure", "payment_intent_authentication_failure"):
		return billingv1alpha1.DeclineReasonAuthenticationRequired
	case is("processing_error", "issuer_not_available", "try_again_later", "reenter_transaction"):
		return billingv1alpha1.DeclineReasonProcessingError
	}
	return billingv1alpha1.DeclineReasonDeclined
}
