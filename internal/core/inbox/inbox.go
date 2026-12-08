// Package inbox is the inbox desired-state use case (docs/INBOX.md,
// ADR-002, ADR-013): per-domain inbound settings, mailboxes, aliases and
// inbound routes (InboxService), and the platform reads and writes of the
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
//   - Addresses, URLs and secrets are never logged.
package inbox

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/webhook"
	"github.com/meghrazchi/concord/internal/platform/reason"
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

// Deps are the dependencies of Service; all but Shard are required.
type Deps struct {
	// Inbox reads the inbox state outside transactions.
	Inbox ports.InboxStore
	// Domains reads domains.
	Domains ports.DomainStore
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
	// Shard is the Stalwart shard new inbound domains are assigned to
	// (default model.DefaultShard).
	Shard string
}

// Service implements InboxService and InboxSyncService. It is safe for
// concurrent use.
type Service struct {
	d      Deps
	once   audit.Idempotent
	random io.Reader
}

// New validates deps and returns the service.
func New(d Deps) (*Service, error) {
	if d.Inbox == nil || d.Domains == nil || d.Tx == nil || d.Idempotency == nil || d.Keys == nil ||
		d.Resolver == nil || d.IDs == nil || d.Clock == nil || d.Audit == nil {
		return nil, errors.New("inbox: every dependency except Shard is required")
	}
	if d.Shard == "" {
		d.Shard = model.DefaultShard
	}
	if !model.ValidShard(d.Shard) {
		return nil, errors.New("inbox: the shard must be 1-32 characters [a-z0-9-]")
	}
	return &Service{d: d, once: audit.Idempotent{Store: d.Idempotency, Tx: d.Tx, Clock: d.Clock}, random: rand.Reader}, nil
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
func (s *Service) UpdateSettings(ctx context.Context, p model.Principal, rawDomainID string, enabled bool, key string) (model.InboundSettings, error) {
	if err := requireScope(p, model.ScopeInboxWrite); err != nil {
		return model.InboundSettings{}, err
	}
	if err := validateKey(key); err != nil {
		return model.InboundSettings{}, err
	}
	d, err := s.domain(ctx, p, rawDomainID)
	if err != nil {
		return model.InboundSettings{}, err
	}
	if enabled && d.Status != model.DomainActive && d.Status != model.DomainDegradedDNS {
		return model.InboundSettings{}, model.Reject(reason.DomainNotVerified, //nolint:wrapcheck // a rejection is returned as is
			"verify the domain's DNS records before it receives mail")
	}
	var out model.InboundSettings
	_, err = s.once.Run(ctx, p.OrgID, OperationSettings, key,
		audit.RequestHash(p.ActorID(), string(d.ID), strconv.FormatBool(enabled)),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			shard := s.d.Shard
			if cur, err := tx.Inbox.GetInboundSettings(ctx, p.OrgID, d.ID); err == nil {
				shard = cur.Shard
			} else if !errors.Is(err, model.ErrNotFound) {
				return "", nil, fmt.Errorf("inbox: settings: %w", err)
			}
			out = model.InboundSettings{OrgID: p.OrgID, DomainID: d.ID, Enabled: enabled, Shard: shard, UpdatedAt: s.now()}
			if err := tx.Inbox.PutInboundSettings(ctx, p.OrgID, out); err != nil {
				return "", nil, fmt.Errorf("inbox: settings: %w", err)
			}
			action := ActionDisable
			if enabled {
				action = ActionEnable
			}
			if _, err := s.d.Audit.Record(ctx, tx.Audit, p, audit.Entry{Action: action}); err != nil {
				return "", nil, err //nolint:wrapcheck // audit errors are already wrapped
			}
			return string(d.ID), nil, nil
		})
	if err != nil {
		return model.InboundSettings{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.DomainID == "" { // replayed
		return s.GetSettings(ctx, p, string(d.ID))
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
	// QuotaBytes is the quota; 0 means model.DefaultMailboxQuota.
	QuotaBytes int64
	// OwnerUserID is the optional owning console user.
	OwnerUserID string
	// IdempotencyKey makes retries return the same mailbox.
	IdempotencyKey string
}

func quota(q int64) (int64, error) {
	if q == 0 {
		return model.DefaultMailboxQuota, nil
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
func (s *Service) CreateMailbox(ctx context.Context, p model.Principal, in CreateMailboxInput) (MailboxView, error) {
	if err := requireScope(p, model.ScopeInboxWrite); err != nil {
		return MailboxView{}, err
	}
	if err := validateKey(in.IdempotencyKey); err != nil {
		return MailboxView{}, err
	}
	d, err := s.domain(ctx, p, in.DomainID)
	if err != nil {
		return MailboxView{}, err
	}
	local, err := model.CanonicalLocalPart(strings.TrimSpace(in.LocalPart))
	if err != nil {
		return MailboxView{}, err //nolint:wrapcheck // a validation error
	}
	q, err := quota(in.QuotaBytes)
	if err != nil {
		return MailboxView{}, err
	}
	own, err := owner(in.OwnerUserID)
	if err != nil {
		return MailboxView{}, err
	}
	var created model.Mailbox
	out, err := s.once.Run(ctx, p.OrgID, OperationCreateMbx, in.IdempotencyKey,
		audit.RequestHash(p.ActorID(), string(d.ID), local, strconv.FormatInt(q, 10), string(own)),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			if err := requireEnabled(ctx, tx, p.OrgID, d.ID); err != nil {
				return "", nil, err
			}
			u, err := s.d.IDs.NewUUID()
			if err != nil {
				return "", nil, fmt.Errorf("inbox: new id: %w", err)
			}
			now := s.now()
			created = model.Mailbox{
				ID: model.NewMailboxID(u), OrgID: p.OrgID, DomainID: d.ID, LocalPart: local, QuotaBytes: q,
				OwnerUserID: own, Active: true, Status: model.MailboxProvisioning, CreatedAt: now, UpdatedAt: now,
			}
			if err := tx.Inbox.CreateMailbox(ctx, p.OrgID, created); err != nil {
				return "", nil, addressTaken(fmt.Errorf("inbox: create mailbox: %w", err))
			}
			if _, err := s.d.Audit.Record(ctx, tx.Audit, p, audit.Entry{Action: ActionMailboxCreate}); err != nil {
				return "", nil, err //nolint:wrapcheck // audit errors are already wrapped
			}
			return string(created.ID), nil, nil
		})
	if err != nil {
		return MailboxView{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.Replayed {
		m, err := s.d.Inbox.GetMailbox(ctx, p.OrgID, d.ID, model.MailboxID(out.ResourceID))
		if err != nil {
			return MailboxView{}, fmt.Errorf("inbox: replay: %w", err)
		}
		created = m
	}
	return MailboxView{Mailbox: created, Address: address(created.LocalPart, d.Name)}, nil
}

// addressTaken turns a store conflict into a clear message.
func addressTaken(err error) error {
	if errors.Is(err, model.ErrConflict) {
		return &model.RejectionError{Reason: reason.AlreadyExists, Message: "the address is already used by a mailbox or alias of the domain"}
	}
	return err
}

// GetMailbox returns a mailbox (inbox:read).
func (s *Service) GetMailbox(ctx context.Context, p model.Principal, rawDomainID, rawID string) (MailboxView, error) {
	if err := requireScope(p, model.ScopeInboxRead); err != nil {
		return MailboxView{}, err
	}
	d, err := s.domain(ctx, p, rawDomainID)
	if err != nil {
		return MailboxView{}, err
	}
	id, err := model.ParseMailboxID(strings.TrimSpace(rawID))
	if err != nil {
		return MailboxView{}, fmt.Errorf("inbox: %w", err)
	}
	m, err := s.d.Inbox.GetMailbox(ctx, p.OrgID, d.ID, id)
	if err != nil {
		return MailboxView{}, fmt.Errorf("inbox: get mailbox: %w", err)
	}
	return MailboxView{Mailbox: m, Address: address(m.LocalPart, d.Name)}, nil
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
	return s.listMailboxes(ctx, d, page)
}

func (s *Service) listMailboxes(ctx context.Context, d model.Domain, page model.PageRequest) (model.Page[MailboxView], error) {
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
	// IdempotencyKey makes retries return the same result.
	IdempotencyKey string
}

// UpdateMailbox changes a mailbox (inbox:write); it is provisioning again
// until Stalwart has the change.
func (s *Service) UpdateMailbox(ctx context.Context, p model.Principal, in UpdateMailboxInput) (MailboxView, error) {
	if err := requireScope(p, model.ScopeInboxWrite); err != nil {
		return MailboxView{}, err
	}
	if err := validateKey(in.IdempotencyKey); err != nil {
		return MailboxView{}, err
	}
	d, err := s.domain(ctx, p, in.DomainID)
	if err != nil {
		return MailboxView{}, err
	}
	id, err := model.ParseMailboxID(strings.TrimSpace(in.MailboxID))
	if err != nil {
		return MailboxView{}, fmt.Errorf("inbox: %w", err)
	}
	ch, err := newMailboxChange(in)
	if err != nil {
		return MailboxView{}, err
	}
	hash := append([]string{p.ActorID(), string(d.ID), string(id)}, ch.hash...)
	var updated model.Mailbox
	_, err = s.once.Run(ctx, p.OrgID, OperationUpdateMbx, in.IdempotencyKey, audit.RequestHash(hash...),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			m, err := tx.Inbox.GetMailbox(ctx, p.OrgID, d.ID, id)
			if err != nil {
				return "", nil, fmt.Errorf("inbox: get mailbox: %w", err)
			}
			ch.apply(&m, s.now())
			if updated, err = tx.Inbox.UpdateMailbox(ctx, p.OrgID, m); err != nil {
				return "", nil, fmt.Errorf("inbox: update mailbox: %w", err)
			}
			if _, err := s.d.Audit.Record(ctx, tx.Audit, p, audit.Entry{Action: ActionMailboxUpdate}); err != nil {
				return "", nil, err //nolint:wrapcheck // audit errors are already wrapped
			}
			return string(id), nil, nil
		})
	if err != nil {
		return MailboxView{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if updated.ID == "" { // replayed: the current state
		return s.GetMailbox(ctx, p, string(d.ID), string(id))
	}
	return MailboxView{Mailbox: updated, Address: address(updated.LocalPart, d.Name)}, nil
}

// mailboxChange is a validated UpdateMailboxInput.
type mailboxChange struct {
	quota  *int64
	owner  *model.UserID
	active *bool
	hash   []string // the request-hash parts of the change
}

func newMailboxChange(in UpdateMailboxInput) (mailboxChange, error) {
	if in.QuotaBytes == nil && in.Active == nil && in.OwnerUserID == nil {
		return mailboxChange{}, model.Invalid("mailbox", "set at least one of quota_bytes, active and owner_user_id")
	}
	var ch mailboxChange
	if in.QuotaBytes != nil {
		q, err := quota(*in.QuotaBytes)
		if err != nil || *in.QuotaBytes == 0 {
			return mailboxChange{}, model.Invalid("quota_bytes", "must be between 1 MiB and 1 TiB")
		}
		ch.quota = &q
		ch.hash = append(ch.hash, "q", strconv.FormatInt(q, 10))
	}
	if in.OwnerUserID != nil {
		own, err := owner(*in.OwnerUserID)
		if err != nil {
			return mailboxChange{}, err
		}
		ch.owner = &own
		ch.hash = append(ch.hash, "o", string(own))
	}
	if in.Active != nil {
		ch.active = in.Active
		ch.hash = append(ch.hash, "a", strconv.FormatBool(*in.Active))
	}
	return ch, nil
}

// apply changes m; UpdatedAt strictly increases, so a status report for
// the previous version is recognized as stale.
func (ch mailboxChange) apply(m *model.Mailbox, now time.Time) {
	if ch.quota != nil {
		m.QuotaBytes = *ch.quota
	}
	if ch.owner != nil {
		m.OwnerUserID = *ch.owner
	}
	if ch.active != nil {
		m.Active = *ch.active
	}
	if !now.After(m.UpdatedAt) {
		now = m.UpdatedAt.Add(time.Microsecond)
	}
	m.UpdatedAt = now
}

// DeleteMailbox deletes a mailbox (inbox:write). The key is validated
// only: deleting twice reports not found.
func (s *Service) DeleteMailbox(ctx context.Context, p model.Principal, rawDomainID, rawID, key string) error {
	if err := requireScope(p, model.ScopeInboxWrite); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	d, err := s.domain(ctx, p, rawDomainID)
	if err != nil {
		return err
	}
	id, err := model.ParseMailboxID(strings.TrimSpace(rawID))
	if err != nil {
		return fmt.Errorf("inbox: %w", err)
	}
	return s.d.Tx.InTenantTx(ctx, p.OrgID, func(ctx context.Context, tx ports.Stores) error { //nolint:wrapcheck // errors are wrapped inside
		if err := tx.Inbox.DeleteMailbox(ctx, p.OrgID, d.ID, id); err != nil {
			return fmt.Errorf("inbox: delete mailbox: %w", err)
		}
		_, err := s.d.Audit.Record(ctx, tx.Audit, p, audit.Entry{Action: ActionMailboxDelete})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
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
		a := address(local, dom)
		if a == self {
			return nil, model.Invalid("targets", "an alias cannot deliver to itself")
		}
		if seen[a] {
			continue
		}
		seen[a] = true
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
		out = append(out, a)
	}
	return out, nil
}

// CreateAlias creates an alias (inbox:write).
func (s *Service) CreateAlias(ctx context.Context, p model.Principal, in CreateAliasInput) (AliasView, error) {
	if err := requireScope(p, model.ScopeInboxWrite); err != nil {
		return AliasView{}, err
	}
	if err := validateKey(in.IdempotencyKey); err != nil {
		return AliasView{}, err
	}
	d, err := s.domain(ctx, p, in.DomainID)
	if err != nil {
		return AliasView{}, err
	}
	local, err := aliasLocalPart(in)
	if err != nil {
		return AliasView{}, err
	}
	self := address(local, d.Name)
	var created model.Alias
	out, err := s.once.Run(ctx, p.OrgID, OperationCreateAlias, in.IdempotencyKey,
		audit.RequestHash(append([]string{p.ActorID(), string(d.ID), local}, in.Targets...)...),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			if err := requireEnabled(ctx, tx, p.OrgID, d.ID); err != nil {
				return "", nil, err
			}
			ts, err := s.targets(ctx, tx, p.OrgID, self, in.Targets)
			if err != nil {
				return "", nil, err
			}
			u, err := s.d.IDs.NewUUID()
			if err != nil {
				return "", nil, fmt.Errorf("inbox: new id: %w", err)
			}
			created = model.Alias{
				ID: model.NewAliasID(u), OrgID: p.OrgID, DomainID: d.ID, LocalPart: local, Targets: ts, CreatedAt: s.now(),
			}
			if err := tx.Inbox.CreateAlias(ctx, p.OrgID, created); err != nil {
				return "", nil, addressTaken(fmt.Errorf("inbox: create alias: %w", err))
			}
			if _, err := s.d.Audit.Record(ctx, tx.Audit, p, audit.Entry{Action: ActionAliasCreate}); err != nil {
				return "", nil, err //nolint:wrapcheck // audit errors are already wrapped
			}
			return string(created.ID), nil, nil
		})
	if err != nil {
		return AliasView{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.Replayed {
		if created, err = s.replayAlias(ctx, d, local, out.ResourceID); err != nil {
			return AliasView{}, err
		}
	}
	return AliasView{Alias: created, Address: address(created.LocalPart, d.Name)}, nil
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
	return s.listAliases(ctx, d, page)
}

func (s *Service) listAliases(ctx context.Context, d model.Domain, page model.PageRequest) (model.Page[AliasView], error) {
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
func (s *Service) DeleteAlias(ctx context.Context, p model.Principal, rawDomainID, rawID, key string) error {
	if err := requireScope(p, model.ScopeInboxWrite); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	d, err := s.domain(ctx, p, rawDomainID)
	if err != nil {
		return err
	}
	id, err := model.ParseAliasID(strings.TrimSpace(rawID))
	if err != nil {
		return fmt.Errorf("inbox: %w", err)
	}
	return s.d.Tx.InTenantTx(ctx, p.OrgID, func(ctx context.Context, tx ports.Stores) error { //nolint:wrapcheck // errors are wrapped inside
		if err := tx.Inbox.DeleteAlias(ctx, p.OrgID, d.ID, id); err != nil {
			return fmt.Errorf("inbox: delete alias: %w", err)
		}
		_, err := s.d.Audit.Record(ctx, tx.Audit, p, audit.Entry{Action: ActionAliasDelete})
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
func (s *Service) CreateRoute(ctx context.Context, p model.Principal, in CreateRouteInput) (CreatedRoute, error) {
	if err := requireScope(p, model.ScopeInboxWrite); err != nil {
		return CreatedRoute{}, err
	}
	if err := validateKey(in.IdempotencyKey); err != nil {
		return CreatedRoute{}, err
	}
	d, err := s.domain(ctx, p, in.DomainID)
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
	out, err := s.once.Run(ctx, p.OrgID, OperationCreateRoute, in.IdempotencyKey,
		audit.RequestHash(p.ActorID(), string(d.ID), pattern, rawURL, strconv.FormatBool(in.StripReplies)),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			var err error
			if created, err = s.createRoute(ctx, tx, p, d.ID, pattern, rawURL, in.StripReplies); err != nil {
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
	r, err := s.d.Inbox.GetInboundRoute(ctx, p.OrgID, d.ID, model.InboundRouteID(out.ResourceID))
	if err != nil {
		return CreatedRoute{}, fmt.Errorf("inbox: replay: %w", err)
	}
	secret, err := s.d.Keys.Decrypt(ctx, r.SecretSealed, model.InboundRouteSecretAAD(p.OrgID, r.ID))
	if err != nil {
		return CreatedRoute{}, fmt.Errorf("inbox: opening the secret: %w", err)
	}
	return CreatedRoute{Route: r, Secret: string(secret)}, nil
}

func (s *Service) createRoute(ctx context.Context, tx ports.Stores, p model.Principal, domainID model.DomainID,
	pattern, rawURL string, strip bool,
) (CreatedRoute, error) {
	if err := requireEnabled(ctx, tx, p.OrgID, domainID); err != nil {
		return CreatedRoute{}, err
	}
	n, err := tx.Inbox.CountInboundRoutes(ctx, p.OrgID, domainID)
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
	r := model.InboundRoute{
		ID: model.NewInboundRouteID(u), OrgID: p.OrgID, DomainID: domainID, Pattern: pattern, WebhookURL: rawURL,
		StripReplies: strip, CreatedAt: s.now(),
	}
	if r.SecretSealed, err = s.d.Keys.Encrypt(ctx, []byte(secret), model.InboundRouteSecretAAD(p.OrgID, r.ID)); err != nil {
		return CreatedRoute{}, fmt.Errorf("inbox: sealing the secret: %w", err)
	}
	if err := tx.Inbox.CreateInboundRoute(ctx, p.OrgID, r); err != nil {
		if errors.Is(err, model.ErrConflict) {
			return CreatedRoute{}, &model.RejectionError{Reason: reason.AlreadyExists, Message: "the domain already has a route with this pattern"}
		}
		return CreatedRoute{}, fmt.Errorf("inbox: create route: %w", err)
	}
	if _, err := s.d.Audit.Record(ctx, tx.Audit, p, audit.Entry{Action: ActionRouteCreate}); err != nil {
		return CreatedRoute{}, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return CreatedRoute{Route: r, Secret: secret}, nil
}

// GetRoute returns a route without its secret (inbox:read).
func (s *Service) GetRoute(ctx context.Context, p model.Principal, rawDomainID, rawID string) (model.InboundRoute, error) {
	if err := requireScope(p, model.ScopeInboxRead); err != nil {
		return model.InboundRoute{}, err
	}
	d, err := s.domain(ctx, p, rawDomainID)
	if err != nil {
		return model.InboundRoute{}, err
	}
	id, err := model.ParseInboundRouteID(strings.TrimSpace(rawID))
	if err != nil {
		return model.InboundRoute{}, fmt.Errorf("inbox: %w", err)
	}
	r, err := s.d.Inbox.GetInboundRoute(ctx, p.OrgID, d.ID, id)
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
func (s *Service) DeleteRoute(ctx context.Context, p model.Principal, rawDomainID, rawID, key string) error {
	if err := requireScope(p, model.ScopeInboxWrite); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	d, err := s.domain(ctx, p, rawDomainID)
	if err != nil {
		return err
	}
	id, err := model.ParseInboundRouteID(strings.TrimSpace(rawID))
	if err != nil {
		return fmt.Errorf("inbox: %w", err)
	}
	return s.d.Tx.InTenantTx(ctx, p.OrgID, func(ctx context.Context, tx ports.Stores) error { //nolint:wrapcheck // errors are wrapped inside
		if err := tx.Inbox.DeleteInboundRoute(ctx, p.OrgID, d.ID, id); err != nil {
			return fmt.Errorf("inbox: delete route: %w", err)
		}
		_, err := s.d.Audit.Record(ctx, tx.Audit, p, audit.Entry{Action: ActionRouteDelete})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
}
