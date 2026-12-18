// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
	stripeinternal "go.miloapis.com/stripe-provider/internal/stripe"
)

// Annotations on the Invoices this keeps. They're the keys openmeter-provider
// used when it kept these Invoices, so the Invoices it made go on being
// updated rather than made again.
const (
	// OpenMeterInvoiceKeyAnnotation is the OpenMeter invoice id on an
	// Invoice openmeter-provider made for one of OpenMeter's invoices.
	OpenMeterInvoiceKeyAnnotation = "openmeter.miloapis.com/invoiceId"
	// StripeInvoiceKeyAnnotation is the id of the Stripe invoice an Invoice
	// is for. On an Invoice without OpenMeterInvoiceKeyAnnotation, it's an
	// invoice made in Stripe, and this is what the Invoice is found by.
	StripeInvoiceKeyAnnotation = "openmeter.miloapis.com/stripeInvoiceId"
	// StripeInvoiceNumberAnnotation is the Stripe invoice's number, printed
	// on it and quoted by the customer, so staff can find it in Stripe.
	StripeInvoiceNumberAnnotation = "openmeter.miloapis.com/stripeInvoiceNumber"
	// InvoiceDocumentFetchedAtAnnotation is when status.documentUri was last
	// read from Stripe (RFC 3339), so it's read again before it expires.
	InvoiceDocumentFetchedAtAnnotation = "openmeter.miloapis.com/documentUriFetchedAt"
	// InvoicePaymentAttemptsReportedAnnotation is how many of Stripe's
	// attempts to collect the invoice the activity timeline has covered, so
	// a failed one isn't recorded twice.
	InvoicePaymentAttemptsReportedAnnotation = "openmeter.miloapis.com/paymentAttemptsReported"
)

// StripeCustomerInvoicesRefreshAnnotation is touched by the webhook when
// Stripe says one of the customer's invoices changed, to have them read
// again at once.
const StripeCustomerInvoicesRefreshAnnotation = "stripe.billing.miloapis.com/invoices-refresh"

// Metadata written onto every Stripe invoice that has an Invoice here, so
// staff can search Stripe for the invoice they see in the portal.
const (
	stripeMetadataMiloInvoice        = stripeinternal.MetadataMiloInvoice
	stripeMetadataMiloBillingAccount = stripeinternal.MetadataMiloBillingAccount
)

const (
	// stripeMadeInvoicesResync is how often a customer's invoices are read
	// from Stripe again, so a missed event only delays a change.
	stripeMadeInvoicesResync = 10 * time.Minute

	// documentURIRefreshAfter is how old status.documentUri may get before
	// it's read from Stripe again. Stripe expires an invoice's link 30 days
	// after its due date, but a link read through the API works for at
	// least 10 days, so reading it again within a week keeps it working for
	// as long as the invoice exists.
	documentURIRefreshAfter = 7 * 24 * time.Hour

	// invoiceReasonNotFoundInStripe: the Stripe invoice an Invoice was made
	// for is no longer listed for the account's Stripe customer. The phase
	// is left as it was.
	invoiceReasonNotFoundInStripe = "NotFoundInStripe"
	// invoiceReasonCurrencyMismatch: the invoice's currency isn't the
	// billing account's.
	invoiceReasonCurrencyMismatch = "CurrencyMismatch"

	// invoiceNameHashLength is how many hex characters of the Stripe
	// invoice id's SHA-256 an Invoice's name carries.
	invoiceNameHashLength = 10
	maxInvoiceNameLength  = 253
)

// stripeMadeInvoicesAPI is the part of Stripe the reconciler needs.
type stripeMadeInvoicesAPI interface {
	ListCustomerInvoices(ctx context.Context, customerID string) ([]stripeinternal.CustomerInvoice, error)
	SetInvoiceMetadata(ctx context.Context, invoiceID string, metadata map[string]string) error
	InvoicePayments(ctx context.Context, invoiceID string) ([]stripeinternal.PaymentResult, error)
}

// StripeMadeInvoiceReconciler keeps an Invoice in step with each Stripe
// invoice of an account that billing didn't build: invoices staff create in
// Stripe by hand (a one-off charge, or the replacement for an invoice voided
// there), and those OpenMeter issued, which openmeter-provider made Invoices
// for. They show in the portals and count towards the account's standing
// like billing's own.
//
//   - A finalized invoice made in Stripe gets its own Invoice, named
//     <account>-<YYYY>-<MM>-<hash of the Stripe invoice id>, with the Stripe
//     invoice id in StripeInvoiceKeyAnnotation. Drafts are left until
//     they're finalized.
//   - An invoice OpenMeter issued is never given one here. Its Invoice,
//     which openmeter-provider made, is kept in step with the Stripe
//     invoice it names, with KeepOpenMeterInvoices.
//   - An invoice billing built is left alone: billing made its Invoice,
//     and BillingInvoiceReconciler keeps it.
//   - Every Stripe invoice with one of these Invoices gets the Invoice's
//     name and billing account in its metadata.
//
// It reconciles each StripeCustomer: when its Stripe customer is first
// known, when the webhook says one of its invoices changed, and every ten
// minutes.
type StripeMadeInvoiceReconciler struct {
	Client client.Client

	// ProviderConfigName names the StripeProviderConfig for SDK
	// credentials, as for the other reconcilers.
	ProviderConfigName string

	// Recorder records what happens to the invoices on the activity
	// timeline.
	Recorder record.EventRecorder

	// KeepOpenMeterInvoices has the Invoices openmeter-provider made for
	// OpenMeter's invoices kept in step with their Stripe invoices. It's for
	// once openmeter-provider no longer does: it takes the phase from
	// OpenMeter, and this from Stripe, so while both run they can disagree,
	// and undo each other's writes and record each change again.
	KeepOpenMeterInvoices bool

	// Now is the clock; nil means time.Now.
	Now func() time.Time

	// stripeClientFactory lets tests stand in for Stripe. Production
	// leaves it nil.
	stripeClientFactory func() stripeMadeInvoicesAPI
}

// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=billingaccounts,verbs=get;list;watch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=invoices,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=invoices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripecustomers,verbs=get;list;watch
// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripeinvoices,verbs=get;list;watch
// +kubebuilder:rbac:groups=stripe.billing.miloapis.com,resources=stripeproviderconfigs,verbs=get;list;watch

// Reconcile brings one account's Stripe invoices into Milo.
func (r *StripeMadeInvoiceReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var sc stripev1alpha1.StripeCustomer
	if err := r.Client.Get(ctx, req.NamespacedName, &sc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !sc.DeletionTimestamp.IsZero() || sc.Status.StripeCustomerID == "" {
		// No Stripe customer yet: its ID being published brings it back.
		return ctrl.Result{}, nil
	}
	var account billingv1alpha1.BillingAccount
	key := types.NamespacedName{Namespace: sc.Namespace, Name: sc.Spec.BillingAccountRef.Name}
	if err := r.Client.Get(ctx, key, &account); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// One controlled by another account was left by an earlier account with
	// the same name, and is waiting to be garbage collected.
	if owner := metav1.GetControllerOf(&sc); owner == nil || owner.UID != account.UID || !account.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	stripe, err := r.stripeClient(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	invoices, err := stripe.ListCustomerInvoices(ctx, sc.Status.StripeCustomerID)
	if err != nil {
		return ctrl.Result{}, err
	}
	retry, err := r.sync(ctx, stripe, &account, invoices)
	switch {
	case err != nil:
		return ctrl.Result{}, err
	case retry:
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return ctrl.Result{RequeueAfter: stripeMadeInvoicesResync}, nil
}

// sync brings the account's Stripe invoices, as Stripe lists them, into
// Milo. A failure on one invoice doesn't stop the others. It reports
// whether an Invoice changed under it, to look again soon.
func (r *StripeMadeInvoiceReconciler) sync(
	ctx context.Context,
	stripe stripeMadeInvoicesAPI,
	account *billingv1alpha1.BillingAccount,
	stripeInvoices []stripeinternal.CustomerInvoice,
) (bool, error) {
	fromOpenMeter, stripeOnly, err := r.projectedInvoices(ctx, account)
	if err != nil {
		return false, err
	}
	var errs []error
	writtenForBilling, err := r.billingWrittenStripeInvoices(ctx, account.Namespace)
	if err != nil {
		// Without it a billing invoice could get a second Invoice, so
		// nothing new is made this pass; the rest is still kept.
		errs = append(errs, err)
	}
	openMeterIssued, openMeterIssuing := openMeterInvoices(fromOpenMeter)

	// Oldest first, so the Invoices' creation order follows Stripe's when
	// several are made in one pass.
	sorted := append([]stripeinternal.CustomerInvoice(nil), stripeInvoices...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].Created.Equal(sorted[j].Created) {
			return sorted[i].Created.Before(sorted[j].Created)
		}
		return sorted[i].ID < sorted[j].ID
	})

	retry := false
	listed := make(map[string]bool, len(sorted))
	for i := range sorted {
		inv := &sorted[i]
		listed[inv.ID] = true
		var err error
		switch {
		case openMeterIssued[inv.ID] != nil:
			if !r.KeepOpenMeterInvoices {
				continue
			}
			err = r.patchOpenMeterInvoiceStatus(ctx, stripe, openMeterIssued[inv.ID], inv)
		case openMeterIssuing(inv) || writtenForBilling[inv.ID] || (writtenForBilling == nil && stripeOnly[inv.ID] == nil):
			continue
		default:
			if _, ok := stripeInvoicePhase(inv, r.now()); !ok {
				continue
			}
			if existing := stripeOnly[inv.ID]; existing != nil {
				err = r.patchStripeInvoiceStatus(ctx, stripe, existing, account, inv)
			} else {
				err = r.createStripeInvoice(ctx, stripe, account, inv)
			}
		}
		switch {
		case apierrors.IsConflict(err):
			retry = true
		case err != nil:
			errs = append(errs, fmt.Errorf("upsert Stripe invoice %s: %w", inv.ID, err))
		}
	}
	for id, obj := range stripeOnly {
		if listed[id] {
			continue
		}
		if err := r.markStripeInvoiceNotFound(ctx, obj, id); err != nil {
			errs = append(errs, err)
		}
	}

	r.writeMiloInvoiceNames(ctx, stripe, account, sorted)
	return retry, errors.Join(errs...)
}

// projectedInvoices returns the account's Invoices for OpenMeter's invoices,
// by the OpenMeter invoice id on their OpenMeterInvoiceKeyAnnotation, and
// those for invoices made in Stripe, by the Stripe invoice id on their
// StripeInvoiceKeyAnnotation. Invoices with neither, billing's among them,
// aren't these. Should two carry the same id, the one with the
// lexicographically smallest name wins.
func (r *StripeMadeInvoiceReconciler) projectedInvoices(
	ctx context.Context,
	account *billingv1alpha1.BillingAccount,
) (fromOpenMeter, fromStripe map[string]*billingv1alpha1.Invoice, err error) {
	var list billingv1alpha1.InvoiceList
	if err := r.Client.List(ctx, &list, client.InNamespace(account.Namespace)); err != nil {
		return nil, nil, fmt.Errorf("list Invoices: %w", err)
	}
	fromOpenMeter = make(map[string]*billingv1alpha1.Invoice)
	fromStripe = make(map[string]*billingv1alpha1.Invoice)
	for i := range list.Items {
		obj := &list.Items[i]
		if obj.Spec.BillingAccountRef.Name != account.Name {
			continue
		}
		out, id := fromOpenMeter, obj.Annotations[OpenMeterInvoiceKeyAnnotation]
		if id == "" {
			out, id = fromStripe, obj.Annotations[StripeInvoiceKeyAnnotation]
		}
		if id == "" {
			continue
		}
		if current, ok := out[id]; ok && current.Name < obj.Name {
			continue
		}
		out[id] = obj
	}
	return fromOpenMeter, fromStripe, nil
}

// openMeterInvoices tells which Stripe invoices OpenMeter issued, from the
// Invoices openmeter-provider made for OpenMeter's invoices (fromOpenMeter,
// by OpenMeter invoice id). This is openmeter-provider's rule, with those
// Invoices standing in for OpenMeter's list of its invoices:
//
//   - issued is OpenMeter's Stripe invoices, by id, each with its Invoice:
//     those an Invoice for one of OpenMeter's invoices names.
//   - issuing reports a Stripe invoice that carries the id of an OpenMeter
//     invoice none of those Invoices names a Stripe invoice for yet:
//     OpenMeter is still issuing it.
//
// OpenMeter's metadata alone isn't enough: Stripe copies an invoice's
// metadata to its revision, which is staff's invoice, not OpenMeter's.
func openMeterInvoices(fromOpenMeter map[string]*billingv1alpha1.Invoice) (
	issued map[string]*billingv1alpha1.Invoice,
	issuing func(*stripeinternal.CustomerInvoice) bool,
) {
	issued = map[string]*billingv1alpha1.Invoice{}
	named := map[string]bool{}
	for omID, obj := range fromOpenMeter {
		if id := obj.Annotations[StripeInvoiceKeyAnnotation]; id != "" {
			issued[id] = obj
			named[omID] = true
		}
	}
	return issued, func(inv *stripeinternal.CustomerInvoice) bool {
		omID := inv.Metadata[stripeinternal.MetadataOpenMeterInvoiceID]
		return omID != "" && !named[omID]
	}
}

// billingWrittenStripeInvoices is the ids of the Stripe invoices written
// for invoices billing built, in namespace: those of the StripeInvoices
// whose source is Billing. A revision staff make of one is another Stripe
// invoice, so it's still given an Invoice.
func (r *StripeMadeInvoiceReconciler) billingWrittenStripeInvoices(ctx context.Context, namespace string) (map[string]bool, error) {
	var list stripev1alpha1.StripeInvoiceList
	if err := r.Client.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list StripeInvoices: %w", err)
	}
	out := map[string]bool{}
	for _, si := range list.Items {
		if si.Spec.Source != nil && si.Spec.Source.System == stripev1alpha1.StripeInvoiceSourceBilling && si.Status.InvoiceID != "" {
			out[si.Status.InvoiceID] = true
		}
	}
	return out, nil
}

// stripeInvoicePhase maps a Stripe invoice's status to a Milo phase, and
// reports whether an invoice in that status has an Invoice at all:
//
//	draft               → none (still being written)
//	open                → Open, or PastDue once its due date has passed
//	paid                → Paid
//	void, uncollectible → Void
//
// Stripe has no overdue status of its own, so PastDue comes from the due
// date, which only invoices sent for payment have.
func stripeInvoicePhase(inv *stripeinternal.CustomerInvoice, now time.Time) (billingv1alpha1.InvoicePhase, bool) {
	switch inv.Status {
	case stripeinternal.InvoiceStatusOpen:
		if inv.DueDate != nil && now.After(*inv.DueDate) {
			return billingv1alpha1.InvoicePhasePastDue, true
		}
		return billingv1alpha1.InvoicePhaseOpen, true
	case stripeinternal.InvoiceStatusPaid:
		return billingv1alpha1.InvoicePhasePaid, true
	case stripeinternal.InvoiceStatusVoid, stripeinternal.InvoiceStatusUncollectible:
		return billingv1alpha1.InvoicePhaseVoid, true
	}
	return "", false
}

// stripeInvoicePeriod is a Stripe invoice's period as Milo's InvoicePeriod,
// with the end made inclusive, to the second. An invoice made in Stripe
// usually has a period of an instant, its creation; one without a period
// uses its creation time.
func stripeInvoicePeriod(inv *stripeinternal.CustomerInvoice) billingv1alpha1.InvoicePeriod {
	start := inv.PeriodStart
	if start.IsZero() {
		start = inv.Created
	}
	start = start.Truncate(time.Second)
	end := start
	if last := inv.PeriodEnd.Add(-time.Nanosecond).Truncate(time.Second); last.After(start) {
		end = last
	}
	return billingv1alpha1.InvoicePeriod{Start: metav1.NewTime(start), End: metav1.NewTime(end)}
}

// invoiceObjectName is the Invoice name for the invoice with id whose period
// starts at start: `<billing-account>-<YYYY>-<MM>-<hash>`, the hash being the
// first characters of the id's SHA-256. The same invoice always gets the
// same name, so making it is idempotent. The account prefix is shortened to
// keep the name within Kubernetes' limit.
func invoiceObjectName(accountName string, start time.Time, id string) string {
	t := start.UTC()
	sum := sha256.Sum256([]byte(id))
	suffix := fmt.Sprintf("-%04d-%02d-%s", t.Year(), int(t.Month()), hex.EncodeToString(sum[:])[:invoiceNameHashLength])
	prefix := accountName
	if len(prefix)+len(suffix) > maxInvoiceNameLength {
		prefix = strings.TrimRight(prefix[:maxInvoiceNameLength-len(suffix)], "-.")
	}
	return prefix + suffix
}

// createStripeInvoice makes the Invoice for an invoice made in Stripe, owned
// by the account but not controlled by it, so the account can be deleted
// while it has invoices. One already there is used if it's for the same
// Stripe invoice.
func (r *StripeMadeInvoiceReconciler) createStripeInvoice(
	ctx context.Context,
	stripe stripeMadeInvoicesAPI,
	account *billingv1alpha1.BillingAccount,
	inv *stripeinternal.CustomerInvoice,
) error {
	period := stripeInvoicePeriod(inv)
	name := invoiceObjectName(account.Name, period.Start.Time, inv.ID)
	obj := &billingv1alpha1.Invoice{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   account.Namespace,
			Annotations: map[string]string{StripeInvoiceKeyAnnotation: inv.ID},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         billingv1alpha1.GroupVersion.String(),
				Kind:               "BillingAccount",
				Name:               account.Name,
				UID:                account.UID,
				Controller:         ptr.To(false),
				BlockOwnerDeletion: ptr.To(false),
			}},
		},
		Spec: billingv1alpha1.InvoiceSpec{
			BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: account.Name},
			Period:            period,
		},
	}
	if err := r.Client.Create(ctx, obj); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create Invoice %s/%s: %w", account.Namespace, name, err)
		}
		var existing billingv1alpha1.Invoice
		if getErr := r.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: account.Namespace}, &existing); getErr != nil {
			return fmt.Errorf("create race re-get Invoice %s/%s: %w", account.Namespace, name, getErr)
		}
		if existing.Annotations[OpenMeterInvoiceKeyAnnotation] != "" || existing.Annotations[StripeInvoiceKeyAnnotation] != inv.ID {
			return fmt.Errorf("stripe invoice %s maps to Invoice %s/%s, which is for another invoice",
				inv.ID, account.Namespace, name)
		}
		obj = &existing
	} else {
		log.FromContext(ctx).Info("made an Invoice for an invoice made in Stripe", "invoice", obj.Name, "stripeInvoice", inv.ID)
	}
	return r.patchStripeInvoiceStatus(ctx, stripe, obj, account, inv)
}

// patchStripeInvoiceStatus writes an invoice made in Stripe onto obj.
func (r *StripeMadeInvoiceReconciler) patchStripeInvoiceStatus(
	ctx context.Context,
	stripe stripeMadeInvoicesAPI,
	obj *billingv1alpha1.Invoice,
	account *billingv1alpha1.BillingAccount,
	inv *stripeinternal.CustomerInvoice,
) error {
	return r.patchInvoice(ctx, stripe, obj, inv, func(obj *billingv1alpha1.Invoice, now time.Time) {
		projectStripeInvoiceStatus(obj, account, inv, now)
	})
}

// patchOpenMeterInvoiceStatus keeps the Invoice openmeter-provider made for
// one of OpenMeter's invoices in step with its Stripe invoice.
func (r *StripeMadeInvoiceReconciler) patchOpenMeterInvoiceStatus(
	ctx context.Context,
	stripe stripeMadeInvoicesAPI,
	obj *billingv1alpha1.Invoice,
	inv *stripeinternal.CustomerInvoice,
) error {
	if _, ok := stripeInvoicePhase(inv, r.now()); !ok {
		return nil
	}
	return r.patchInvoice(ctx, stripe, obj, inv, func(obj *billingv1alpha1.Invoice, now time.Time) {
		projectOpenMeterInvoiceStatus(obj, inv, now)
	})
}

// patchInvoice writes the Stripe invoice's id, number and link onto obj,
// then its status as project works it out, and records what changed on the
// activity timeline. Each write is made only if obj is as it was read, so a
// change is never recorded from an old copy.
func (r *StripeMadeInvoiceReconciler) patchInvoice(
	ctx context.Context,
	stripe stripeMadeInvoicesAPI,
	obj *billingv1alpha1.Invoice,
	inv *stripeinternal.CustomerInvoice,
	project func(*billingv1alpha1.Invoice, time.Time),
) error {
	now := r.now()
	refreshLink := inv.HostedInvoiceURL != "" && documentURIDue(obj, now)
	annotations := map[string]string{StripeInvoiceKeyAnnotation: inv.ID}
	if inv.Number != "" {
		annotations[StripeInvoiceNumberAnnotation] = inv.Number
	}
	if refreshLink {
		annotations[InvoiceDocumentFetchedAtAnnotation] = now.UTC().Format(time.RFC3339)
	}
	attemptEvent, attempts := r.paymentAttemptEvent(ctx, stripe, obj, inv)
	if attempts != "" {
		annotations[InvoicePaymentAttemptsReportedAnnotation] = attempts
	}
	if err := r.patchInvoiceAnnotations(ctx, obj, annotations); err != nil {
		return err
	}
	// The attempt is stored now, so it's recorded whatever happens to the
	// status write, after the status events, which come first on the
	// timeline.
	if attemptEvent != nil {
		defer recordInvoiceEvents(r.Recorder, obj, *attemptEvent)
	}

	base := obj.DeepCopy()
	project(obj, now)
	if refreshLink {
		obj.Status.DocumentURI = inv.HostedInvoiceURL
	}
	if equality.Semantic.DeepEqual(base.Status, obj.Status) {
		return nil
	}
	if err := r.Client.Status().Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("patch Invoice status %s/%s: %w", obj.Namespace, obj.Name, err)
	}
	events := invoiceStatusEvents(obj, base.Status, inv.Status == stripeinternal.InvoiceStatusUncollectible)
	events = append(events, currencyMismatchEvents(obj, base.Status)...)
	recordInvoiceEvents(r.Recorder, obj, events...)
	return nil
}

// patchInvoiceAnnotations sets annotations on obj, when any differ.
func (r *StripeMadeInvoiceReconciler) patchInvoiceAnnotations(ctx context.Context, obj *billingv1alpha1.Invoice, annotations map[string]string) error {
	changed := false
	for k, v := range annotations {
		if obj.Annotations[k] != v {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	base := obj.DeepCopy()
	if obj.Annotations == nil {
		obj.Annotations = map[string]string{}
	}
	for k, v := range annotations {
		obj.Annotations[k] = v
	}
	if err := r.Client.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("patch Invoice metadata %s/%s: %w", obj.Namespace, obj.Name, err)
	}
	return nil
}

// stripeInvoiceAmounts is what's been paid on a Stripe invoice and what's
// still due: what's left to pay after payments and credit notes, nothing
// for a paid or void invoice, and the unpaid balance for one written off.
func stripeInvoiceAmounts(inv *stripeinternal.CustomerInvoice) (paid, due string) {
	paid = stripeinternal.FormatAmount(inv.AmountPaid, inv.Currency)
	due = stripeinternal.FormatAmount(inv.AmountRemaining, inv.Currency)
	if inv.Status == stripeinternal.InvoiceStatusVoid || inv.Status == stripeinternal.InvoiceStatusPaid {
		due = "0"
	}
	return paid, due
}

// projectStripeInvoiceStatus writes an invoice made in Stripe onto
// obj.Status. Amounts are Stripe's; see stripeInvoiceAmounts.
func projectStripeInvoiceStatus(obj *billingv1alpha1.Invoice, account *billingv1alpha1.BillingAccount, inv *stripeinternal.CustomerInvoice, now time.Time) {
	phase, ok := stripeInvoicePhase(inv, now)
	if !ok {
		return
	}
	obj.Status.Phase = phase
	obj.Status.CurrencyCode = inv.Currency
	obj.Status.Total = stripeinternal.FormatAmount(inv.Total, inv.Currency)
	obj.Status.AmountPaid, obj.Status.AmountDue = stripeInvoiceAmounts(inv)
	obj.Status.ObservedGeneration = obj.Generation
	if inv.Number != "" {
		obj.Status.Number = inv.Number
	}

	obj.Status.DueDate = nil
	if inv.DueDate != nil {
		obj.Status.DueDate = &metav1.Time{Time: *inv.DueDate}
	}
	obj.Status.PaidAt = nil
	if phase == billingv1alpha1.InvoicePhasePaid {
		paidAt := now
		if inv.PaidAt != nil {
			paidAt = *inv.PaidAt
		}
		obj.Status.PaidAt = &metav1.Time{Time: paidAt}
	}

	ready := metav1.Condition{
		Type:               billingv1alpha1.InvoiceConditionReady,
		Status:             metav1.ConditionTrue,
		Reason:             string(phase),
		Message:            fmt.Sprintf("Invoice created in Stripe (%s), projected with status %s", stripeInvoiceLabel(inv), inv.Status),
		ObservedGeneration: obj.Generation,
	}
	if inv.Status == stripeinternal.InvoiceStatusUncollectible {
		ready.Message = fmt.Sprintf("Invoice created in Stripe (%s) and marked uncollectible (written off); amountDue is the unpaid balance", stripeInvoiceLabel(inv))
	}
	if inv.Currency != "" && account.Spec.CurrencyCode != "" && inv.Currency != account.Spec.CurrencyCode {
		ready.Status = metav1.ConditionFalse
		ready.Reason = invoiceReasonCurrencyMismatch
		ready.Message = fmt.Sprintf(
			"invoice currency %q does not match BillingAccount currency %q",
			inv.Currency, account.Spec.CurrencyCode,
		)
	}
	apimeta.SetStatusCondition(&obj.Status.Conditions, ready)
}

// projectOpenMeterInvoiceStatus writes the Stripe invoice OpenMeter issued
// onto its Invoice's status, as openmeter-provider did once OpenMeter's
// status had followed Stripe's: the phase, the amounts paid and due (while
// the currency is the Invoice's), the due date (unless it's void), the
// number and the paid date, which is kept once set. The total and currency
// stay OpenMeter's. Ready is rewritten only when its reason isn't already
// the phase, and never over CurrencyMismatch, so it doesn't flip between
// two messages while openmeter-provider still writes it too.
func projectOpenMeterInvoiceStatus(obj *billingv1alpha1.Invoice, inv *stripeinternal.CustomerInvoice, now time.Time) {
	phase, ok := stripeInvoicePhase(inv, now)
	if !ok {
		return
	}
	s := &obj.Status
	s.Phase = phase
	s.ObservedGeneration = obj.Generation
	if strings.EqualFold(inv.Currency, s.CurrencyCode) {
		s.AmountPaid, s.AmountDue = stripeInvoiceAmounts(inv)
	}
	if phase != billingv1alpha1.InvoicePhaseVoid && inv.DueDate != nil {
		s.DueDate = &metav1.Time{Time: *inv.DueDate}
	}
	if inv.Number != "" {
		s.Number = inv.Number
	}
	switch {
	case phase != billingv1alpha1.InvoicePhasePaid:
		s.PaidAt = nil
	case s.PaidAt == nil:
		paidAt := now
		if inv.PaidAt != nil {
			paidAt = *inv.PaidAt
		}
		s.PaidAt = &metav1.Time{Time: paidAt}
	}

	if reason := readyReason(*s); reason == string(phase) || reason == invoiceReasonCurrencyMismatch {
		return
	}
	apimeta.SetStatusCondition(&s.Conditions, metav1.Condition{
		Type:               billingv1alpha1.InvoiceConditionReady,
		Status:             metav1.ConditionTrue,
		Reason:             string(phase),
		Message:            fmt.Sprintf("Invoice issued by OpenMeter, kept in step with its Stripe invoice (%s), status %s", stripeInvoiceLabel(inv), inv.Status),
		ObservedGeneration: obj.Generation,
	})
}

// stripeInvoiceLabel names a Stripe invoice by its number, and its id.
func stripeInvoiceLabel(inv *stripeinternal.CustomerInvoice) string {
	if inv.Number == "" {
		return inv.ID
	}
	return inv.Number + ", " + inv.ID
}

// documentURIDue reports whether obj has no link yet or its link is due for
// a refresh (see documentURIRefreshAfter).
func documentURIDue(obj *billingv1alpha1.Invoice, now time.Time) bool {
	if obj.Status.DocumentURI == "" {
		return true
	}
	fetchedAt, err := time.Parse(time.RFC3339, obj.Annotations[InvoiceDocumentFetchedAtAnnotation])
	return err != nil || now.Sub(fetchedAt) >= documentURIRefreshAfter
}

func readyReason(status billingv1alpha1.InvoiceStatus) string {
	c := apimeta.FindStatusCondition(status.Conditions, billingv1alpha1.InvoiceConditionReady)
	if c == nil {
		return ""
	}
	return c.Reason
}

// currencyMismatchEvents is the staff-only timeline entry for an Invoice
// that has just been found in another currency than its billing account's.
func currencyMismatchEvents(obj *billingv1alpha1.Invoice, before billingv1alpha1.InvoiceStatus) []invoiceEvent {
	if readyReason(obj.Status) != invoiceReasonCurrencyMismatch || readyReason(before) == invoiceReasonCurrencyMismatch {
		return nil
	}
	return []invoiceEvent{{
		reason:    billingv1alpha1.EventReasonInvoiceCurrencyMismatch,
		eventType: corev1.EventTypeWarning,
		message:   "Invoice currency does not match the billing account's.",
		detail:    invoiceEventDetail(obj),
		staffOnly: true,
	}}
}

// paymentAttemptEvent checks inv, obj's Stripe invoice, for collection
// attempts the timeline hasn't covered yet. It returns the event to record
// for the latest one, if any, and the value to store in
// InvoicePaymentAttemptsReportedAnnotation ("" to leave it as it is, so the
// next pass looks again). The caller stores the value before recording the
// event, so a requeue can't record it twice.
//
// Only an attempt on an invoice that's still open is reported: if the
// invoice is paid or closed, the attempt succeeded or collection stopped,
// which the status events cover.
func (r *StripeMadeInvoiceReconciler) paymentAttemptEvent(
	ctx context.Context,
	stripe stripeMadeInvoicesAPI,
	obj *billingv1alpha1.Invoice,
	inv *stripeinternal.CustomerInvoice,
) (*invoiceEvent, string) {
	current := strconv.FormatInt(inv.AttemptCount, 10)
	stored, hasStored := obj.Annotations[InvoicePaymentAttemptsReportedAnnotation]
	if !hasStored && obj.Status.Phase != "" {
		// Shown before attempts were reported: start counting now rather
		// than replay old failures.
		return nil, current
	}
	reported, _ := strconv.ParseInt(stored, 10, 64)
	// lookAgain is what to store to decide on the attempts later: nothing
	// for an invoice already being counted, and the count so far for a new
	// one, which would otherwise look like one shown before attempts were
	// reported.
	lookAgain := ""
	if !hasStored {
		lookAgain = strconv.FormatInt(reported, 10)
	}
	if inv.AttemptCount <= reported {
		return nil, lookAgain
	}
	if inv.Status != stripeinternal.InvoiceStatusOpen {
		return nil, current
	}

	payments, err := stripe.InvoicePayments(ctx, inv.ID)
	if err != nil {
		log.FromContext(ctx).Error(err, "reading the invoice's payments failed; will look again on the next pass",
			"invoice", obj.Name, "stripeInvoice", inv.ID)
		return nil, lookAgain
	}
	var next *metav1.Time
	if inv.NextPaymentAttempt != nil {
		next = &metav1.Time{Time: *inv.NextPaymentAttempt}
	}
	event, decided := latestPaymentAttemptEvent(obj,
		invoicePayments(&stripeinternal.InvoiceResult{Payments: payments}),
		inv.AttemptCount, next, stripeinternal.FormatAmount(inv.AmountRemaining, inv.Currency))
	if !decided {
		return nil, lookAgain
	}
	if event != nil {
		// A new Invoice has no currency or number in status yet.
		event.detail[billingv1alpha1.EventAnnotationCurrency] = inv.Currency
		if inv.Number != "" {
			event.detail[billingv1alpha1.EventAnnotationInvoiceNumber] = inv.Number
		}
	}
	return event, current
}

// markStripeInvoiceNotFound records that obj's Stripe invoice is no longer
// listed for the account's Stripe customer. That isn't evidence the invoice
// is void (the account may have moved to another customer), so the phase
// and amounts are left as they are and only Ready says it's stale.
func (r *StripeMadeInvoiceReconciler) markStripeInvoiceNotFound(ctx context.Context, obj *billingv1alpha1.Invoice, stripeInvoiceID string) error {
	base := obj.DeepCopy()
	apimeta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{
		Type:               billingv1alpha1.InvoiceConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             invoiceReasonNotFoundInStripe,
		Message:            fmt.Sprintf("Stripe invoice %s is no longer listed for this billing account's Stripe customer", stripeInvoiceID),
		ObservedGeneration: obj.Generation,
	})
	if equality.Semantic.DeepEqual(base.Status, obj.Status) {
		return nil
	}
	if err := r.Client.Status().Patch(ctx, obj, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patch Invoice status %s/%s: %w", obj.Namespace, obj.Name, err)
	}
	return nil
}

// writeMiloInvoiceNames gives every finalized Stripe invoice that has one
// of these Invoices the Invoice's name and billing account in its metadata,
// once. A failure is logged and retried on the next pass: it mustn't hold
// up the invoices themselves.
func (r *StripeMadeInvoiceReconciler) writeMiloInvoiceNames(
	ctx context.Context,
	stripe stripeMadeInvoicesAPI,
	account *billingv1alpha1.BillingAccount,
	stripeInvoices []stripeinternal.CustomerInvoice,
) {
	logger := log.FromContext(ctx)
	var list billingv1alpha1.InvoiceList
	if err := r.Client.List(ctx, &list, client.InNamespace(account.Namespace)); err != nil {
		logger.Error(err, "listing Invoices to name their Stripe invoices failed")
		return
	}
	names := map[string]string{}
	for i := range list.Items {
		obj := &list.Items[i]
		if id := obj.Annotations[StripeInvoiceKeyAnnotation]; id != "" && obj.Spec.BillingAccountRef.Name == account.Name {
			if current, ok := names[id]; !ok || obj.Name < current {
				names[id] = obj.Name
			}
		}
	}
	for i := range stripeInvoices {
		inv := &stripeInvoices[i]
		name := names[inv.ID]
		if name == "" || inv.Status == stripeinternal.InvoiceStatusDraft ||
			(inv.Metadata[stripeMetadataMiloInvoice] == name && inv.Metadata[stripeMetadataMiloBillingAccount] == account.Name) {
			continue
		}
		if err := stripe.SetInvoiceMetadata(ctx, inv.ID, map[string]string{
			stripeMetadataMiloInvoice:        name,
			stripeMetadataMiloBillingAccount: account.Name,
		}); err != nil {
			logger.Error(err, "writing the Milo invoice's name onto its Stripe invoice failed; retrying next pass",
				"invoice", name, "stripeInvoice", inv.ID)
		}
	}
}

func (r *StripeMadeInvoiceReconciler) stripeClient(ctx context.Context) (stripeMadeInvoicesAPI, error) {
	if r.stripeClientFactory != nil {
		return r.stripeClientFactory(), nil
	}
	cfg, err := stripeinternal.ResolveConfig(ctx, r.Client, r.ProviderConfigName)
	if err != nil {
		return nil, fmt.Errorf("resolving StripeProviderConfig: %w", err)
	}
	return stripeinternal.NewClient(cfg), nil
}

func (r *StripeMadeInvoiceReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// stripeMadeInvoicesStale passes a StripeCustomer when it's created, when
// its Stripe customer's ID is published, and when the webhook says one of
// the customer's invoices changed. Every other change is left alone: each
// pass costs Stripe calls.
var stripeMadeInvoicesStale = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldSC, okOld := e.ObjectOld.(*stripev1alpha1.StripeCustomer)
		newSC, okNew := e.ObjectNew.(*stripev1alpha1.StripeCustomer)
		return okOld && okNew && (oldSC.Status.StripeCustomerID != newSC.Status.StripeCustomerID ||
			oldSC.Annotations[StripeCustomerInvoicesRefreshAnnotation] != newSC.Annotations[StripeCustomerInvoicesRefreshAnnotation])
	},
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// SetupWithManager wires the reconciler.
func (r *StripeMadeInvoiceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.Client = mgr.GetClient()
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("stripe-provider") //nolint:staticcheck // SA1019: the events/v1 recorder can't set annotations, which timeline events need.
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("stripemadeinvoice").
		For(&stripev1alpha1.StripeCustomer{}, builder.WithPredicates(stripeMadeInvoicesStale)).
		Complete(r)
}
