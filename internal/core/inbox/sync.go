package inbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
)

// The InboxSyncService use cases. The caller is the inbox service principal
// (checked by the RPC layer); organizations come from the core's own
// listing, and every call naming one checks the domain belongs to it.

// ListInboundDomains lists one shard's inbound domains across
// organizations. The cursor is the last domain ID of the previous page.
func (s *Service) ListInboundDomains(ctx context.Context, shard string, page model.PageRequest) (model.Page[model.InboundDomain], error) {
	if shard == "" {
		shard = model.DefaultShard
	}
	if !model.ValidShard(shard) {
		return model.Page[model.InboundDomain]{}, model.Invalid("shard", "must be 1-32 characters [a-z0-9-]")
	}
	var after model.DomainID
	if page.Cursor != "" {
		id, err := model.ParseDomainID(page.Cursor)
		if err != nil {
			return model.Page[model.InboundDomain]{}, model.Invalid("page_token", "malformed cursor")
		}
		after = id
	}
	limit := page.Size
	if limit <= 0 {
		limit = model.DefaultPageSize
	}
	limit = min(limit, maxSyncDomainsPerPage)
	items, err := s.d.Inbox.ListInboundDomains(ctx, shard, after, limit)
	if err != nil {
		return model.Page[model.InboundDomain]{}, fmt.Errorf("inbox: list inbound domains: %w", err)
	}
	out := model.Page[model.InboundDomain]{Items: items}
	if len(items) == limit {
		out.NextCursor = string(items[len(items)-1].DomainID)
	}
	return out, nil
}

// syncDomain returns orgID's domain rawDomainID with inbound mail enabled.
// Errors: ErrNotFound for a domain of another organization or one without
// inbound mail.
func (s *Service) syncDomain(ctx context.Context, rawOrgID, rawDomainID string) (model.Domain, error) {
	orgID, err := model.ParseOrgID(strings.TrimSpace(rawOrgID))
	if err != nil {
		return model.Domain{}, fmt.Errorf("inbox: %w", err)
	}
	id, err := model.ParseDomainID(strings.TrimSpace(rawDomainID))
	if err != nil {
		return model.Domain{}, fmt.Errorf("inbox: %w", err)
	}
	d, err := s.d.Domains.GetDomain(ctx, orgID, id)
	if err != nil {
		return model.Domain{}, fmt.Errorf("inbox: domain: %w", err)
	}
	return d, nil
}

// ListDomainMailboxes lists every mailbox of a domain (desired state).
func (s *Service) ListDomainMailboxes(ctx context.Context, rawOrgID, rawDomainID string, page model.PageRequest) (model.Page[MailboxView], error) {
	d, err := s.syncDomain(ctx, rawOrgID, rawDomainID)
	if err != nil {
		return model.Page[MailboxView]{}, err
	}
	return s.fetchMailboxPage(ctx, d, page)
}

// ListMailboxAppPasswords returns the active app passwords, with their
// hashes, of mailboxes of an organization (at most 1000 mailboxes), keyed by
// mailbox: the secrets concord-inbox gives the mail server. Only the inbox
// service principal reaches it (checked by the RPC layer); the store reads
// within the organization, so a mailbox of another one yields nothing.
func (s *Service) ListMailboxAppPasswords(ctx context.Context, rawOrgID string, mailboxIDs []model.MailboxID) (map[model.MailboxID][]model.AppPassword, error) {
	orgID, err := model.ParseOrgID(strings.TrimSpace(rawOrgID))
	if err != nil {
		return nil, fmt.Errorf("inbox: %w", err)
	}
	if len(mailboxIDs) > maxSyncDomainsPerPage {
		return nil, model.Invalid("mailbox_ids", "at most 1000 mailboxes per call")
	}
	out, err := s.d.Inbox.ListActiveAppPasswords(ctx, orgID, mailboxIDs)
	if err != nil {
		return nil, fmt.Errorf("inbox: list app passwords: %w", err)
	}
	return out, nil
}

// ListSharesOfMailboxes returns the grants of mailboxes of an organization
// (at most 1000 mailboxes), keyed by shared mailbox: what concord-inbox
// gives the mail server as folder access. Only the inbox service principal
// reaches it (checked by the RPC layer); the store reads within the
// organization, so a mailbox of another one yields nothing.
func (s *Service) ListSharesOfMailboxes(ctx context.Context, rawOrgID string, mailboxIDs []model.MailboxID) (map[model.MailboxID][]model.MailboxShare, error) {
	orgID, err := model.ParseOrgID(strings.TrimSpace(rawOrgID))
	if err != nil {
		return nil, fmt.Errorf("inbox: %w", err)
	}
	if len(mailboxIDs) > maxSyncDomainsPerPage {
		return nil, model.Invalid("mailbox_ids", "at most 1000 mailboxes per call")
	}
	out, err := s.d.Inbox.ListSharesOfMailboxes(ctx, orgID, mailboxIDs)
	if err != nil {
		return nil, fmt.Errorf("inbox: list shares: %w", err)
	}
	return out, nil
}

// ListDomainAliases lists every alias of a domain and whether it has
// inbound routes.
func (s *Service) ListDomainAliases(ctx context.Context, rawOrgID, rawDomainID string, page model.PageRequest) (model.Page[AliasView], bool, error) {
	d, err := s.syncDomain(ctx, rawOrgID, rawDomainID)
	if err != nil {
		return model.Page[AliasView]{}, false, err
	}
	out, err := s.fetchAliasPage(ctx, d, page)
	if err != nil {
		return model.Page[AliasView]{}, false, err
	}
	n, err := s.d.Inbox.CountInboundRoutes(ctx, d.OrgID, d.ID)
	if err != nil {
		return model.Page[AliasView]{}, false, fmt.Errorf("inbox: count routes: %w", err)
	}
	return out, n > 0, nil
}

// ReportMailboxStatus records a reconcile outcome; applied is false when
// the mailbox changed since the reconciler read it.
func (s *Service) ReportMailboxStatus(ctx context.Context, rawOrgID, rawMailboxID string, report model.MailboxStatusReport) (bool, error) {
	orgID, err := model.ParseOrgID(strings.TrimSpace(rawOrgID))
	if err != nil {
		return false, fmt.Errorf("inbox: %w", err)
	}
	id, err := model.ParseMailboxID(strings.TrimSpace(rawMailboxID))
	if err != nil {
		return false, fmt.Errorf("inbox: %w", err)
	}
	if err := model.CheckMailboxStatusReport(report); err != nil {
		return false, err //nolint:wrapcheck // a validation error
	}
	applied, err := s.d.Inbox.SetMailboxStatus(ctx, orgID, id, report)
	if errors.Is(err, model.ErrNotFound) {
		return false, nil // deleted since: nothing to record
	}
	if err != nil {
		return false, fmt.Errorf("inbox: report status: %w", err)
	}
	return applied, nil
}

// RecipientKind is what an inbound address delivers to.
type RecipientKind int

// Recipient kinds.
const (
	RecipientUnknown RecipientKind = iota
	RecipientMailbox
	RecipientAlias
	RecipientRoute
)

// RouteTarget is what concord-inbox needs to post to a route.
type RouteTarget struct {
	// ID is the route.
	ID model.InboundRouteID
	// WebhookURL is the https URL.
	WebhookURL string
	// Secret is the opened signing secret.
	Secret string
	// StripReplies asks for stripped_text.
	StripReplies bool
}

// Resolution is where an inbound address delivers to.
type Resolution struct {
	// Kind is what the address delivers to.
	Kind RecipientKind
	// OrgID and DomainID are set unless Kind is RecipientUnknown.
	OrgID    model.OrgID
	DomainID model.DomainID
	// MailboxID is the mailbox of a RecipientMailbox (the base mailbox of
	// a subaddress); empty for the other kinds.
	MailboxID model.MailboxID
	// AliasMailboxIDs are the active mailboxes of the organization a
	// RecipientAlias delivers to, in target order without duplicates: the
	// alias's targets that are active mailboxes of an inbound-enabled
	// domain, which is what the mail server delivers to (the reconciler
	// makes only those the members of the alias's list). Empty for the
	// other kinds, and for a catch-all alias none of whose targets can
	// receive: nothing is delivered then.
	AliasMailboxIDs []model.MailboxID
	// Route is set for RecipientRoute.
	Route *RouteTarget
}

// ResolveRecipient resolves an envelope recipient, in this order: an exact
// active mailbox, an exact alias, the most specific matching route, the
// base of a subaddress ("user+tag" → "user") as mailbox or alias, the
// catch-all alias. Anything else, a malformed address and a domain without
// inbound mail are RecipientUnknown (not an error).
func (s *Service) ResolveRecipient(ctx context.Context, rawAddress string) (Resolution, error) {
	local, dom, ok := parseRecipient(rawAddress)
	if !ok {
		return Resolution{}, nil
	}
	domain, err := s.d.Domains.LookupDomainByName(ctx, dom)
	if errors.Is(err, model.ErrNotFound) {
		return Resolution{}, nil
	}
	if err != nil {
		return Resolution{}, fmt.Errorf("inbox: resolve: %w", err)
	}
	st, err := s.d.Inbox.GetInboundSettings(ctx, domain.OrgID, domain.ID)
	if errors.Is(err, model.ErrNotFound) || (err == nil && !st.Enabled) {
		return Resolution{}, nil
	}
	if err != nil {
		return Resolution{}, fmt.Errorf("inbox: resolve: %w", err)
	}
	return s.resolveLocal(ctx, domain, local)
}

// parseRecipient canonicalizes an address; ok is false for an address no
// mailbox can have.
func parseRecipient(raw string) (local, dom string, ok bool) {
	if raw == "" || len(raw) > model.MaxAddressLen {
		return "", "", false
	}
	local, dom, ok = model.SplitAddress(strings.ToLower(strings.TrimSpace(raw)))
	if !ok {
		return "", "", false
	}
	var err error
	if local, err = model.CanonicalLocalPart(local); err != nil {
		return "", "", false
	}
	if dom, err = model.NormalizeDomain(dom); err != nil {
		return "", "", false
	}
	return local, dom, true
}

// resolveLocal resolves a local part of an inbound-enabled domain.
func (s *Service) resolveLocal(ctx context.Context, domain model.Domain, local string) (Resolution, error) {
	found := Resolution{OrgID: domain.OrgID, DomainID: domain.ID}
	kind, mailboxID, alias, err := s.exact(ctx, domain, local)
	if err != nil || kind != RecipientUnknown {
		found.Kind, found.MailboxID = kind, mailboxID
		return s.withAliasMailboxes(ctx, found, alias, err)
	}
	route, err := s.route(ctx, domain, local)
	if err != nil {
		return Resolution{}, err
	}
	if route != nil {
		found.Kind, found.Route = RecipientRoute, route
		return found, nil
	}
	if base, _, sub := strings.Cut(local, "+"); sub && base != "" {
		if kind, mailboxID, alias, err = s.exact(ctx, domain, strings.TrimSuffix(base, ".")); err != nil || kind != RecipientUnknown {
			found.Kind, found.MailboxID = kind, mailboxID
			return s.withAliasMailboxes(ctx, found, alias, err)
		}
	}
	catchAll, err := s.d.Inbox.GetAliasByLocalPart(ctx, domain.OrgID, domain.ID, model.CatchAllLocalPart)
	switch {
	case err == nil:
		found.Kind = RecipientAlias
		return s.withAliasMailboxes(ctx, found, &catchAll, nil)
	case errors.Is(err, model.ErrNotFound):
		return Resolution{}, nil
	default:
		return Resolution{}, fmt.Errorf("inbox: resolve: %w", err)
	}
}

// exact resolves a local part to an active mailbox (returned with its ID)
// or an alias (returned with it).
func (s *Service) exact(ctx context.Context, d model.Domain, local string) (RecipientKind, model.MailboxID, *model.Alias, error) {
	m, err := s.d.Inbox.GetMailboxByLocalPart(ctx, d.OrgID, d.ID, local)
	switch {
	case err == nil && m.Active:
		return RecipientMailbox, m.ID, nil, nil
	case err == nil:
		return RecipientUnknown, "", nil, nil // an inactive mailbox receives nothing
	case !errors.Is(err, model.ErrNotFound):
		return RecipientUnknown, "", nil, fmt.Errorf("inbox: resolve: %w", err)
	}
	alias, err := s.d.Inbox.GetAliasByLocalPart(ctx, d.OrgID, d.ID, local)
	switch {
	case err == nil:
		return RecipientAlias, "", &alias, nil
	case errors.Is(err, model.ErrNotFound):
		return RecipientUnknown, "", nil, nil
	default:
		return RecipientUnknown, "", nil, fmt.Errorf("inbox: resolve: %w", err)
	}
}

// withAliasMailboxes adds the target mailboxes of alias to a resolution; a
// resolution without an alias, or after an error, passes through.
func (s *Service) withAliasMailboxes(ctx context.Context, found Resolution, alias *model.Alias, err error) (Resolution, error) {
	if err != nil || alias == nil {
		return found, err
	}
	ids, err := s.aliasMailboxes(ctx, found.OrgID, alias)
	if err != nil {
		return Resolution{}, err
	}
	found.AliasMailboxIDs = ids
	return found, nil
}

// aliasMailboxes returns the IDs of the active mailboxes among the targets
// of alias that sit on an inbound-enabled domain of orgID. Targets are
// addresses of mailboxes of the organization (model.Alias), so nothing
// outside orgID is ever read.
func (s *Service) aliasMailboxes(ctx context.Context, orgID model.OrgID, alias *model.Alias) ([]model.MailboxID, error) {
	var ids []model.MailboxID
	inboundByDomain := map[string]*model.Domain{} // nil: no inbound mail
	for _, target := range alias.Targets {
		local, targetDomain, ok := model.SplitAddress(target)
		if !ok {
			continue
		}
		domain, seen := inboundByDomain[targetDomain]
		if !seen {
			var err error
			if domain, err = s.inboundDomain(ctx, orgID, targetDomain); err != nil {
				return nil, err
			}
			inboundByDomain[targetDomain] = domain
		}
		if domain == nil {
			continue
		}
		m, err := s.d.Inbox.GetMailboxByLocalPart(ctx, orgID, domain.ID, local)
		switch {
		case errors.Is(err, model.ErrNotFound):
			continue
		case err != nil:
			return nil, fmt.Errorf("inbox: resolve alias target: %w", err)
		}
		if m.Active && !slices.Contains(ids, m.ID) {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

// inboundDomain returns orgID's domain called name when it has inbound mail
// enabled, and nil when it does not exist or has none.
func (s *Service) inboundDomain(ctx context.Context, orgID model.OrgID, name string) (*model.Domain, error) {
	domain, err := s.d.Domains.GetDomainByName(ctx, orgID, name)
	if errors.Is(err, model.ErrNotFound) {
		return nil, nil //nolint:nilnil // no such domain: its targets receive nothing
	}
	if err != nil {
		return nil, fmt.Errorf("inbox: resolve alias target: %w", err)
	}
	settings, err := s.d.Inbox.GetInboundSettings(ctx, orgID, domain.ID)
	if errors.Is(err, model.ErrNotFound) || (err == nil && !settings.Enabled) {
		return nil, nil //nolint:nilnil // no inbound mail: its targets receive nothing
	}
	if err != nil {
		return nil, fmt.Errorf("inbox: resolve alias target: %w", err)
	}
	return &domain, nil
}

// route returns the most specific route of the domain matching local, with
// its opened secret, or nil.
func (s *Service) route(ctx context.Context, domain model.Domain, local string) (*RouteTarget, error) {
	page, err := s.d.Inbox.ListInboundRoutes(ctx, domain.OrgID, domain.ID, model.PageRequest{Size: model.MaxRoutesPerDomain})
	if err != nil {
		return nil, fmt.Errorf("inbox: resolve: %w", err)
	}
	matches := slices.DeleteFunc(page.Items, func(r model.InboundRoute) bool { return !model.MatchRoutePattern(r.Pattern, local) })
	if len(matches) == 0 {
		return nil, nil //nolint:nilnil // no route matches
	}
	best := slices.MaxFunc(matches, func(a, b model.InboundRoute) int {
		if c := model.RouteSpecificity(a.Pattern) - model.RouteSpecificity(b.Pattern); c != 0 {
			return c
		}
		return strings.Compare(b.Pattern, a.Pattern) // deterministic tie-break
	})
	secret, err := s.d.Keys.Decrypt(ctx, best.SecretSealed, model.InboundRouteSecretAAD(domain.OrgID, best.ID))
	if err != nil {
		return nil, fmt.Errorf("inbox: opening the route secret: %w", err)
	}
	return &RouteTarget{ID: best.ID, WebhookURL: best.WebhookURL, Secret: string(secret), StripReplies: best.StripReplies}, nil
}
