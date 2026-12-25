# ADR-027: Usage Metering & Billing Boundary

- **Status:** Accepted (billing provider: Stripe, decided 2026-12-16, driver built; prices set 2026-12-16 and found by lookup key)
- **Date:** 2026-12-04

## Context

Quotas, plan limits, invoices, capacity planning, and unit economics all need the same numbers: messages accepted and delivered per organization, stream, and day, plus storage. The plan had per-organization quotas but no durable usage record and no place for billing. The billing provider and pricing model are not chosen yet, and that choice must not block the build.

## Decision

1. **The Mail Core owns metering.** `concord-worker-ops` aggregates `CONCORD_EVENTS` into `usage_daily` (organization × day × stream). Counters are idempotent per event ID, so replays do not double count.
2. **Real-time quota enforcement stays in Valkey** (policy gate 6). `usage_daily` is the durable record and re-seeds the Valkey counters after a data loss.
3. **Plans are data:** `organizations.plan` selects a row in a versioned `plans.yaml` (limits for daily sends, mailboxes, storage, MCP budgets, retention bounds) shipped with the core. Changing a limit is a pull request.
4. **Billing is an adapter behind `internal/billing`** with one interface (`ReportUsage`, `SyncCustomer`, `HandleWebhook`). It runs in `concord-worker --role=ops`, reads usage through the core API, and holds no tenant database credentials. The first implementation is chosen by the end of Phase 4.
5. **Concord never stores card data.** Payment pages are hosted by the provider; Concord keeps only an opaque `billing_customer_ref`.
6. **Non-payment** moves an organization to a restricted plan through the normal quota gate. It never deletes data outside the retention policy.

## Alternatives Considered

- **Let the billing provider's metering be the source of truth:** couples quotas and dashboards to a vendor and its outages.
- **Meter from `email_events` at query time:** too slow at volume and lost when partitions expire.
- **A separate billing service with its own database:** more moving parts than a v1 needs; the adapter can be promoted to a service later without changing the interface.

## Consequences

- **Positive:** one set of numbers for quotas, invoices, and capacity; the provider can be swapped; self-hosted deployments run with billing disabled.
- **Negative / Mitigations:** daily granularity limits pricing models to per-day or per-month units (hourly counters remain in Valkey for limits); the aggregator must be exactly-once in effect (event-ID dedupe table with 48 h retention).

## Verification

A nightly reconciliation job compares `usage_daily` with counts from `email_events` and with the provider's reported usage, and alerts on a difference above 0.1%. The launch checklist requires one full billing cycle reconciled for beta tenants.

## Addendum (2026-12-06): metering runs in the Mail Core over the ledger

**Decision.** Until `concord-worker-ops` writes `email_events` from `CONCORD_EVENTS`, the usage aggregator runs as a background job of the Mail Core (`internal/core/usage.Aggregator`) and meters the ledger the core already writes: `messages` (accepted messages and bytes) and `message_events` (intake and delivery outcomes per recipient). The aggregator meters rows, not stream messages. Instead of an event-ID dedupe table with 48 h retention, each ledger row carries `metered_at`. One `SECURITY DEFINER` statement claims unmetered rows with `FOR NO KEY UPDATE SKIP LOCKED`, stamps them and adds them to `usage_daily`, so the effect is exactly once for any lateness, retry or number of replicas.

**Counters.** `usage_daily` has PLAN.md's `accepted`, `delivered`, `bounced` and `complained`, plus `messages`, `rejected`, `suppressed`, `size_bytes`, `sent` and `deferred`. `accepted` counts recipients, the unit of the daily quota. `storage_bytes` is added with the mailbox storage snapshot (Phase 4), and API and MCP call counts are not metered yet.

**Read side.** `UsageService.GetUsage`, `GET /v1/usage` and the MCP tool `usage.get` (scope `usage:read`), with ranges of at most 366 days. `GetPlanLimits` and `plans.yaml` come with the quota-gate work; `usage.Service.Totals` already returns the day and month-to-date totals it needs.

**Sandbox.** Messages submitted with a test-kind credential (`concord_test_`) and their events are stamped `metered_at` but add nothing to `usage_daily`: sandbox traffic is isolated from live data (API.md §7) and must not reach quotas, invoices or the bounce and complaint rates. The function decides by the message's credential, whose kind never changes and which is revoked, never deleted.

**Consequences.** One extra `UPDATE` per ledger row, and it is not a HOT update: `metered_at` appears in the predicate of the partial indexes the claim scans, and PostgreSQL treats predicate columns as indexed. Each stamp therefore writes a new heap tuple and a new entry in every index of the table (on `messages` its primary key, `messages_org_id_id_key`, `messages_org_created_idx` and `messages_org_idem_idx`; on `message_events` its primary key and `message_events_org_message_idx`). Heap and index writes and dead tuples on the two ledger tables roughly double, and the first deployment rewrites the whole existing ledger once, batch by batch. A lower `fillfactor` does not help, because HOT is ruled out by the index, not by page space. This is accepted for now: the ledger is small, the cost is spread over the aggregator's batches, and autovacuum keeps up at current volume (OPERATIONS.md §6 lists the bloat signals to watch). Before `messages` and `message_events` are partitioned, metering moves off per-row updates. The preferred design is an unmetered queue table that ledger writes append to in the same transaction and the metering statement deletes from, so the ledger rows are never rewritten. When the ledger moves to `email_events` partitions, the claim-count statement moves with it.

## Addendum (2026-12-15): plans, the quota gate and the usage export

**Decision.** The decision above (points 3 and 4) is implemented as follows. Where the ADR was silent the simplest replaceable design was chosen.

**Plans.** `internal/core/plan/plans.yaml` ships inside the core binary (`go:embed`) and is parsed and validated at start: `free`, `starter`, `growth`, `scale` and `restricted`, each with `daily_sends`, `mailboxes`, `storage_bytes`, `mcp_hourly_budget` and `max_body_retention_days`. `organizations.plan` (migration `00040`) names one. An organization with an empty plan predates plans and keeps its own `daily_send_quota`; a plan the catalog no longer knows is treated the same way. New organizations created from the console get the default plan (`free`, 1000 recipients a day, the former default quota); the dev seed keeps its quota. Staff change a plan with `AdminService.SetOrganizationPlan` (`concordctl admin org plan`), audited as `organization.plan.<name>`, operator workload only. Non-payment (point 6) is the `restricted` plan through the same call.

**Quota gate.** The existing `DailyQuotaGate` and `MCPBudgetGate` read the limit from the plan of the organization row the engine already loaded, so the check stays one limiter round trip (ADR-031); no second gate exists. A refusal is `QUOTA_EXCEEDED` with `retry_after`, `plan` and `limit` in its details. Enforced: daily sends and the MCP hourly budget. Reported by `UsageService.GetPlanLimits` but not yet enforced: mailboxes (needs an organization-wide mailbox count in the inbox store), storage (needs the Phase 4 storage snapshot) and the retention bound. A limit per message recipients count, domains and a monthly message cap are not in the ADR and are not added.

**Where the exporter runs.** Point 4 puts the adapter in `concord-worker --role=ops` reading the usage API. That worker does not exist yet, and the usage aggregator already runs in the core (addendum of 2026-12-06), so the exporter, `internal/core/billingexport`, runs in the core too. `internal/billing` itself imports nothing from `internal/core`: it is the port and its drivers, so the exporter moves to the ops worker later without touching the port. It holds no credentials of its own beyond the core's.

**Export.** The billed metric is `usage_daily.accepted` summed over streams (recipients accepted, the quota unit), per organization and closed UTC day. `billing_exports` is the ledger, one row per organization, day, metric and revision, with the idempotency key; `billing_customers` holds the opaque provider reference (point 5). Usage that arrives after a day was exported is exported as a new revision with the difference. A day whose ledger exceeds `usage_daily` is reported (`overexported`) and never changed automatically. The cross-tenant read is the `SECURITY DEFINER` function `concord_list_billing_balances`, like `concord_meter_usage`.

**Provider.** No provider is chosen, so none is implemented. The port has the three methods of point 4 (`SyncCustomer`, `ReportUsage`, `HandleWebhook`) and two drivers: `memory` (tests, development) and `file` (JSON Lines, for any invoicing job). Webhook handling is therefore `ErrUnsupported` in both; `billing.SignHMAC` and `billing.VerifyHMAC` are ready for the first provider that signs webhooks. A provider driver is done when it passes `billingtest.Run`, and choosing one needs its own decision record, its sub-processor entry ([COMPLIANCE.md](../COMPLIANCE.md#1-roles)) and its key in OpenBao.

**Reconciliation.** Each export pass compares `usage_daily` with the ledger over the lookback window and exports the drift in parts per million (`ConcordBillingReconciliationDrift` above 0.1%). The comparisons with `email_events` and with the provider's own report that the Verification section lists are not built: the first waits for `email_events`, the second for a provider.

**Consequences.** Billing is optional (`CONCORD_BILLING_DRIVER` empty turns it off). The file driver must be owned by one replica. Plan limits are changed by pull request and reach every replica with the next deploy; a plan assignment reaches the next send at once.

## Addendum (2026-12-16): Stripe is the billing provider

**Built (Phase 6).** The decision is Stripe. The `stripe` driver (`internal/billing/stripe`) sits behind the port with the `memory` and `file` drivers, selected by `CONCORD_BILLING_DRIVER=stripe`. This addendum closes the open decision of the status line and replaces "the first implementation is chosen by the end of Phase 4" in point 4. One thing is open: the Customer Portal's own configuration in Stripe, which is set once in the dashboard. The plan prices are decided (see the addendum "prices by lookup key" below).

**Driver.** The `stripe` driver passes `billingtest.Run` against a fake Stripe (`internal/billing/stripe/stripetest`), like the other drivers. It speaks Stripe's HTTPS API directly with a pinned `Stripe-Version`, one client with a deadline, and form-encoded requests: it uses about eight endpoints, and the signature check and the event mapping have to be written and fuzzed anyway, so the Stripe SDK would only add dependency and vulnerability surface. A Stripe error reaches the logs as its type and code, never its message, which can quote customer data.

- **`SyncCustomer`** creates or updates a Stripe Customer. Stripe receives the opaque organization ID, the display name and the organization's billing contact, nothing else. Concord keeps only the opaque reference. Card details are entered on Stripe Checkout and the Stripe Customer Portal, which Stripe hosts; Concord never sees or stores them (point 5).
- **`ReportUsage`** sends a Stripe usage-based billing meter event. The idempotency key of the export ledger (`<org>:<day>:recipients_accepted:r<revision>`, [OPERATIONS.md §6](../OPERATIONS.md#billing-export-and-reconciliation)) is also the Stripe idempotency key, so a retry never bills twice.
- **`HandleWebhook`** verifies the `Stripe-Signature` header: the HMAC over the timestamp and the raw body, a timestamp tolerance (5 minutes), and replay protection by remembering event IDs. It maps these events: subscription created, updated and deleted to a plan change (the port's `Event` gains the new plan, the subscription's Stripe product mapped back to a plan), `invoice.payment_failed` to `payment_failed` and `invoice.paid` to `payment_recovered`. After `payment_failed` the organization keeps sending for a grace period (the catalog setting `billing.payment_grace_days`). When the grace period ends without a payment, the core moves it to the `restricted` plan (point 6) and sending pauses at the restricted quota. `payment_recovered` restores the plan. No data is deleted.

How it is built: the signature is the HMAC-SHA256 over `timestamp.raw_body` and every `v1` value is tried, so a webhook secret can be rotated without a gap. Event IDs are remembered in the platform table `billing_webhook_events` for 14 days (longer than Stripe retries). The webhook is `POST /webhooks/stripe` on the unsubscribe host of the edge role, which forwards the raw body to the core (`EdgeService.HandleBillingWebhook`, limit 256 KiB, its own per-address rate limit); the core answers 400 for a signature that does not verify and 503 when it could not apply the event, so Stripe retries. The state of an organization in grace or restricted is the tenant table `billing_payment_state` (the plan to restore, when the failure started, when it was restricted). The core finds the organization by its customer reference (a unique index on `billing_customers`) and an event for one organization never changes another. A periodic check in the core (every `CONCORD_BILLING_ACCOUNT_INTERVAL`, default 10 minutes, with an injected clock in tests) restricts the organizations whose grace period has ended, using each organization's own effective `billing.payment_grace_days`; a check that cannot read its data restricts nobody. A plan that staff set while an organization was restricted is not overwritten when it recovers.

**Plans and Prices.** Each paid plan in `plans.yaml` carries its prices as amounts (`prices_cents`, see the addendum "prices by lookup key" below, which replaces the first version of this paragraph that named Stripe Price IDs), so Stripe stays a mapping and Concord's plan stays the source of limits. The `free` plan has no Stripe subscription. The core refuses to start with the `stripe` driver while a plan that is sold has no monthly price.

**Checkout and the Customer Portal.** Organizations with the `billing:write` scope (the owner and admin roles; it cannot be granted to an OAuth client) open Stripe's hosted pages through `POST /v1/billing/checkout` and `POST /v1/billing/portal` (`BillingService`, the SDK and `concordctl billing checkout|portal`). Concord sends Stripe the customer, the plan's Price and the payment methods and gets a single-use URL back; the plan changes only when the webhook reports the result. It is not an agent action, so there is no MCP tool (the ADR-032 parity test records the reason).

**Secrets.** The Stripe API key and the webhook signing secret live in OpenBao at `concord/shared/stripe`, keys `api_key` and `webhook_secret`, read through external-secrets like every other secret ([DEPLOYMENT.md §8](../DEPLOYMENT.md#8-secrets)). Rotation is in [OPERATIONS.md](../OPERATIONS.md#stripe-webhook-secret-rotation).

**Privacy.** Stripe becomes a sub-processor of account and billing data only: the organization's billing contact and opaque references, never message data ([COMPLIANCE.md §1](../COMPLIANCE.md#1-roles)). It is listed 30 days before it receives data.

**Consequences.** The `Event` type of the port changed (plan, due date, new event types), so the `memory` and `file` drivers and `billingtest` changed with it. Stripe outages delay invoices and plan changes but never sending, because quotas stay in the core.

## Addendum (2026-12-16): credits and gift credits

**Built (2026-12-16); `usage` entries and the Stripe customer-balance mapping followed on 2026-12-24 ([addendum](#addendum-2026-12-24-credit-consumption-and-customer-provisioning)).** Built: the `credit_ledger` (migration `00047`), the staff RPCs `GrantCredit` and `ReverseCreditEntry` (and `ListOrganizationCreditLedger`), `GET /v1/credits` and `/v1/credits/ledger`, the SDK, `concordctl credits` and `concordctl admin credits`, the tool `credits.get`, purchases and their refunds through the Stripe driver (`POST /v1/billing/credits/checkout`), the expiry job, the consistency check, metrics, alerts and [the runbook](../runbooks/credits.md). A partial refund is not reversed automatically; staff reverse it. Staff roles: there is no per-staff role table yet, so the admin service token acts as the staff `admin` role and `credits.Service` enforces it; other roles are refused in the service and tested there.

**The ledger.** Each organization has a `credit_ledger`. It is append-only: rows are only inserted.

- The application role has `INSERT` and `SELECT` on the table and no `UPDATE` or `DELETE` (GRANTs). A trigger also rejects `UPDATE`, `DELETE` and `TRUNCATE` for every role, so the ledger stays read-only even through a bug or a migration mistake. Row-level security is forced, like on every tenant table ([ADR-003](./ADR-003-multi-tenant-b2b-isolation-postgres-rls.md)).
- A mistake is fixed by a new `reversal` entry that references the original, never by an edit.

**Entries.** Each row has:

| Field | Meaning |
| :--- | :--- |
| `kind` | `gift` (a staff grant), `purchase` (a Stripe payment), `usage` (consumed by billed usage at export time), `expiry` or `reversal` |
| `amount` | A signed integer in the smallest unit of the organization's billing currency (cents for USD or EUR). No floating point |
| `balance_after` | The balance after this entry |
| `actor` | The staff ID for `gift` and `reversal`; `system` for `usage` and `expiry`; `stripe` for `purchase` |
| `reason`, `ticket` | Required for `gift` and `reversal`. The reason must not hold personal data |
| `reverses` | For a `reversal`, the entry it reverses |
| `expires_at` | Optional, for a gift |
| `idempotency_key` | A repeated request inserts nothing new |
| `created_at` | UTC time of the insert |

The balance is derived from the ledger and never edited. The running `balance_after` column is checked against the sum of the amounts by a test and by a scheduled check.

**Who can write.** Only the staff `admin` role can grant a gift or a reversal, through new `AdminService` RPCs, `GrantCredit` and `ReverseCreditEntry`, from the staff console ([ADR-026 addendum](./ADR-026-platform-admin-plane-and-abuse-desk.md#addendum-2026-12-16-the-staff-consoles-menus-overrides-and-domain-disputes)). The `support`, `abuse` and `sre` roles can read the ledger only. An organization can read its balance and history (the Billing and usage menu, `GET /v1/credits`, `GET /v1/credits/ledger`, the SDK and the read-only MCP tool `credits.get`) and can never write; `concordctl credits balance|ledger` reads the same data, and staff use `concordctl admin credits grant|reverse|ledger` ([ADR-032](./ADR-032-settings-catalog-defaults-and-layered-overrides.md) point 6) ([API.md §6g](../API.md#6h-credits)). Every grant and reversal also writes the organization's `audit_logs` with `actor_type = staff`, which the organization sees. The alert of ADR-026 fires on a ledger row from staff that has no matching audit row.

**Order of use.** Credits are consumed before Stripe charges. With Stripe they map to the Stripe customer balance, so invoices show them. The ledger in Concord is the source of truth, and the nightly reconciliation compares it with Stripe.

**Limit.** The catalog setting `billing.max_gift_credit_per_grant` ([ADR-032](./ADR-032-settings-catalog-defaults-and-layered-overrides.md); changed by staff `admin` only) caps one grant, so a typo cannot grant a large amount. A larger grant is refused with `CREDIT_GRANT_TOO_LARGE`.

**Open detail.** `usage` entries need the price of the billed usage at export time. How the price reaches the exporter (from the plan data or from Stripe) is settled when the driver is built.

**Verification.** Planned tests:

- A migration test that `UPDATE` and `DELETE` on `credit_ledger` fail for the application role and for the owner role, and that `TRUNCATE` fails.
- A test that non-admin staff roles and every organization role cannot grant or reverse.
- The ADR-032 parity test covers the credits reads and the grant and reversal RPCs.
- A grant repeated with the same idempotency key inserts one row.
- The balance equals the ledger sum.
- A reversal restores the balance and leaves the original row unchanged.

## Addendum (2026-12-16): payment methods

**Built (Phase 6).** This addendum extends the Stripe addendum above.

**Every method goes through Stripe.** Concord offers the methods Stripe supports and never integrates a second payment provider, so there is one webhook path, one reconciliation and no card or bank details in Concord (point 5):

| Method | Confirms | Notes |
| :--- | :--- | :--- |
| Cards, Apple Pay, Google Pay, Link | At once | The default for every paid plan |
| SEPA Direct Debit | Days later | Accounts billed in EUR |
| ACH Direct Debit | Days later | Accounts billed in USD |
| Bank transfer | When the money arrives | Stripe gives each customer its own account number to pay into |
| PayPal | At once | Only in the countries where Stripe offers it |
| Invoice with net terms | When the invoice is paid | Sent by Stripe Invoicing; for larger customers |

**Who decides which methods are offered.** The catalog setting `billing.payment_methods` ([ADR-032](./ADR-032-settings-catalog-defaults-and-layered-overrides.md)) is a list of the methods above. The platform value is the default, each plan can narrow or widen it, and staff can override it for one organization (for example, net terms for one customer). Organizations can read it but not change it. Stripe's own payment method settings are never changed by hand in the Stripe dashboard: `concordctl admin billing sync` applies them from the catalog through Stripe's payment method configurations, one per plan, and reports drift ([OPERATIONS.md](../OPERATIONS.md#syncing-stripe-payment-methods)). The setting is a list-of-enum type (`enum_list`) with the values `card`, `sepa_debit`, `us_bank_account`, `bank_transfer`, `paypal` and `invoice`; the platform default is `card`, and `plans.yaml` sets a list per plan (`payment_methods`). The nightly reconciliation runs the same comparison as `sync --dry-run` and exports the number of plans that differ as `concord_billing_payment_method_drift` (alert `ConcordBillingPaymentMethodDrift`). When Checkout is opened for an organization with a staff override, the core passes that organization's methods explicitly; otherwise the plan's configuration decides. An organization whose methods allow invoice terms only gets `409 BILLING_BY_INVOICE`: staff arrange it.

**Several methods per customer.** A customer adds methods and chooses the default on the Stripe Customer Portal, which the console opens from Billing and usage. Concord stores no method, only the opaque customer reference. When the default method fails, Stripe retries with the customer's other saved methods before the invoice counts as failed.

**Methods that confirm later.** For SEPA, ACH, bank transfer and invoice terms, the webhook handler maps `payment_intent.processing` to a pending payment, then `payment_intent.succeeded` or `invoice.paid` to `payment_recovered`, and `payment_intent.payment_failed` or `invoice.payment_failed` to `payment_failed`. A pending payment never pauses sending. The grace period (`billing.payment_grace_days`) starts only at `payment_failed`, and an unpaid net-terms invoice counts as failed only after its due date.

**Credits.** A credit purchase uses any method the organization's `billing.payment_methods` allows. The `purchase` entry enters the credit ledger only on `payment_intent.succeeded`, never while the payment is pending, so a debit that fails days later never leaves credits behind. A refunded or disputed purchase adds a `reversal` entry ([credits addendum](#addendum-2026-12-16-credits-and-gift-credits)).

**Verification.** Built: `billingtest.RunWebhooks` has a case per confirmation path (at once, later, failed later, pending) for every driver with webhooks; `billingaccount` tests prove that a pending payment never starts a grace period; `billingtest.RunHostedPages` and the payment method tests run `sync` against the fake Stripe and show that the configurations match the catalog and that a configuration changed in the dashboard is reported as drift. Not built, because credits are: the `purchase` entry on `payment_intent.succeeded` and the refund and dispute `reversal`. The webhook mapping already reports `payment_intent.succeeded`, so the credit ledger can hang its entry on it.

## Addendum (2026-12-16): prices by lookup key

**Decided and built.** `plans.yaml` holds amounts, not Stripe Price IDs: `prices_cents` per interval (`monthly`, `yearly`) in the catalog `currency` (`usd`), and `metered_usage: true` for the usage price. USD, per plan: `starter` 29 a month or 290 a year, `growth` 149 or 1,490, `scale` 699 or 6,990; `free` and `restricted` have none. There is no overage: usage is reported to Stripe as meter events and the metered price has a unit price of zero.

**Lookup keys.** The catalog derives the key of every price: `concord_<plan>_<monthly|yearly|usage>_v<price_version>`, for example `concord_starter_monthly_v1` and `concord_starter_usage_v1`. `plan.Parse` refuses an unknown interval, an amount that is not between 1 and 99,999,999, prices on the default or restricted plan, `metered_usage` without a price, and a key that does not match the pattern. The driver resolves a key with `GET /v1/prices?lookup_keys[]=...&active=true` when it opens a Checkout Session and keeps the answer in memory for 5 minutes (`PriceCacheTTL`), so no Price ID is configured or stored anywhere. The pinned `Stripe-Version` and the plain HTTPS client are unchanged. A key no active price holds fails the checkout as unavailable (503) with a log line that says to run the sync.

**Changing an amount: `transfer_lookup_key`, not a version bump.** Stripe cannot edit a price's amount, so a change creates a new price. Two ways were weighed. Bumping the version in the key (`_v1` to `_v2`) makes every key in the file new, forces the code and the file to agree on a number for a routine edit, and leaves two active keys to reason about. Creating the new price with `transfer_lookup_key=true` moves the key to it in one Stripe step, so the file changes only the amount, the key is stable, and the old price is archived (`active=false`) with its existing subscribers kept on it. The second is cleaner and is what the sync does. `price_version` stays in the key for a change a transfer cannot express (currency or interval) and is bumped by hand then. Because the old price loses its key, a subscription event names the plan by the subscription's product (`concord_<plan>`, created by the sync), never by price, so subscribers on an archived price still map to their plan.

**The sync.** `concordctl admin billing sync [--dry-run]` also syncs prices: it goes through the same `SyncBillingPaymentMethods` RPC, whose response gains `price_drift`, so there is no new RPC and the ADR-032 parity row is unchanged (the Stripe secret key never leaves the core). For each plan it creates the product `concord_<plan>` when missing, the meter of the configured event name when missing, and each price whose key no active price holds; a price with the same key and amount is left alone, a changed amount is replaced as above, and an active price on a Concord product that holds no wanted key (left by a run that stopped half way, or removed from `plans.yaml`) is archived. It is idempotent. The Stripe key needs write access to Products, Prices and Billing meters.

**Not done.** Customers already subscribed keep the price they hold; moving them to a new price is a decision per change and is not automated. A live test against Stripe is still open.

## Addendum (2026-12-24): credit consumption and customer provisioning

This addendum closes the two parts the credits addendum left as design (`usage` entries and the Stripe customer balance) and its open detail about prices.

**Unit of consumption.** A credit is money: one unit is the smallest unit of the ledger currency (a cent). Stripe prices the invoice from the plan's prices in `plans.yaml` (by lookup key, above) and applies the customer balance to it before charging. The `usage` entry is the amount Stripe applied, so the core computes no price and needs none at export time.

**Mapping.** The ledger is the source of truth and there is no mirror table. Every non-usage entry is written to the Stripe customer balance as one balance transaction, idempotent on the ledger entry ID (idempotency key and `concord_credit_entry` metadata). The balance transactions Stripe writes when it applies or gives back credit on an invoice become `usage` entries (one per invoice) and their reversals. A removal never takes the Stripe balance below zero, which would charge the customer. A change the core cannot account for (a dashboard edit, a credit note, another currency) is not copied into the ledger; it is reported as drift.

**When it runs.** Right after the webhook of a payment, invoice or credit purchase, and in every pass of the billing account job (the grace check interval). A failed sync never fails the webhook. Drift, stalled and failing passes have metrics and alerts ([runbook](../runbooks/billing-payments.md)). The optional driver capability is `billing.CreditBalances`; the `file` driver has none, so it consumes no credit.

**Order within the ledger.** `usage` consumes the gift that expires soonest first, then gifts without expiry, then purchased credit. A gift's expiry removes only what is left of it. Only the system reverses a `usage` entry.

**Customer at signup.** With a driver that has customers, the Stripe customer (organization name, owner's email, `concord_org_id` metadata) is created when the organization is, and a periodic pass creates the missing ones, including for organizations older than billing. It is best effort: signup never fails or waits for Stripe.

**Plan changes** publish the webhook event `plan.changed` (`plan`, `previous_plan`) to the organization's endpoints.
