// Package inbox is the inbox desired-state use case (docs/INBOX.md,
// ADR-002, ADR-013): per-domain inbound settings, mailboxes, aliases and
// inbound routes and mailbox app passwords (InboxService), and the platform reads and writes of the
// concord-inbox reconciler and MTA hook (InboxSyncService).
//
// Security properties:
//
//   - Every tenant call is scoped by the principal's organization and its
//     domain binding; the sync calls are reachable only with the inbox
//     service token and check that a named domain belongs to the named
//     organization.
//   - Inbound mail can only be enabled on a verified domain, so a pending
//     claim on someone else's name never receives their mail.
//   - Alias targets must be mailboxes of the same organization: an alias is
//     never an open forwarder to outside addresses.
//   - Route URLs follow the webhook URL policy (https, public addresses,
//     resolved at creation; concord-inbox checks the connected address
//     again). Route signing secrets ("whsec_...") are generated from
//     crypto/rand, shown once, and stored envelope-encrypted with
//     model.InboundRouteSecretAAD; only ResolveRecipient (inbox service
//     token) opens them.
//   - App passwords ("apw_...") are generated from crypto/rand (180 bits),
//     shown once, and stored only as an Argon2id hash; a replayed create
//     returns the secret sealed under model.AppPasswordSecretAAD. Hashes
//     leave the core only through the sync calls (inbox service token).
//     SMTP logins are verified here (AuthenticateAppPassword) with the same
//     refusal for every failure.
//   - Addresses, URLs and secrets are never logged.
package inbox

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/provision"
	"github.com/meghrazchi/concord/internal/core/webhook"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/search"
)

// Idempotency operations and audit actions.
const (
	OperationSettings     = "inbox.settings"
	OperationCreateMbx    = "inbox.mailbox_create"
	OperationUpdateMbx    = "inbox.mailbox_update"
	OperationCreateAlias  = "inbox.alias_create"
	OperationCreateRoute  = "inbox.route_create"
	ActionEnable          = "inbox.enable"
	ActionDisable         = "inbox.disable"
	ActionMailboxCreate   = "inbox.mailbox_create"
	ActionMailboxUpdate   = "inbox.mailbox_update"
	ActionMailboxDelete   = "inbox.mailbox_delete"
	ActionAliasCreate     = "inbox.alias_create"
	ActionAliasDelete     = "inbox.alias_delete"
	ActionRouteCreate     = "inbox.route_create"
	ActionRouteDelete     = "inbox.route_delete"
	maxSyncDomainsPerPage = 1000
	secretBytes           = 32
)

// Deps are the dependencies of Service; all but Shard and Search are
// required.
type Deps struct {
	// Inbox reads the inbox state outside transactions.
	Inbox ports.InboxStore
	// Domains reads domains.
	Domains ports.DomainStore
	// Organizations tells whether a mailbox's organization may be used: an
	// app password of a suspended organization, or one with a pending
	// deletion, authenticates nothing.
	Organizations ports.OrganizationStore
	// OrganizationPurge lists the purged organizations whose external data
	// concord-inbox still has to remove, and records that it did.
	OrganizationPurge ports.OrganizationPurgeStore
	// Tx runs writes atomically with their audit events.
	Tx ports.Transactor
	// Idempotency reserves idempotency keys.
	Idempotency ports.IdempotencyStore
	// Keys seals and opens route signing secrets.
	Keys ports.KeyManager
	// Resolver resolves route hosts for the SSRF check.
	Resolver ports.HostResolver
	// IDs generates IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Audit records the changes.
	Audit *audit.Recorder
	// Policy decides which route URLs are accepted (https is required
	// regardless).
	Policy webhook.URLPolicy
	// Limits resolves the mailbox settings of the catalog (the default quota
	// and mailboxes.max_count, ADR-032). Optional: without it a mailbox gets
	// model.DefaultMailboxQuota and the count is not limited.
	Limits provision.Limits
	// Shard is the Stalwart shard new inbound domains are assigned to
	// (default model.DefaultShard).
	Shard string
	// Search runs mail searches (SearchMail). Optional: without it
	// SearchMail answers unavailable.
	Search search.Searcher
	// Logger receives operational warnings (never secrets or addresses);
	// optional.
	Logger *slog.Logger
}

// Service implements InboxService and InboxSyncService. It is safe for
// concurrent use.
type Service struct {
	d      Deps
	once   audit.Idempotent
	random io.Reader
	auth   *appAuth
}

// New validates deps and returns the service.
func New(deps Deps) (*Service, error) {
	if deps.Inbox == nil || deps.Domains == nil || deps.Organizations == nil || deps.OrganizationPurge == nil || deps.Tx == nil || deps.Idempotency == nil || deps.Keys == nil ||
		deps.Resolver == nil || deps.IDs == nil || deps.Clock == nil || deps.Audit == nil {
		return nil, errors.New("inbox: every dependency except Shard is required")
	}
	if deps.Shard == "" {
		deps.Shard = model.DefaultShard
	}
	if !model.ValidShard(deps.Shard) {
		return nil, errors.New("inbox: the shard must be 1-32 characters [a-z0-9-]")
	}
	return &Service{d: deps, once: audit.Idempotent{Store: deps.Idempotency, Tx: deps.Tx, Clock: deps.Clock}, random: rand.Reader, auth: newAppAuth()}, nil
}

// MailboxView is a mailbox with its full address.
type MailboxView struct {
	model.Mailbox
	// Address is local_part@domain.
	Address string
}

// AliasView is an alias with its full address.
type AliasView struct {
	model.Alias
	// Address is local_part@domain ("*@domain" for the catch-all).
	Address string
}

func requireScope(p model.Principal, scope model.Scope) error {
	if p.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !p.HasScope(scope) {
		return model.ErrPermissionDenied
	}
	return nil
}

func validateKey(key string) error {
	if key == "" {
		return nil
	}
	if err := model.ValidateIdempotencyKey(key); err != nil {
		return fmt.Errorf("inbox: %w", err)
	}
	return nil
}

// now returns the clock's time at the precision every store keeps
// (microseconds), so a stored UpdatedAt compares equal to what was read.
func (s *Service) now() time.Time { return s.d.Clock.Now().UTC().Truncate(time.Microsecond) }

// domain resolves rawID for p (scope checked by the caller).
func (s *Service) domain(ctx context.Context, p model.Principal, rawID string) (model.Domain, error) {
	id, err := model.ParseDomainID(strings.TrimSpace(rawID))
	if err != nil {
		return model.Domain{}, fmt.Errorf("inbox: %w", err)
	}
	if p.DomainID != "" && id != p.DomainID {
		return model.Domain{}, fmt.Errorf("inbox: %w", model.ErrNotFound)
	}
	d, err := s.d.Domains.GetDomain(ctx, p.OrgID, id)
	if err != nil {
		return model.Domain{}, fmt.Errorf("inbox: domain: %w", err)
	}
	return d, nil
}

// requireEnabled fails unless inbound mail is enabled for the domain.
func requireEnabled(ctx context.Context, tx ports.Stores, orgID model.OrgID, id model.DomainID) error {
	st, err := tx.Inbox.GetInboundSettings(ctx, orgID, id)
	if errors.Is(err, model.ErrNotFound) || (err == nil && !st.Enabled) {
		return model.Invalid("domain_id", "inbound mail is not enabled for this domain; enable it first")
	}
	if err != nil {
		return fmt.Errorf("inbox: settings: %w", err)
	}
	return nil
}

func address(local, domain string) string { return local + "@" + domain }

// ---- inbound settings ----

// GetSettings returns a domain's inbound settings (inbox:read); a domain
// that never enabled inbound mail reports Enabled false and no shard.
func (s *Service) GetSettings(ctx context.Context, p model.Principal, rawDomainID string) (model.InboundSettings, error) {
	if err := requireScope(p, model.ScopeInboxRead); err != nil {
		return model.InboundSettings{}, err
	}
	d, err := s.domain(ctx, p, rawDomainID)
	if err != nil {
		return model.InboundSettings{}, err
	}
	st, err := s.d.Inbox.GetInboundSettings(ctx, p.OrgID, d.ID)
	if errors.Is(err, model.ErrNotFound) {
		return model.InboundSettings{OrgID: p.OrgID, DomainID: d.ID}, nil
	}
	if err != nil {
		return model.InboundSettings{}, fmt.Errorf("inbox: settings: %w", err)
	}
	return st, nil
}

// UpdateSettings enables or disables inbound mail (inbox:write). Enabling
// requires a verified domain (DOMAIN_NOT_VERIFIED). The shard of a domain
// is kept once assigned.
func (s *Service) UpdateSettings(ctx context.Context, principal model.Principal, rawDomainID string, enabled bool, key string) (model.InboundSettings, error) {
	if err := requireScope(principal, model.ScopeInboxWrite); err != nil {
		return model.InboundSettings{}, err
	}
	if err := validateKey(key); err != nil {
		return model.InboundSettings{}, err
	}
	domain, err := s.domain(ctx, principal, rawDomainID)
	if err != nil {
		return model.InboundSettings{}, err
	}
	if enabled && domain.Status != model.DomainActive && domain.Status != model.DomainDegradedDNS {
		return model.InboundSettings{}, model.Reject(reason.DomainNotVerified, //nolint:wrapcheck // a rejection is returned as is
			"verify the domain's DNS records before it receives mail")
	}
	var out model.InboundSettings
	_, err = s.once.Run(ctx, principal.OrgID, OperationSettings, key,
		audit.RequestHash(principal.ActorID(), string(domain.ID), strconv.FormatBool(enabled)),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			shard := s.d.Shard
			if cur, err := tx.Inbox.GetInboundSettings(ctx, principal.OrgID, domain.ID); err == nil {
				shard = cur.Shard
			} else if !errors.Is(err, model.ErrNotFound) {
				return "", nil, fmt.Errorf("inbox: settings: %w", err)
			}
			out = model.InboundSettings{OrgID: principal.OrgID, DomainID: domain.ID, Enabled: enabled, Shard: shard, UpdatedAt: s.now()}
			if err := tx.Inbox.PutInboundSettings(ctx, principal.OrgID, out); err != nil {
				return "", nil, fmt.Errorf("inbox: settings: %w", err)
			}
			action := ActionDisable
			if enabled {
				action = ActionEnable
			}
			if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: action}); err != nil {
				return "", nil, err //nolint:wrapcheck // audit errors are already wrapped
			}
			return string(domain.ID), nil, nil
		})
	if err != nil {
		return model.InboundSettings{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.DomainID == "" { // replayed
		return s.GetSettings(ctx, principal, string(domain.ID))
	}
	return out, nil
}

// ---- mailboxes ----

// CreateMailboxInput describes a mailbox.
type CreateMailboxInput struct {
	// DomainID is the domain.
	DomainID string
	// LocalPart is the local part (canonicalized).
	LocalPart string
	// QuotaBytes is the quota; 0 means the plan's mailboxes.storage_bytes
	// (model.DefaultMailboxQuota without a plan).
	QuotaBytes int64
	// OwnerUserID is the optional owning console user.
	OwnerUserID string
	// IdempotencyKey makes retries return the same mailbox.
	IdempotencyKey string
}

// quota validates a requested quota; 0 yields fallback.
func quota(q, fallback int64) (int64, error) {
	if q == 0 {
		return fallback, nil
	}
	if q < model.MinMailboxQuota || q > model.MaxMailboxQuota {
		return 0, model.Invalid("quota_bytes", "must be between 1 MiB and 1 TiB")
	}
	return q, nil
}

func owner(raw string) (model.UserID, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	id, err := model.ParseUserID(raw)
	if err != nil {
		return "", fmt.Errorf("inbox: %w", err)
	}
	return id, nil
}

// CreateMailbox creates a mailbox in provisioning state (inbox:write).
func (s *Service) CreateMailbox(ctx context.Context, principal model.Principal, in CreateMailboxInput) (MailboxView, error) {
	if err := requireScope(principal, model.ScopeInboxWrite); err != nil {
		return MailboxView{}, err
	}
	if err := validateKey(in.IdempotencyKey); err != nil {
		return MailboxView{}, err
	}
	domain, err := s.domain(ctx, principal, in.DomainID)
	if err != nil {
		return MailboxView{}, err
	}
	local, err := model.CanonicalLocalPart(strings.TrimSpace(in.LocalPart))
	if err != nil {
		return MailboxView{}, err //nolint:wrapcheck // a validation error
	}
	limits, err := s.mailboxLimits(ctx, principal.OrgID)
	if err != nil {
		return MailboxView{}, err
	}
	quotaBytes, err := quota(in.QuotaBytes, limits.DefaultQuota())
	if err != nil {
		return MailboxView{}, err
	}
	own, err := owner(in.OwnerUserID)
	if err != nil {
		return MailboxView{}, err
	}
	var created model.Mailbox
	out, err := s.once.Run(ctx, principal.OrgID, OperationCreateMbx, in.IdempotencyKey,
		audit.RequestHash(principal.ActorID(), string(domain.ID), local, strconv.FormatInt(in.QuotaBytes, 10), string(own)),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			var err error
			if created, err = s.insertMailbox(ctx, tx, principal, domain, model.Mailbox{LocalPart: local, QuotaBytes: quotaBytes, OwnerUserID: own}, limits); err != nil {
				return "", nil, err
			}
			return string(created.ID), nil, nil
		})
	if err != nil {
		return MailboxView{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.Replayed {
		m, err := s.d.Inbox.GetMailbox(ctx, principal.OrgID, domain.ID, model.MailboxID(out.ResourceID))
		if err != nil {
			return MailboxView{}, fmt.Errorf("inbox: replay: %w", err)
		}
		created = m
	}
	return MailboxView{Mailbox: created, Address: address(created.LocalPart, domain.Name)}, nil
}

// insertMailbox stores the new mailbox (its LocalPart, QuotaBytes and
// OwnerUserID are set in want) in provisioning state, refused when the
// organization is at its mailbox limit, with its audit event.
func (s *Service) insertMailbox(ctx context.Context, tx ports.Stores, principal model.Principal, domain model.Domain,
	want model.Mailbox, limits provision.MailboxLimits,
) (model.Mailbox, error) {
	if err := requireEnabled(ctx, tx, principal.OrgID, domain.ID); err != nil {
		return model.Mailbox{}, err
	}
	if err := tx.Inbox.LockMailboxCreation(ctx, principal.OrgID); err != nil {
		return model.Mailbox{}, fmt.Errorf("inbox: lock mailbox creation: %w", err)
	}
	existing, err := tx.Inbox.CountMailboxes(ctx, principal.OrgID)
	if err != nil {
		return model.Mailbox{}, fmt.Errorf("inbox: count mailboxes: %w", err)
	}
	if err := limits.CheckMailboxCount(existing); err != nil {
		return model.Mailbox{}, err //nolint:wrapcheck // a rejection is returned unchanged
	}
	u, err := s.d.IDs.NewUUID()
	if err != nil {
		return model.Mailbox{}, fmt.Errorf("inbox: new id: %w", err)
	}
	now := s.now()
	created := model.Mailbox{
		ID: model.NewMailboxID(u), OrgID: principal.OrgID, DomainID: domain.ID, LocalPart: want.LocalPart, QuotaBytes: want.QuotaBytes,
		OwnerUserID: want.OwnerUserID, Active: true, Status: model.MailboxProvisioning, CreatedAt: now, UpdatedAt: now,
	}
	if err := tx.Inbox.CreateMailbox(ctx, principal.OrgID, created); err != nil {
		return model.Mailbox{}, addressTaken(fmt.Errorf("inbox: create mailbox: %w", err))
	}
	if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionMailboxCreate}); err != nil {
		return model.Mailbox{}, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return created, nil
}

// mailboxLimits resolves the mailbox settings of the organization; without
// Limits there are none (no limit, the platform's default quota).
func (s *Service) mailboxLimits(ctx context.Context, orgID model.OrgID) (provision.MailboxLimits, error) {
	if s.d.Limits == nil {
		return provision.MailboxLimits{}, nil
	}
	org, err := s.d.Organizations.GetOrganization(ctx, orgID)
	if err != nil {
		return provision.MailboxLimits{}, fmt.Errorf("inbox: organization: %w", err)
	}
	limits, err := provision.ResolveMailboxLimits(ctx, s.d.Limits, org)
	if err != nil {
		return provision.MailboxLimits{}, fmt.Errorf("inbox: %w", err)
	}
	return limits, nil
}

// addressTaken turns a store conflict into a clear message.
func addressTaken(err error) error {
	if errors.Is(err, model.ErrConflict) {
		return &model.RejectionError{Reason: reason.AlreadyExists, Message: "the address is already used by a mailbox or alias of the domain"}
	}
	return err
}

// GetMailbox returns a mailbox (inbox:read).
func (s *Service) GetMailbox(ctx context.Context, principal model.Principal, rawDomainID, rawID string) (MailboxView, error) {
	if err := requireScope(principal, model.ScopeInboxRead); err != nil {
		return MailboxView{}, err
	}
	domain, err := s.domain(ctx, principal, rawDomainID)
	if err != nil {
		return MailboxView{}, err
	}
	id, err := model.ParseMailboxID(strings.TrimSpace(rawID))
	if err != nil {
		return MailboxView{}, fmt.Errorf("inbox: %w", err)
	}
	m, err := s.d.Inbox.GetMailbox(ctx, principal.OrgID, domain.ID, id)
	if err != nil {
		return MailboxView{}, fmt.Errorf("inbox: get mailbox: %w", err)
	}
	return MailboxView{Mailbox: m, Address: address(m.LocalPart, domain.Name)}, nil
}

// ListMailboxes lists a domain's mailboxes, newest first (inbox:read).
func (s *Service) ListMailboxes(ctx context.Context, p model.Principal, rawDomainID string, page model.PageRequest) (model.Page[MailboxView], error) {
	if err := requireScope(p, model.ScopeInboxRead); err != nil {
		return model.Page[MailboxView]{}, err
	}
	d, err := s.domain(ctx, p, rawDomainID)
	if err != nil {
		return model.Page[MailboxView]{}, err
	}
	return s.fetchMailboxPage(ctx, d, page)
}

func (s *Service) fetchMailboxPage(ctx context.Context, d model.Domain, page model.PageRequest) (model.Page[MailboxView], error) {
	res, err := s.d.Inbox.ListMailboxes(ctx, d.OrgID, d.ID, page)
	if err != nil {
		return model.Page[MailboxView]{}, fmt.Errorf("inbox: list mailboxes: %w", err)
	}
	out := model.Page[MailboxView]{Items: make([]MailboxView, len(res.Items)), NextCursor: res.NextCursor}
	for i := range res.Items {
		out.Items[i] = MailboxView{Mailbox: res.Items[i], Address: address(res.Items[i].LocalPart, d.Name)}
	}
	return out, nil
}

// UpdateMailboxInput changes a mailbox; nil fields keep their value.
type UpdateMailboxInput struct {
	// DomainID is the domain.
	DomainID string
	// MailboxID is the mailbox.
	MailboxID string
	// QuotaBytes is the new quota.
	QuotaBytes *int64
	// Active is the new active flag.
	Active *bool
	// OwnerUserID is the new owner ("" clears it).
	OwnerUserID *string
	// RetentionDays is the new retention in days (0 keeps mail).
	RetentionDays *int
	// IdempotencyKey makes retries return the same result.
	IdempotencyKey string
}

// UpdateMailbox changes a mailbox (inbox:write); it is provisioning again
// until Stalwart has the change.
func (s *Service) UpdateMailbox(ctx context.Context, principal model.Principal, in UpdateMailboxInput) (MailboxView, error) {
	if err := requireScope(principal, model.ScopeInboxWrite); err != nil {
		return MailboxView{}, err
	}
	if err := validateKey(in.IdempotencyKey); err != nil {
		return MailboxView{}, err
	}
	domain, err := s.domain(ctx, principal, in.DomainID)
	if err != nil {
		return MailboxView{}, err
	}
	id, err := model.ParseMailboxID(strings.TrimSpace(in.MailboxID))
	if err != nil {
		return MailboxView{}, fmt.Errorf("inbox: %w", err)
	}
	change, err := newMailboxChange(in)
	if err != nil {
		return MailboxView{}, err
	}
	hash := append([]string{principal.ActorID(), string(domain.ID), string(id)}, change.hash...)
	var updated model.Mailbox
	_, err = s.once.Run(ctx, principal.OrgID, OperationUpdateMbx, in.IdempotencyKey, audit.RequestHash(hash...),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			m, err := tx.Inbox.GetMailbox(ctx, principal.OrgID, domain.ID, id)
			if err != nil {
				return "", nil, fmt.Errorf("inbox: get mailbox: %w", err)
			}
			change.apply(&m, s.now())
			if updated, err = tx.Inbox.UpdateMailbox(ctx, principal.OrgID, m); err != nil {
				return "", nil, fmt.Errorf("inbox: update mailbox: %w", err)
			}
			if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionMailboxUpdate}); err != nil {
				return "", nil, err //nolint:wrapcheck // audit errors are already wrapped
			}
			return string(id), nil, nil
		})
	if err != nil {
		return MailboxView{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if updated.ID == "" { // replayed: the current state
		return s.GetMailbox(ctx, principal, string(domain.ID), string(id))
	}
	return MailboxView{Mailbox: updated, Address: address(updated.LocalPart, domain.Name)}, nil
}

// mailboxChange is a validated UpdateMailboxInput.
type mailboxChange struct {
	quota  *int64
	owner  *model.UserID
	active *bool
	retain *int
	hash   []string // the request-hash parts of the change
}

func newMailboxChange(in UpdateMailboxInput) (mailboxChange, error) {
	if in.QuotaBytes == nil && in.Active == nil && in.OwnerUserID == nil && in.RetentionDays == nil {
		return mailboxChange{}, model.Invalid("mailbox", "set at least one of quota_bytes, active, owner_user_id and retention_days")
	}
	var change mailboxChange
	if in.RetentionDays != nil {
		if err := model.CheckRetentionDays(*in.RetentionDays); err != nil {
			return mailboxChange{}, err //nolint:wrapcheck // a validation error
		}
		change.retain = in.RetentionDays
		change.hash = append(change.hash, "r", strconv.Itoa(*in.RetentionDays))
	}
	if in.QuotaBytes != nil {
		q, err := quota(*in.QuotaBytes, model.DefaultMailboxQuota)
		if err != nil || *in.QuotaBytes == 0 {
			return mailboxChange{}, model.Invalid("quota_bytes", "must be between 1 MiB and 1 TiB")
		}
		change.quota = &q
		change.hash = append(change.hash, "q", strconv.FormatInt(q, 10))
	}
	if in.OwnerUserID != nil {
		own, err := owner(*in.OwnerUserID)
		if err != nil {
			return mailboxChange{}, err
		}
		change.owner = &own
		change.hash = append(change.hash, "o", string(own))
	}
	if in.Active != nil {
		change.active = in.Active
		change.hash = append(change.hash, "a", strconv.FormatBool(*in.Active))
	}
	return change, nil
}

// apply changes m; UpdatedAt strictly increases, so a status report for
// the previous version is recognized as stale.
func (ch mailboxChange) apply(mailbox *model.Mailbox, now time.Time) {
	if ch.quota != nil {
		mailbox.QuotaBytes = *ch.quota
	}
	if ch.owner != nil {
		mailbox.OwnerUserID = *ch.owner
	}
	if ch.active != nil {
		mailbox.Active = *ch.active
	}
	if ch.retain != nil {
		mailbox.RetentionDays = *ch.retain
	}
	if !now.After(mailbox.UpdatedAt) {
		now = mailbox.UpdatedAt.Add(time.Microsecond)
	}
	mailbox.UpdatedAt = now
}

// DeleteMailbox deletes a mailbox (inbox:write). The key is validated
// only: deleting twice reports not found.
func (s *Service) DeleteMailbox(ctx context.Context, principal model.Principal, rawDomainID, rawID, key string) error {
	if err := requireScope(principal, model.ScopeInboxWrite); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	d, err := s.domain(ctx, principal, rawDomainID)
	if err != nil {
		return err
	}
	id, err := model.ParseMailboxID(strings.TrimSpace(rawID))
	if err != nil {
		return fmt.Errorf("inbox: %w", err)
	}
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Inbox.DeleteMailbox(ctx, principal.OrgID, d.ID, id); err != nil {
			return fmt.Errorf("inbox: delete mailbox: %w", err)
		}
		_, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionMailboxDelete})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	return err //nolint:wrapcheck // errors are wrapped inside
}

// ---- aliases ----

// CreateAliasInput describes an alias.
type CreateAliasInput struct {
	// DomainID is the domain.
	DomainID string
	// LocalPart is the local part or "*".
	LocalPart string
	// Targets are mailbox addresses of the organization.
	Targets []string
	// IdempotencyKey makes retries return the same alias.
	IdempotencyKey string
}

// canonicalTarget lower-cases and validates an alias target address.
func canonicalTarget(raw string) (local, domain string, err error) {
	raw = strings.TrimSpace(raw)
	bad := model.Invalid("targets", "must be mailbox addresses of your organization, such as ana@example.com")
	if raw == "" || len(raw) > model.MaxAddressLen {
		return "", "", bad
	}
	l, dom, ok := model.SplitAddress(strings.ToLower(raw))
	if !ok {
		return "", "", bad
	}
	if local, err = model.CanonicalLocalPart(l); err != nil {
		return "", "", bad
	}
	if domain, err = model.NormalizeDomain(dom); err != nil {
		return "", "", bad
	}
	return local, domain, nil
}

// targets canonicalizes and checks the targets of an alias inside the
// transaction: each must be a mailbox of orgID on a domain of orgID.
func (s *Service) targets(ctx context.Context, tx ports.Stores, orgID model.OrgID, self string, raw []string) ([]string, error) {
	if len(raw) == 0 || len(raw) > model.MaxAliasTargets {
		return nil, model.Invalid("targets", "must list 1-20 mailbox addresses")
	}
	out := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, r := range raw {
		local, dom, err := canonicalTarget(r)
		if err != nil {
			return nil, err
		}
		fullAddress := address(local, dom)
		if fullAddress == self {
			return nil, model.Invalid("targets", "an alias cannot deliver to itself")
		}
		if seen[fullAddress] {
			continue
		}
		seen[fullAddress] = true
		td, err := tx.Domains.GetDomainByName(ctx, orgID, dom)
		if err == nil {
			_, err = tx.Inbox.GetMailboxByLocalPart(ctx, orgID, td.ID, local)
		}
		if errors.Is(err, model.ErrNotFound) {
			return nil, model.Invalid("targets", "every target must be a mailbox of your organization; create it first")
		}
		if err != nil {
			return nil, fmt.Errorf("inbox: alias target: %w", err)
		}
		out = append(out, fullAddress)
	}
	return out, nil
}

// CreateAlias creates an alias (inbox:write).
func (s *Service) CreateAlias(ctx context.Context, principal model.Principal, in CreateAliasInput) (AliasView, error) {
	if err := requireScope(principal, model.ScopeInboxWrite); err != nil {
		return AliasView{}, err
	}
	if err := validateKey(in.IdempotencyKey); err != nil {
		return AliasView{}, err
	}
	domain, err := s.domain(ctx, principal, in.DomainID)
	if err != nil {
		return AliasView{}, err
	}
	local, err := aliasLocalPart(in)
	if err != nil {
		return AliasView{}, err
	}
	self := address(local, domain.Name)
	var created model.Alias
	out, err := s.once.Run(ctx, principal.OrgID, OperationCreateAlias, in.IdempotencyKey,
		audit.RequestHash(append([]string{principal.ActorID(), string(domain.ID), local}, in.Targets...)...),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			if err := requireEnabled(ctx, tx, principal.OrgID, domain.ID); err != nil {
				return "", nil, err
			}
			ts, err := s.targets(ctx, tx, principal.OrgID, self, in.Targets)
			if err != nil {
				return "", nil, err
			}
			u, err := s.d.IDs.NewUUID()
			if err != nil {
				return "", nil, fmt.Errorf("inbox: new id: %w", err)
			}
			created = model.Alias{
				ID: model.NewAliasID(u), OrgID: principal.OrgID, DomainID: domain.ID, LocalPart: local, Targets: ts, CreatedAt: s.now(),
			}
			if err := tx.Inbox.CreateAlias(ctx, principal.OrgID, created); err != nil {
				return "", nil, addressTaken(fmt.Errorf("inbox: create alias: %w", err))
			}
			if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionAliasCreate}); err != nil {
				return "", nil, err //nolint:wrapcheck // audit errors are already wrapped
			}
			return string(created.ID), nil, nil
		})
	if err != nil {
		return AliasView{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.Replayed {
		if created, err = s.replayAlias(ctx, domain, local, out.ResourceID); err != nil {
			return AliasView{}, err
		}
	}
	return AliasView{Alias: created, Address: address(created.LocalPart, domain.Name)}, nil
}

// aliasLocalPart validates an alias's local part and target count.
func aliasLocalPart(in CreateAliasInput) (string, error) {
	local := strings.TrimSpace(in.LocalPart)
	if local != model.CatchAllLocalPart {
		var err error
		if local, err = model.CanonicalLocalPart(local); err != nil {
			return "", err //nolint:wrapcheck // a validation error
		}
	}
	if len(in.Targets) == 0 || len(in.Targets) > model.MaxAliasTargets {
		return "", model.Invalid("targets", "must list 1-20 mailbox addresses")
	}
	return local, nil
}

// replayAlias returns the alias a replayed creation made.
func (s *Service) replayAlias(ctx context.Context, d model.Domain, local, id string) (model.Alias, error) {
	a, err := s.d.Inbox.GetAliasByLocalPart(ctx, d.OrgID, d.ID, local)
	if err != nil || string(a.ID) != id {
		return model.Alias{}, fmt.Errorf("inbox: replay: %w", model.ErrNotFound)
	}
	return a, nil
}

// ListAliases lists a domain's aliases, newest first (inbox:read).
func (s *Service) ListAliases(ctx context.Context, p model.Principal, rawDomainID string, page model.PageRequest) (model.Page[AliasView], error) {
	if err := requireScope(p, model.ScopeInboxRead); err != nil {
		return model.Page[AliasView]{}, err
	}
	d, err := s.domain(ctx, p, rawDomainID)
	if err != nil {
		return model.Page[AliasView]{}, err
	}
	return s.fetchAliasPage(ctx, d, page)
}

func (s *Service) fetchAliasPage(ctx context.Context, d model.Domain, page model.PageRequest) (model.Page[AliasView], error) {
	res, err := s.d.Inbox.ListAliases(ctx, d.OrgID, d.ID, page)
	if err != nil {
		return model.Page[AliasView]{}, fmt.Errorf("inbox: list aliases: %w", err)
	}
	out := model.Page[AliasView]{Items: make([]AliasView, len(res.Items)), NextCursor: res.NextCursor}
	for i := range res.Items {
		out.Items[i] = AliasView{Alias: res.Items[i], Address: address(res.Items[i].LocalPart, d.Name)}
	}
	return out, nil
}

// DeleteAlias deletes an alias (inbox:write).
func (s *Service) DeleteAlias(ctx context.Context, principal model.Principal, rawDomainID, rawID, key string) error {
	if err := requireScope(principal, model.ScopeInboxWrite); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	d, err := s.domain(ctx, principal, rawDomainID)
	if err != nil {
		return err
	}
	id, err := model.ParseAliasID(strings.TrimSpace(rawID))
	if err != nil {
		return fmt.Errorf("inbox: %w", err)
	}
	return s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error { //nolint:wrapcheck // errors are wrapped inside
		if err := tx.Inbox.DeleteAlias(ctx, principal.OrgID, d.ID, id); err != nil {
			return fmt.Errorf("inbox: delete alias: %w", err)
		}
		_, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionAliasDelete})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
}

// ---- inbound routes ----

// CreateRouteInput describes an inbound route.
type CreateRouteInput struct {
	// DomainID is the domain.
	DomainID string
	// Pattern is the local-part pattern.
	Pattern string
	// WebhookURL is the https URL.
	WebhookURL string
	// StripReplies asks for stripped_text.
	StripReplies bool
	// IdempotencyKey makes retries return the same route and secret.
	IdempotencyKey string
}

// CreatedRoute is a new route with its signing secret, shown once.
type CreatedRoute struct {
	// Route is the stored route.
	Route model.InboundRoute
	// Secret is the signing secret ("whsec_...").
	Secret string
}

// CreateRoute creates an inbound route (inbox:write). The URL is checked
// and its host resolved before anything is stored; a replay with the same
// key returns the same route and secret.
func (s *Service) CreateRoute(ctx context.Context, principal model.Principal, in CreateRouteInput) (CreatedRoute, error) {
	if err := requireScope(principal, model.ScopeInboxWrite); err != nil {
		return CreatedRoute{}, err
	}
	if err := validateKey(in.IdempotencyKey); err != nil {
		return CreatedRoute{}, err
	}
	domain, err := s.domain(ctx, principal, in.DomainID)
	if err != nil {
		return CreatedRoute{}, err
	}
	pattern, err := model.CanonicalRoutePattern(strings.TrimSpace(in.Pattern))
	if err != nil {
		return CreatedRoute{}, err //nolint:wrapcheck // a validation error
	}
	rawURL, host, err := s.d.Policy.ParseURL(in.WebhookURL)
	if err != nil {
		return CreatedRoute{}, model.Invalid("webhook_url", "must be an https URL on a public address")
	}
	if !strings.HasPrefix(rawURL, "https://") {
		return CreatedRoute{}, model.Invalid("webhook_url", "must use https")
	}
	if err := s.d.Policy.CheckHost(ctx, s.d.Resolver, host); err != nil {
		return CreatedRoute{}, err //nolint:wrapcheck // validation errors of the URL policy
	}
	var created CreatedRoute
	out, err := s.once.Run(ctx, principal.OrgID, OperationCreateRoute, in.IdempotencyKey,
		audit.RequestHash(principal.ActorID(), string(domain.ID), pattern, rawURL, strconv.FormatBool(in.StripReplies)),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			var err error
			if created, err = s.createRouteInTx(ctx, tx, principal, domain.ID, pattern, rawURL, in.StripReplies); err != nil {
				return "", nil, err
			}
			return string(created.Route.ID), nil, nil
		})
	if err != nil {
		return CreatedRoute{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if !out.Replayed {
		return created, nil
	}
	r, err := s.d.Inbox.GetInboundRoute(ctx, principal.OrgID, domain.ID, model.InboundRouteID(out.ResourceID))
	if err != nil {
		return CreatedRoute{}, fmt.Errorf("inbox: replay: %w", err)
	}
	secret, err := s.d.Keys.Decrypt(ctx, r.SecretSealed, model.InboundRouteSecretAAD(principal.OrgID, r.ID))
	if err != nil {
		return CreatedRoute{}, fmt.Errorf("inbox: opening the secret: %w", err)
	}
	return CreatedRoute{Route: r, Secret: string(secret)}, nil
}

func (s *Service) createRouteInTx(ctx context.Context, tx ports.Stores, principal model.Principal, domainID model.DomainID,
	pattern, rawURL string, strip bool,
) (CreatedRoute, error) {
	if err := requireEnabled(ctx, tx, principal.OrgID, domainID); err != nil {
		return CreatedRoute{}, err
	}
	n, err := tx.Inbox.CountInboundRoutes(ctx, principal.OrgID, domainID)
	if err != nil {
		return CreatedRoute{}, fmt.Errorf("inbox: count routes: %w", err)
	}
	if n >= model.MaxRoutesPerDomain {
		return CreatedRoute{}, model.Invalid("match_pattern", "a domain has at most 100 inbound routes")
	}
	u, err := s.d.IDs.NewUUID()
	if err != nil {
		return CreatedRoute{}, fmt.Errorf("inbox: new id: %w", err)
	}
	var raw [secretBytes]byte
	if _, err := io.ReadFull(s.random, raw[:]); err != nil {
		return CreatedRoute{}, fmt.Errorf("inbox: generating the secret: %w", err)
	}
	secret := webhook.SecretPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	route := model.InboundRoute{
		ID: model.NewInboundRouteID(u), OrgID: principal.OrgID, DomainID: domainID, Pattern: pattern, WebhookURL: rawURL,
		StripReplies: strip, CreatedAt: s.now(),
	}
	if route.SecretSealed, err = s.d.Keys.Encrypt(ctx, []byte(secret), model.InboundRouteSecretAAD(principal.OrgID, route.ID)); err != nil {
		return CreatedRoute{}, fmt.Errorf("inbox: sealing the secret: %w", err)
	}
	if err := tx.Inbox.CreateInboundRoute(ctx, principal.OrgID, route); err != nil {
		if errors.Is(err, model.ErrConflict) {
			return CreatedRoute{}, &model.RejectionError{Reason: reason.AlreadyExists, Message: "the domain already has a route with this pattern"}
		}
		return CreatedRoute{}, fmt.Errorf("inbox: create route: %w", err)
	}
	if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionRouteCreate}); err != nil {
		return CreatedRoute{}, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return CreatedRoute{Route: route, Secret: secret}, nil
}

// GetRoute returns a route without its secret (inbox:read).
func (s *Service) GetRoute(ctx context.Context, principal model.Principal, rawDomainID, rawID string) (model.InboundRoute, error) {
	if err := requireScope(principal, model.ScopeInboxRead); err != nil {
		return model.InboundRoute{}, err
	}
	d, err := s.domain(ctx, principal, rawDomainID)
	if err != nil {
		return model.InboundRoute{}, err
	}
	id, err := model.ParseInboundRouteID(strings.TrimSpace(rawID))
	if err != nil {
		return model.InboundRoute{}, fmt.Errorf("inbox: %w", err)
	}
	r, err := s.d.Inbox.GetInboundRoute(ctx, principal.OrgID, d.ID, id)
	if err != nil {
		return model.InboundRoute{}, fmt.Errorf("inbox: get route: %w", err)
	}
	return r, nil
}

// ListRoutes lists a domain's routes, newest first (inbox:read).
func (s *Service) ListRoutes(ctx context.Context, p model.Principal, rawDomainID string, page model.PageRequest) (model.Page[model.InboundRoute], error) {
	if err := requireScope(p, model.ScopeInboxRead); err != nil {
		return model.Page[model.InboundRoute]{}, err
	}
	d, err := s.domain(ctx, p, rawDomainID)
	if err != nil {
		return model.Page[model.InboundRoute]{}, err
	}
	res, err := s.d.Inbox.ListInboundRoutes(ctx, p.OrgID, d.ID, page)
	if err != nil {
		return model.Page[model.InboundRoute]{}, fmt.Errorf("inbox: list routes: %w", err)
	}
	return res, nil
}

// DeleteRoute deletes a route (inbox:write).
func (s *Service) DeleteRoute(ctx context.Context, principal model.Principal, rawDomainID, rawID, key string) error {
	if err := requireScope(principal, model.ScopeInboxWrite); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	d, err := s.domain(ctx, principal, rawDomainID)
	if err != nil {
		return err
	}
	id, err := model.ParseInboundRouteID(strings.TrimSpace(rawID))
	if err != nil {
		return fmt.Errorf("inbox: %w", err)
	}
	return s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error { //nolint:wrapcheck // errors are wrapped inside
		if err := tx.Inbox.DeleteInboundRoute(ctx, principal.OrgID, d.ID, id); err != nil {
			return fmt.Errorf("inbox: delete route: %w", err)
		}
		_, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionRouteDelete})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
}
