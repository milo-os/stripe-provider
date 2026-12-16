// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"go.miloapis.com/billing/pkg/credits"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"
)

// Account credit comes off an invoice through the Stripe customer's
// balance, which Stripe takes off an invoice after its tax as it's
// finalized. Stripe can't be told which invoice a balance is for, so it's
// given just before the invoice is finalized, only as much as the invoice
// will use, and anything it didn't use is taken back straight after.

// giveCredit works out what a draft about to be finalized uses of the
// credits it may use, and puts that on the customer's balance.
func (r *StripeInvoiceReconciler) giveCredit(ctx context.Context, inv *stripev1alpha1.StripeInvoice, stripe stripeInvoicer) error {
	if len(inv.Spec.Credits) == 0 || creditSettled(inv) {
		return nil
	}
	credit, err := r.invoiceCredit(ctx, inv)
	if err != nil {
		return err
	}
	draft, err := stripe.RecalculateInvoice(ctx, inv.Status.InvoiceID)
	if err != nil {
		return err
	}
	if draft.Status != "draft" {
		// Finalized in Stripe by someone else, with what it was given.
		return nil
	}
	given, err := stripe.InvoiceCreditGiven(ctx, credit)
	if err != nil {
		return err
	}
	// A draft's starting balance is the customer's balance now, with what
	// an earlier attempt gave it.
	before := draft.StartingBalance + given
	planned, err := planCredit(inv.Spec.Credits, draft, before)
	if err != nil {
		return err
	}
	// Recorded first: what it used is worked out from this if finalizing is
	// interrupted.
	if err := r.setStatus(ctx, inv, func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.Credits = statusCredits(planned)
		s.BalanceBeforeCredit = credits.Format(before)
	}); err != nil {
		return err
	}
	return stripe.SetInvoiceCredit(ctx, credit, credits.Total(planned))
}

// planCredit applies billing's rule to a draft. before is its customer's
// balance without what's given for it.
func planCredit(may []stripev1alpha1.StripeInvoiceCredit, draft *stripeinternal.InvoiceResult, before int64) ([]credits.Applied, error) {
	// What the customer's balance holds of its own comes off first, such as
	// a balance staff gave them in Stripe. An amount they owe from an
	// earlier invoice isn't this invoice's to pay with credit.
	payable := draft.Total + min(before, 0)
	lines := make([]credits.Line, len(draft.Lines))
	for i, l := range draft.Lines {
		lines[i] = credits.Line{Service: l.Key, Amount: l.Amount - l.Discount + l.Tax}
	}
	in := make([]credits.Credit, len(may))
	for i, c := range may {
		amount, err := credits.Cents(c.Amount)
		if err != nil {
			return nil, fmt.Errorf("credit %s: %w", c.Name, err)
		}
		in[i] = credits.Credit{Name: c.Name, Amount: amount, Services: c.LineKeys}
	}
	return credits.Apply(payable, lines, in), nil
}

// settleCredit records what an invoice used of its credits once Stripe has
// finalized it, and takes back what it didn't: all of it for an invoice that
// was voided, whose credit Stripe returns to the customer's balance, or whose
// draft was deleted.
func (r *StripeInvoiceReconciler) settleCredit(ctx context.Context, inv *stripev1alpha1.StripeInvoice, stripe stripeInvoicer, result *stripeinternal.InvoiceResult) error {
	if len(inv.Spec.Credits) == 0 {
		return nil
	}
	gone := inv.Status.State == stripev1alpha1.StripeInvoiceStateVoid || inv.Status.State == stripev1alpha1.StripeInvoiceStateDeleted
	switch {
	case !gone && (creditSettled(inv) || !invoiceFinalized(inv)):
		return nil
	case gone && creditSettled(inv) && len(inv.Status.Credits) == 0:
		return nil
	}
	settled := func(used []credits.Applied) error {
		return r.setStatus(ctx, inv, func(s *stripev1alpha1.StripeInvoiceStatus) {
			s.Credits = statusCredits(used)
			s.CreditsApplied = credits.Format(credits.Total(used))
		})
	}
	// What an invoice will use is recorded before it's given any.
	if len(inv.Status.Credits) == 0 {
		return settled(nil)
	}
	credit, err := r.invoiceCredit(ctx, inv)
	if err != nil {
		return err
	}
	var used []credits.Applied
	if !gone {
		given, err := stripe.InvoiceCreditGiven(ctx, credit)
		if err != nil {
			return err
		}
		before, err := credits.Cents(inv.Status.BalanceBeforeCredit)
		if err != nil {
			return fmt.Errorf("reading the balance before credit: %w", err)
		}
		if used, err = trimCredit(inv.Status.Credits, creditUsed(given, before, result)); err != nil {
			return err
		}
		if total := credits.Total(used); total < given {
			log.FromContext(ctx).Info("the invoice used less credit than it was given; taking the rest back",
				"stripeInvoice", inv.Name, "given", given, "used", total)
		}
	}
	if err := stripe.SetInvoiceCredit(ctx, credit, credits.Total(used)); err != nil {
		return err
	}
	return settled(used)
}

// creditUsed is how much of the credit given for an invoice came off it,
// from the customer's balance before that and as Stripe finalized it. It's
// all of it, less what another invoice finalized in between took, and less
// what's left over when this one came to less than was worked out.
func creditUsed(given, before int64, result *stripeinternal.InvoiceResult) int64 {
	taken := max(result.StartingBalance-(before-given), 0)
	over := max(-result.EndingBalance, 0)
	return max(given-taken-over, 0)
}

// trimCredit is planned cut down to total cents, from the last credit back.
func trimCredit(planned []stripev1alpha1.StripeInvoiceCreditUsed, total int64) ([]credits.Applied, error) {
	var out []credits.Applied
	for _, c := range planned {
		amount, err := credits.Cents(c.Amount)
		if err != nil {
			return nil, fmt.Errorf("credit %s: %w", c.Name, err)
		}
		if amount = min(amount, total); amount <= 0 {
			break
		}
		total -= amount
		out = append(out, credits.Applied{Name: c.Name, Amount: amount})
	}
	return out, nil
}

// creditSettled reports whether what an invoice used of its credits has been
// recorded.
func creditSettled(inv *stripev1alpha1.StripeInvoice) bool { return inv.Status.CreditsApplied != "" }

func statusCredits(applied []credits.Applied) []stripev1alpha1.StripeInvoiceCreditUsed {
	var out []stripev1alpha1.StripeInvoiceCreditUsed
	for _, a := range applied {
		out = append(out, stripev1alpha1.StripeInvoiceCreditUsed{Name: a.Name, Amount: credits.Format(a.Amount)})
	}
	return out
}

// invoiceCredit is whose balance an invoice's credit goes on, and how it's
// found there again.
func (r *StripeInvoiceReconciler) invoiceCredit(ctx context.Context, inv *stripev1alpha1.StripeInvoice) (stripeinternal.InvoiceCredit, error) {
	var customer stripev1alpha1.StripeCustomer
	key := types.NamespacedName{Namespace: inv.Namespace, Name: inv.Spec.BillingAccountRef.Name}
	if err := r.Client.Get(ctx, key, &customer); err != nil {
		return stripeinternal.InvoiceCredit{}, fmt.Errorf("getting StripeCustomer %s: %w", key, err)
	}
	return stripeinternal.InvoiceCredit{
		CustomerID:  customer.Status.StripeCustomerID,
		For:         string(inv.UID),
		Since:       inv.CreationTimestamp.Time,
		Description: "Account credit for invoice " + creditSource(inv),
	}, nil
}

// creditSource names the invoice in the customer's balance history.
func creditSource(inv *stripev1alpha1.StripeInvoice) string {
	if src := inv.Spec.Source; src != nil && src.InvoiceID != "" {
		return src.InvoiceID
	}
	return inv.Name
}

// releaseCredit takes back the credit given for an invoice that's being
// deleted before it was finalized. A customer that's gone has no balance.
func (r *StripeInvoiceReconciler) releaseCredit(ctx context.Context, inv *stripev1alpha1.StripeInvoice, stripe stripeInvoicer) error {
	if len(inv.Status.Credits) == 0 || invoiceFinalized(inv) {
		return nil
	}
	credit, err := r.invoiceCredit(ctx, inv)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return stripe.SetInvoiceCredit(ctx, credit, 0)
}
