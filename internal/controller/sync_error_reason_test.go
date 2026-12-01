// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"errors"
	"fmt"
	"testing"

	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"
)

func TestSyncErrorReason(t *testing.T) {
	if got := syncErrorReason(fmt.Errorf("%w: line \"rack\"", stripeinternal.ErrLinePrecision)); got != "PrecisionLoss" {
		t.Errorf("a refused line: %q, want PrecisionLoss", got)
	}
	if got := syncErrorReason(errors.New("adding line to Stripe draft")); got != "StripeError" {
		t.Errorf("a Stripe failure: %q, want StripeError", got)
	}
}
