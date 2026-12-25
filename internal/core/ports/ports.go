// Package ports declares the interfaces the Mail Core use cases depend on.
// Drivers (store/memory, store/postgres, dispatch/*, keys/*, …) implement
// them; the composition root (internal/core/app) selects drivers from
// configuration. Use cases never import a driver.
//
// Contract rules shared by every port:
//
//   - context.Context is the first parameter and every call honors it.
//
//   - Parameters and results are model types, never driver types.
//
//   - Errors are the model sentinels (model.ErrNotFound, model.ErrConflict,
//     model.ErrInvalid, …), possibly wrapped; compare with errors.Is. Any
//     other error is an infrastructure failure the caller treats as
//     UNAVAILABLE/INTERNAL.
//
//   - Tenant-scoped methods take the organization ID explicitly and only ever
//     see that organization's rows. An entity owned by another organization is
//     reported as model.ErrNotFound, exactly like a missing one. Create and
//     append methods take the tenant as orgID too and never trust the entity:
//     an empty orgID, or an entity whose OrgID differs from it, is
//     model.ErrInvalid. A driver sets its tenant context (for example the
//     PostgreSQL app.current_org_id) from orgID only.
//
//   - Lists take a model.PageRequest (size clamped to model.MaxPageSize) and
//     return a model.Page whose NextCursor is empty on the last page. A
//     malformed cursor yields model.ErrInvalid. Lists are keyset-paged on
//     (timestamp, ID), so create and append methods reject an entity whose
//     CreatedAt or OccurredAt is the zero time with model.ErrInvalid, and
//     cursors must encode any representable time losslessly.
//
//   - Enumerations (streams, statuses, reasons) are validated on write; an
//     unknown value is model.ErrInvalid.
//
//   - Writes that must be atomic together (the message row, its outbox
//     entry and the idempotency completion of SendMessage) run inside
//     Transactor.InTenantTx; outside a transaction every call is its own
//     unit of work.
//
// Every store port and the Transactor have a contract suite in ports/porttest
// that each driver runs.
package ports

import (
	"context"
	"io"
	"net/netip"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// Clock is the time source of the Mail Core (re-exported so use cases depend
// only on ports).
type Clock = clock.Clock

// OrganizationStore persists tenants. Organizations are platform rows: the
// methods are not tenant-scoped.
type OrganizationStore interface {
	// CreateOrganization stores org. Errors: ErrConflict when the ID or slug
	// exists; ErrInvalid when ID or slug is empty or CreatedAt is zero.
	CreateOrganization(ctx context.Context, org model.Organization) error
	// GetOrganization returns the organization. Errors: ErrNotFound.
	GetOrganization(ctx context.Context, id model.OrgID) (model.Organization, error)
	// UpdateOrganization applies the non-nil fields of update and returns
	// the organization. Errors: ErrNotFound; ErrInvalid for an empty or
	// longer than model.MaxOrganizationNameLen name or retention days
	// outside 0 to model.MaxBodyRetentionDays.
	UpdateOrganization(ctx context.Context, id model.OrgID, update model.OrganizationUpdate) (model.Organization, error)
	// SuspendOrganization suspends the organization and returns it: the
	// trust tier becomes suspended (the tier it had is remembered), and
	// SuspendedAt and the code are recorded. Suspending a suspended
	// organization changes nothing (the first time and code stay).
	// Errors: ErrNotFound; ErrInvalid for an unknown code or a zero at.
	SuspendOrganization(ctx context.Context, id model.OrgID, code model.SuspensionCode, at time.Time) (model.Organization, error)
	// ResumeOrganization lifts a suspension and returns the organization:
	// the remembered trust tier is restored unless a deletion request still
	// holds the organization. Resuming an organization that is not
	// suspended changes nothing. Errors: ErrNotFound.
	ResumeOrganization(ctx context.Context, id model.OrgID) (model.Organization, error)
	// MarkOrganizationDeleted records the owner's deletion request at at and
	// locks the organization like a suspension does; it keeps its data until
	// PurgeOrganization removes it model.DeletionGracePeriod later. Marking
	// a pending deletion again keeps the original time, so the grace period
	// is never extended. Errors: ErrNotFound; ErrInvalid for a zero at.
	MarkOrganizationDeleted(ctx context.Context, id model.OrgID, at time.Time) (model.Organization, error)
	// RestoreOrganization cancels a pending deletion and returns the
	// organization; the trust tier returns unless a suspension holds it.
	// Restoring an organization with no pending deletion changes nothing.
	// Errors: ErrNotFound.
	RestoreOrganization(ctx context.Context, id model.OrgID) (model.Organization, error)
	// SetOrganizationPlan assigns the plan named plan (a plan of the
	// internal/core/plan catalog; the caller validates the name) and returns
	// the organization. Errors: ErrNotFound; ErrInvalid for an empty name or
	// one longer than model.MaxPlanNameLen.
	SetOrganizationPlan(ctx context.Context, id model.OrgID, plan string) (model.Organization, error)
}

// MaxOrganizationPurgeBatch bounds the organizations one
// ListPurgeableOrganizations call returns.
const MaxOrganizationPurgeBatch = 100

// OrganizationPurgeStore lists and removes the organizations whose deletion
// grace period has passed (docs/COMPLIANCE.md §3). It serves the purge job,
// a platform worker spanning every organization.
type OrganizationPurgeStore interface {
	// ListPurgeableOrganizations returns up to limit organizations whose
	// deletion was requested at or before deletedBefore, oldest first. It
	// changes nothing. Errors: ErrInvalid for limit <= 0 or a zero
	// deletedBefore.
	ListPurgeableOrganizations(ctx context.Context, deletedBefore time.Time, limit int) ([]model.OrgID, error)
	// ListBodies returns up to limit messages of the organization that still
	// have a body (BlobKey set), by ID, so the purge can delete the bodies
	// from the blob store and mark them purged (RetentionStore) before the
	// rows go. It changes nothing. Errors: ErrInvalid for limit <= 0.
	ListBodies(ctx context.Context, id model.OrgID, limit int) ([]model.PurgeCandidate, error)
	// PurgeOrganization deletes the organization and every row of it,
	// message bodies stored in the database included, except its audit
	// log and the identity event trail, which outlive it. It deletes
	// nothing unless the organization's deletion was requested at or before
	// deletedBefore, and reports whether it deleted the organization: a
	// restored or already purged organization is false, not an error.
	// Errors: ErrInvalid for a zero deletedBefore.
	PurgeOrganization(ctx context.Context, id model.OrgID, deletedBefore time.Time) (bool, error)
	// ListPurgedOrganizations returns up to limit purged organizations
	// whose external data (what services other than the core keep about
	// them) is not yet reported removed, oldest purge first. PurgeOrganization
	// records an organization here in the transaction that deletes it, so
	// none is missed. It changes nothing. Errors: ErrInvalid for limit <= 0.
	ListPurgedOrganizations(ctx context.Context, limit int) ([]model.OrgID, error)
	// CompleteOrganizationCleanup records that the external data of a purged
	// organization is removed, and reports whether it was pending: a repeat
	// or an organization that was never purged is false, not an error.
	CompleteOrganizationCleanup(ctx context.Context, id model.OrgID) (bool, error)
}

// CredentialStore persists API, SMTP and MCP credentials.
type CredentialStore interface {
	// CreateCredential stores c in orgID. Errors: ErrNotFound when the
	// organization does not exist; ErrConflict when c.ID or c.KeyID already
	// exists (key ids are globally unique); ErrInvalid when ID or KeyID is
	// empty or c.OrgID != orgID.
	CreateCredential(ctx context.Context, orgID model.OrgID, c model.Credential) error
	// GetCredentialByKeyID returns the credential with the public key id,
	// revoked or not, for authentication. It is the only lookup that is not
	// tenant-scoped, because the tenant is unknown before authentication.
	// Errors: ErrNotFound.
	GetCredentialByKeyID(ctx context.Context, keyID string) (model.Credential, error)
	// GetCredential returns one credential of orgID. Errors: ErrNotFound.
	GetCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID) (model.Credential, error)
	// RevokeCredential sets RevokedAt to at and returns the credential.
	// Revoking a revoked credential keeps the original RevokedAt and returns
	// it unchanged. Errors: ErrNotFound.
	RevokeCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID, at time.Time) (model.Credential, error)
	// TouchCredential records a successful authentication at at (LastUsedAt
	// never moves backwards). Errors: ErrNotFound.
	TouchCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID, at time.Time) error
	// RevokeDomainCredentials revokes, at at, every credential of orgID
	// that is bound to the domain and not revoked yet, and returns their
	// IDs (empty when there is none), so the caller can invalidate their
	// cached authentications once the transaction commits.
	RevokeDomainCredentials(ctx context.Context, orgID model.OrgID, domainID model.DomainID, at time.Time) ([]model.CredentialID, error)
	// ListCredentials returns orgID's credentials, newest first. Revoked
	// credentials are included only when includeRevoked is true.
	ListCredentials(ctx context.Context, orgID model.OrgID, includeRevoked bool, page model.PageRequest) (model.Page[model.Credential], error)
}

// DomainStore persists sending domains and their DNS check state.
type DomainStore interface {
	// CreateDomain stores d in orgID. Errors: ErrNotFound when the
	// organization does not exist; ErrConflict when d.ID exists or d.Name is
	// registered by any organization; ErrInvalid when ID or Name is empty or
	// d.OrgID != orgID.
	CreateDomain(ctx context.Context, orgID model.OrgID, d model.Domain) error
	// GetDomain returns one domain of orgID. Errors: ErrNotFound.
	GetDomain(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, error)
	// LockDomain returns the domain like GetDomain and, inside InTenantTx,
	// locks it until the transaction ends: a concurrent LockDomain or write
	// of the domain row waits, and the returned state is the latest
	// committed one. Writers that decide a status from the domain's state
	// read it this way, so two checks never overwrite each other's result
	// from a stale read. Outside a transaction it is GetDomain. Errors:
	// ErrNotFound.
	LockDomain(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, error)
	// GetDomainByName returns orgID's domain with the normalized name.
	// Errors: ErrNotFound (also when another organization owns the name).
	GetDomainByName(ctx context.Context, orgID model.OrgID, name string) (model.Domain, error)
	// LookupDomainByName returns the domain with the normalized name,
	// whichever organization owns it. It serves the MTA-STS policy host of
	// the edge, a platform lookup in which the tenant is unknown until the
	// domain is found; inside InTenantTx it only sees that organization's
	// domains. The result's DKIMMode is not read (empty): reload the domain
	// with GetDomain for it. Errors: ErrNotFound.
	LookupDomainByName(ctx context.Context, name string) (model.Domain, error)
	// ListDomains returns orgID's domains, newest first.
	ListDomains(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Domain], error)
	// UpdateDomainStatus sets the status and returns the domain. The first
	// transition to model.DomainActive sets VerifiedAt to at. Errors:
	// ErrNotFound; ErrInvalid for an unknown status.
	UpdateDomainStatus(ctx context.Context, orgID model.OrgID, id model.DomainID, status model.DomainStatus, at time.Time) (model.Domain, error)
	// SetDKIMMode sets where the domain's DKIM records are published and
	// returns the domain. Errors: ErrNotFound; ErrInvalid for an unknown
	// mode.
	SetDKIMMode(ctx context.Context, orgID model.OrgID, id model.DomainID, mode model.DKIMMode) (model.Domain, error)
	// SetTrackingEnabled turns click and open tracking on or off for the
	// domain and returns it. It does not check the preconditions of turning
	// it on (the domain service does). Errors: ErrNotFound.
	SetTrackingEnabled(ctx context.Context, orgID model.OrgID, id model.DomainID, enabled bool) (model.Domain, error)
	// SetBIMI sets the domain's BIMI logo and certificate URLs (empty means
	// not set) and returns the domain. It does not validate them (the domain
	// service does). Errors: ErrNotFound.
	SetBIMI(ctx context.Context, orgID model.OrgID, id model.DomainID, logoURL, certificateURL string) (model.Domain, error)
	// SetTrackingCertificateReady records whether a certificate for the
	// domain's tracking host is installed and returns the domain. It serves
	// platform staff. Errors: ErrNotFound.
	SetTrackingCertificateReady(ctx context.Context, orgID model.OrgID, id model.DomainID, ready bool) (model.Domain, error)
	// PutDNSChecks replaces the stored check results of a domain. Errors:
	// ErrNotFound.
	PutDNSChecks(ctx context.Context, orgID model.OrgID, id model.DomainID, checks []model.DNSCheck) error
	// ListDNSChecks returns the stored check results in the order they were
	// put (empty before the first check). Errors: ErrNotFound.
	ListDNSChecks(ctx context.Context, orgID model.OrgID, id model.DomainID) ([]model.DNSCheck, error)
	// PutDKIMKey stores k for its domain, replacing the key with the same
	// (selector, algorithm), rotation times included. A domain has at most
	// one pending key per algorithm. Errors: ErrNotFound when the domain
	// does not exist in orgID; ErrConflict when k is pending and the domain
	// already has another pending key of k.Algorithm; ErrInvalid when
	// model.CheckDKIMKey rejects k (k.OrgID != orgID, Selector or PublicKey
	// empty, Algorithm or Status unknown, CreatedAt zero, PrivateKeySealed
	// empty on a key that is not erased, or an erased key that is not
	// retired or still has a private key).
	PutDKIMKey(ctx context.Context, orgID model.OrgID, k model.DKIMKey) error
	// ListDKIMKeys returns the domain's keys ordered by CreatedAt, then
	// selector, then algorithm (empty when none). Errors: ErrNotFound.
	ListDKIMKeys(ctx context.Context, orgID model.OrgID, id model.DomainID) ([]model.DKIMKey, error)
	// DeleteDomain deletes the domain with everything that hangs off it:
	// DNS checks, DKIM keys, the DNS provider connection, inbound settings,
	// received DMARC and TLS reports. Suppressions are organization-wide
	// and stay; so does the message ledger. The name becomes free for any
	// organization. Errors: ErrNotFound.
	DeleteDomain(ctx context.Context, orgID model.OrgID, id model.DomainID) error
	// ClaimDomainChecks leases up to limit domains that are due for a DNS
	// check at now: status pending (created at or after pendingSince),
	// active or degraded_dns, with NextCheckAt zero or not after now. Never
	// checked domains come first, then the earliest due, then by ID. It
	// sets NextCheckAt to now+lease (the claim) and returns the updated
	// domains. Concurrent claims never return the same domain while its
	// lease runs. It serves the DNS reconciler, a platform worker, and spans
	// every organization (inside InTenantTx it only sees that
	// organization's domains). The domains' DKIMMode is not read (empty):
	// reload a domain with GetDomain for it. Errors: ErrInvalid for limit
	// <= 0, lease <= 0 or a zero now.
	ClaimDomainChecks(ctx context.Context, now time.Time, lease time.Duration, pendingSince time.Time, limit int) ([]model.Domain, error)
	// ListDKIMRotationDue returns up to q.Limit domains, ordered by ID and
	// after q.After, that have DKIM rotation work (model.DKIMRotationQuery):
	// a pending key, a retired key not erased yet whose RetiredAt is at or
	// before q.RetiredBefore, or status active with no pending key and a
	// newest active key whose ActiveSince is at or before q.ActiveBefore.
	// It only reads. It serves the DKIM rotator, a platform worker, and
	// spans every organization (inside InTenantTx it only sees that
	// organization's domains). Errors: ErrInvalid when q.Validate fails.
	ListDKIMRotationDue(ctx context.Context, q model.DKIMRotationQuery) ([]model.DKIMRotationRef, error)
	// ScheduleDomainCheck records the outcome of a scheduled check: it sets
	// LastCheckedAt, NextCheckAt and CheckFailures, but only while the
	// domain's NextCheckAt still equals s.Claim. Errors: ErrNotFound;
	// ErrConflict when the claim no longer holds (another reconciler took
	// the domain over); ErrInvalid when a time is zero or Failures < 0.
	ScheduleDomainCheck(ctx context.Context, orgID model.OrgID, id model.DomainID, s model.DomainCheckSchedule) error
	// SetOwnershipMissingSince records when the ownership record of the
	// domain was first found missing; the zero time clears it. It returns
	// the domain. Errors: ErrNotFound.
	SetOwnershipMissingSince(ctx context.Context, orgID model.OrgID, id model.DomainID, since time.Time) (model.Domain, error)
	// PauseDomain sets the status to paused with reason (for example
	// model.PausedOwnershipLost) and returns the domain. UpdateDomainStatus
	// to any other status, or to paused without a reason, clears the reason.
	// Errors: ErrNotFound; ErrInvalid for an empty or over-long reason.
	PauseDomain(ctx context.Context, orgID model.OrgID, id model.DomainID, reason string) (model.Domain, error)
	// ListUnverifiedDomains returns up to limit domains, oldest first, that
	// never became active (VerifiedAt zero), are not suspended and were
	// created before cutoff. It only reads, spans every organization
	// (inside InTenantTx it only sees that organization's domains) and
	// serves the release job, a platform worker. Errors: ErrInvalid for
	// limit <= 0 or a zero cutoff.
	ListUnverifiedDomains(ctx context.Context, cutoff time.Time, limit int) ([]model.DomainRef, error)
	// CreateDomainClaim stores claim for its organization. Errors:
	// ErrNotFound when the organization does not exist; ErrConflict when the
	// organization already has a claim on the name; ErrInvalid for an empty
	// field, a zero time or ExpiresAt not after CreatedAt.
	CreateDomainClaim(ctx context.Context, orgID model.OrgID, claim model.DomainClaim) error
	// GetDomainClaim returns orgID's claim by ID. Errors: ErrNotFound.
	GetDomainClaim(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.DomainClaim, error)
	// GetDomainClaimByName returns orgID's claim on the normalized name.
	// Errors: ErrNotFound.
	GetDomainClaimByName(ctx context.Context, orgID model.OrgID, name string) (model.DomainClaim, error)
	// DeleteDomainClaim removes orgID's claim. Errors: ErrNotFound.
	DeleteDomainClaim(ctx context.Context, orgID model.OrgID, id model.DomainID) error
	// ExpireDomainClaims deletes up to limit claims whose ExpiresAt is at or
	// before now, across every organization (inside InTenantTx: that
	// organization's), and returns how many it deleted. It serves the
	// release job, a platform worker. Errors: ErrInvalid for limit <= 0 or
	// a zero now.
	ExpireDomainClaims(ctx context.Context, now time.Time, limit int) (int, error)
}

// DomainDisputeStore keeps domain disputes. A dispute lives in the tenant of
// the organization that opened it; the staff reads (GetDomainDispute,
// ListDomainDisputes) span every organization and serve the staff console, a
// platform caller. The contract suite is porttest.RunDomainDisputeStoreSuite.
type DomainDisputeStore interface {
	// CreateDomainDispute stores dispute (status open) for its organization.
	// Errors: ErrNotFound when the organization does not exist; ErrConflict
	// when the organization already has an open dispute on the name;
	// ErrInvalid for an empty field, an over-long contact or a zero time.
	CreateDomainDispute(ctx context.Context, orgID model.OrgID, dispute model.DomainDispute) error
	// GetOpenDomainDisputeByName returns orgID's open dispute on the
	// normalized name. Errors: ErrNotFound.
	GetOpenDomainDisputeByName(ctx context.Context, orgID model.OrgID, name string) (model.DomainDispute, error)
	// CountOpenDomainDisputes returns how many open disputes orgID has.
	CountOpenDomainDisputes(ctx context.Context, orgID model.OrgID) (int, error)
	// ResolveDomainDispute records the decision on orgID's open dispute and
	// returns it. Errors: ErrNotFound when it does not exist or is already
	// resolved; ErrInvalid when resolution is incomplete.
	ResolveDomainDispute(ctx context.Context, orgID model.OrgID, id model.DisputeID, resolution model.DisputeResolution) (model.DomainDispute, error)
	// GetDomainDispute returns one dispute whichever organization opened it
	// (inside InTenantTx: that organization's). Errors: ErrNotFound.
	GetDomainDispute(ctx context.Context, id model.DisputeID) (model.DomainDispute, error)
	// ListDomainDisputes returns the disputes of q.Status (all when empty)
	// across every organization, oldest first, after q.After. Errors:
	// ErrInvalid when q is invalid.
	ListDomainDisputes(ctx context.Context, q model.DomainDisputeQuery) ([]model.DomainDispute, error)
}

// PlanEvents receives the plan changes of organizations (by staff, by the
// billing provider or for non-payment). It is called inside the transaction
// that changes the plan, with that transaction's stores, so a webhook is
// enqueued exactly when the change commits; returning an error rolls the
// change back. Implementations must not call InTenantTx.
type PlanEvents interface {
	// PlanChanged reports one change.
	PlanChanged(ctx context.Context, tx Stores, change model.PlanChange) error
}

// DomainEvents receives the status transitions of sending domains (pending
// -> active, active -> degraded_dns, degraded_dns -> active), whether a
// customer's verification or the DNS reconciler caused them. It is called
// inside the transaction that commits the transition, with that
// transaction's stores, so an implementation can enqueue a webhook
// atomically with the change; returning an error rolls the transition back.
// Implementations must not call InTenantTx.
type DomainEvents interface {
	// DomainStatusChanged reports one transition.
	DomainStatusChanged(ctx context.Context, tx Stores, change model.DomainStatusChange) error
	// DomainEnded reports a domain that left its organization without that
	// organization deleting it (released, taken over or transferred), in the
	// transaction that removed it.
	DomainEnded(ctx context.Context, tx Stores, end model.DomainEnd) error
}

// ReputationEvents receives circuit-breaker transitions
// (docs/DELIVERABILITY.md §5). It is called inside the tenant transaction
// that audits the transition, with that transaction's stores, so a webhook
// is enqueued exactly when the audit entry commits. Implementations must
// not call InTenantTx.
type ReputationEvents interface {
	// BreakerChanged reports one transition.
	BreakerChanged(ctx context.Context, tx Stores, change model.BreakerChange) error
}

// MaxSuppressionLookup bounds the addresses of one FindSuppressions call.
const MaxSuppressionLookup = 1000

// SuppressionStore persists suppression lists: per-tenant entries and
// platform-wide entries (OrgID empty: global hard bounces, spam traps) that
// block every tenant (docs/DELIVERABILITY.md §2 gate 5). Addresses are
// compared case-insensitively (citext); callers pass model.NormalizeEmail
// output.
//
// Mapping to the PLAN.md §3 suppression_list table: the table has a stream
// column ('all' for model.StreamAll) and its unique key is (org_id,
// domain_id, email, stream) NULLS NOT DISTINCT. Platform-wide rows have
// org_id NULL and stream 'all'. domain_id stays NULL for every row these
// ports write (per-domain entries are not modeled yet). Tenant rows are
// under row-level security; concord_app reads platform rows through a
// SELECT-only policy (org_id IS NULL) and only the platform role writes them.
type SuppressionStore interface {
	// AddSuppression stores s in orgID. Errors: ErrNotFound when the
	// organization does not exist; ErrConflict when s.ID exists or an entry
	// for the same (email, stream) exists; ErrInvalid when ID or Email is
	// empty, s.OrgID != orgID, or Stream (StreamAll or a concrete stream) or
	// Reason is unknown.
	AddSuppression(ctx context.Context, orgID model.OrgID, s model.Suppression) error
	// FindSuppression returns the entry that blocks sending from orgID to
	// email on stream, preferring, in order: orgID's entry for exactly that
	// stream, orgID's every-stream entry (StreamAll), a platform-wide entry.
	// With stream == StreamAll any entry for the address matches. Errors:
	// ErrNotFound.
	FindSuppression(ctx context.Context, orgID model.OrgID, email string, stream model.Stream) (model.Suppression, error)
	// FindSuppressions is FindSuppression for many addresses in one round
	// trip (the recipients of one message). The result maps each suppressed
	// address, as passed, to its blocking entry; addresses that are not
	// suppressed are absent. Errors: ErrInvalid for more than
	// MaxSuppressionLookup addresses.
	FindSuppressions(ctx context.Context, orgID model.OrgID, emails []string, stream model.Stream) (map[string]model.Suppression, error)
	// RemoveSuppression deletes orgID's entry for exactly (email, stream);
	// platform-wide entries are not affected. Errors: ErrNotFound.
	RemoveSuppression(ctx context.Context, orgID model.OrgID, email string, stream model.Stream) error
	// ListSuppressions returns orgID's entries matching filter, newest first
	// (platform-wide entries are not listed).
	ListSuppressions(ctx context.Context, orgID model.OrgID, filter model.SuppressionFilter, page model.PageRequest) (model.Page[model.Suppression], error)
	// AddGlobalSuppression stores a platform-wide entry. It is a platform
	// operation (bounce processing, operators), never reached with a tenant's
	// credentials. Errors: ErrConflict when s.ID exists or a platform-wide
	// entry for the address exists; ErrInvalid when ID or Email is empty,
	// s.OrgID is set, Stream is not StreamAll, Reason is unknown or
	// CreatedAt is zero.
	AddGlobalSuppression(ctx context.Context, s model.Suppression) error
	// RemoveGlobalSuppression deletes the platform-wide entry for email.
	// Errors: ErrNotFound.
	RemoveGlobalSuppression(ctx context.Context, email string) error
}

// MaxContactUpsertBatch bounds one UpsertContacts call.
const MaxContactUpsertBatch = model.MaxContactBatch

// ContactStore persists marketing contacts, audiences and import jobs
// (PLAN.md §3 block 14: contacts, audiences, audience_members; the import
// jobs table is an addition). Contacts are personal data: an address,
// attributes and the consent provenance. Addresses compare
// case-insensitively (citext); callers pass model.NormalizeEmail output.
// Every method is scoped to one organization.
type ContactStore interface {
	// UpsertContacts creates or updates contacts by address in one atomic
	// step and returns the stored contacts in input order. An existing
	// contact keeps its ID, status, double opt-in time and creation time;
	// its attributes, timezone and consent provenance are replaced. A new
	// contact takes the input's ID and status. Duplicate addresses in one
	// call are ErrInvalid. Errors: ErrNotFound when the organization does
	// not exist; ErrInvalid for an empty or oversized batch (at most
	// MaxContactUpsertBatch), an empty address, ID, unknown status, a zero
	// time, or a consent source or time missing.
	UpsertContacts(ctx context.Context, orgID model.OrgID, contacts []model.ContactUpsert) ([]model.ContactUpsertResult, error)
	// GetContact returns the contact. Errors: ErrNotFound.
	GetContact(ctx context.Context, orgID model.OrgID, id model.ContactID) (model.Contact, error)
	// FindContactByEmail returns the contact with the address. Errors:
	// ErrNotFound.
	FindContactByEmail(ctx context.Context, orgID model.OrgID, email string) (model.Contact, error)
	// ListContacts returns the contacts matching filter, newest first
	// (by creation time, then ID). Errors: ErrNotFound when the filter
	// names an audience that does not exist; ErrInvalid for an invalid
	// segment or status, or a malformed cursor.
	ListContacts(ctx context.Context, orgID model.OrgID, filter model.ContactFilter, page model.PageRequest) (model.Page[model.Contact], error)
	// CountContacts returns how many contacts match filter. Errors as
	// ListContacts.
	CountContacts(ctx context.Context, orgID model.OrgID, filter model.ContactFilter) (int, error)
	// SetContactStatus moves a contact to another status when
	// model.ContactStatus.CanTransition allows it, in one conditional
	// update: concurrent changes never skip a rule. Changing to the current
	// status succeeds and writes nothing but the optional confirmation and
	// consent. Errors: ErrNotFound; ErrConflict when the move is not
	// allowed; ErrInvalid for an unknown status or a zero time.
	SetContactStatus(ctx context.Context, orgID model.OrgID, id model.ContactID, change model.ContactStatusChange) (model.Contact, error)
	// SetContactStatusByEmail is SetContactStatus for the address of a
	// delivery event (unsubscribe, bounce, complaint). It reports whether
	// a contact changed: an unknown address, a move the rules forbid (for
	// example from complained) and a contact already in the status are all
	// (false, nil).
	SetContactStatusByEmail(ctx context.Context, orgID model.OrgID, email string, to model.ContactStatus, at time.Time) (bool, error)
	// DeleteContact deletes the contact and its audience memberships.
	// Errors: ErrNotFound.
	DeleteContact(ctx context.Context, orgID model.OrgID, id model.ContactID) error
	// DeleteContactByEmail is DeleteContact for an address (erasure
	// requests); it reports whether a contact existed.
	DeleteContactByEmail(ctx context.Context, orgID model.OrgID, email string) (bool, error)

	// CreateAudience stores a. Errors: ErrNotFound when the organization
	// does not exist; ErrConflict when the ID or the name exists; ErrInvalid
	// when a.Validate fails or a time is zero.
	CreateAudience(ctx context.Context, orgID model.OrgID, a model.Audience) error
	// UpdateAudience renames an audience and replaces the filter of a
	// segment; the kind never changes. Errors: ErrNotFound; ErrConflict
	// when the name exists; ErrInvalid.
	UpdateAudience(ctx context.Context, orgID model.OrgID, a model.Audience) (model.Audience, error)
	// GetAudience returns the audience. Errors: ErrNotFound.
	GetAudience(ctx context.Context, orgID model.OrgID, id model.AudienceID) (model.Audience, error)
	// ListAudiences returns the audiences, newest first.
	ListAudiences(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Audience], error)
	// DeleteAudience deletes the audience and its memberships; the contacts
	// stay. Errors: ErrNotFound.
	DeleteAudience(ctx context.Context, orgID model.OrgID, id model.AudienceID) error
	// AddAudienceMembers adds contacts to a static audience and returns how
	// many were new (contacts already members are skipped). Errors:
	// ErrNotFound when the audience or any contact does not exist in the
	// organization (nothing is added); ErrInvalid for a segment audience, an
	// empty list or more than model.MaxAudienceMembersPerCall contacts.
	AddAudienceMembers(ctx context.Context, orgID model.OrgID, id model.AudienceID, contacts []model.ContactID, at time.Time) (int, error)
	// RemoveAudienceMembers removes contacts from a static audience and
	// returns how many were members. Errors: ErrNotFound for the audience;
	// ErrInvalid as AddAudienceMembers.
	RemoveAudienceMembers(ctx context.Context, orgID model.OrgID, id model.AudienceID, contacts []model.ContactID) (int, error)

	// CreateImportJob stores a queued import job (due at job.CreatedAt).
	// Errors: ErrNotFound when the organization does not exist; ErrConflict
	// when the ID exists; ErrInvalid.
	CreateImportJob(ctx context.Context, orgID model.OrgID, job model.ImportJob) error
	// GetImportJob returns the job. Errors: ErrNotFound.
	GetImportJob(ctx context.Context, orgID model.OrgID, id model.ImportJobID) (model.ImportJob, error)
	// ClaimImportJobs leases up to limit jobs that are queued or whose lease
	// has ended at now, oldest lease first: it counts the attempt, marks
	// them running and sets the lease to now+lease. It serves the import
	// runner, a platform worker, and spans every organization (inside
	// InTenantTx it only sees that organization's jobs). Errors: ErrInvalid
	// for limit <= 0 or lease <= 0.
	ClaimImportJobs(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.ImportJob, error)
	// SaveImportJob writes the progress or the outcome of a claimed job
	// (status, counts, errors, failure code, finish time and the lease), but
	// only while job.Attempts still equals the stored attempts: a runner
	// whose claim was lost changes nothing. Errors: ErrNotFound when the job
	// does not exist or the claim was lost.
	SaveImportJob(ctx context.Context, orgID model.OrgID, job model.ImportJob) error
}

// MessageStore is the message ledger and event timeline.
type MessageStore interface {
	// CreateMessage stores m with its recipients in orgID. Errors:
	// ErrNotFound when the organization does not exist; ErrConflict when m.ID
	// exists; ErrInvalid when ID is empty, m.OrgID != orgID or Stream is not
	// a concrete stream.
	CreateMessage(ctx context.Context, orgID model.OrgID, m model.Message) error
	// GetMessage returns one message of orgID with its recipients. Errors:
	// ErrNotFound.
	GetMessage(ctx context.Context, orgID model.OrgID, id model.MessageID) (model.Message, error)
	// AppendEvents stores events of one or more messages of orgID atomically
	// and moves each addressed recipient to the event's status
	// (model.EventType.RecipientStatus) when the event is not older than the
	// recipient's last event. An event whose ID already exists is skipped,
	// so redelivered batches are harmless. Errors: ErrNotFound when a
	// message does not exist in orgID (nothing is stored); ErrInvalid when
	// an event has an empty ID or an OrgID other than orgID.
	AppendEvents(ctx context.Context, orgID model.OrgID, events []model.Event) error
	// ListMessageEvents returns a message's events oldest first (by
	// OccurredAt, then ID). Errors: ErrNotFound when the message does not
	// exist in orgID.
	ListMessageEvents(ctx context.Context, orgID model.OrgID, id model.MessageID, page model.PageRequest) (model.Page[model.Event], error)
}

// IdempotencyStore implements reserve/complete idempotency for mutating RPCs.
// Keys are scoped by (orgID, operation, key).
//
// A record has two separate lifetimes:
//
//   - Lease: Reserve stores an in-progress record that blocks duplicates
//     until now+lease (model.IdempotencyLease, longer than any request
//     deadline). If the request crashes or hangs, the key is free again
//     once the lease ends, and the next Reserve takes it over.
//   - Retention: Complete stores the response and keeps it for replay until
//     completion time + retention (model.IdempotencyTTL, 24 h).
//
// Complete and Release take the reservation returned by Reserve and act only
// while that exact reservation (model.IdempotencyRecord.SameReservation)
// still holds the key, so a request whose lease ran out can never complete
// or release a retry's reservation. Call Complete in the same transaction
// (Transactor) as the writes it covers.
type IdempotencyStore interface {
	// Reserve claims (orgID, operation, key) for a request with hash.
	//
	//   - No live record (absent or expired at now): a new in-progress record
	//     with CreatedAt == now and ExpiresAt == now+lease is stored and
	//     returned with reserved == true.
	//   - A live record with the same hash: it is returned with reserved ==
	//     false; State tells the caller to replay the stored response
	//     (completed) or to report a concurrent duplicate (in progress).
	//   - A live record with a different hash: model.ErrIdempotencyConflict.
	//
	// Concurrent calls for one key are atomic: exactly one reserves it.
	// Errors also: ErrInvalid for an empty key or operation, or lease <= 0.
	Reserve(ctx context.Context, orgID model.OrgID, operation, key string, hash model.RequestHash, now time.Time, lease time.Duration) (rec model.IdempotencyRecord, reserved bool, err error)
	// Complete stores the response of reservation, marks it completed and
	// sets ExpiresAt to now+retention. Errors: ErrNotFound when reservation no
	// longer holds the key (released, lease expired at now, or taken over);
	// ErrConflict when it is already completed; ErrInvalid when retention <=
	// 0 or reservation.OrgID != orgID.
	Complete(ctx context.Context, orgID model.OrgID, reservation model.IdempotencyRecord, resourceID string, response []byte, now time.Time, retention time.Duration) error
	// Release deletes reservation after a failed request so the client may
	// retry at once; an expired lease that was not taken over is released
	// too. Errors: ErrNotFound when reservation no longer holds the key
	// (released or taken over); ErrConflict when it is completed (completed
	// results are never released); ErrInvalid when reservation.OrgID !=
	// orgID.
	Release(ctx context.Context, orgID model.OrgID, reservation model.IdempotencyRecord) error
}

// AuditStore is the append-only audit log.
type AuditStore interface {
	// AppendAudit stores e in orgID. Errors: ErrNotFound when the
	// organization does not exist; ErrConflict when e.ID exists; ErrInvalid
	// when ID is empty or e.OrgID != orgID.
	AppendAudit(ctx context.Context, orgID model.OrgID, e model.AuditEvent) error
	// ListAudit returns orgID's events, newest first (by OccurredAt, then ID).
	ListAudit(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.AuditEvent], error)
}

// OutboxStore is the transactional outbox (PLAN.md §3 11b, ADR-010).
// SendMessage enqueues an entry in the same transaction that stores the
// message; when the Dispatcher accepts the message right away the entry is
// acknowledged, otherwise a relay claims it later, calls Dispatcher.Dispatch
// and acknowledges it. Dispatch is therefore at least once; the queue
// de-duplicates by message ID.
//
// Mapping to the PLAN.md outbox_messages table: nats_msg_id holds the message
// ID, nats_subject is derived from Stream, and the claim adds two columns
// (attempts, lease_until) in the migration that creates the table.
type OutboxStore interface {
	// Enqueue stores e in orgID. Errors: ErrNotFound when the message does
	// not exist in orgID; ErrConflict when an entry for e.MessageID exists;
	// ErrInvalid when e.OrgID != orgID, Stream is not a concrete stream or
	// CreatedAt is zero.
	Enqueue(ctx context.Context, orgID model.OrgID, e model.OutboxEntry) error
	// Claim leases up to limit entries whose lease has ended at now, oldest
	// first (by CreatedAt, then MessageID): it sets LeaseUntil to now+lease,
	// increments Attempts and returns the updated entries. Concurrent claims
	// never return the same entry while its lease runs. It serves the relay,
	// a platform worker, and spans every organization (inside InTenantTx it
	// only sees that organization's entries). Errors: ErrInvalid for limit
	// <= 0 or lease <= 0.
	Claim(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.OutboxEntry, error)
	// Ack deletes the entry of a dispatched message. Errors: ErrNotFound.
	Ack(ctx context.Context, orgID model.OrgID, messageID model.MessageID) error
}

// MaxWebhookEndpoints bounds the endpoints of one organization
// (CreateWebhookEndpoint enforces it); it also bounds
// ListSubscribedWebhookEndpoints.
const MaxWebhookEndpoints = 20

// MaxWebhookDeliveriesPerEnqueue bounds one EnqueueWebhookDeliveries call.
const MaxWebhookDeliveriesPerEnqueue = 1000

// WebhookStore persists customer webhook endpoints and their deliveries
// (PLAN.md §3 webhook_endpoints, webhook_deliveries). Deliveries are a
// transactional outbox: they are enqueued in the same transaction that
// records the event, claimed by the webhook dispatcher (a platform worker)
// and completed with the outcome of each attempt.
//
// Mapping to the PLAN.md tables: webhook_endpoints adds failing_since;
// webhook_deliveries adds event_id. A claim moves next_retry_at to the end
// of its lease, so next_retry_at is both the due time and the lease.
type WebhookStore interface {
	// CreateWebhookEndpoint stores e in orgID. The organization's endpoint
	// count is checked atomically with the insert: concurrent creates never
	// exceed MaxWebhookEndpoints. Errors: ErrNotFound when the
	// organization does not exist; ErrConflict when e.ID exists;
	// ErrInvalid (model.TooManyWebhookEndpoints) when orgID already has
	// MaxWebhookEndpoints endpoints, or when ID or URL is empty, e.OrgID != orgID, Events is
	// empty or holds an unknown type, SecretSealed is empty or CreatedAt is
	// zero.
	CreateWebhookEndpoint(ctx context.Context, orgID model.OrgID, e model.WebhookEndpoint) error
	// GetWebhookEndpoint returns one endpoint of orgID. Errors: ErrNotFound.
	GetWebhookEndpoint(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID) (model.WebhookEndpoint, error)
	// ListWebhookEndpoints returns orgID's endpoints, newest first.
	ListWebhookEndpoints(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.WebhookEndpoint], error)
	// CountWebhookEndpoints returns the number of orgID's endpoints.
	CountWebhookEndpoints(ctx context.Context, orgID model.OrgID) (int, error)
	// ListSubscribedWebhookEndpoints returns orgID's active endpoints
	// subscribed to at least one of types, oldest first, at most
	// MaxWebhookEndpoints. Inside InTenantTx a concurrent
	// DeleteWebhookEndpoint of a listed endpoint waits until the
	// transaction ends, so deliveries enqueued for it in the transaction
	// cannot fail with ErrNotFound.
	ListSubscribedWebhookEndpoints(ctx context.Context, orgID model.OrgID, types []model.WebhookEventType) ([]model.WebhookEndpoint, error)
	// DeleteWebhookEndpoint deletes the endpoint and its deliveries.
	// Errors: ErrNotFound.
	DeleteWebhookEndpoint(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID) error
	// RecordWebhookEndpointHealth records the outcome of an attempt at at,
	// atomically: success clears FailingSince; failure sets FailingSince to
	// at unless it is already set, and when at - FailingSince >=
	// disableAfter it also sets Active to false and DisabledReason to
	// reason (an inactive endpoint stays inactive). It returns the updated
	// endpoint. Errors: ErrNotFound; ErrInvalid for disableAfter <= 0 or a
	// zero at.
	RecordWebhookEndpointHealth(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID, ok bool, at time.Time, disableAfter time.Duration, reason string) (model.WebhookEndpoint, error)
	// EnableWebhookEndpoint makes the endpoint active again: Active is set,
	// DisabledReason and FailingSince are cleared (a new failure run starts
	// from the next failed attempt). Enabling an active endpoint only
	// clears its failure run. It returns the updated endpoint. Errors:
	// ErrNotFound.
	EnableWebhookEndpoint(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID) (model.WebhookEndpoint, error)
	// EnqueueWebhookDeliveries stores ds in orgID atomically (Attempts and
	// LastHTTPCode are stored as zero). Errors:
	// ErrNotFound when an endpoint does not exist in orgID (nothing is
	// stored); ErrConflict when an ID exists; ErrInvalid for more than
	// MaxWebhookDeliveriesPerEnqueue entries, an empty ID or EventID, an
	// OrgID other than orgID, an unknown EventType, a Payload that is not a
	// JSON object, a Status other than pending, or a zero CreatedAt or
	// NextRetryAt.
	EnqueueWebhookDeliveries(ctx context.Context, orgID model.OrgID, ds []model.WebhookDelivery) error
	// GetWebhookDelivery returns one delivery of orgID. Errors: ErrNotFound.
	GetWebhookDelivery(ctx context.Context, orgID model.OrgID, id model.WebhookDeliveryID) (model.WebhookDelivery, error)
	// ListWebhookDeliveries returns an endpoint's deliveries, newest first.
	// Errors: ErrNotFound when the endpoint does not exist in orgID.
	ListWebhookDeliveries(ctx context.Context, orgID model.OrgID, endpointID model.WebhookEndpointID, page model.PageRequest) (model.Page[model.WebhookDelivery], error)
	// ClaimWebhookDeliveries leases up to limit due deliveries (pending or
	// retrying with NextRetryAt <= now), earliest due first (by NextRetryAt,
	// then ID): it sets NextRetryAt to now+lease, increments Attempts and
	// returns the updated deliveries. Concurrent claims never return the
	// same delivery while its lease runs. It serves the dispatcher, a
	// platform worker, and spans every organization (inside InTenantTx it
	// only sees that organization's deliveries). Errors: ErrInvalid for
	// limit <= 0, lease <= 0 or a zero now.
	ClaimWebhookDeliveries(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.WebhookDelivery, error)
	// CompleteWebhookDelivery records the outcome of an attempt and returns
	// the updated delivery. It is fenced by the claim: it applies only
	// while the delivery's Attempts equals res.Attempt and its status is
	// pending or retrying, so a dispatcher whose lease expired cannot
	// overwrite the result of a newer claim. Errors: ErrNotFound when the
	// delivery does not exist in orgID or the claim was lost; ErrInvalid
	// when res.Attempt < 1, res.Status is not delivered, retrying or dlq,
	// or NextRetryAt is zero for retrying (it is ignored otherwise).
	CompleteWebhookDelivery(ctx context.Context, orgID model.OrgID, id model.WebhookDeliveryID, res model.WebhookResult) (model.WebhookDelivery, error)
}

// MaxMeterBatch bounds the messages and the events one MeterUsage call
// rolls up (each).
const MaxMeterBatch = 10000

// UsageStore is the durable usage record (PLAN.md §3 block 17 usage_daily,
// ADR-027): per organization, UTC day and stream. It is written only by
// MeterUsage, which rolls the message ledger up into it; tenants can only
// read it.
//
// Mapping to the PLAN.md usage_daily table: the counters are those of
// model.UsageCounters (PLAN.md's accepted, delivered, bounced and
// complained, plus messages, rejected, suppressed, size_bytes, sent and
// deferred); storage_bytes is added with the mailbox storage snapshot.
// messages and message_events gain a metered_at column that marks the rows
// already counted.
type UsageStore interface {
	// MeterUsage counts up to limit messages and up to limit events that
	// were not metered yet into the usage record and marks them metered, in
	// one atomic step: a message adds to Messages and SizeBytes on the UTC
	// day of its CreatedAt, an event adds to its counter
	// (model.UsageCounters.CountEvent) on the UTC day of its OccurredAt,
	// both under the message's stream. Every message and event is counted
	// exactly once, however often MeterUsage runs and however many callers
	// run it at once (concurrent calls skip each other's rows). Oldest rows
	// are metered first. It serves the usage aggregator, a platform worker,
	// and spans every organization (inside InTenantTx it only meters that
	// organization's rows). Errors: ErrInvalid for limit <= 0 or a zero now.
	MeterUsage(ctx context.Context, now time.Time, limit int) (model.MeterResult, error)
	// ListUsage returns orgID's rows within filter, ordered by day, then
	// stream. Days and streams without traffic have no row. Errors:
	// ErrInvalid when filter is invalid (model.UsageFilter.Validate).
	ListUsage(ctx context.Context, orgID model.OrgID, filter model.UsageFilter) ([]model.UsageDay, error)
}

// MaxPurgeBatch bounds the candidates one ListPurgeableBodies call
// returns.
const MaxPurgeBatch = 10000

// RetentionStore finds and records the purge of message bodies whose
// retention has passed (docs/COMPLIANCE.md §3). The body itself lives in the
// BlobStore; the purge job deletes it there first and then records the
// purge here, so a crash between the two steps leaves a candidate that the
// next pass finishes and a body is never orphaned.
//
// Mapping to the PLAN.md tables: organizations gains tx_body_purge_days
// (0 to model.MaxBodyRetentionDays, default model.DefaultTxBodyPurgeDays)
// and messages gains body_purged_at; a purged message has no blob_key. The
// per-organization retention is not part of model.Organization yet: it is
// set in the database until a settings API exposes it (the memory driver
// has SetTxBodyPurgeDays for tests).
type RetentionStore interface {
	// ListPurgeableBodies returns up to limit messages that still have a
	// body (BlobKey set) and whose body is due at now (model.BodyPurgeDue
	// with the organization's transactional retention): the retention
	// passed and no recipient is queued or deferred, or
	// model.MaxBodyRetentionDays passed whatever the recipients' states.
	// Oldest first (by CreatedAt, then ID). It locks and changes nothing, so
	// concurrent callers may list the same candidates; the purge is
	// idempotent. It serves the purge job, a platform worker, and spans
	// every organization (inside InTenantTx it only lists that
	// organization's messages). At most MaxPurgeBatch are returned.
	// Errors: ErrInvalid for limit <= 0 or a zero now.
	ListPurgeableBodies(ctx context.Context, now time.Time, limit int) ([]model.PurgeCandidate, error)
	// MarkBodyPurged records that the body blobKey of a message of orgID
	// was deleted: BlobKey becomes empty and BodyPurgedAt now. It applies
	// only while the message still points at blobKey, so it is idempotent:
	// a message already purged (or pointing elsewhere) is left unchanged
	// and nil is returned. Errors: ErrNotFound when the message does not
	// exist in orgID; ErrInvalid for an empty blobKey or a zero now.
	MarkBodyPurged(ctx context.Context, orgID model.OrgID, id model.MessageID, blobKey string, now time.Time) error
}

// MaxFeedbackPurgeBatch bounds the reports one PurgeFeedbackReports call
// deletes.
const MaxFeedbackPurgeBatch = 10000

// FeedbackStore keeps the DMARC aggregate and SMTP TLS reports ingested
// for an organization's sending domains (docs/DELIVERABILITY.md §7,
// tenant data under row-level security): one header per report and its
// aggregated rows (DMARC: per source IP; TLS: per policy and result type),
// dated by the UTC day the report's period begins. The contract suite is
// porttest.RunFeedbackStoreSuite.
type FeedbackStore interface {
	// PutDMARCReport stores a DMARC report header (Kind ReportDMARC) and
	// its rows atomically. Errors: ErrConflict when the domain already has
	// a report of the kind with the same Reporter and ReportID (the
	// idempotency key) or the ID exists; ErrNotFound when the domain does
	// not exist in orgID; ErrInvalid for a malformed header, more than
	// model.MaxReportRows rows, a row with an invalid IP, a negative count
	// or pass counts above Messages.
	PutDMARCReport(ctx context.Context, orgID model.OrgID, r model.FeedbackReport, rows []model.DMARCRow) error
	// PutTLSReport stores a TLS report header (Kind ReportTLSRPT) and its
	// rows atomically. Errors as PutDMARCReport (a row needs a policy and
	// a result type).
	PutTLSReport(ctx context.Context, orgID model.OrgID, r model.FeedbackReport, rows []model.TLSRow) error
	// CountFeedbackReports returns how many reports of the domain were
	// received at or after since (the per-domain daily quota).
	CountFeedbackReports(ctx context.Context, orgID model.OrgID, domainID model.DomainID, since time.Time) (int, error)
	// FeedbackStats returns the number of reports of kind whose day is in
	// q's range, and up to maxReporters distinct reporters (sorted).
	FeedbackStats(ctx context.Context, orgID model.OrgID, kind model.ReportKind, q model.FeedbackQuery, maxReporters int) (int64, []string, error)
	// DMARCDays returns the per-day totals of the domain's DMARC rows in q's
	// range (SourceIP unset), oldest first, at most q.Limit.
	DMARCDays(ctx context.Context, orgID model.OrgID, q model.FeedbackQuery) ([]model.DMARCRow, error)
	// DMARCSources returns, per day of q's range, the sums per source IP:
	// at most perDay IPs per day (most messages first, then IP), days
	// oldest first, at most q.Limit rows in all.
	DMARCSources(ctx context.Context, orgID model.OrgID, q model.FeedbackQuery, perDay int) ([]model.DMARCRow, error)
	// TLSResults returns the sums per day, policy type and result type of
	// the domain's TLS rows in q's range, ordered by day, policy type and
	// result type, at most q.Limit.
	TLSResults(ctx context.Context, orgID model.OrgID, q model.FeedbackQuery) ([]model.TLSRow, error)
	// PurgeFeedbackReports deletes up to limit reports (with their rows)
	// whose day is before before, across every organization (inside
	// InTenantTx only that organization's), and returns how many it
	// deleted. Errors: ErrInvalid for limit <= 0 or above
	// MaxFeedbackPurgeBatch, or a zero before.
	PurgeFeedbackReports(ctx context.Context, before time.Time, limit int) (int, error)
}

// DNSConnectionStore persists DNS provider connections (ADR-016,
// PLAN.md §3 dns_provider_connections): one per domain, its credentials
// sealed by the caller. The contract suite is
// porttest.RunDNSConnectionStoreSuite.
type DNSConnectionStore interface {
	// CreateDNSConnection stores a new connection (model.CheckDNSConnection
	// rules). Errors: ErrConflict when the domain already has a connection or
	// the ID exists; ErrNotFound when the domain does not exist in orgID;
	// ErrInvalid for a malformed connection.
	CreateDNSConnection(ctx context.Context, orgID model.OrgID, c model.DNSConnection) error
	// GetDNSConnection returns the connection of a domain. Errors:
	// ErrNotFound.
	GetDNSConnection(ctx context.Context, orgID model.OrgID, domainID model.DomainID) (model.DNSConnection, error)
	// ListDNSConnections lists the organization's connections, newest first.
	ListDNSConnections(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.DNSConnection], error)
	// UpdateDNSConnectionState records the outcome of a provider call on
	// connection id and returns the updated connection. It is keyed by the
	// connection, not the domain, so the outcome of a call made with a
	// connection that was since deleted and replaced is never written onto
	// the replacement. A zero AppliedAt keeps LastAppliedAt. Errors:
	// ErrNotFound (also for a deleted connection); ErrInvalid for an
	// invalid state.
	UpdateDNSConnectionState(ctx context.Context, orgID model.OrgID, id model.DNSConnectionID, s model.DNSConnectionState) (model.DNSConnection, error)
	// DeleteDNSConnection deletes the connection of a domain (and with it
	// the sealed credentials). Errors: ErrNotFound.
	DeleteDNSConnection(ctx context.Context, orgID model.OrgID, domainID model.DomainID) error
	// AcquireDNSApplyLease gives holder the apply lease of a domain until
	// now+ttl, so that one apply at a time writes to the domain's zone
	// across replicas. The lease is per domain (it outlives a replaced
	// connection). A free or expired lease is taken; holder's own lease is
	// extended. Errors: ErrConflict while another holder's lease is live;
	// ErrNotFound for a domain not in orgID; ErrInvalid for a holder that
	// is empty or longer than 64 bytes, or ttl <= 0.
	AcquireDNSApplyLease(ctx context.Context, orgID model.OrgID, domainID model.DomainID, holder string, now time.Time, ttl time.Duration) error
	// ReleaseDNSApplyLease ends holder's lease of a domain. Releasing a
	// lease holder does not hold (expired and taken over, or never taken)
	// changes nothing and is not an error.
	ReleaseDNSApplyLease(ctx context.Context, orgID model.OrgID, domainID model.DomainID, holder string) error
}

// InboxStore persists the inbox desired state (docs/INBOX.md, PLAN.md
// Phase 4): per-domain inbound settings, mailboxes, aliases and inbound
// routes. Every address of a domain (a mailbox's or an alias's local part,
// or the catch-all "*") belongs to at most one mailbox or alias: a create
// that would reuse one is ErrConflict. Every method is tenant-scoped except
// ListInboundDomains, a platform read for the reconciler. The contract
// suite is porttest.RunInboxStoreSuite.
type InboxStore interface {
	// GetInboundSettings returns a domain's settings. Errors: ErrNotFound
	// when the domain has none (it never enabled inbound mail) or is not
	// orgID's.
	GetInboundSettings(ctx context.Context, orgID model.OrgID, domainID model.DomainID) (model.InboundSettings, error)
	// PutInboundSettings creates or replaces a domain's settings
	// (model.CheckInboundSettings). Errors: ErrNotFound when the domain is
	// not orgID's; ErrInvalid.
	PutInboundSettings(ctx context.Context, orgID model.OrgID, s model.InboundSettings) error
	// ListInboundDomains lists the domains with inbound mail enabled on
	// shard, across organizations (one organization inside InTenantTx),
	// ordered by domain ID, starting after the domain ID after (empty for
	// the first page), at most limit (1..1000) of them. A platform read.
	ListInboundDomains(ctx context.Context, shard string, after model.DomainID, limit int) ([]model.InboundDomain, error)

	// CreateMailbox stores a new mailbox (model.CheckMailbox). Errors:
	// ErrConflict when the ID or the address is taken; ErrNotFound when the
	// domain is not orgID's; ErrInvalid.
	CreateMailbox(ctx context.Context, orgID model.OrgID, m model.Mailbox) error
	// LockMailboxCreation serializes the mailbox creates of the organization
	// until the transaction ends, so a CountMailboxes before CreateMailbox
	// cannot go stale (mailboxes.max_count). Call it before counting.
	LockMailboxCreation(ctx context.Context, orgID model.OrgID) error
	// CountMailboxes returns the number of mailboxes of the organization,
	// across its domains (ADR-032: mailboxes.max_count).
	CountMailboxes(ctx context.Context, orgID model.OrgID) (int, error)
	// GetMailbox returns a mailbox of a domain. Errors: ErrNotFound.
	GetMailbox(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.MailboxID) (model.Mailbox, error)
	// GetMailboxByLocalPart returns the mailbox with a canonical local part.
	// Errors: ErrNotFound.
	GetMailboxByLocalPart(ctx context.Context, orgID model.OrgID, domainID model.DomainID, localPart string) (model.Mailbox, error)
	// ListMailboxes lists a domain's mailboxes, newest first.
	ListMailboxes(ctx context.Context, orgID model.OrgID, domainID model.DomainID, page model.PageRequest) (model.Page[model.Mailbox], error)
	// UpdateMailbox replaces the quota, owner, active flag and retention of a mailbox,
	// sets its status to provisioning (no reason) and UpdatedAt to
	// m.UpdatedAt, and returns it. Other fields of m are ignored. Errors:
	// ErrNotFound; ErrInvalid.
	UpdateMailbox(ctx context.Context, orgID model.OrgID, m model.Mailbox) (model.Mailbox, error)
	// SetMailboxStatus records a reconcile outcome when the mailbox's
	// UpdatedAt equals r.ObservedUpdatedAt and reports whether it did. It
	// never moves UpdatedAt. Errors: ErrNotFound; ErrInvalid.
	SetMailboxStatus(ctx context.Context, orgID model.OrgID, id model.MailboxID, r model.MailboxStatusReport) (bool, error)
	// DeleteMailbox deletes a mailbox and frees its address. Errors:
	// ErrNotFound.
	DeleteMailbox(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.MailboxID) error

	// CreateAlias stores a new alias (model.CheckAlias). Errors as
	// CreateMailbox.
	CreateAlias(ctx context.Context, orgID model.OrgID, a model.Alias) error
	// GetAliasByLocalPart returns the alias with a canonical local part (or
	// "*"). Errors: ErrNotFound.
	GetAliasByLocalPart(ctx context.Context, orgID model.OrgID, domainID model.DomainID, localPart string) (model.Alias, error)
	// ListAliases lists a domain's aliases, newest first.
	ListAliases(ctx context.Context, orgID model.OrgID, domainID model.DomainID, page model.PageRequest) (model.Page[model.Alias], error)
	// DeleteAlias deletes an alias and frees its address. Errors:
	// ErrNotFound.
	DeleteAlias(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.AliasID) error

	// CreateInboundRoute stores a new route (model.CheckInboundRoute).
	// Errors: ErrConflict when the ID or the domain's pattern exists;
	// ErrNotFound when the domain is not orgID's; ErrInvalid.
	CreateInboundRoute(ctx context.Context, orgID model.OrgID, r model.InboundRoute) error
	// GetInboundRoute returns a route of a domain. Errors: ErrNotFound.
	GetInboundRoute(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.InboundRouteID) (model.InboundRoute, error)
	// ListInboundRoutes lists a domain's routes, newest first.
	ListInboundRoutes(ctx context.Context, orgID model.OrgID, domainID model.DomainID, page model.PageRequest) (model.Page[model.InboundRoute], error)
	// CountInboundRoutes returns the number of a domain's routes.
	CountInboundRoutes(ctx context.Context, orgID model.OrgID, domainID model.DomainID) (int, error)
	// CountDomainInboxObjects returns how many mailboxes, aliases and
	// inbound routes a domain has.
	CountDomainInboxObjects(ctx context.Context, orgID model.OrgID, domainID model.DomainID) (model.DomainInboxCounts, error)
	// DeleteInboundRoute deletes a route. Errors: ErrNotFound.
	DeleteInboundRoute(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.InboundRouteID) error

	// CreateAppPassword stores a new app password of a mailbox
	// (model.CheckAppPassword). Errors: ErrConflict when the ID or the
	// key ID of the mailbox is taken; ErrNotFound when the mailbox is not
	// orgID's; ErrInvalid.
	CreateAppPassword(ctx context.Context, orgID model.OrgID, a model.AppPassword) error
	// GetAppPassword returns an app password of a mailbox, revoked or not.
	// Errors: ErrNotFound.
	GetAppPassword(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, id model.AppPasswordID) (model.AppPassword, error)
	// GetAppPasswordByKeyID returns the app password of a mailbox with a
	// secret prefix (the authentication lookup), revoked or not. Errors:
	// ErrNotFound.
	GetAppPasswordByKeyID(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, keyID string) (model.AppPassword, error)
	// ListAppPasswords lists a mailbox's app passwords, revoked ones
	// included, newest first.
	ListAppPasswords(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, page model.PageRequest) (model.Page[model.AppPassword], error)
	// LockMailboxAppPasswords locks the mailbox until the transaction ends,
	// so concurrent creates of its app passwords run one after the other and
	// a count taken after it cannot go stale (the cap is then hard). Outside
	// a transaction it only checks that the mailbox exists. Errors:
	// ErrNotFound.
	LockMailboxAppPasswords(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) error
	// CountActiveAppPasswords returns the number of a mailbox's app
	// passwords that are not revoked.
	CountActiveAppPasswords(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) (int, error)
	// RevokeAppPassword sets RevokedAt of a mailbox's app password to at
	// and returns it. Revoking a revoked app password keeps its first
	// RevokedAt. Errors: ErrNotFound.
	RevokeAppPassword(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, id model.AppPasswordID, at time.Time) (model.AppPassword, error)
	// TouchAppPassword moves LastUsedAt of an app password forward to at;
	// an earlier or equal at changes nothing. Errors: ErrNotFound.
	TouchAppPassword(ctx context.Context, orgID model.OrgID, id model.AppPasswordID, at time.Time) error
	// ListActiveAppPasswords returns the app passwords that are not
	// revoked of the given mailboxes (at most 1000 mailboxes), keyed by
	// mailbox. It carries the hashes the inbox reconciler gives the mail
	// server.
	ListActiveAppPasswords(ctx context.Context, orgID model.OrgID, mailboxIDs []model.MailboxID) (map[model.MailboxID][]model.AppPassword, error)

	// PutMailboxShare stores a grant of one mailbox to another, or changes
	// the rights of the existing grant of that pair (model.CheckMailboxShare).
	// The grant is stored only when both mailboxes belong to orgID and to
	// the domain the share names, in the statement that stores it. Errors:
	// ErrNotFound when either mailbox is not on that domain of orgID;
	// ErrInvalid.
	PutMailboxShare(ctx context.Context, orgID model.OrgID, share model.MailboxShare) error
	// DeleteMailboxShare removes a grant. Errors: ErrNotFound.
	DeleteMailboxShare(ctx context.Context, orgID model.OrgID, mailboxID, granteeID model.MailboxID) error
	// ListMailboxShares returns the grants of a shared mailbox (at most
	// model.MaxSharesPerMailbox), oldest first.
	ListMailboxShares(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) ([]model.MailboxShare, error)
	// ListSharesGrantedTo returns the grants a mailbox holds (at most
	// model.MaxSharesPerGrantee): the mailboxes it may open besides its own.
	ListSharesGrantedTo(ctx context.Context, orgID model.OrgID, granteeID model.MailboxID) ([]model.MailboxShare, error)
	// ListSharesOfMailboxes returns the grants of the given shared mailboxes
	// (at most 1000 mailboxes), keyed by shared mailbox. It carries what the
	// inbox reconciler gives the mail server.
	ListSharesOfMailboxes(ctx context.Context, orgID model.OrgID, mailboxIDs []model.MailboxID) (map[model.MailboxID][]model.MailboxShare, error)
	// LockMailboxShares locks the mailbox until the transaction ends, so
	// concurrent grants of one mailbox run one after the other and a count
	// taken after it cannot go stale. Errors: ErrNotFound.
	LockMailboxShares(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) error
	// CountMailboxShares returns the number of grants of a shared mailbox.
	CountMailboxShares(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) (int, error)
	// CountSharesGrantedTo returns the number of grants a mailbox holds.
	CountSharesGrantedTo(ctx context.Context, orgID model.OrgID, granteeID model.MailboxID) (int, error)

	// CreateMailboxDataRequest stores a request to erase or export a
	// mailbox's mail (model.CheckMailboxDataRequest), or returns the
	// request of the same kind that is still pending for the mailbox
	// unchanged, so a repeated request is one request. Errors: ErrNotFound
	// when the mailbox is not orgID's or not on the request's domain;
	// ErrInvalid.
	CreateMailboxDataRequest(ctx context.Context, orgID model.OrgID, r model.MailboxDataRequest) (model.MailboxDataRequest, error)
	// GetMailboxDataRequest returns a request of a mailbox. Errors:
	// ErrNotFound.
	GetMailboxDataRequest(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, id model.MailboxDataRequestID) (model.MailboxDataRequest, error)
	// ListMailboxDataRequests lists a mailbox's requests, newest first.
	ListMailboxDataRequests(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, page model.PageRequest) (model.Page[model.MailboxDataRequest], error)
	// ListDomainMailboxDataWork returns the requests of a domain that
	// concord-inbox has to act on, oldest first, at most limit: the pending
	// ones and the completed exports whose ExpiresAt is not after now.
	ListDomainMailboxDataWork(ctx context.Context, orgID model.OrgID, domainID model.DomainID, now time.Time, limit int) ([]model.MailboxDataRequest, error)
	// CompleteMailboxDataRequest records the outcome of a request
	// (model.CheckMailboxDataResult) at the given time and reports whether
	// it did: a pending request becomes completed or failed, a completed
	// export becomes expired (its link is dropped), and a request in any
	// other state is left alone (false). Errors: ErrNotFound; ErrInvalid.
	CompleteMailboxDataRequest(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, id model.MailboxDataRequestID, r model.MailboxDataResult, at time.Time) (bool, error)
}

// CertificateStore keeps the TLS certificates of customer-domain hosts
// (mta-sts., links., autoconfig. and autodiscover.<domain>) that the edge
// obtains from an ACME server (ADR-022 addendum "Per-domain certificates").
// A row exists while the host is wanted; it carries the chain, the private
// key sealed by the caller (model.CertificateKeyAAD), the issuance lease
// that keeps edge replicas from ordering the same host twice, and the
// failure backoff. Rows hang off their domain: deleting the domain, or its
// organization, deletes them. Callers pass every time; drivers read no
// clock. The contract suite is porttest.RunCertificateStoreSuite.
type CertificateStore interface {
	// WantCertificate records that host (purpose) of the domain needs a
	// certificate. It changes nothing when the host is already wanted for
	// that domain. Errors: ErrNotFound when the domain does not exist in
	// orgID; ErrConflict when the host is wanted by another domain;
	// ErrInvalid for an empty host or an unknown purpose.
	WantCertificate(ctx context.Context, orgID model.OrgID, domainID model.DomainID, host string, purpose model.CertificatePurpose, at time.Time) error
	// GetCertificate returns the state of the host. Errors: ErrNotFound.
	GetCertificate(ctx context.Context, orgID model.OrgID, host string) (model.Certificate, error)
	// ListCertificates returns the hosts of a domain ordered by host (empty
	// when none). Errors: ErrNotFound when the domain does not exist.
	ListCertificates(ctx context.Context, orgID model.OrgID, domainID model.DomainID) ([]model.Certificate, error)
	// LeaseCertificate takes the issuance lease of the host until until,
	// when no unexpired lease exists at now. Errors: ErrNotFound; ErrConflict
	// when another lease is held.
	LeaseCertificate(ctx context.Context, orgID model.OrgID, host, leaseID string, now, until time.Time) error
	// SaveCertificate stores an issued certificate, clears the failure state
	// and releases the lease, only while leaseID is the host's unexpired
	// lease at issued.At. Errors: ErrNotFound; ErrConflict when it is not;
	// ErrInvalid for an empty chain or key or a zero validity.
	SaveCertificate(ctx context.Context, orgID model.OrgID, host, leaseID string, issued model.IssuedCertificate) error
	// FailCertificate records a failed order (Failures + 1, the
	// classification, NextAttemptAt) and releases the lease, only while
	// leaseID is the host's lease. Errors: ErrNotFound; ErrConflict when it
	// is not; ErrInvalid for an unknown classification.
	FailCertificate(ctx context.Context, orgID model.OrgID, host, leaseID string, failure model.CertificateFailureRecord) error
	// DeleteCertificate removes the host's row and certificate. Deleting a
	// host that is not there succeeds.
	DeleteCertificate(ctx context.Context, orgID model.OrgID, host string) error
	// ListCertificateWork returns up to limit hosts that need an order at
	// now: no certificate yet, or one that expires at or before renewBefore;
	// not in backoff (NextAttemptAt not after now) and not leased. Hosts
	// without a certificate come first, then the earliest expiry, then by
	// host. It spans every organization (inside InTenantTx it only sees that
	// organization's rows) and serves the edge's reconciler. Errors:
	// ErrInvalid for limit <= 0.
	ListCertificateWork(ctx context.Context, now, renewBefore time.Time, limit int) ([]model.CertificateWork, error)
}

// Stores groups every store port. A driver usually implements all of them
// with one value.
type Stores struct {
	Organizations  OrganizationStore
	Credentials    CredentialStore
	Domains        DomainStore
	Suppressions   SuppressionStore
	Messages       MessageStore
	Idempotency    IdempotencyStore
	Audit          AuditStore
	Outbox         OutboxStore
	Webhooks       WebhookStore
	Usage          UsageStore
	DNSConnections DNSConnectionStore
	// Certificates keeps the per-domain TLS certificates of the edge.
	Certificates CertificateStore
	Retention    RetentionStore
	Feedback     FeedbackStore
	Inbox        InboxStore
	// Schedules keeps schedules and their fenced claims.
	Schedules ScheduleStore
	// Contacts keeps the marketing contacts, audiences and import jobs.
	Contacts  ContactStore
	Templates TemplateStore
	// Campaigns keeps campaigns and the progress of their fan-out.
	Campaigns CampaignStore
	// OrganizationPurge removes organizations whose deletion grace period
	// has passed.
	OrganizationPurge OrganizationPurgeStore
	// Billing keeps the billing export ledger and the provider customers.
	Billing BillingStore
	// Settings keeps the values of the settings catalog (ADR-032).
	Settings SettingsStore
	// Disputes keeps the domain disputes of the organization.
	Disputes DomainDisputeStore
	// Credits keeps the organization's append-only credit ledger.
	Credits CreditStore
}

// BillingStore is the billing export ledger and the provider customer
// references (ADR-027). The ledger is what makes the export exactly-once in
// effect: a revision of a day is recorded once, however often it is
// reported. The contract suite is porttest.RunBillingStoreSuite.
type BillingStore interface {
	// ListBillingBalances returns, across every organization (inside a
	// tenant transaction: only that tenant), the days in filter with the
	// usage record's recipients accepted next to what the ledger holds,
	// ordered by organization, then day, after the filter's cursor.
	// Errors: ErrInvalid when filter is invalid.
	ListBillingBalances(ctx context.Context, filter model.BillingBalanceFilter) ([]model.BillingBalance, error)
	// RecordBillingExport records one reported revision of orgID's day. It
	// reports whether the row is new: false means this revision (or this
	// idempotency key) was already recorded and nothing changed. Errors:
	// ErrInvalid when export is invalid; ErrNotFound for another tenant.
	RecordBillingExport(ctx context.Context, orgID model.OrgID, export model.BillingExport) (recorded bool, err error)
	// GetBillingCustomer returns the provider reference of orgID. Errors:
	// ErrNotFound when none is stored.
	GetBillingCustomer(ctx context.Context, orgID model.OrgID) (string, error)
	// SetBillingCustomer stores or replaces the provider reference. Errors:
	// ErrInvalid for an empty reference or provider; ErrNotFound.
	SetBillingCustomer(ctx context.Context, orgID model.OrgID, customerRef, provider string, at time.Time) error
	// FindBillingCustomerOrg returns the organization whose customer at
	// provider has reference customerRef (a webhook names only the
	// customer). It reads across tenants through a SECURITY DEFINER
	// function and answers only an exact match; another tenant's customer is
	// never reachable by a guess. Errors: ErrNotFound when no organization
	// has the customer, ErrInvalid for an empty argument.
	FindBillingCustomerOrg(ctx context.Context, provider, customerRef string) (model.OrgID, error)
	// GetBillingPaymentState returns the payment state of orgID. Errors:
	// ErrNotFound when the organization has none (its payments are fine).
	GetBillingPaymentState(ctx context.Context, orgID model.OrgID) (model.BillingPaymentState, error)
	// PutBillingPaymentState stores or replaces the payment state. Errors:
	// ErrInvalid for an invalid state; ErrNotFound for another tenant.
	PutBillingPaymentState(ctx context.Context, orgID model.OrgID, state model.BillingPaymentState) error
	// DeleteBillingPaymentState removes the state, so the organization's
	// payments count as fine; removing none succeeds.
	DeleteBillingPaymentState(ctx context.Context, orgID model.OrgID) error
	// ListBillingPaymentStates returns, across every organization (inside a
	// tenant transaction: only that tenant), the states with status
	// (PaymentStateGrace or PaymentStateRestricted), ordered by
	// organization, after afterOrg. Errors: ErrInvalid for an unknown status
	// or a limit outside 1 to MaxBillingBalancePage.
	ListBillingPaymentStates(ctx context.Context, status string, afterOrg model.OrgID, limit int) ([]model.BillingPaymentState, error)
	// RecordBillingEvent remembers a provider webhook event ID, for replay
	// protection, and reports whether it is new. The ID is opaque and no
	// tenant owns it, so this is a platform call. Errors: ErrInvalid for an
	// empty argument.
	RecordBillingEvent(ctx context.Context, provider, eventID string, receivedAt time.Time) (isNew bool, err error)
	// HasBillingEvent reports whether the event ID was recorded.
	HasBillingEvent(ctx context.Context, provider, eventID string) (bool, error)
	// PruneBillingEvents forgets the event IDs recorded before the given
	// time and returns how many it removed.
	PruneBillingEvents(ctx context.Context, before time.Time) (int64, error)
	// ListUnprovisionedBillingOrganizations returns, across every
	// organization (inside a tenant transaction: only that tenant), those
	// without a customer at provider, ordered by ID, after afterOrg. It
	// includes organizations awaiting deletion, which the caller skips. Errors: ErrInvalid for an empty provider or a
	// limit outside 1 to MaxBillingBalancePage.
	ListUnprovisionedBillingOrganizations(ctx context.Context, provider string, afterOrg model.OrgID, limit int) ([]model.OrgID, error)
	// ListCreditBillingCustomers returns, across every organization (inside
	// a tenant transaction: only that tenant), the customers at provider of
	// the organizations that have credit ledger entries, ordered by
	// organization, after afterOrg. Errors as
	// ListUnprovisionedBillingOrganizations.
	ListCreditBillingCustomers(ctx context.Context, provider string, afterOrg model.OrgID, limit int) ([]model.BillingCustomer, error)
}

// Transactor runs units of work atomically (the data-access skill's
// WithTenantTx). The PostgreSQL driver opens a transaction and sets the
// transaction-local tenant (app.current_org_id) for row-level security.
type Transactor interface {
	// InTenantTx calls fn with stores bound to one transaction of orgID and
	// commits when fn returns nil. When fn returns an error or panics, every
	// write made through those stores is rolled back and the error is
	// returned (errors.Is matches it) or the panic propagates.
	//
	// Inside, every call is bound to orgID: a call naming another
	// organization, and a platform-wide write (AddGlobalSuppression,
	// RemoveGlobalSuppression), fails with ErrNotFound and changes nothing;
	// the platform lookups (GetOrganization, GetCredentialByKeyID,
	// OutboxStore.Claim, WebhookStore.ClaimWebhookDeliveries,
	// UsageStore.MeterUsage, RetentionStore.ListPurgeableBodies,
	// DomainStore.ClaimDomainChecks, DomainStore.ListDKIMRotationDue and
	// ScheduleStore.ClaimDueSchedules)
	// only see
	// orgID's rows, while FindSuppression(s)
	// still honors platform-wide entries. fn must use only the stores
	// it is given, must not keep them after it returns, and must not call
	// InTenantTx again (drivers that detect it return ErrInvalid). Errors
	// also: ErrInvalid for an empty orgID or a nil fn; a commit failure.
	InTenantTx(ctx context.Context, orgID model.OrgID, fn func(ctx context.Context, tx Stores) error) error
}

// MaxBlobKeyLength bounds a BlobStore key.
const MaxBlobKeyLength = 256

// BlobStore keeps raw message content (assembled MIME) out of the ledger:
// MessageStore records only metadata and model.Message.BlobKey points here.
// Production uses S3-compatible object storage (content encrypted
// client-side per blob) or PostgreSQL; the memory driver serves tests and
// local development. Blobs are immutable
// once written. The contract suite is porttest.RunBlobStoreSuite.
//
// Keys are chosen by the caller (the message ID for raw MIME), contain only
// [A-Za-z0-9._/-], do not start with "/" and are at most MaxBlobKeyLength
// bytes. Blobs are tenant-scoped: the same key in two organizations names two
// blobs, and a blob of another organization is reported as ErrNotFound.
type BlobStore interface {
	// Put reads r to the end and stores it as key in orgID. It returns the
	// number of bytes stored. Nothing is stored when it fails. Errors:
	// ErrConflict when key exists in orgID; ErrInvalid for an empty orgID,
	// a malformed key, maxBytes <= 0, or content longer than maxBytes (the
	// error is then a *model.ValidationError on field "content");
	// ErrUnavailable when the backend cannot be reached.
	Put(ctx context.Context, orgID model.OrgID, key string, r io.Reader, maxBytes int64) (int64, error)
	// Get opens the blob for reading; the caller closes it. Errors:
	// ErrNotFound; ErrInvalid for a malformed key.
	Get(ctx context.Context, orgID model.OrgID, key string) (io.ReadCloser, error)
	// Delete removes the blob (retention jobs, erasure requests). Errors:
	// ErrNotFound; ErrInvalid for a malformed key.
	Delete(ctx context.Context, orgID model.OrgID, key string) error
}

// BlobOrganizationEraser is implemented by BlobStore drivers that keep their
// objects outside the database and can remove everything stored for one
// organization (the organization purge, docs/COMPLIANCE.md §3). The
// PostgreSQL driver does not: its rows go with the organization.
type BlobOrganizationEraser interface {
	// DeleteOrganization removes every blob of orgID, including any no
	// message points at (a content write whose ledger transaction failed),
	// and returns how many it removed. It is idempotent: an organization
	// with no blobs returns 0 and no error, and a rerun after a failure
	// removes the rest. Errors: ErrInvalid for a malformed orgID;
	// ErrUnavailable when the backend cannot be reached.
	DeleteOrganization(ctx context.Context, orgID model.OrgID) (int, error)
}

// Pinger is implemented by drivers that can check their backend; the
// composition root registers it as a readiness check.
type Pinger interface {
	// Ping returns nil when the backend is usable.
	Ping(ctx context.Context) error
}

// Dispatcher hands accepted messages to the delivery pipeline (NATS
// JetStream in production, inline for tests).
type Dispatcher interface {
	// Dispatch enqueues a stored message for delivery on its stream's queue.
	// It must be durable when it returns nil. Errors: ErrUnavailable when the
	// queue cannot accept the message (the caller falls back to the outbox).
	Dispatch(ctx context.Context, orgID model.OrgID, id model.MessageID, stream model.Stream) error
}

// CredentialInvalidationBus carries cache invalidations between the Mail
// Core replicas (ADR-013; docs/THREAT_MODEL.md has the revocation latency): a replica
// that changes what an authenticated principal may do publishes it, and every
// replica (the publisher included) evicts the matching cache entries. The
// messages carry opaque IDs only. It is best effort by design: the cache TTL
// bounds what a lost message costs, and Subscribe reports when messages may
// have been missed so the subscriber can drop its cache.
type CredentialInvalidationBus interface {
	// Publish sends inv to every subscriber. Errors: ErrInvalid for an
	// invalid message; ErrUnavailable when the bus cannot take it.
	Publish(ctx context.Context, inv model.CredentialInvalidation) error
	// Subscribe delivers every invalidation to handle until the returned
	// Closer is closed. It returns only once the subscription is active
	// (messages published afterwards reach handle). onHealth(true) reports
	// the subscription is live; onHealth(false) reports it dropped and
	// onHealth(true) again that it is back, in which case messages may have
	// been lost in between. Callbacks run on the driver's goroutines and
	// must not block. Errors: ErrUnavailable.
	Subscribe(ctx context.Context, handle func(model.CredentialInvalidation), onHealth func(healthy bool)) (io.Closer, error)
}

// OAuthInvalidationBus is CredentialInvalidationBus for cached OAuth access
// tokens: it carries model.OAuthInvalidation on its own channel (NATS subject
// core.oauth.invalidate), so a replica that predates it never sees a message
// it cannot read. The delivery guarantees and the Subscribe contract are those
// of CredentialInvalidationBus.
type OAuthInvalidationBus interface {
	// Publish sends inv to every subscriber. Errors: ErrInvalid for an
	// invalid message; ErrUnavailable when the bus cannot take it.
	Publish(ctx context.Context, inv model.OAuthInvalidation) error
	// Subscribe delivers every invalidation to handle until the returned
	// Closer is closed; see CredentialInvalidationBus.Subscribe. A message
	// that cannot be decoded reaches handle as the zero value, which fails
	// Validate.
	Subscribe(ctx context.Context, handle func(model.OAuthInvalidation), onHealth func(healthy bool)) (io.Closer, error)
}

// KeyManager envelope-encrypts secrets at rest (DKIM keys, provider tokens,
// webhook secrets) with AES-256-GCM data keys under a KMS/OpenBao key
// encryption key. Associated data binds a ciphertext to its owner, for
// example org_id || resource_id. Encrypting the same plaintext twice yields
// different ciphertexts (fresh data key and nonce). The contract suite is
// porttest.RunKeyManagerSuite.
// MaxKeyPlaintextBytes bounds what a KeyManager seals. Envelope encryption
// protects small secrets (API key secrets, DKIM private keys, TOTP and
// webhook secrets, DNS provider credentials), never message content, so a
// larger plaintext is a caller bug or a hostile input.
const MaxKeyPlaintextBytes = 64 << 10

type KeyManager interface {
	// Encrypt seals plaintext (which may be empty, at most
	// MaxKeyPlaintextBytes) bound to associatedData. Errors: ErrInvalid for
	// a larger plaintext; ErrUnavailable when the KMS cannot be reached.
	Encrypt(ctx context.Context, plaintext, associatedData []byte) ([]byte, error)
	// Decrypt opens ciphertext and returns the original plaintext. Errors:
	// ErrInvalid when the ciphertext is corrupt, truncated, sealed by
	// another key, or associatedData does not match; ErrUnavailable when the
	// KMS cannot be reached.
	Decrypt(ctx context.Context, ciphertext, associatedData []byte) ([]byte, error)
}

// DNSCredentialField describes one credential field of a DNS provider.
type DNSCredentialField struct {
	// Name is the JSON field name ("api_token").
	Name string
	// Description says what to paste and which permissions it needs.
	Description string
	// Required reports whether the field must be set.
	Required bool
}

// DNSProviderInfo describes a supported DNS provider.
type DNSProviderInfo struct {
	// Name is the provider name used in connections ("cloudflare").
	Name string
	// Title is the human-readable name ("Cloudflare").
	Title string
	// Fields are the credential fields, in display order.
	Fields []DNSCredentialField
}

// DNSZoneClient reads and writes one provider account's zones with the
// credentials it was opened with. Writes are per record (exact-match
// delete, append), never whole-set replacement: libdns providers disagree on
// set semantics, and a set write could remove a customer's own records. Implementations never include provider
// response text or credentials in their errors: failures are
// *model.DNSProviderError (or the context's error). The contract suite is
// porttest.RunDNSZoneClientSuite.
type DNSZoneClient interface {
	// GetRecords returns every record of zone (any type), names as FQDNs.
	GetRecords(ctx context.Context, zone string) ([]model.ZoneRecord, error)
	// DeleteRecords deletes each record that exactly matches (name, type,
	// value and, for MX, priority) one in zone; records that do not exist
	// are ignored and nothing else is touched. A nil error means the
	// records are gone: drivers whose provider can report a delete it did
	// not make check by reading the zone again. Errors: ErrInvalid for a
	// record outside zone or an unsupported type; a *model.DNSProviderError
	// with DNSErrIncomplete when a record is still there afterwards.
	DeleteRecords(ctx context.Context, zone string, records []model.ZoneRecord) error
	// AppendRecords adds records to zone next to the existing ones of the
	// same name and type. Errors: ErrInvalid for a record outside zone or
	// an unsupported type (TXT, CNAME, MX and SRV are written; a driver
	// whose provider cannot write one of them refuses it with ErrInvalid).
	AppendRecords(ctx context.Context, zone string, records []model.ZoneRecord) error
}

// DNSProviders is the registry of DNS provider drivers (libdns behind the
// port). The composition root decides which providers are enabled.
type DNSProviders interface {
	// Providers lists the enabled providers, sorted by name.
	Providers() []DNSProviderInfo
	// Open validates credentials for provider and returns a client. It makes
	// no network call. Errors: ErrInvalid for an unknown provider or
	// malformed credentials (the message never echoes a value).
	Open(provider string, credentials map[string]string) (DNSZoneClient, error)
}

// Resolver performs DNS lookups for verification and recipient checks
// (validating, caching resolver in production).
type Resolver interface {
	// LookupTXT returns the TXT strings at name (each record's strings
	// concatenated). Errors: ErrNotFound for NXDOMAIN or no TXT records;
	// ErrUnavailable for temporary failures.
	LookupTXT(ctx context.Context, name string) ([]string, error)
	// LookupMX returns MX records sorted by preference. Errors: as LookupTXT.
	LookupMX(ctx context.Context, name string) ([]model.MX, error)
	// LookupCNAME returns the CNAME target without trailing dot. Errors: as
	// LookupTXT.
	LookupCNAME(ctx context.Context, name string) (string, error)
	// LookupSRV returns the SRV records at name (the full owner name, for
	// example "_imaps._tcp.acme.com"), targets without trailing dot and
	// the null target as ".". Errors: as LookupTXT.
	LookupSRV(ctx context.Context, name string) ([]model.SRV, error)
}

// NameserverResolver finds the authoritative nameservers of a zone through
// the configured recursive resolver. The authoritative verifier starts from
// it (docs/DNS.md "Authoritative verification").
type NameserverResolver interface {
	// LookupNS returns the NS host names (without trailing dot) published at
	// name. Errors: ErrNotFound when name is not a zone apex (NXDOMAIN or no
	// NS records); ErrUnavailable for temporary failures; ErrInvalid for a
	// malformed name.
	LookupNS(ctx context.Context, name string) ([]string, error)
}

// HostResolver resolves host names to addresses for outbound connections to
// customer-supplied URLs (the webhook SSRF guard).
type HostResolver interface {
	// LookupIP returns the IPv4 and IPv6 addresses of host. Errors:
	// ErrNotFound for NXDOMAIN or no addresses; ErrUnavailable for
	// temporary failures; ErrInvalid for a malformed name.
	LookupIP(ctx context.Context, host string) ([]netip.Addr, error)
}

// WebhookRequest is one signed webhook POST.
type WebhookRequest struct {
	// URL is the endpoint URL.
	URL string
	// Headers are the request headers (signature, event ID, content type).
	Headers map[string]string
	// Body is the exact signed body.
	Body []byte
}

// WebhookResponse is what the endpoint answered.
type WebhookResponse struct {
	// StatusCode is the HTTP status.
	StatusCode int
}

// WebhookPoster delivers webhook requests over HTTP(S). The production
// driver connects only to public addresses, checked on the connected IP (so
// DNS rebinding cannot reach internal hosts), does not follow redirects and
// bounds every request by the context's deadline.
type WebhookPoster interface {
	// Post sends req and returns the response status. Any status is a
	// response, not an error. Errors: ErrUnavailable (wrapped) when no
	// response was received (connection refused, timeout, TLS failure, a
	// refused address).
	Post(ctx context.Context, req WebhookRequest) (WebhookResponse, error)
}

// RateLimit is a quota of Limit units per Window.
type RateLimit struct {
	// Limit is the number of units allowed per window.
	Limit int
	// Window is the window length.
	Window time.Duration
}

// RateDecision is the outcome of a rate-limit check.
type RateDecision struct {
	// Allowed reports whether the units were granted (and consumed).
	Allowed bool
	// Remaining is the number of units left in the window.
	Remaining int
	// RetryAfter is how long to wait when not allowed.
	RetryAfter time.Duration
	// ResetAt is when the window resets.
	ResetAt time.Time
}

// RateLimiter enforces quotas and rate limits (Valkey in production) with
// fixed windows. Drivers read time from an injected Clock. The contract suite
// is porttest.RunRateLimiterSuite.
//
//   - The first granted call for a key after its previous window ended opens
//     a window of limit.Window; ResetAt is its end.
//   - A call is allowed when the units used in the window plus n do not
//     exceed limit.Limit; the units are then consumed. A denied call
//     consumes nothing (all or nothing).
//   - Remaining is limit.Limit minus the units used after the call.
//     RetryAfter is zero when allowed and ResetAt-now when denied.
//   - Keys are independent of each other.
type RateLimiter interface {
	// Allow tries to consume n units of key under limit. Keys are built by the
	// caller and must include the tenant (for example "org:<id>:tx:hour").
	// Errors: ErrInvalid for an empty key, n <= 0, n > limit.Limit (it could
	// never be granted), limit.Limit <= 0 or limit.Window <= 0;
	// ErrUnavailable when the backend is down (policy then fails closed).
	Allow(ctx context.Context, key string, limit RateLimit, n int) (RateDecision, error)
}

// ReputationStore keeps the shared sending-reputation state
// (docs/DELIVERABILITY.md §4–§5): rolling delivery outcomes per subject,
// circuit breakers, and hourly send volume per organization. It is shared
// by every replica (Valkey in production), so a breaker tripped from one
// replica's delivery results pauses sends on all of them. Callers pass
// every time; drivers read no clock. The contract suite is
// porttest.RunReputationStoreSuite.
//
// Errors: ErrInvalid for an invalid subject, negative counts or a
// non-positive window or limit; ErrUnavailable when the backend is down
// (the policy gates then fail closed).
type ReputationStore interface {
	// AddOutcomes adds c to s's minute and hour buckets of at. Buckets
	// expire on their own: minute buckets after ReputationMinuteRetention,
	// hour buckets after ReputationHourRetention.
	AddOutcomes(ctx context.Context, s model.ReputationSubject, at time.Time, c model.OutcomeCounts) error
	// Counts sums s's outcomes over the window ending at now: the minute
	// buckets of the last window when window <= time.Hour, otherwise the
	// hour buckets that overlap it (whole hours).
	Counts(ctx context.Context, s model.ReputationSubject, now time.Time, window time.Duration) (model.OutcomeCounts, error)
	// GetBreaker returns s's breaker; model.ClosedBreaker(s) (Version 0)
	// when none is stored.
	GetBreaker(ctx context.Context, s model.ReputationSubject) (model.Breaker, error)
	// SwapBreaker stores next when the stored version equals next.Version
	// (0: none stored) and returns it with the new version. swapped is
	// false, and nothing changes, when another writer got there first.
	// An open breaker that does not require review is listed by
	// DueBreakers from its CooldownUntil; every other state is not.
	SwapBreaker(ctx context.Context, next model.Breaker) (stored model.Breaker, swapped bool, err error)
	// ListBreakers returns the stored breakers of org's subjects
	// (organization, domain and volume scopes), at most
	// model.MaxBreakersPerOrg, in key order.
	ListBreakers(ctx context.Context, org model.OrgID) ([]model.Breaker, error)
	// DueBreakers returns up to limit subjects whose open breaker's
	// cool-down ended at or before now, earliest first.
	DueBreakers(ctx context.Context, now time.Time, limit int) ([]model.ReputationSubject, error)
	// AdmitVolume adds n recipients to org's hour of at unless limit > 0
	// and the hour's total would exceed it (then nothing is added and
	// allowed is false). total is the hour's total after the call.
	// Hours expire after ReputationVolumeRetention.
	AdmitVolume(ctx context.Context, org model.OrgID, at time.Time, n, limit int64) (allowed bool, total int64, err error)
	// HourlyVolumes returns org's volume for each hour from the hour of
	// from (inclusive) to the hour of to (exclusive), oldest first; at most
	// ReputationMaxHours hours.
	HourlyVolumes(ctx context.Context, org model.OrgID, from, to time.Time) ([]int64, error)
}

// Reputation retention and bounds.
const (
	// ReputationMinuteRetention is how long a minute bucket lives.
	ReputationMinuteRetention = 2 * time.Hour
	// ReputationHourRetention is how long an hour bucket lives (the 24 h
	// window plus the previous UTC day for the warmup decision).
	ReputationHourRetention = 50 * time.Hour
	// ReputationVolumeRetention is how long an hourly volume lives (the
	// 7-day baseline plus a day).
	ReputationVolumeRetention = 8 * 24 * time.Hour
	// ReputationMaxHours bounds HourlyVolumes and an hour-bucket Counts.
	ReputationMaxHours = 8 * 24
)

// EgressStore is the egress IP inventory (PLAN.md §3 block 16): platform
// data without a tenant. The PostgreSQL driver reaches it only through
// SECURITY DEFINER functions; concord_app holds no grant on the tables.
// The contract suite is porttest.RunEgressStoreSuite.
type EgressStore interface {
	// ListEgressIPs returns the inventory ordered by pool, then IP; at
	// most model.MaxEgressIPs.
	ListEgressIPs(ctx context.Context) ([]model.EgressIP, error)
	// PutEgressIP inserts ip, or updates the IP with the same address
	// (keeping its stored ID). Times are stored at microsecond precision
	// and StageDay as a date. Errors: ErrInvalid (model.EgressIP.Validate,
	// or no ID); ErrConflict when another IP has the hostname.
	PutEgressIP(ctx context.Context, ip model.EgressIP) error
	// DecideWarmup records the warmup decision of day for the IP id: the
	// stage moves from fromStage to toStage and the status becomes status,
	// only while the stored stage is fromStage and StageDay is before day,
	// so concurrent deciders decide each day once. The decision and the
	// day's outcomes are kept in the warmup history. decided is false when
	// the IP was already decided for day or changed meanwhile. Errors:
	// ErrInvalid for a negative stage, an invalid status or a zero day.
	DecideWarmup(ctx context.Context, d model.WarmupDecision) (decided bool, err error)
}

// BlocklistResult is the answer of one DNS blocklist for one IP.
type BlocklistResult struct {
	// IP is the checked address.
	IP netip.Addr
	// List is the list's label (never a secret such as a query key).
	List string
	// Listed reports a listing.
	Listed bool
	// Failed reports that the list could not answer (timeout, refused
	// query, unexpected answer): neither listed nor clean.
	Failed bool
	// Detail explains a listing or failure (no secrets).
	Detail string
}

// BlocklistChecker checks IPs against the configured DNS blocklists
// (internal/platform/dnsbl in production).
type BlocklistChecker interface {
	// CheckBlocklists checks every IP against every list.
	CheckBlocklists(ctx context.Context, ips []netip.Addr) []BlocklistResult
}

// ScanResult is the verdict of a content scan.
type ScanResult struct {
	// Clean reports whether no threat was found.
	Clean bool
	// Signature names the detected threat when not clean.
	Signature string
}

// Scanner scans attachments and raw messages for malware (ClamAV in
// production). Scanning fails closed: an error means the content is not
// accepted.
type Scanner interface {
	// Scan reads r to the end and returns the verdict. Errors:
	// ErrUnavailable when the scanner cannot be reached; ErrInvalid when the
	// content exceeds the scanner's limits.
	Scan(ctx context.Context, r io.Reader) (ScanResult, error)
}

// ContentScore is the verdict of an external content scorer.
type ContentScore struct {
	// Score is the spam score (Rspamd scale: 0 is clean, higher is
	// spammier; it may be negative for trusted content).
	Score float64
	// Symbols names the scorer rules that matched (for example
	// "MISSING_MID"), at most model.MaxContentSymbols, sorted. Never
	// message content.
	Symbols []string
}

// ContentScorer scores a message for spam with an external engine (Rspamd
// in production; ADR-023 policy v2). It is optional: the core runs without
// one, and the built-in content lint applies either way. The contract
// suite is porttest.RunContentScorerSuite.
type ContentScorer interface {
	// Score scores content, a complete RFC 5322 message. Errors:
	// ErrUnavailable when the scorer cannot be reached, answers badly or
	// its circuit is open; ErrInvalid when content exceeds the scorer's
	// size limit.
	Score(ctx context.Context, content []byte) (ContentScore, error)
}

// IDGenerator creates unique, time-ordered identifiers.
type IDGenerator interface {
	// NewUUID returns a new UUIDv7. Errors only when randomness is unavailable.
	NewUUID() (model.UUID, error)
}

// CreditStore is the append-only credit ledger of ADR-027 (credits and gift
// credits). Rows are only inserted: the application role holds INSERT and
// SELECT and a trigger rejects UPDATE, DELETE and TRUNCATE for every role.
// The balance is derived from the ledger, and each append computes
// balance_after under a per-organization lock, so concurrent appends never
// lose an amount. Every write is idempotent on the entry's idempotency key
// (unique per organization): a repeated key returns the first entry and
// changes nothing. The rows outlive the organization (financial records,
// docs/COMPLIANCE.md section 3). The contract suite is
// porttest.RunCreditStoreSuite.
type CreditStore interface {
	// AppendCreditEntry appends a gift, purchase or usage entry (Validate
	// passes; Seq, BalanceAfter and an empty Currency are filled in) and
	// returns it with appended true. A repeated IdempotencyKey returns the
	// first entry with appended false, and ErrIdempotencyConflict when the
	// repeat names another kind or amount. The currency is the ledger's: an
	// entry in another one is ErrInvalid. A usage entry that would take the
	// balance below zero is ErrInvalid.
	AppendCreditEntry(ctx context.Context, orgID model.OrgID, entry model.CreditEntry) (model.CreditEntry, bool, error)
	// ReverseCreditEntry appends the reversal of entry.Reverses and returns
	// it. The reversal's amount is the opposite of the original's (any
	// Amount of entry is ignored). Errors: ErrNotFound for an unknown
	// original; CREDIT_ENTRY_NOT_REVERSIBLE (model.Reject) when the original
	// is a reversal, an expiry or a usage entry, was reversed already, or
	// is a gift that expired; the idempotency rules of AppendCreditEntry.
	ReverseCreditEntry(ctx context.Context, orgID model.OrgID, entry model.CreditEntry) (model.CreditEntry, bool, error)
	// ExpireCreditGift appends the expiry entry of a gift whose expiry has
	// passed at now: what is left of the gift, capped by the balance, so
	// credit already used is not taken back. Expiring a gift twice appends
	// one entry (appended false the second time). Errors: ErrNotFound for
	// an unknown gift; ErrInvalid for a gift without an expiry or one that
	// has not passed.
	ExpireCreditGift(ctx context.Context, orgID model.OrgID, giftID, entryID model.CreditEntryID, now time.Time) (model.CreditEntry, bool, error)
	// GetCreditEntry returns one entry. Errors: ErrNotFound.
	GetCreditEntry(ctx context.Context, orgID model.OrgID, id model.CreditEntryID) (model.CreditEntry, error)
	// GetCreditEntryByKey returns the entry written under an idempotency
	// key (the purchase of a payment, the expiry of a gift). Errors:
	// ErrNotFound.
	GetCreditEntryByKey(ctx context.Context, orgID model.OrgID, key string) (model.CreditEntry, error)
	// CreditBalance returns the balance derived from the ledger.
	CreditBalance(ctx context.Context, orgID model.OrgID) (model.CreditBalance, error)
	// ListCreditEntries lists the ledger newest first.
	ListCreditEntries(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.CreditEntry], error)
	// NextCreditExpiry returns the soonest expiry after now of a gift that
	// has not expired or been reversed; the zero value when there is none.
	NextCreditExpiry(ctx context.Context, orgID model.OrgID, now time.Time) (model.ExpiringCredit, error)
	// ListExpiredCreditGifts returns, across every organization (inside a
	// tenant transaction: that organization only), the gifts that expired
	// by now and have no expiry entry, ordered by organization and entry
	// after the given position (zero for the first page).
	ListExpiredCreditGifts(ctx context.Context, now time.Time, after model.ExpirableGift, limit int) ([]model.ExpirableGift, error)
	// CheckCreditLedgers verifies, across every organization, that the last
	// balance_after of each ledger equals the sum of its amounts, and that
	// every grant and reversal by staff has its audit row. It returns at
	// most limit offenders of each kind.
	CheckCreditLedgers(ctx context.Context, limit int) (model.CreditCheck, error)
}
