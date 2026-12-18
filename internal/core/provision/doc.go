// Package provision states what each tenant event applies (ADR-032 point 4),
// in one place that the services call and one test file that proves it.
//
// The catalog holds the defaults and the layers above them (internal/core/
// settings), so provisioning never copies a default into a row: an
// organization that has no stored value for a setting resolves the catalog
// value, and a later change of a plan or default reaches it. What an event
// applies is therefore the few facts that are not settings, plus the reads
// of the catalog it needs.
//
//   - Organization signup (NewOrganization): the default plan of plans.yaml,
//     the creator as owner, probation trust tier. MFA required
//     (security.mfa_required) and the default retention (retention.max_body_days
//     and the organization's tx_body_purge_days column default) come from the
//     catalog and the schema, not from this package.
//   - Domain added (internal/core/domain.Service.Create): the ownership
//     token, the DKIM keys, the DNS plan with the DMARC p=none suggestion,
//     tracking off and verification polling. The domain scope of the catalog
//     is not built, so no domain default comes from it yet.
//   - Plan change (internal/core/organization.Service.SetPlan): the plan
//     layer is read from the organization row on every resolution, so the
//     limits follow the new plan at once; stored organization values and
//     staff overrides are kept; the organization's cached settings are
//     dropped immediately (settings.Service.InvalidateOrg).
//   - Mailbox created (ResolveMailboxLimits, CheckMailboxCount,
//     MailboxLimits.DefaultQuota): the quota from mailboxes.storage_bytes
//     and the refusal at mailboxes.max_count.
//
// Every function here is idempotent: the same input gives the same result,
// and none writes. The services that call them write inside the transaction
// of the event, which is already audited, so provisioning adds no audit row
// per default.
package provision
