# stripe-provider

Stripe reference implementation of the payment provider pattern for the
[milo-os/billing](https://github.com/milo-os/billing) `PaymentMethod` and
`PaymentMethodClass` CRDs.

The billing service intentionally knows nothing about Stripe; it only owns
the generic `PaymentMethod` resource and the cluster-scoped
`PaymentMethodClass` registry. This service watches `PaymentMethod`
resources that name a `PaymentMethodClass` belonging to it, drives the
Stripe SetupIntent lifecycle through a provider-owned `StripePaymentMethod`
CRD, and projects normalized outcome state back onto `PaymentMethod`
status once the instrument is confirmed.

See [`docs/enhancements/payment-methods.md`](https://github.com/milo-os/billing/blob/main/docs/enhancements/payment-methods.md)
in the billing repo for the full design.

## CRDs

| Resource | Scope | Purpose |
|---|---|---|
| `StripeProviderConfig` | Cluster | Operator-configured Stripe SDK settings (publishable key) referenced by a `PaymentMethodClass.spec.parametersRef`. |
| `StripePaymentMethod` | Namespace | Provider-owned state for a single `PaymentMethod`. Child of the parent `PaymentMethod` via `ownerReference`. |
| `StripeCustomer` | Namespace | The Stripe `Customer` for a `BillingAccount`, named after it and owned by it. `status.stripeCustomerId` is what invoicing providers bill, so an account with payment terms can be invoiced without a card. |
| `StripeProduct` | Namespace | The Stripe `Product` for one SKU of the catalog (or one list `ServicePricing` without a SKU), named and taxed as its newest list pricing. A SKU taxed at its facility has one for each Location. Invoice lines name it. See [`docs/architecture/invoicing.md`](docs/architecture/invoicing.md#stripeproduct). |
| `StripeTaxLocation` | Namespace | The street address that charges at one Milo Location are taxed at, for pricings with `tax.location: Facility`. Operators write it; customers can't read it. See [`docs/architecture/invoicing.md`](docs/architecture/invoicing.md#stripetaxlocation). |
| `StripeInvoice` | Namespace | An invoice for Stripe to work out, as lines with a Product, quantity, unit price, service period and tax. It previews (Stripe's preview with nothing created, or a draft for staff to open in the dashboard, deleted after a day) or writes a real invoice: a draft kept in step with its lines, finalized on request, its payment state read from Stripe. See [`docs/architecture/invoicing.md`](docs/architecture/invoicing.md#invoice-controller). |

## Invoicing

stripe-provider is taking over writing invoices to Stripe from OpenMeter's
Stripe app, with a Product, quantity, unit price, service period and tax
settings on every line. See
[`docs/architecture/invoicing.md`](docs/architecture/invoicing.md).

## Components

- **PaymentMethod watcher** — watches billing `PaymentMethod` resources;
  creates a `StripePaymentMethod` child when the resource's class points
  at a Stripe `PaymentMethodClass`.
- **StripePaymentMethod controller** — ensures a Stripe `Customer` for
  the billing account, creates a `SetupIntent`, writes `clientSecret`
  onto `StripePaymentMethod.status.setupIntent`, then projects normalized
  details onto `PaymentMethod.status` once confirmation arrives. For a
  payment method with `spec.collection: Hosted` it opens a Stripe Checkout
  session in setup mode instead (billing address required), writes the
  session's link to the billing `PaymentMethodSetupLink` of the same name,
  and replaces the session before it expires. The session's SetupIntent
  finishes through the same webhooks. Hosted collection needs
  `spec.hostedSetup` on the `StripeProviderConfig`, the pages Checkout
  returns people to; without it, Hosted payment methods fail with
  `HostedCollectionUnsupported`.
- **BillingAccount controller** — keeps the account's Stripe `Customer`
  in sync with the `BillingAccount`, and creates it, with its
  `StripeCustomer`, once the account has a payment method or billing
  reports it is billed by invoice (`status.paymentArrangement`). Both
  controllers create customers through one shared, per-account lock, so
  an account never gets two. While the account is on payment terms, the
  terms' PO number and agreement reference are printed on every invoice
  (`invoice_settings.custom_fields`).
- **Product controllers** — give every `ServicePricing` a
  `StripeProduct`, one per SKU, and keep its Stripe `Product`'s name, tax
  code and active flag in step with the newest list pricing. A pricing
  taxed at its facility gets a Product for each Location, taxed at the
  address in that Location's `StripeTaxLocation`.
- **StripeInvoice controller** — has Stripe preview a `StripeInvoice`, or
  make it a draft for the dashboard, and deletes it, with its draft, once it
  expires. For a real invoice (`purpose: Invoice`) it keeps a Stripe draft in
  step with the lines, finalizes it when `spec.finalize` is set, and reads
  its state from Stripe until it's paid or void.
- **Webhook server** — receives Stripe `setup_intent.*` and `invoice.sent`
  events on `POST /webhooks/stripe`. Signature-verified via the per-class
  webhook secret stored in the `Secret` referenced by `StripeProviderConfig`.
  `invoice.sent` records an `InvoiceSent` Event on the billing account's
  activity timeline each time Stripe emails an invoice. `invoice.finalized`,
  `invoice.paid`, `invoice.payment_failed`, `invoice.payment_succeeded`,
  `invoice.voided`, `invoice.marked_uncollectible`, `invoice.deleted` and
  `invoice.updated` have a real invoice's `StripeInvoice` read again, and
  the invoices of the customer it belongs to. So do
  `credit_note.created`, `credit_note.updated`, `credit_note.voided`,
  `charge.refunded`, `charge.refund.updated`, `refund.created`,
  `refund.updated`, `refund.failed`, `charge.dispute.created`,
  `charge.dispute.updated`, `charge.dispute.closed`,
  `charge.dispute.funds_withdrawn` and `charge.dispute.funds_reinstated`,
  for the invoice the credit note, refund or dispute belongs to.
  `customer.updated` has the `StripeCustomer`'s balance read again. The
  endpoint has to be subscribed to each of them in Stripe.
- **StripeCustomer balance controller** — publishes each Stripe customer's
  balance and the changes to it on `StripeCustomer.status`, for the account
  ledger.
- **Stripe-made invoice controller** — keeps an `Invoice` in step with each
  of an account's Stripe invoices billing didn't build: those staff create
  in Stripe, and, with `--keep-openmeter-invoices`, those OpenMeter issued.
  Its status, amounts, due date, number and link follow Stripe, a new one
  in Stripe gets an `Invoice`, and changes go on the activity timeline. Billing's own invoices are left to
  the billing invoice controller. It reads each customer's invoices every
  ten minutes, and at once when an `invoice.*` event arrives. See
  [`docs/architecture/invoicing.md`](docs/architecture/invoicing.md#invoices-made-in-stripe).

## Develop

```
task install-tools
task generate
task manifests
task build
task test
task lint
```
