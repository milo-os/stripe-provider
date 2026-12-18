<!-- omit from toc -->
# Invoicing Architecture

- [Summary](#summary)
- [Where Each Piece Lives](#where-each-piece-lives)
  - [Why stripe-provider writes the invoices](#why-stripe-provider-writes-the-invoices)
- [Resources](#resources)
  - [StripeProduct](#stripeproduct)
  - [StripeTaxLocation](#stripetaxlocation)
  - [StripeInvoice](#stripeinvoice)
- [Controllers](#controllers)
  - [Product controller](#product-controller)
  - [Invoice controller](#invoice-controller)
  - [Invoice numbers](#invoice-numbers)
  - [Billing's invoices](#billings-invoices)
  - [Invoices made in Stripe](#invoices-made-in-stripe)
  - [Preview controller](#preview-controller)
  - [Webhooks](#webhooks)
- [The Invoice Lifecycle](#the-invoice-lifecycle)
- [Writing Lines](#writing-lines)
  - [Products and prices](#products-and-prices)
  - [Service periods](#service-periods)
  - [Tax](#tax)
  - [Discounts](#discounts)
  - [Credits](#credits)
  - [Notes and metadata](#notes-and-metadata)
  - [Checking amounts](#checking-amounts)
- [Previews](#previews)
- [Idempotency and Failure](#idempotency-and-failure)
- [What Other Repos Do](#what-other-repos-do)
  - [billing](#billing)
  - [openmeter-provider](#openmeter-provider)
  - [staff-portal](#staff-portal)
- [Implementation Phases](#implementation-phases)
- [Observability](#observability)
- [Open Questions](#open-questions)
- [References](#references)

## Summary

This is how stripe-provider implements the
[Writing Our Own Stripe Invoices][enhancement] enhancement. OpenMeter keeps
rating usage, scheduling fees and assembling one invoice per billing period.
Instead of OpenMeter's Stripe app sending that invoice to Stripe, we write
it, line by line, with a Stripe Product (SKU and tax code), a quantity, a unit
price, a service period, tax settings, a staff note and our metadata.

stripe-provider gains three resources:

- **`StripeProduct`**: one per SKU, keeping a Stripe Product in step with
  the catalog.
- **`StripeTaxLocation`**: the address charges at one Location are taxed at.
- **`StripeInvoice`**: an invoice to write to Stripe, as lines. The same
  resource previews an invoice without creating one, or creates a preview
  draft for staff to open in the Stripe dashboard.

openmeter-provider turns OpenMeter's draft invoices into `StripeInvoice`s
and reports Stripe's results back to OpenMeter. stripe-provider never calls
OpenMeter.

Billing is taking over building invoices from OpenMeter (billing's
[billing-built invoices][billing-built] enhancement). An invoice billing
builds is a billing `Invoice` with `spec.lines`, and stripe-provider writes
it through a `StripeInvoice` of its own. See [Billing's
invoices](#billings-invoices).

## Where Each Piece Lives

| Piece | Repo | Today | With this design |
|---|---|---|---|
| Stripe customer, address, tax IDs, payment terms | stripe-provider | `StripeCustomer`, BillingAccount controller | Unchanged |
| Stripe Products | stripe-provider | None | `StripeProduct`, from `ServicePricing`s |
| Writing Stripe invoices and lines | stripe-provider | OpenMeter's Stripe app | `StripeInvoice` |
| Previews, from Stripe, with tax | stripe-provider | Our own arithmetic, in openmeter-provider | `StripeInvoice` with `purpose: Preview` or `PreviewDraft` |
| Invoice payment events | stripe-provider | OpenMeter's Stripe app, and polling in openmeter-provider | Webhooks, onto `StripeInvoice` status |
| Rating, fee schedules, invoice assembly | OpenMeter | OpenMeter | Unchanged |
| Turning OpenMeter invoices into lines | openmeter-provider | OpenMeter's Stripe app | OpenMeter's Custom Invoicing app, and `StripeInvoice` |
| `Invoice` projection for the portals | openmeter-provider | Reads OpenMeter and Stripe | Unchanged |
| `Invoice`s for invoices made in Stripe, and OpenMeter's issued ones | stripe-provider | openmeter-provider | Read from Stripe; see [Invoices made in Stripe](#invoices-made-in-stripe) |
| Tax codes, SKUs, charges staff add | billing | SKU only | `ServicePricing` tax settings, and a charge resource |

### Why stripe-provider writes the invoices

The enhancement sketched openmeter-provider writing to Stripe. This design
moves the writing here instead:

- **Every Stripe write in one place.** stripe-provider already owns the
  Stripe customer, its address, tax IDs and payment terms. Invoices,
  Products, coupons and previews belong with them, behind the same key,
  client, rate limits and webhook endpoint.
- **Each provider talks to one vendor.** openmeter-provider maps OpenMeter's
  invoices to lines. It doesn't need to know how Stripe wants them written.
  If we move off OpenMeter for any part of billing, the Stripe side is
  unchanged.
- **There's a precedent.** openmeter-provider already reads stripe-provider's
  `StripeCustomer` (`internal/controller/stripe_customer.go`). It would write
  `StripeInvoice`s and read their status the same way.
- **Previews and real invoices share one writer.** Both build Stripe lines
  from the same spec, so a preview can't drift from what's billed.

The cost is one more hop: openmeter-provider waits for `StripeInvoice`
status before it tells OpenMeter a draft is synced. OpenMeter holds the
draft until then, so nothing is lost.

## Resources

All are in `stripe.billing.miloapis.com/v1alpha1`, next to `StripeCustomer`.

### StripeProduct

One per SKU, in the namespace of its `ServicePricing`s (`milo-system`).
Named from the SKU, lower-cased, with a short hash of the exact SKU so case
and punctuation never collide (`sku-dc-cab-01-3f9a2c`). A list
`ServicePricing` without a SKU gets one of its own, named `pricing-<name>`,
which customer pricings based on it share.

```yaml
apiVersion: stripe.billing.miloapis.com/v1alpha1
kind: StripeProduct
metadata:
  name: sku-dc-cab-01-3f9a2c
  namespace: milo-system
spec:
  sku: DC-CAB-01              # exact SKU; or pricingRef for a pricing without one
status:
  productId: datum_3f9a...    # chosen by us, from the StripeProduct's name
  name: Structured cabling    # from the newest list pricing
  taxCode: txcd_20030000      # from the newest list pricing
  active: true                # false once no pricing stands for it
  pricings: [acme-cabling, cabling-v1, cabling-v2]
  conditions: [Ready, TaxCodeConflict]
```

The product controller creates these, and never deletes them: a Product
nothing sells any more is archived. Nobody else writes them. Other
controllers find a SKU's Product through `status.productId`.

The Product's ID is ours: `datum_` and a hash of the StripeProduct's
namespace and name. A create retried after a lost response finds the ID
taken and updates that Product instead of making another, so no search of
Stripe is needed.

A `ServicePricing` with `tax.location: Facility` gets one StripeProduct for
each Location it's sold at, with `spec.location` set
(`sku-colo-rack-7b01de-at-us-east-1`). Its Stripe Product names the
Location's tax location, so its lines are taxed at the facility's address.
It's kept apart from the SKU's own Product, which is taxed at the customer's
address.

### StripeTaxLocation

The address that charges at one Location are taxed at, when they're taxed
where the facility is. It has the Location's name, and is in the
`ServicePricing`s' namespace.

```yaml
apiVersion: stripe.billing.miloapis.com/v1alpha1
kind: StripeTaxLocation
metadata:
  name: us-east-1             # the Milo Location
  namespace: milo-system
spec:
  address:
    line1: 1 Example St
    city: Springfield
    state: VA
    postalCode: "22150"
    country: US
status:
  taxLocationId: taxloc_...
  address: {...}              # the one taxLocationId was made from
  conditions: [Ready]
```

Operators write it, with the platform's configuration. The address is
internal: it goes to Stripe to work out tax and nowhere else. Customers see
the Location's city in the line's name, never the address.

Stripe can't change or delete a tax location. A new address makes another
one, and the Location's Products move to it. Invoices already finalized
keep the tax they had.

### StripeInvoice

One per invoice to write, in the billing account's namespace, next to its
`StripeCustomer`. The creator owns it. For an OpenMeter invoice that's
openmeter-provider, and the name is derived from OpenMeter's invoice ID.

```yaml
apiVersion: stripe.billing.miloapis.com/v1alpha1
kind: StripeInvoice
metadata:
  name: om-01jd...            # from OpenMeter's invoice ID
  namespace: <account namespace>
spec:
  billingAccountRef: {name: acme}
  purpose: Invoice            # Invoice | Preview | PreviewDraft
  currency: USD
  source:                     # where the invoice came from: om_invoice_id metadata
    system: OpenMeter
    invoiceId: 01JD...
  lines:
    - key: 01JD...LINE        # stable; OpenMeter's line ID for its invoices
      description: Structured cabling
      servicePricingRef: {name: cabling-v2}  # its StripeProduct is the line's Product
      quantity: "4"           # decimal string
      unitAmount: "300.00"    # decimal string, before discounts
      amount: "1200.00"       # what the source charged, before discounts
      period: {start: 2026-12-15T00:00:00Z, end: 2027-01-14T23:59:59Z}
      tax:
        code: txcd_...        # optional; the Product's when empty
        taxable: true
      discountPercent: "10"   # optional; or discountAmount: "12.50", not both
      note: Install delayed a week at the customer's request
      metadata:               # ours, copied onto the Stripe line
        servicePricing: cabling-v2
        listUnitAmount: "350.00"
        billingEntitlement: acme
  daysUntilDue: 14            # optional; due date on payment terms, in place of net days
  memo: Year 1 of 3           # optional, up to 500 characters; printed in the invoice's memo
  finalize: false             # set true when the source issues the invoice
status:
  invoiceId: in_...
  number: ""                  # set at finalization
  state: Draft                # Draft | Open | Paid | Void | Uncollectible | Deleted
  lines:
    - key: 01JD...LINE
      invoiceItemId: ii_...
      amount: "1200.00"
      discount: "120.00"
      tax: "86.40"
      taxCode: txcd_...       # the code the line was written with; empty for the account's default
  subtotal: "1200.00"
  discount: "120.00"
  tax: "86.40"
  taxes:                      # tax, split by what Stripe Tax charged
    - name: Sales Tax
      jurisdiction: California
      country: US
      state: CA
      rate: "8"               # percent
      taxableAmount: "1080.00"
      amount: "86.40"
      taxabilityReason: standard_rated  # Stripe's own word
  total: "1166.40"
  hostedInvoiceUrl: ""        # set at finalization
  finalizedAt: null
  dueDate: null               # for an invoice that's sent
  paidAt: null
  voidedAt: null
  markedUncollectibleAt: null
  amountPaid: "0.00"
  amountRemaining: "0.00"
  paymentAttempts: 1          # how many times Stripe has tried to charge it
  nextPaymentAttempt: null    # when it tries again
  payments:                   # one per Stripe invoice payment, oldest first
    - id: inpay_...
      status: Succeeded       # Succeeded | Failed | Pending | Canceled
      amount: "1166.40"
      time: 2027-01-02T00:00:00Z
      method:
        type: Card            # Card | BankAccount | BankTransfer | OutOfBand | Other
        brand: visa
        last4: "4242"
        stripePaymentMethodId: pm_...
      actionRequired: false   # a Pending card payment to be authenticated
      reference: ""           # a bank transfer's or an out-of-band payment's
  creditNotes:                # credit notes against the invoice, oldest first
    - id: cn_...
      number: 1042-0003-CN-01
      status: Issued          # Issued | Void
      amount: "200.00"        # tax included
      issuedAt: 2027-01-10T00:00:00Z
      reason: ProductUnsatisfactory
      memo: Cabling finished a week late
  refunds:                    # refunds of its payments, oldest first
    - id: re_...
      status: Succeeded       # Succeeded | Pending | Failed | Canceled
      amount: "200.00"
      time: 2027-01-10T00:00:00Z
      paymentId: inpay_...    # in payments
      creditNoteId: cn_...    # in creditNotes; unset for a refund without one
      reason: ProductUnsatisfactory
  disputes:                   # disputes of its payments, oldest first
    - id: dp_...
      status: Lost            # Inquiry | Open | Won | Lost
      amount: "966.40"
      openedAt: 2027-02-01T00:00:00Z
      closedAt: 2027-03-03T00:00:00Z
      paymentId: inpay_...
      reason: product_not_received  # Stripe's own word
  creditsApplied: "100.00"    # account credit it used; set once settled
  credits:                    # what it used of each in spec.credits
    - name: support-goodwill
      amount: "100.00"
  linesHash: 3f9a...          # the spec lines last written
  dashboardUrl: https://dashboard.stripe.com/invoices/in_...
  conditions: [Synced, Finalized, AmountsMatch, PaymentFailed]
  observedGeneration: 3
```

All three purposes are built. A preview's whole spec is immutable, so a new
preview is a new `StripeInvoice`. An `Invoice`'s lines can change until
`finalize` is set.

Rules, enforced by CEL:

- `purpose` and `billingAccountRef` are immutable.
- A line's period can't end before it starts, and a line that isn't taxable
  can't have a tax code.
- Once `finalize` is true, the spec is immutable: Stripe won't change a
  finalized invoice.
- `finalize` is only allowed for `purpose: Invoice`.
- Up to 250 lines, Stripe's limit per invoice.

#### Payments, credits, taxes and tax codes in status

openmeter-provider projects these into billing's `Invoice`, for the staff
portal's ledger and invoice detail (billing's
[Invoice Detail and the Account Ledger](https://github.com/milo-os/billing/blob/main/docs/enhancements/invoice-detail-and-ledger.md)).
The customer's balance is on its `StripeCustomer`: see
[Customer balance](#customer-balance).

`status.payments` has one entry per Stripe invoice payment that's been
tried, at most the newest 50, oldest first. Only an `Invoice` that's been
finalized has any.

Stripe makes an invoice its payment the moment it's finalized, open, before
anyone has tried to pay. An invoice sent for payment has one, with the
customer's default card on its PaymentIntent, though nothing will be
charged. So an open payment is listed only once it's been tried or is under
way, and an invoice waiting to be paid has none. It appears when it's
attempted: Stripe's events have the invoice read again.

| Field | From Stripe |
|---|---|
| `id` | The invoice payment's ID (`inpay_...`). It keys the list. |
| `status` | `paid` is `Succeeded` and `canceled` is `Canceled`. An `open` payment is `Failed` when its PaymentIntent is back to `requires_payment_method` after a failed attempt. It's `Pending` when the PaymentIntent is `processing`, is waiting on the customer (`requires_action`: to authenticate, or to send a bank transfer), or has a charge. Any other `open` payment was never attempted, and is left out: a PaymentIntent in `requires_payment_method` or `requires_confirmation` with no charge and no error, or a payment with neither a PaymentIntent nor a payment record. |
| `amount` | `amount_paid` for a `Succeeded` payment, else `amount_requested`. |
| `time` | When it reached its status: `paid_at`, `canceled_at`, or the failed charge's time. The payment's `created` when Stripe has nothing better. |
| `method` | `Card` or `BankAccount` (a US bank account) with brand, last four and bank name, from the charge's payment method details. `BankTransfer` is a payment from the customer's cash balance, which a bank transfer they sent funds. `OutOfBand` is a payment record: one made outside Stripe and recorded on the invoice. Anything else is `Other`. Unset when Stripe doesn't say. |
| `failureReason` | On a `Failed` payment: `Declined`, `InsufficientFunds`, `ExpiredCard`, `AuthenticationRequired` or `ProcessingError`, by the mapping payment method setup uses. Stripe's codes aren't kept. |
| `reference` | What the payer quoted, to match the payment to a bank statement. For a `BankTransfer`, the reference on the bank transfer that funded it, when that transfer is the only money that could have. For an `OutOfBand` payment, the payment record's reference (`processor_details.custom.payment_reference`), else its description. Unset otherwise. |

Stripe doesn't tie a payment made from the cash balance to a transfer: the
balance is a pot of money per currency. Its transactions say when a
transfer came in, with its reference, and when money was applied to a
payment. References are matched within a currency, by the currency Stripe
gives each transaction: a transfer in one currency never funds a payment
in another, however the two are interleaved.

A payment takes a transfer's reference only when the transfer is the only
money that could have paid it. Within the payment's currency:

- the transfer is the last thing that happened to the balance before money
  was applied to the payment, other than money applied to other payments;
- the balance was at zero when the transfer came in, by the transaction's
  `ending_balance` less its `net_amount`;
- the transfer covers everything applied from the balance before the next
  transfer;
- no transfer was reversed since; and
- the funding is a bank transfer.

Otherwise the payment has no reference, rather than a guessed one. Stripe
spends a currency's balance as one sum, so a transfer onto money already
there can't be told apart from it: a customer with USD 100 on the balance
who sends another USD 100 and then pays USD 50 gets no reference, though
the transfer alone would have been enough. The same goes for whatever an
overpayment leaves behind, until it's used up. It also covers two
transfers that paid one invoice between them, money returned to the
balance from another payment or a refund, a transaction Stripe gives no
currency for, and a transfer more than 300 transactions back. One transfer
onto an empty balance that paid several invoices in full gives each its
reference.

Reading the transactions is one call more, made only for an invoice with a
payment from the cash balance.

Stripe retries a failed charge on the same PaymentIntent, so the same
invoice payment. A charge that fails and later succeeds is one entry that
goes from `Failed` to `Succeeded`, not two. Two entries mean two payments:
a part payment, or one made another way after the first failed.

`status.taxes` has one entry per tax Stripe Tax reports on the invoice
(`total_taxes`), at most 50, for previews too. `name`, `jurisdiction`,
`country`, `state` and `rate` are the tax rate's. `rate` is the percentage
Stripe applied, so `"0"` on a tax that wasn't charged, whatever the
jurisdiction's own rate is. `taxabilityReason` is Stripe's word for why the
amount is what it is, such as `standard_rated`, `reverse_charge`,
`not_collecting` or `customer_exempt`: an invoice with no tax still lists
the tax that wasn't charged and the reason. The consumer maps it to its own
reasons.

`status.lines[].taxCode` is the tax code the line was written with: its
own, else its Product's, and empty when neither has one, so the account's
default applied. Stripe doesn't return a line's tax code, so it's recorded
when the lines are written, and kept from then on: a finalized invoice
keeps the codes of its last write, even after its Product's code changes.
An invoice finalized before this was recorded has none.

`status.creditNotes` has one entry per Stripe credit note against the
invoice, voided ones included, at most the newest 50, oldest first.

| Field | From Stripe |
|---|---|
| `id`, `number` | The credit note's ID and number. |
| `status` | `issued` is `Issued`, `void` is `Void`. |
| `amount` | Its `total`, tax included. |
| `issuedAt`, `voidedAt` | `created` and `voided_at`. |
| `reason` | `duplicate`, `fraudulent`, `order_change` and `product_unsatisfactory` map to `Duplicate`, `Fraudulent`, `OrderChange` and `ProductUnsatisfactory`. No reason is `Other`. |
| `memo` | Its memo. |

A credit note on an open invoice lowers what's due. On a paid one Stripe
refunds the customer, credits their balance, or records that it was
settled outside Stripe. The refund is in `refunds`, the balance credit is
a `credit_note` transaction on the customer's balance, and the amount
settled outside Stripe is reported as a refund too.

`status.refunds` has the refunds of the invoice's payments, at most the
newest 50, oldest first, each at the amount that is this invoice's.

Stripe keeps a refund, and a dispute, against the charge, not the invoice,
and one charge can pay several invoices: a PaymentIntent attached to more
than one, each taking a share. So a refund or dispute is reported on an
invoice only as far as it's known to be that invoice's:

- A refund one of the invoice's credit notes lists is reported at the
  amount the credit note gives it (`refunds[].amount_refunded`), added up
  when more than one of the invoice's credit notes lists it. A refund can
  be split between credit notes on different invoices, and each invoice
  then reports its own part.
- Any other refund, and every dispute, is reported, in full, only when the
  charge paid this invoice and nothing else: the invoice payment's
  `amount_paid` is all the PaymentIntent received (`amount_received`), or
  all the charge captured when there's no PaymentIntent.
- On a charge that paid more than this invoice, a refund no credit note
  lists and a dispute are left out. Stripe doesn't say which invoice they
  belong to, and listing them on each would count them once per invoice.
  They're on the charge in Stripe, and on no `StripeInvoice`.

The two invoices' statuses therefore never add up to more than the charge
was refunded or disputed for. They can add up to less.

| Field | From Stripe |
|---|---|
| `id` | The refund's ID. |
| `status` | `succeeded`, `failed` and `canceled` as they are. `pending` and `requires_action` are `Pending`. |
| `amount` | This invoice's part of it: what its credit notes give it, else the refund's whole amount on a charge that paid this invoice alone. |
| `time` | `created`. Stripe keeps no time for when a refund succeeded or failed. |
| `paymentId` | The entry in `payments` whose charge was refunded. |
| `creditNoteId` | The credit note whose `refunds` lists it. Unset for a refund made without one, which leaves the invoice as charged. |
| `reason` | The refund's own (`duplicate`, `fraudulent`, `requested_by_customer`), else its credit note's, else `Other`. |

Two kinds of entry aren't Stripe refunds:

- A credit note's `out_of_band_amount`, money returned outside Stripe, is
  a `Succeeded` refund with the ID `<credit note id>-out-of-band`, that
  `creditNoteId`, the credit note's time and reason, and no `paymentId`.
- A refund recorded against a payment record (the credit note's
  `payment_record_refund`) is a `Succeeded` refund with the payment
  record's payment as its `paymentId`.

`status.disputes` has the disputes on the charges of the invoice's
payments, at most the newest 20, oldest first. A dispute is listed only
when its charge paid this invoice and nothing else, as above: Stripe
disputes a charge, and nothing says how much of a shared one is each
invoice's.

| Field | From Stripe |
|---|---|
| `id` | The dispute's ID. |
| `status` | `warning_needs_response`, `warning_under_review` and `warning_closed` are `Inquiry`: the bank is asking, and no money has moved. `needs_response` and `under_review` are `Open`. `won` is `Won` and `lost` is `Lost`. `prevented` is a closed `Inquiry`: Stripe settled it with a refund, which shows as one. Anything else, such as an appeal, is `Open`. |
| `amount` | Its amount. |
| `openedAt` | `created`. |
| `closedAt` | When it was won or lost, or the inquiry closed. Stripe keeps no such time. For a dispute that's won it's the time of the balance transaction that returned the funds. For any other it's when the controller first read it closed, which `charge.dispute.closed` makes moments after; that time is kept from then on. A dispute closed before this was built gets the time it's first read. |
| `paymentId` | The entry in `payments` whose charge is disputed. |
| `reason` | Stripe's own, such as `fraudulent` or `product_not_received`. |

#### Customer balance

`StripeCustomer.status.balance` is the Stripe customer's balance, which
Stripe carries onto their next invoice, as a signed decimal string. It's
signed as Stripe signs it: positive for what the customer owes, negative
for credit. It's unset until it's first read, so `"0.00"` is a balance
known to be zero.

`StripeCustomer.status.balanceTransactions` are the changes Stripe made to
it, the newest 100, oldest first: `id`, `type` (Stripe's own word, such as
`adjustment`, `applied_to_invoice`, `credit_note`, `invoice_overpaid` or
`invoice_too_small`), `amount` (signed the same way), `time`,
`description`, `invoice`, the Stripe invoice it belongs to, and `creditNote`,
the credit note it came from. The consumer
decides which are entries in a ledger and which an invoice already counts.
`accountCredit` marks the changes this provider made to put
[account credit](#account-credit) on the balance for an invoice, or take it
back: Stripe calls them `adjustment`, as it does a change staff made, but the
invoice's `creditsApplied` already counts them.

A small reconciler of its own reads them: when the customer's ID is first
published, when Stripe's `customer.updated` event carries a balance that
isn't the one in status, and every six hours. Each read is two Stripe
calls, the customer and one page of its balance transactions. It writes
only these two fields, as a merge patch, so it never undoes what the
BillingAccount controller writes to the rest of the status.

Customer details come from the account's `StripeCustomer`. Collection method
and days until due come from the `BillingAccount`'s payment arrangement, as
the BillingAccount controller already reads it for the PO number and
agreement reference. They're not repeated on the spec.

The one exception is `spec.daysUntilDue` (1 to 365). An invoice that needs
its own due date, such as one for a staff charge invoiced now with its own
terms, sets it, and for an account on payment terms the sent invoice is due
that many days later instead of the arrangement's net days. It's ignored for
an account that isn't on payment terms: that invoice is charged to the
payment method, and has no due date.

`spec.memo` (up to 500 characters, Stripe's limit) is printed in the
invoice's memo, Stripe's `description`. openmeter-provider fills it from
the invoice memo of the account's contract (see billing's `docs/enhancements/invoice-memos.md`). A preview
draft keeps its own memo, saying it's a preview.

## Controllers

### Product controller

Two reconcilers:

1. **ServicePricing → StripeProduct.** Each `ServicePricing` gets the
   `StripeProduct` that stands for it, created if it's missing.
2. **StripeProduct → Stripe.** For each `StripeProduct`, it reads the
   pricings it stands for and creates or updates the Stripe Product: name,
   `tax_code`, `active` and metadata (`datum_sku`, `datum_stripe_product`,
   `datum_managed_by`). Only fields that differ are sent. A
   `ServicePricing` event requeues its `StripeProduct`. One with a
   `spec.location` also sends `tax_details.performance_location`. Until the
   Location has a `StripeTaxLocation` that Stripe has, it isn't `Ready`
   (`WaitingForTaxLocation`), and the Product isn't made or changed.

A third, **StripeTaxLocation → Stripe**, creates the Stripe tax location for
each address, and requeues the `StripeProduct`s at that Location.

It sets `TaxCodeConflict` when list pricings with one SKU are taxed
differently. The newest one still decides: pricings are immutable, so a SKU
priced before tax codes existed would otherwise never get one. The
condition names the others, for finance to check.

The rules from the enhancement:

- One Product per SKU, not per price. Customer pricings (`basedOn`) never
  add a Product.
- The Product's name, description and tax code come from the newest list
  pricing with the SKU. A pricing without a description clears the
  Product's. A pricing's `notes` never reach Stripe.
- No Stripe Prices. Lines pass their unit price inline.
- A Product is archived (`active: false`) once no pricing uses its SKU, and
  reactivated if one does again. Stripe won't delete an invoiced Product.
  An archived Product keeps its last name, description and tax code.
- A pricing that isn't taxable makes its Product Stripe's nontaxable
  `txcd_00000000`. One with no tax leaves the Product without a code, so the
  account's default applies.

Products are created when a pricing is applied, so previews can use them
before anything is billed.

### Invoice controller

Reconciles `StripeInvoice`s with `purpose: Invoice`. On each pass:

1. **Wait for dependencies.** The account's `StripeCustomer` is `Ready`, and
   every line's SKU has a `Ready` `StripeProduct`. Otherwise it sets
   `Synced=False` with the reason and requeues.
2. **Create the invoice** if `status.invoiceId` is empty:
   - `customer` from the `StripeCustomer`;
   - `auto_advance: false`, so Stripe never finalizes it on its own;
   - `pending_invoice_items_behavior: exclude`, so no stray items join it;
   - `collection_method` and `days_until_due` from the payment arrangement,
     with `spec.daysUntilDue` in place of its net days when set;
   - `automatic_tax.enabled: true`;
   - `description` from `spec.memo`, when set;
   - metadata: `om_invoice_id` (for OpenMeter's invoices), `datum_stripe_invoice`
     (namespace/name), `datum_purpose`, and `datum_memo: "true"` when it
     writes a memo.
   - It records `status.invoiceId` before anything else.
3. **Sync the lines.** Each invoice item carries its line's key
   (`datum_line_key`) and a hash of everything it's written from
   (`datum_line_hash`). An item whose line is gone, or whose hash no longer
   matches, is deleted; a line with no current item is created. Writing a
   changed line again, rather than updating its item, keeps one code path
   for every field. See [Writing Lines](#writing-lines). Every item is created
   with `invoice` set to this invoice. The draft's collection method and
   days until due follow the payment arrangement and `spec.daysUntilDue` if
   they changed, and so does its memo. A memo removed from the spec is
   cleared only when `datum_memo` says we wrote it, so a default memo Stripe
   fills in from its invoice settings is kept. Any change to the spec, not
   just its lines, writes the draft again, so a new due date or memo reaches
   Stripe before it's finalized.
4. **Read back** amounts, discounts and tax per line, totals, and the tax
   broken down by what Stripe charged, into status, with the tax code each
   line was written with.
5. **Check amounts.** See [Checking amounts](#checking-amounts). `Synced`
   becomes True only when they match.
6. **Finalize** when `spec.finalize` is true. The draft is updated with
   `automatic_tax.enabled` first, so Stripe works its tax out again from the
   customer as it is now. Steps 3 to 5 run once more
   first, even if the spec hasn't changed, so an item someone added to or
   removed from the draft in the Stripe dashboard is put right rather than
   billed; an item without a current `datum_line_key` is deleted. If
   `Synced` is True after that, check the customer's invoice prefix (see
   [Invoice numbers](#invoice-numbers)), finalize
   the invoice with `auto_advance: true`, then record `number`,
   `hostedInvoiceUrl` and `Finalized=True`. Stripe then charges the default
   payment method or sends the invoice, by its collection method.
7. **Read its state** from Stripe on every pass, and every six hours until
   it's paid or void with no refund or dispute undecided: state, number, amounts, taxes, due, paid, voided and
   uncollectible dates, its payments, how many times Stripe has tried to
   charge it and when it tries next, and `PaymentFailed` while those
   attempts are failing. A draft someone deleted in Stripe
   becomes `state: Deleted` and isn't written again.

   Reading a draft is one Stripe call, the invoice with its tax rates
   expanded. Reading a finalized invoice is three:

   - the invoice;
   - its invoice payments, each with its PaymentIntent, last charge and
     payment method, or its payment record, expanded, so no payment needs
     a call of its own;
   - its credit notes, each with its refunds expanded.

   Only an invoice something has happened to costs more: one call for the
   refunds of each charge Stripe marks as refunded, one for the disputes
   of each charge it marks as disputed, and one for the customer's cash
   balance transactions when a payment was made from them. A charge that
   paid more than this invoice isn't read for either: nothing on it could
   be reported. An invoice
   with more than ten lines also has its lines listed.

A `StripeInvoice` deleted before finalization deletes its Stripe draft
(finalizer). One deleted after finalization leaves the Stripe invoice alone:
finalized invoices are voided by staff, never deleted.

### Invoice numbers

With `spec.invoiceNumbers.firstCustomerNumber` set on the
`StripeProviderConfig`, invoice numbers are all digits, like `1042-0003`:
the account's customer number, then Stripe's count of its invoices. Before
each finalize, the invoice controller:

1. Hands the account a customer number if its `StripeCustomer` has none.
   The counter is `StripeProviderConfig.status.lastCustomerNumber`, moved
   with an update that fails on a conflicting write before the number is
   recorded on `StripeCustomer.status.customerNumber`. After a restart, the
   counter is first raised to the highest number any `StripeCustomer`
   holds.
2. Reads the Stripe customer's `invoice_prefix` and sets it to the number
   if it differs, then sets `InvoicePrefixSet=True` on the
   `StripeCustomer`. This puts right a crash between recording a number
   and setting it, and a prefix changed in the Stripe dashboard.
3. If Stripe refuses the number as taken: while `InvoicePrefixSet` isn't
   True, no invoice carries it, so the next number replaces it and a
   `CustomerNumberRefused` event says so. Once it's True, the finalize
   waits with `Finalized=False` (`NumberingFailed`) for staff to fix the
   prefix in Stripe.

Any failure here stops the finalize, so an invoice is never numbered with
a random prefix because numbering failed. Without `invoiceNumbers`, Stripe's
random prefixes are left alone. The design is billing's
[invoice numbers enhancement](https://github.com/milo-os/billing/blob/main/docs/enhancements/invoice-numbers.md).

### Billing's invoices

Billing creates an `Invoice` with `spec.lines` when it sends an invoice
draft. The billing invoice controller keeps one `StripeInvoice` per such
`Invoice`, named `billing-<invoice>` and owned by it, with purpose
`Invoice`, source `Billing` (the `Invoice`'s name, written to the Stripe
invoice's `milo_invoice` metadata, with `milo_billing_account`) and
`finalize: true`. The invoice controller above writes and finalizes it like
any other: the `Invoice`'s lines never change, so there's nothing to wait
for once Stripe's amounts match.

A separate invoice can have its own due date. The `Invoice`'s
`daysUntilDue` goes on the `StripeInvoice`, in place of the net days of the
account's payment terms.

Each `Invoice` line becomes one `StripeInvoice` line, keyed `line-001` on:

- its pricing, or the `StripeProviderConfig`'s `customChargePricing` for a
  line with none, such as one staff added. With neither, the `Invoice`
  waits with reason `LineWithoutPricing`;
- its quantity and unit price when they come to its amount, else its
  quantity at the unit price that does, else 1 × its amount;
- its billed period with the end included, or the invoice's period;
- its tax code, and its discount as `discountAmount`;
- a credit (a negative line) at its amount after its discount, undiscounted;
- metadata: `service_pricing`, `line_source`, and `service_key`, `rate` and
  `sku` when set.

A line with neither quantity nor amount is left off. An `Invoice` with more
than 250 lines, Stripe's limit, waits with reason `TooManyLines`, and one
with nothing to bill with `NothingToBill`.

What Stripe reports on the `StripeInvoice` is copied onto the `Invoice`'s
status as openmeter-provider projects its invoices: the phase (`Open`, then
`PastDue` once its due date passes; `Paid`; `Void`, which a written-off
invoice also shows, with its unpaid balance still due), total, amounts paid
and due, due date, paid date, number and hosted invoice link. `Ready` is
True once it's in Stripe, and otherwise carries the `StripeInvoice`'s
reason, such as `WaitingForProduct`.

Once it's finalized, its detail is copied too. Billing's
[account ledger](https://github.com/milo-os/billing/blob/main/docs/enhancements/invoice-detail-and-ledger.md)
is worked out from it:

| `Invoice.status` | From the `StripeInvoice` |
|---|---|
| `issuedAt` | `status.finalizedAt` |
| `voidedAt`, `voidReason` | `voidedAt` and `Voided`, or `markedUncollectibleAt` and `Uncollectible`. Only while the phase is `Void`. |
| `subtotal`, `discount`, `tax` | The same in status |
| `startingBalance` | `status.startingBalance`, or `status.balanceBeforeCredit` when the invoice was given account credit: that's in `creditsApplied`. Unset when zero. |
| `taxes` | `status.taxes`, with Stripe's `taxabilityReason` as one of billing's reasons. One billing doesn't have is `Unknown`. |
| `payments` | `status.payments`. A payment made with one of the account's `PaymentMethod`s names it. |
| `creditNotes`, `refunds`, `disputes` | The same in status |
| `lines` | `spec.lines`, in order, with Stripe's amounts. The amount is after the line's discount. `source` is the `Invoice` line's: `Fee` for a service, `Usage` or `Staff`; a credit has none. |

A value billing's schema would refuse is left off, so it can't stop the
phase and amounts being written.

What happens to these invoices goes on the organization's activity timeline,
as openmeter-provider does for the invoices it projects: `InvoiceIssued`,
`InvoicePaymentSucceeded`, `InvoicePaymentFailed`,
`InvoicePaymentActionRequired`, `InvoicePartiallyPaid`, `InvoicePastDue`,
`InvoiceVoided`, `InvoiceMarkedUncollectible` and `InvoiceDueDateChanged`,
recorded on the `Invoice`. The reasons and their detail are billing's (see
its [Billing Activity](https://github.com/milo-os/billing/blob/main/docs/enhancements/billing-activity.md)).
An entry for an invoice that used credit has how much, and what's left to pay.
Each change of status is recorded once its write succeeds. A failed attempt
to charge the invoice doesn't change its status, so the number of attempts
covered is kept in the `StripeInvoice`'s
`stripe.billing.miloapis.com/payment-attempts-reported` annotation.

### Account credit

An `Invoice` may name the account's credits it can use (`spec.credits`, see
billing's [Credits](https://github.com/milo-os/billing/blob/main/docs/enhancements/credits/README.md)).
They go on the `StripeInvoice`, limited to the lines of their services, and
come off after tax through the customer's balance: Stripe takes the balance
off the customer's next invoice as it's finalized, and can't be told which.
So as an invoice is finalized, the invoice controller:

1. has Stripe work the draft's tax out again, and works out what it uses with
   billing's `pkg/credits`. A balance staff gave the customer in Stripe comes
   off first, and an amount they owe from an earlier invoice isn't paid with
   credit;
2. records that in `status.credits`, with the customer's balance before it
   (`status.balanceBeforeCredit`);
3. gives the customer's balance that much. The change names the
   `StripeInvoice` in its `datum_credit_for` metadata, so trying again finds
   it rather than giving it twice. If this fails the invoice isn't
   finalized;
4. finalizes the invoice, takes back anything it didn't use, and sets
   `status.creditsApplied`. Billing sends the account's next invoice only
   then.

When an invoice is voided, Stripe returns the credit to the customer's
balance, and the controller takes it back from there: it's the account's to
use again in billing. The same goes for an invoice deleted before it was
finalized. One written off as uncollectible keeps its credit.

Another invoice finalized for the customer in the moment between steps 3 and 4
would take the credit. What's reported is what this one used.

Neither openmeter-provider nor the [Stripe-made invoice
controller](#invoices-made-in-stripe) takes these Stripe invoices for
invoices made in Stripe: both skip the Stripe invoice of every
`StripeInvoice` whose source is `Billing`.

### Invoices made in Stripe

Some of an account's Stripe invoices weren't built by billing: invoices
staff create in Stripe by hand (a one-off charge, or the replacement for an
invoice voided there), and invoices OpenMeter issued before billing built
them all. The Stripe-made invoice controller keeps an `Invoice` in step with
each, so they show in the portals, in Patch and in `datumctl billing
invoices`, and count towards the account's standing. openmeter-provider did
this until it stopped invoicing; this is the same behaviour, with the same
names and annotations, so the `Invoice`s it made carry on being updated
rather than made again.

It reconciles each `StripeCustomer` and lists its Stripe customer's
invoices: when the customer's ID is first published, when the webhook
stamps the `stripe.billing.miloapis.com/invoices-refresh` annotation (any
`invoice.*` event the webhook handles for the customer, other than a
preview draft's), and every ten minutes. A `StripeCustomer` the account
doesn't control, or one whose account is being deleted, is left alone.

Which `Invoice`, if any, a Stripe invoice has:

| Stripe invoice | `Invoice` |
|---|---|
| Written for an invoice billing built: the `status.invoiceId` of a `StripeInvoice` whose source is `Billing` | Billing's own. Left to the [billing invoice controller](#billings-invoices). |
| Named by an `Invoice` openmeter-provider made for one of OpenMeter's invoices (`openmeter.miloapis.com/invoiceId`, with the Stripe invoice's ID in `openmeter.miloapis.com/stripeInvoiceId`) | That one, kept in step with `--keep-openmeter-invoices`, and otherwise left to openmeter-provider |
| Carries `om_invoice_id` of an OpenMeter invoice no such `Invoice` names a Stripe invoice for yet | None: OpenMeter is still issuing it |
| A draft | None until it's finalized |
| Anything else | One made in Stripe |

A revision staff make of OpenMeter's or billing's invoice is another Stripe
invoice, with the original's metadata copied, so it gets its own `Invoice`.
While the `StripeInvoice`s can't be listed, no new `Invoice` is made, since
it might be billing's; the ones already made are still kept.

An invoice made in Stripe gets an `Invoice` named
`<account>-<YYYY>-<MM>-<hash>`: the month its period starts (its creation,
for one without a period) and the first ten hex characters of the SHA-256
of its Stripe ID. It's owned by the `BillingAccount`, not as controller, so
the account can be deleted while it has invoices. Its period is Stripe's,
with the end made inclusive. Its status is Stripe's:

| `Invoice.status` | From the Stripe invoice |
|---|---|
| `phase` | `open` is `Open`, or `PastDue` once its due date has passed; `paid` is `Paid`; `void` and `uncollectible` are `Void` |
| `total`, `currencyCode` | Its total and currency |
| `amountPaid`, `amountDue` | `amount_paid`, and `amount_remaining`: `0` for a paid or void invoice, the unpaid balance for one written off |
| `dueDate`, `paidAt`, `number` | The same in Stripe |
| `documentUri` | The hosted invoice page, read again every week: Stripe only promises a link works for ten days |

`Ready` is True with the phase as its reason, or False with
`CurrencyMismatch` when the invoice isn't in the account's currency, or
`NotFoundInStripe` (phase left as it was) once the Stripe invoice is no
longer listed for the customer.

With `--keep-openmeter-invoices`, for an `Invoice` OpenMeter's invoice has, the phase, amounts paid and due,
due date (unless void), number and link come from its Stripe invoice the
same way. Its total and currency stay OpenMeter's, its paid date is kept
once set, and `Ready` is rewritten only when its reason isn't already the
phase.

The Stripe invoice's ID and number go in the `openmeter.miloapis.com/stripeInvoiceId`
and `openmeter.miloapis.com/stripeInvoiceNumber` annotations, and when the
link was read in `openmeter.miloapis.com/documentUriFetchedAt`. Each Stripe
invoice that has one of these `Invoice`s gets its name and account in its
`milo_invoice` and `milo_billing_account` metadata.

What happens to them goes on the organization's activity timeline, as for
[billing's invoices](#billings-invoices): `InvoiceIssued`,
`InvoicePaymentSucceeded`, `InvoicePaymentFailed`,
`InvoicePaymentActionRequired`, `InvoicePartiallyPaid`, `InvoicePastDue`,
`InvoiceVoided`, `InvoiceMarkedUncollectible` and `InvoiceDueDateChanged`,
and `InvoiceCurrencyMismatch` for staff only. The number of Stripe's
attempts to collect an invoice already covered is kept in the `Invoice`'s
`openmeter.miloapis.com/paymentAttemptsReported` annotation.

Each write to an `Invoice` is made only if it hasn't changed since it was
read, so an event is never recorded from an old copy.

openmeter-provider did all this until it stopped invoicing, and the two can
run at once while it's rolled out. For invoices made in Stripe they write the
same names, annotations and values from the same Stripe invoice, so they
don't undo each other. The one thing that can happen twice is a timeline
entry, if both see the same change before either has written it. For
OpenMeter's invoices they don't agree: openmeter-provider takes the phase
from OpenMeter and this controller from Stripe, so, say, after staff move a
due date in Stripe, each would put back its own phase every pass and record
the change again. So those are left to openmeter-provider until
`--keep-openmeter-invoices` is set, which is for once openmeter-provider no
longer keeps them.

### Invoice draft previews

While staff prepare a separate invoice in billing (an `InvoiceDraft` with
`spec.send: Manual`), the invoice draft preview controller works out what it
would come to with tax. For each generation of the draft that has lines, it
creates a `StripeInvoice` with purpose `Preview`, named
`preview-<draft>-<generation>` and owned by the draft. Its lines are built
as [billing's invoices](#billings-invoices) are, so a preview is what would
be billed. Nothing is created in Stripe.

It copies Stripe's tax, tax per line, total, starting balance and amount due
to the draft's `status.preview`, with the generation they're for. When they
can't be worked out, or Stripe's amounts differ from the lines', it says why
in `status.preview.message`, and replaces that once they can. The upcoming
invoice billing builds isn't previewed.

The controller doesn't start where billing's `InvoiceDraft` isn't served.

### Preview controller

Reconciles `StripeInvoice`s with `purpose: Preview` or `PreviewDraft`. See
[Previews](#previews).

Two controllers make them for billing's own invoices. One previews each
separate invoice staff are preparing, onto its `InvoiceDraft`. The other
completes `InvoiceRequest`s billing has built: billing writes the invoice's
lines to `status.invoiceLines`, and this adds each line's tax, the totals and,
with `spec.draft`, a link to a draft in the dashboard. One Stripe can't answer
within a minute, such as for an account with no Stripe customer, is completed
before tax, and says why.

### Webhooks

The webhook server today handles `setup_intent.*`, and `invoice.sent` for
the activity timeline: each time Stripe emails one of an account's
invoices, whoever created it, it records `InvoiceSent` on the account's
`BillingAccount` (see billing's
[Stripe Invoice Activity](https://github.com/milo-os/billing/blob/main/docs/enhancements/stripe-invoice-activity.md)).
That needs no `StripeInvoice`. For invoices it writes itself, it adds:

| Event | Effect |
|---|---|
| `invoice.finalized` | `state: Open`, number and URLs |
| `invoice.paid` | `state: Paid`, `paidAt`, its payments |
| `invoice.payment_failed` | Condition `PaymentFailed`, with Stripe's reason; the payment is `Failed` |
| `invoice.voided` | `state: Void`, `voidedAt` |
| `invoice.marked_uncollectible` | `state: Uncollectible`, `markedUncollectibleAt` |
| `invoice.deleted` | `state: Deleted` |
| `credit_note.created`, `credit_note.updated`, `credit_note.voided` | The invoice's credit notes, and their refunds |
| `charge.refunded`, `refund.created`, `refund.updated`, `refund.failed`, `charge.refund.updated` | The invoice's refunds |
| `charge.dispute.created`, `charge.dispute.updated`, `charge.dispute.closed`, `charge.dispute.funds_withdrawn`, `charge.dispute.funds_reinstated` | The invoice's disputes |
| `customer.updated` | The `StripeCustomer`'s balance and balance transactions |

An event finds its `StripeInvoice` through `datum_stripe_invoice` (and
`datum_stripe_invoice_uid`) in the invoice's metadata, and stamps the
event's ID on its `stripe.billing.miloapis.com/refresh` annotation. The
controller then reads the invoice from Stripe: events say that something
changed, Stripe says what, so a late or repeated event can't set an old
state. `invoice.payment_succeeded`, `invoice.updated` and `invoice.sent` do
the same. A part payment leaves the invoice open, so `invoice.paid` doesn't
say it: `invoice.updated` does, when the invoice's amount paid changes.
Events for invoices without our metadata (staff-created ones) and
for preview drafts touch no `StripeInvoice`. Every `invoice.*` event above
except a preview draft's also stamps the customer's `StripeCustomer` with
`stripe.billing.miloapis.com/invoices-refresh`, so the [Stripe-made invoice
controller](#invoices-made-in-stripe) reads its invoices again. The invoice controller also refreshes state
every six hours, so a missed event only delays a status. The webhook
endpoint has to be subscribed to these events in each Stripe account.

The credit note, refund and dispute events don't carry the invoice's
metadata. A credit note names its invoice, and the `StripeInvoice` is
found by `status.invoiceId`. A charge, a refund and a dispute name only
their PaymentIntent, so the webhook asks Stripe which invoices it paid
(one call, listing invoice payments by PaymentIntent) and refreshes
those. If that call fails the event is refused, and Stripe sends it again.

Stripe has no event for a customer balance transaction. A change to the
balance is a change to the customer, so `customer.updated` is what says
it, and the webhook stamps the `StripeCustomer`'s refresh annotation when
the event's balance isn't the one in status. The same event follows every
update the BillingAccount controller makes to the customer's details;
those carry the balance status already has, and are left alone.

A paid or void invoice is otherwise never read again. One with a payment or
refund still pending, or a dispute or inquiry that isn't closed, is read every
six hours until they're decided, so a missed event doesn't leave a dispute
open for good. A pending payment is read every minute for the first ten
minutes after the invoice was paid: when two payments cover an invoice, Stripe
says it's paid a few seconds before it settles the second. A refund or dispute
that starts on a settled invoice and whose first event is missed isn't seen
until the next restart.

## The Invoice Lifecycle

For an OpenMeter invoice:

```text
OpenMeter                 openmeter-provider                stripe-provider            Stripe
---------                 ------------------                ---------------            ------
draft, waiting on sync -> builds lines, creates
                          StripeInvoice              ->     creates draft,      ->     draft invoice
                                                            writes lines               with items
                                                     <-     Synced=True
draft synchronized     <- reports Stripe IDs
...collection period...
issuing, waiting       -> sets spec.finalize         ->     finalizes           ->     open; charged
                                                     <-     Finalized=True             or sent
issuing synchronized   <- reports number
                                                     <-     webhooks: Paid ...  <-     invoice.paid
payment status         <- reports payment status
```

If OpenMeter changes a draft before it's issued (late usage, a staff charge
added), openmeter-provider updates the spec, and the invoice controller
updates the lines in place.

## Writing Lines

Each spec line becomes one Stripe invoice item on the invoice.

### Products and prices

- `price_data.product`: the `StripeProduct` of the line's pricing.
- `price_data.unit_amount_decimal`: `unitAmount`, in cents.
- `price_data.tax_behavior`: `exclusive`, always.
- `quantity_decimal`: `quantity`, so a prorated line can read
  "0.43 × $1,000.00". This needs stripe-go v87 (API `2026-10-28.endive`),
  which stripe-provider is upgraded to first. The source still decides
  whether a prorated line has a decimal quantity or 1 × its amount, so that
  [amounts match](#checking-amounts).
- `description`: `description`, the price's display name. It's printed on
  the invoice, so it never carries the SKU.

**SKUs are internal.** They're for tracking and reporting, never printed on
an invoice. A line's SKU goes on its metadata (`datum_sku`, taken from its
pricing) and on its Product's metadata, where Stripe's reports and exports
can group by it. Stripe Products have no SKU field of their own, and invoices
don't print metadata.

### Service periods

- `period.start` and `period.end` from the line, on every line. Stripe's
  periods are inclusive.
- The source decides the period. stripe-provider only checks that the end
  isn't before the start.
- Revenue Recognition reads them, so a line without a period is refused
  rather than written without one.

### Tax

- The invoice has `automatic_tax.enabled`. Stripe Tax uses the customer's
  address, tax IDs and exemption from the `StripeCustomer`. Stripe won't
  finalize an invoice without the customer's location
  (`customer_tax_location_invalid`), and needs a postal code to place a US
  or Canadian customer. So an account whose own address has no postal code,
  or no address at all, as is usual for one paying by card, gives its
  customer the default card's billing address until it has one.
- A line taxed as its Product, nearly every line, is written with the
  Product and no `tax_code`. A line with a code of its own (`tax.code`) is
  written with that `tax_code` and no Product, which Stripe takes only
  without `price_data`; its Product is kept in `datum_product` metadata.
- `tax.taxable: false` writes Stripe's nontaxable code (`txcd_00000000`)
  instead.
- A line whose pricing has `tax.location: Facility` is taxed at its
  Location's address. Stripe reads that from the Product's
  `tax_details.performance_location`, so the line is written with the
  Product for its `location`. One invoice can have lines taxed at different
  facilities, and at the customer's address.
- Such a line is never taxed at the customer's address instead. The invoice
  waits (`WaitingForProduct`) when the line has no location, when its
  pricing isn't sold there, when the Location has no address yet, or when
  the line has a tax code that isn't its Product's, since Stripe takes that
  only without the Product.
- Stripe's [tax codes][stripe-tax-codes] say whether each takes a
  performance location. Services and hardware installation do. Hosting and
  cloud infrastructure don't.

### Discounts

- `discountPercent` becomes a coupon on the item (`discounts[].coupon`).
- `discountAmount` becomes a coupon for that amount off, in the invoice's
  currency. Usage discounts come from pricing, already worked out, and
  rounded separately from the amount, so a percentage wouldn't land on the
  same cent.
- Coupons are standing, one per percentage or amount, with fixed IDs
  (`datum-pct-10`, `datum-off-usd-1250`), created on first use. They're
  never created per invoice.

### Credits

A line with a negative `amount` and `unitAmount` is a credit: a period
already billed that was given back. Stripe won't put a negative amount on a
Product's price, so it's written without `price_data`, at
`unit_amount_decimal`, with its Product's tax code (or its own) as
`tax_code` and its Product in `datum_product` metadata. It can't be
discounted: the source writes it at its amount after its discount.

Without its Product, a credit for something taxed at its facility would give
back tax at the customer's address, which was never charged. So it's written
as nontaxable, with `datum_facility_credit: untaxed` in its metadata, and
staff give back its tax in Stripe, with a credit note on the invoice that
charged it.

Stripe takes a negative item on a draft with automatic tax, and calculates
the draft's tax with status `complete`. How Stripe Tax spreads a credit's
tax where we collect is still to be checked (see [Open
Questions](#open-questions)).

### Notes and metadata

- `note` goes in the item's metadata as `datum_note`. Metadata isn't printed
  on invoices, so customers never see it.
- `metadata` is copied onto the item, prefixed `datum_`, with
  `datum_line_key`, and `om_line_id` for OpenMeter's lines.
- Stripe allows 50 metadata keys of 500 characters each. Notes longer than
  that are refused at the source.

### Checking amounts

Before `Synced` is True, the controller compares each Stripe item's amount,
before discount, with the line's `amount`, and the invoice's subtotal with
the sum of the lines.

- A difference of a cent or more on any line sets `AmountsMatch=False` and
  leaves `Synced` False. openmeter-provider then doesn't tell OpenMeter the
  draft is synced, so nothing is issued.
- Quantity × unit price is the line's amount only when it divides exactly.
  The source must send lines that do, or a quantity of 1. Stripe's rounding
  is never allowed to change an amount.

## Previews

`purpose: Preview` previews without creating anything:

- It calls `invoices.create_preview` with the customer, `automatic_tax`
  and the lines as `invoice_items` (up to 250), written exactly as for a real
  invoice.
- It writes Stripe's lines, discounts, tax and totals into status, with
  `Ready=True` (reason `Previewed`), and `AmountsMatch` saying whether each
  line came to its `amount`.
- It also writes the customer's `startingBalance`, which Stripe carries
  onto the invoice (positive for what they owe, such as an earlier invoice
  below Stripe's minimum charge, negative for credit), and the `amountDue`
  with it applied.
- It waits, with `Ready=False`, for the account's `StripeCustomer` and each
  line's `StripeProduct` to be ready.
- Not built yet: a customer without an address, previewed with one in the
  spec as `customer_details`. Today the account needs a Stripe customer.
- It deletes itself an hour after it's created (`status.expiresAt`), so the
  creator needn't.

`purpose: PreviewDraft` creates a real draft for staff to open in the Stripe
dashboard:

- It's written exactly as a real invoice, with `auto_advance: false`, and
  never finalized. CEL refuses `finalize` on it.
- Its metadata has `datum_purpose: PreviewDraft`, and its memo says it's a
  preview and not to send it.
- `status.dashboardUrl` links to it, under the dashboard's test pages for a
  test key.
- Its lines are created on the draft itself, so none is left pending on the
  customer for a real invoice to pick up. A draft made before a lost status
  write is found by its UID in metadata and finished, not made again.
- A finalizer deletes the Stripe draft with the `StripeInvoice`, which
  deletes itself a day after it's created. A draft someone finalized in
  Stripe can't be deleted: that's a `DraftNotDeleted` event, and the
  `StripeInvoice` still goes.
- openmeter-provider never projects drafts to `Invoice`s, and skips this
  metadata as well, so a preview draft can't reach the portals.

Previews have no PDF or hosted page in Stripe. The staff portal renders
`status` in a Datum invoice layout.

## Idempotency and Failure

- **Creating an invoice.** The idempotency key is the `StripeInvoice`'s UID
  plus `create`. `status.invoiceId` is written straight after. If the write
  is lost, the next pass lists the customer's draft invoices and adopts the
  one whose `datum_stripe_invoice` metadata names this resource.
- **Creating a line.** The key is the UID, the line key, the spec
  generation and the line's hash. Lines are matched to items by
  `datum_line_key`, so a retried pass updates rather than duplicates. The
  generation is there because Stripe replays a reused key for 24 hours with
  the item it first created, even if that item has since been deleted: a
  line removed and added back unchanged, which is a new generation, gets a
  new key and is written again. An item someone deletes in the Stripe
  dashboard is the one case a reused key can't fix: within the same
  generation and 24 hours, the line stays missing, `Synced` stays False on
  `AmountsDiffer`, and the invoice isn't finalized until the key expires or
  the spec changes.
- **Finalizing** is safe to repeat: Stripe refuses to finalize twice, and the
  controller reads the state back. It carries no idempotency key: Stripe
  replays a keyed request's result, a refusal included, for 24 hours, so a
  draft refused once would stay refused after its cause was fixed.
- **Stripe errors.** Rate limits and 5xx requeue with backoff. A 4xx sets a
  condition with Stripe's message and stops until the spec changes.
- **stripe-provider down.** OpenMeter holds drafts until they're synced, so
  invoices are late, never lost or doubled.

## What Other Repos Do

### billing

- `ServicePricing` gains `tax.code`, `tax.taxable` and `tax.location`
  (`Customer` or `Facility`), part of the immutable spec. A customer pricing
  must match its list pricing's tax settings, as it must its SKU.
- A resource for charges staff add to an account: catalog pricing or custom
  description and amount, quantity, service period, tax settings, note and
  whether to invoice now. Its design belongs in billing's docs.
- The `InvoiceRequest` Preview gains Stripe's lines, tax and totals, and a
  link to a preview draft when one is asked for.

### openmeter-provider

- **Tax codes first.** Set each rate card's `taxConfig.stripe.code` from its
  pricing. That works with OpenMeter's Stripe app, before anything else
  here.
- **Custom Invoicing.** Install OpenMeter's Custom Invoicing app with the
  draft and issuing sync hooks on. Give each account moving over a new
  billing profile on it, switched at a billing boundary.
- **Lines.** For each OpenMeter draft waiting on sync, build a
  `StripeInvoice`:
  - each line's pricing, unit price, quantity and note from the pricing
    behind its rate card key, and the contract's quantity;
  - usage from OpenMeter's rated quantity and per-unit amount, one line per
    tier;
  - the period from OpenMeter's line;
  - discounts as `discountPercent`;
  - charges staff add, which reach OpenMeter as pending lines carrying our
    metadata.
- **Reporting back.** When `Synced` is True, call
  `/apps/custom-invoicing/{id}/draft/synchronized` with the Stripe invoice
  and item IDs. When OpenMeter is issuing, set `spec.finalize`. When
  `Finalized` is True, call `/issuing/synchronized`. Report payment status
  changes to `/payment/status`.
- **Previews.** The `InvoiceRequest` Preview builds the same lines from the
  Offer and creates a `StripeInvoice` with `purpose: Preview` or
  `PreviewDraft`.
- **Projection.** `Invoice` projection is unchanged. The Stripe invoice is
  OpenMeter's, because the draft sync reports its ID to OpenMeter and its
  metadata carries `om_invoice_id`.

### staff-portal

- Tax settings on catalog pricings and custom fees.
- The contract preview, from the `InvoiceRequest` Preview, with "Open as a
  Stripe draft".
- Adding charges to an account.

## Implementation Phases

Each phase ships on its own.

0. **Upgrade stripe-go to v87.** It pins Stripe API `2026-10-28.endive`,
   for decimal quantities, and moves the client to `stripe.Client`.
1. **Tax codes through OpenMeter.** billing: `ServicePricing` tax settings.
   openmeter-provider: rate card tax codes. Lines are taxed per product from
   here on.
2. **Products.** stripe-provider: `StripeProduct` and the product controller.
   Products exist in Stripe. Nothing on invoices changes.
3. **Previews.** stripe-provider: the preview controller. openmeter-provider
   and staff-portal: Stripe previews of contracts. This exercises line
   writing, tax and Products against real customers without billing anyone.
4. **Invoices on staging.** stripe-provider: the invoice controller and
   webhooks (built). openmeter-provider: Custom Invoicing and the line builder.
   Staging accounts move over, and each invoice is compared with what
   OpenMeter's Stripe app would have written.
5. **Charges staff add.** billing, openmeter-provider and staff-portal.
6. **Production, account by account**, at billing boundaries: internal
   accounts, then contracts, then everyone else.
7. ~~Retire SKUs in line names~~: done early. SKUs are internal, so
   openmeter-provider stopped putting them in line names before any
   release carried them.

## Observability

Metrics:

- `stripe_invoice_sync_seconds`: from `StripeInvoice` creation to `Synced`.
- `stripe_invoices{state,purpose}`.
- `stripe_invoice_amount_mismatches_total`.
- `stripe_api_errors_total{operation,code}`.
- `stripe_products{active}`, and `stripe_product_tax_code_conflicts`.

Alerts:

- a `StripeInvoice` with `purpose: Invoice` not `Synced` after an hour;
- any amount mismatch;
- a finalized invoice with no `Finalized` condition after an hour;
- preview drafts older than two days, meaning the sweep isn't running.

## Open Questions

- **Prorated lines.** Decimal quantities are available once stripe-go is
  on v87. Finance still chooses between "0.43 × $1,000.00" and
  "1 × $430.00" (an open question in the enhancement).
- **Payment events in openmeter-provider.** It polls Stripe for invoice
  status today. It could read `StripeInvoice` status instead, which would
  remove its own Stripe calls for OpenMeter's invoices.
- **Tax on credits.** A negative line was checked in Stripe's sandbox, where
  nothing is collected. Whether Stripe Tax reduces the tax by the credit's
  share where we're registered is to be checked before credits reach
  customers.
- **Where previews live.** A `StripeInvoice` per preview is simple but
  writes to etcd for every preview. If previews are frequent, an aggregated
  API or a direct call may suit better.

## References

- [Writing Our Own Stripe Invoices][enhancement] (enhancements)
- billing: `docs/enhancements/invoicing.md`, `docs/enhancements/contract-billing.md`
- openmeter-provider: `internal/controller/stripe_customer.go`,
  `internal/controller/stripe_invoice_sync.go`,
  `internal/controller/offer_mapping.go`
- [OpenMeter Custom Invoicing](https://openmeter.io/docs/integrations/external-invoicing/overview)
- Stripe: [invoice items](https://docs.stripe.com/api/invoiceitems/create),
  [create_preview](https://docs.stripe.com/api/invoices/create_preview),
  [tax codes](https://docs.stripe.com/tax/products-prices-tax-codes-tax-behavior),
  [Revenue Recognition](https://docs.stripe.com/revenue-recognition/methodology/subscriptions-and-invoicing),
  [idempotent requests](https://docs.stripe.com/api/idempotent_requests)

[enhancement]: https://github.com/datum-cloud/enhancements/blob/main/enhancements/platform/billing/stripe-invoicing/README.md
[stripe-tax-codes]: https://docs.stripe.com/tax/tax-codes
[billing-built]: https://github.com/milo-os/billing/blob/main/docs/enhancements/billing-built-invoices.md
