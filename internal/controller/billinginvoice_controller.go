// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"time"

	"github.com/shopspring/decimal"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/billing/pkg/credits"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

const (
	// billingStripeInvoicePrefix starts the name of the StripeInvoice that
	// writes a billing Invoice: the prefix, then the Invoice's name.
	billingStripeInvoicePrefix = "billing-"
	// maxBillingInvoiceLines is the most lines a StripeInvoice takes,
	// Stripe's limit on one invoice.
	maxBillingInvoiceLines = 250
	// unitAmountPlaces is the decimal places a unit price worked out from a
	// line's amount and quantity is given.
	unitAmountPlaces = 10

	// Reasons on a billing Invoice's Ready condition while it isn't
	// written to Stripe.
	invoiceReasonWriting            = "Writing"
	invoiceReasonLineWithoutPricing = "LineWithoutPricing"
	invoiceReasonTooManyLines       = "TooManyLines"
	invoiceReasonNothingToBill      = "NothingToBill"
)

// BillingInvoiceReconciler writes the invoices billing builds to Stripe.
// Billing creates an Invoice with spec.lines when it sends an invoice
// draft. For each, this keeps a StripeInvoice that writes it, owned by the
// Invoice and named billing-<invoice>: purpose Invoice, source Billing, set
// to finalize, so StripeInvoiceReconciler writes its draft, checks Stripe's
// amounts against the lines, and finalizes it. What Stripe reports on the
// StripeInvoice is copied onto the Invoice's status, as openmeter-provider
// does for the invoices it projects. Each change of it, and each failed
// payment, is recorded on the account's activity timeline (see
// billinginvoice_events.go).
//
// Invoices without lines are a provider's own, and are left alone.
type BillingInvoiceReconciler struct {
	Client client.Client

	// ProviderConfigName names the StripeProviderConfig, for its custom
	// charge pricing.
	ProviderConfigName string

	// Recorder records what happens to the invoices on the activity
	// timeline.
	Recorder record.EventRecorder

	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=invoices,verbs=get;list;watch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=invoices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=paymentmethods,verbs=get;list;watch
// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripeinvoices,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripepaymentmethods,verbs=get;list;watch
// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripeproviderconfigs,verbs=get;list;watch

// Reconcile writes one billing Invoice to Stripe.
func (r *BillingInvoiceReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var inv billingv1alpha1.Invoice
	if err := r.Client.Get(ctx, req.NamespacedName, &inv); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if len(inv.Spec.Lines) == 0 || !inv.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	var si stripev1alpha1.StripeInvoice
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: inv.Namespace, Name: billingStripeInvoiceName(inv.Name)}, &si)
	switch {
	case apierrors.IsNotFound(err):
		return r.createStripeInvoice(ctx, &inv)
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("getting StripeInvoice for Invoice %s: %w", inv.Name, err)
	}
	if !metav1.IsControlledBy(&si, &inv) {
		return ctrl.Result{}, r.setNotReady(ctx, &inv, invoiceReasonWriting,
			fmt.Sprintf("StripeInvoice %s exists and doesn't belong to this invoice", si.Name))
	}
	return r.project(ctx, &inv, &si)
}

// createStripeInvoice makes the StripeInvoice that writes inv, or says on
// inv why it can't.
func (r *BillingInvoiceReconciler) createStripeInvoice(ctx context.Context, inv *billingv1alpha1.Invoice) (ctrl.Result, error) {
	custom, err := r.customChargePricing(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	lines, reason, msg := stripeInvoiceLines(inv.Spec.Lines, inv.Spec.Period, custom)
	if reason != "" {
		if reason == invoiceReasonNothingToBill || reason == invoiceReasonTooManyLines {
			// It will never be issued, so it uses no credit.
			return ctrl.Result{}, r.setNeverIssued(ctx, inv, reason, msg)
		}
		return ctrl.Result{}, r.setNotReady(ctx, inv, reason, msg)
	}
	si := &stripev1alpha1.StripeInvoice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: inv.Namespace,
			Name:      billingStripeInvoiceName(inv.Name),
		},
		Spec: stripev1alpha1.StripeInvoiceSpec{
			BillingAccountRef: stripev1alpha1.BillingAccountLocalRef{Name: inv.Spec.BillingAccountRef.Name},
			Purpose:           stripev1alpha1.StripeInvoicePurposeInvoice,
			Currency:          "USD",
			Lines:             lines,
			DaysUntilDue:      inv.Spec.DaysUntilDue,
			Credits:           stripeInvoiceCredits(inv, lines),
			Source: &stripev1alpha1.StripeInvoiceSource{
				System:    stripev1alpha1.StripeInvoiceSourceBilling,
				InvoiceID: inv.Name,
			},
			// The lines never change, so the invoice is finalized as soon as
			// its draft holds them and Stripe's amounts match.
			Finalize: true,
		},
	}
	if err := controllerutil.SetControllerReference(inv, si, r.Client.Scheme()); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Client.Create(ctx, si); err != nil && !apierrors.IsAlreadyExists(err) {
		return ctrl.Result{}, fmt.Errorf("creating StripeInvoice %s: %w", si.Name, err)
	}
	log.FromContext(ctx).Info("writing a billing invoice to Stripe", "invoice", inv.Name, "stripeInvoice", si.Name, "lines", len(lines))
	return ctrl.Result{}, r.setNotReady(ctx, inv, invoiceReasonWriting, "Writing the invoice to Stripe")
}

// project copies what Stripe reports on si onto inv's status, and records
// what changed on the activity timeline.
func (r *BillingInvoiceReconciler) project(ctx context.Context, inv *billingv1alpha1.Invoice, si *stripev1alpha1.StripeInvoice) (ctrl.Result, error) {
	base := inv.DeepCopy()
	now := r.now()
	requeue := projectBillingInvoice(inv, si, now)
	paymentMethods, err := r.paymentMethodNames(ctx, inv, si)
	if err != nil {
		return ctrl.Result{}, err
	}
	projectInvoiceDetail(inv, si, paymentMethods)
	if !equality.Semantic.DeepEqual(base.Status, inv.Status) {
		// Only if the status is as it was read: from an older copy, a change
		// already recorded would be recorded again.
		if err := r.Client.Status().Patch(ctx, inv, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, fmt.Errorf("updating Invoice %s status: %w", inv.Name, err)
		}
		recordInvoiceEvents(r.Recorder, inv, invoiceStatusEvents(inv, base.Status,
			si.Status.State == stripev1alpha1.StripeInvoiceStateUncollectible)...)
	}
	return r.reportPaymentAttempt(ctx, inv, si, requeue)
}

// projectBillingInvoice writes si's state onto inv.Status, and says when
// to look again: when an open invoice falls due, so it shows past due.
func projectBillingInvoice(inv *billingv1alpha1.Invoice, si *stripev1alpha1.StripeInvoice, now time.Time) ctrl.Result {
	s := &inv.Status
	s.ObservedGeneration = inv.Generation
	s.CurrencyCode = si.Spec.Currency
	if s.CurrencyCode == "" {
		s.CurrencyCode = "USD"
	}
	if si.Status.Total != "" {
		s.Total = si.Status.Total
	}
	if si.Status.Number != "" {
		s.Number = si.Status.Number
	}
	if si.Status.HostedInvoiceURL != "" {
		s.DocumentURI = si.Status.HostedInvoiceURL
	}
	s.DueDate = si.Status.DueDate
	s.PaidAt = nil
	if len(inv.Spec.Credits) > 0 {
		projectCredits(s, si)
	}

	var result ctrl.Result
	switch si.Status.State {
	case stripev1alpha1.StripeInvoiceStateOpen:
		s.Phase = billingv1alpha1.InvoicePhaseOpen
		if due := si.Status.DueDate; due != nil {
			if now.After(due.Time) {
				s.Phase = billingv1alpha1.InvoicePhasePastDue
			} else {
				result.RequeueAfter = due.Sub(now) + time.Second
			}
		}
		s.AmountPaid = orZero(si.Status.AmountPaid)
		s.AmountDue = orZero(si.Status.AmountRemaining)
	case stripev1alpha1.StripeInvoiceStatePaid:
		s.Phase = billingv1alpha1.InvoicePhasePaid
		s.AmountPaid = orZero(si.Status.AmountPaid)
		s.AmountDue = "0"
		s.PaidAt = si.Status.PaidAt
	case stripev1alpha1.StripeInvoiceStateVoid:
		s.Phase = billingv1alpha1.InvoicePhaseVoid
		s.AmountPaid = orZero(si.Status.AmountPaid)
		s.AmountDue = "0"
	case stripev1alpha1.StripeInvoiceStateUncollectible:
		// As openmeter-provider projects a written-off invoice: void, with
		// the unpaid balance still due.
		s.Phase = billingv1alpha1.InvoicePhaseVoid
		s.AmountPaid = orZero(si.Status.AmountPaid)
		s.AmountDue = orZero(si.Status.AmountRemaining)
	}

	ready := metav1.Condition{
		Type:               billingv1alpha1.InvoiceConditionReady,
		ObservedGeneration: inv.Generation,
	}
	switch {
	case s.Phase != "":
		ready.Status = metav1.ConditionTrue
		ready.Reason = string(s.Phase)
		ready.Message = fmt.Sprintf("Written to Stripe as %s (%s), status %s", orDash(si.Status.Number), si.Status.InvoiceID, si.Status.State)
	case si.Status.State == stripev1alpha1.StripeInvoiceStateDeleted:
		ready.Status = metav1.ConditionFalse
		ready.Reason = string(stripev1alpha1.StripeInvoiceStateDeleted)
		ready.Message = "Its Stripe draft was deleted before it was finalized"
	default:
		ready.Status = metav1.ConditionFalse
		ready.Reason = invoiceReasonWriting
		ready.Message = "Writing the invoice to Stripe"
		for _, t := range []string{stripev1alpha1.StripeInvoiceConditionSynced, stripev1alpha1.StripeInvoiceConditionReady} {
			if c := apimeta.FindStatusCondition(si.Status.Conditions, t); c != nil && c.Status != metav1.ConditionTrue {
				ready.Reason, ready.Message = c.Reason, c.Message
				break
			}
		}
	}
	apimeta.SetStatusCondition(&s.Conditions, ready)
	return result
}

// stripeInvoiceLines builds the StripeInvoice lines for a billing
// Invoice's, or an InvoiceDraft's to preview it, or says why it can't be written: a line with no pricing and
// no custom charge pricing to put it under, more lines than Stripe takes,
// or nothing to bill.
//
//   - A line with neither quantity nor amount is left off: Stripe's
//     quantities are positive.
//   - A credit, a negative line, is written at its amount after its
//     discount, with no discount: Stripe can't discount a negative line.
//   - Quantity and unit price are the line's when they come to its
//     amount, else the line's quantity at the unit price that does, else
//     one at the amount.
//   - A line's period is its billed period, with its end included; a line
//     without one, the invoice's period.
func stripeInvoiceLines(lines []billingv1alpha1.InvoiceLine, period billingv1alpha1.InvoicePeriod, customPricing string) ([]stripev1alpha1.StripeInvoiceLine, string, string) {
	var out []stripev1alpha1.StripeInvoiceLine
	for i, l := range lines {
		amount, err := decimal.NewFromString(l.Amount)
		if err != nil {
			return nil, invoiceReasonWriting, fmt.Sprintf("line %d has amount %q", i+1, l.Amount)
		}
		discount := decimal.Zero
		if l.Discount != "" {
			if discount, err = decimal.NewFromString(l.Discount); err != nil {
				return nil, invoiceReasonWriting, fmt.Sprintf("line %d has discount %q", i+1, l.Discount)
			}
		}
		quantity := decimal.NewFromInt(1)
		if l.Quantity != "" {
			if quantity, err = decimal.NewFromString(l.Quantity); err != nil {
				return nil, invoiceReasonWriting, fmt.Sprintf("line %d has quantity %q", i+1, l.Quantity)
			}
		}
		if amount.IsZero() && discount.IsZero() && !quantity.IsPositive() {
			continue
		}
		if !quantity.IsPositive() {
			quantity = decimal.NewFromInt(1)
		}
		if amount.IsNegative() {
			amount, discount = amount.Sub(discount), decimal.Zero
		}
		pricing := l.ServicePricing
		if pricing == "" {
			pricing = customPricing
		}
		if pricing == "" {
			return nil, invoiceReasonLineWithoutPricing, fmt.Sprintf(
				"line %d (%s) has no pricing, and StripeProviderConfig sets no customChargePricing to write it under", i+1, l.Description)
		}
		q, unit := lineQuantityAndUnit(quantity, l.UnitAmount, amount)
		line := stripev1alpha1.StripeInvoiceLine{
			Key:               billingLineKey(i),
			Description:       l.Description,
			ServicePricingRef: stripev1alpha1.ServicePricingRef{Namespace: billingv1alpha1.DefaultServicePricingNamespace, Name: pricing},
			Location:          l.Location,
			Quantity:          q,
			UnitAmount:        unit,
			Amount:            amount.StringFixed(2),
			Period:            linePeriod(l.Period, period),
			Metadata:          map[string]string{"service_pricing": pricing, "line_source": string(l.Source)},
		}
		if l.TaxCode != "" {
			line.Tax = &stripev1alpha1.StripeInvoiceLineTax{Code: l.TaxCode}
		}
		if discount.IsPositive() {
			line.DiscountAmount = discount.StringFixed(2)
		}
		for k, v := range map[string]string{"service_key": l.ServiceKey, "rate": l.Rate, "sku": l.SKU} {
			if v != "" {
				line.Metadata[k] = v
			}
		}
		out = append(out, line)
	}
	switch {
	case len(out) == 0:
		return nil, invoiceReasonNothingToBill, "None of the invoice's lines bills anything"
	case len(out) > maxBillingInvoiceLines:
		return nil, invoiceReasonTooManyLines, fmt.Sprintf("It has %d lines; a Stripe invoice takes %d", len(out), maxBillingInvoiceLines)
	}
	return out, "", ""
}

// billingLineKey is the StripeInvoice line key of a billing invoice's line,
// by its place on the invoice.
func billingLineKey(i int) string { return fmt.Sprintf("line-%03d", i+1) }

// lineQuantityAndUnit is the quantity and unit price a line is written
// with: its own when they come to its amount, else its quantity at the
// unit price that does (to unitAmountPlaces, close enough that Stripe's
// rounding of the product lands on the amount), else one at the amount.
func lineQuantityAndUnit(quantity decimal.Decimal, unitAmount string, amount decimal.Decimal) (string, string) {
	if u, err := decimal.NewFromString(unitAmount); err == nil && quantity.Mul(u).Round(2).Equal(amount) {
		return quantity.String(), u.String()
	}
	if quantity.Exponent() >= -12 && quantity.LessThan(decimal.New(1, 7)) {
		u := amount.DivRound(quantity, unitAmountPlaces)
		if quantity.Mul(u).Round(2).Equal(amount) {
			return quantity.String(), u.String()
		}
	}
	return "1", amount.StringFixed(2)
}

// linePeriod is a line's billed period as a StripeInvoice line's, both
// ends included, or the invoice's for a line without one.
func linePeriod(p *billingv1alpha1.BilledPeriod, invoice billingv1alpha1.InvoicePeriod) stripev1alpha1.StripeInvoiceLinePeriod {
	if p == nil {
		return stripev1alpha1.StripeInvoiceLinePeriod{Start: invoice.Start, End: invoice.End}
	}
	start := p.Start.UTC().Truncate(time.Second)
	end := start
	if last := p.End.UTC().Add(-time.Second); last.After(start) {
		end = last
	}
	return stripev1alpha1.StripeInvoiceLinePeriod{Start: metav1.NewTime(start), End: metav1.NewTime(end)}
}

// billingStripeInvoiceName is the name of the StripeInvoice that writes the
// billing Invoice named invoice. A name too long to prefix is shortened,
// with a hash of it kept to tell it apart.
func billingStripeInvoiceName(invoice string) string {
	name := billingStripeInvoicePrefix + invoice
	if len(name) <= 253 {
		return name
	}
	sum := sha256.Sum256([]byte(invoice))
	suffix := "-" + hex.EncodeToString(sum[:])[:10]
	return name[:253-len(suffix)] + suffix
}

// customChargePricing is the StripeProviderConfig's custom charge pricing,
// "" when it has none.
func (r *BillingInvoiceReconciler) customChargePricing(ctx context.Context) (string, error) {
	return customChargePricing(ctx, r.Client, r.ProviderConfigName)
}

func customChargePricing(ctx context.Context, c client.Client, configName string) (string, error) {
	var cfg stripev1alpha1.StripeProviderConfig
	if err := c.Get(ctx, types.NamespacedName{Name: configName}, &cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("getting StripeProviderConfig %s: %w", configName, err)
	}
	return cfg.Spec.CustomChargePricing, nil
}

// projectCredits copies what the invoice used of its credits, once that's
// settled: billing sends the account's next invoice then.
func projectCredits(s *billingv1alpha1.InvoiceStatus, si *stripev1alpha1.StripeInvoice) {
	s.CreditsApplied, s.Credits = si.Status.CreditsApplied, nil
	switch {
	case len(si.Spec.Credits) == 0:
		// None of them pays for anything on it.
		s.CreditsApplied = credits.Format(0)
	case s.CreditsApplied == "":
		return
	}
	for _, c := range si.Status.Credits {
		s.Credits = append(s.Credits, billingv1alpha1.AppliedCredit{Grant: c.Name, Amount: c.Amount})
	}
}

// stripeInvoiceCredits is the credits a billing Invoice may use, for the
// StripeInvoice lines that write it. One limited to some services is limited
// to their lines, and left out when there are none.
func stripeInvoiceCredits(inv *billingv1alpha1.Invoice, lines []stripev1alpha1.StripeInvoiceLine) []stripev1alpha1.StripeInvoiceCredit {
	written := map[string]bool{}
	for _, l := range lines {
		written[l.Key] = true
	}
	var out []stripev1alpha1.StripeInvoiceCredit
	for _, c := range inv.Spec.Credits {
		credit := stripev1alpha1.StripeInvoiceCredit{Name: c.Grant, Amount: c.Amount}
		for i, l := range inv.Spec.Lines {
			if key := billingLineKey(i); written[key] && slices.Contains(c.Services, l.ServiceKey) {
				credit.LineKeys = append(credit.LineKeys, key)
			}
		}
		if len(c.Services) > 0 && len(credit.LineKeys) == 0 {
			continue
		}
		out = append(out, credit)
	}
	return out
}

// setNeverIssued says why an invoice can't be written to Stripe, ever, and
// that it uses none of its credits.
func (r *BillingInvoiceReconciler) setNeverIssued(ctx context.Context, inv *billingv1alpha1.Invoice, reason, msg string) error {
	if len(inv.Spec.Credits) > 0 && inv.Status.CreditsApplied == "" {
		base := inv.DeepCopy()
		inv.Status.CreditsApplied = credits.Format(0)
		if err := r.Client.Status().Patch(ctx, inv, client.MergeFrom(base)); err != nil {
			return fmt.Errorf("updating Invoice %s status: %w", inv.Name, err)
		}
	}
	return r.setNotReady(ctx, inv, reason, msg)
}

func (r *BillingInvoiceReconciler) setNotReady(ctx context.Context, inv *billingv1alpha1.Invoice, reason, msg string) error {
	base := inv.DeepCopy()
	inv.Status.ObservedGeneration = inv.Generation
	apimeta.SetStatusCondition(&inv.Status.Conditions, metav1.Condition{
		Type:               billingv1alpha1.InvoiceConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: inv.Generation,
	})
	if equality.Semantic.DeepEqual(base.Status, inv.Status) {
		return nil
	}
	if err := r.Client.Status().Patch(ctx, inv, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("updating Invoice %s status: %w", inv.Name, err)
	}
	return nil
}

func (r *BillingInvoiceReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// hasLines picks the Invoices billing built.
var hasLines = predicate.NewPredicateFuncs(func(obj client.Object) bool {
	inv, ok := obj.(*billingv1alpha1.Invoice)
	return ok && len(inv.Spec.Lines) > 0
})

// SetupWithManager wires the reconciler.
func (r *BillingInvoiceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.Client = mgr.GetClient()
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("stripe-provider") //nolint:staticcheck // SA1019: the events/v1 recorder can't set annotations, which timeline events need.
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("billinginvoice").
		For(&billingv1alpha1.Invoice{}, builder.WithPredicates(hasLines)).
		Owns(&stripev1alpha1.StripeInvoice{}).
		Complete(r)
}
