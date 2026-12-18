//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr; model.Check* errors are domain validation errors.
package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// Owner kinds of an inbox_addresses claim (00022).
const (
	ownerMailbox = "mailbox"
	ownerAlias   = "alias"
)

// maxInboundDomainsPage is the largest page of ListInboundDomains (the
// SECURITY DEFINER function caps it too).
const maxInboundDomainsPage = 1000

func toMailbox(r *storedb.Mailbox) model.Mailbox {
	m := model.Mailbox{
		ID: model.NewMailboxID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID), DomainID: model.NewDomainID(model.UUID(r.DomainID)),
		LocalPart: r.LocalPart, QuotaBytes: r.QuotaBytes, Active: r.Active, Status: model.MailboxStatus(r.Status),
		StatusReason: derefString(r.StatusReason), CreatedAt: utc(r.CreatedAt), UpdatedAt: utc(r.UpdatedAt),
		RetentionDays: int(r.RetentionDays),
	}
	if r.OwnerUserID != nil {
		m.OwnerUserID = model.NewUserID(model.UUID(*r.OwnerUserID))
	}
	return m
}

func toAlias(r *storedb.Alias) model.Alias {
	return model.Alias{
		ID: model.NewAliasID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID), DomainID: model.NewDomainID(model.UUID(r.DomainID)),
		LocalPart: r.LocalPart, Targets: append([]string{}, r.Targets...), CreatedAt: utc(r.CreatedAt),
	}
}

func toInboundRoute(r *storedb.InboundRoute) model.InboundRoute {
	return model.InboundRoute{
		ID: model.NewInboundRouteID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID), DomainID: model.NewDomainID(model.UUID(r.DomainID)),
		Pattern: r.Pattern, WebhookURL: r.WebhookUrl, StripReplies: r.StripReplies, SecretSealed: r.SecretEnc,
		CreatedAt: utc(r.CreatedAt),
	}
}

// GetInboundSettings implements ports.InboxStore.
func (v *view) GetInboundSettings(ctx context.Context, orgID model.OrgID, domainID model.DomainID) (model.InboundSettings, error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return model.InboundSettings{}, err
	}
	var row storedb.InboundSetting
	err = v.tenantCall(ctx, "get inbound settings", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetInboundSettings(ctx, storedb.GetInboundSettingsParams{OrgID: org, DomainID: dom})
		return err
	})
	if err != nil {
		return model.InboundSettings{}, err
	}
	return model.InboundSettings{
		OrgID: toOrgID(row.OrgID), DomainID: model.NewDomainID(model.UUID(row.DomainID)), Enabled: row.Enabled,
		Shard: row.Shard, UpdatedAt: utc(row.UpdatedAt),
	}, nil
}

// PutInboundSettings implements ports.InboxStore. A domain missing from
// the tenant fails the composite foreign key (not found).
func (v *view) PutInboundSettings(ctx context.Context, orgID model.OrgID, settings model.InboundSettings) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if err := model.CheckInboundSettings(orgID, &settings); err != nil {
		return err
	}
	org, dom, err := domainKey(orgID, settings.DomainID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "put inbound settings", orgID, true, func(q *storedb.Queries) error {
		return q.PutInboundSettings(ctx, storedb.PutInboundSettingsParams{
			OrgID: org, DomainID: dom, Enabled: settings.Enabled, Shard: settings.Shard, UpdatedAt: settings.UpdatedAt,
		})
	})
}

// ListInboundDomains implements ports.InboxStore through the SECURITY
// DEFINER concord_inbound_domains.
func (v *view) ListInboundDomains(ctx context.Context, shard string, after model.DomainID, limit int) ([]model.InboundDomain, error) {
	if !model.ValidShard(shard) {
		return nil, model.Invalid("shard", "must be 1-32 characters [a-z0-9-]")
	}
	if limit < 1 || limit > maxInboundDomainsPage {
		return nil, model.Invalid("limit", "must be between 1 and 1000")
	}
	afterID := uuid.Nil
	if after != "" {
		u, err := after.UUID()
		if err != nil {
			return nil, err
		}
		afterID = uuid.UUID(u)
	}
	var rows []storedb.ListInboundDomainsRow
	err := v.platformCall(ctx, "list inbound domains", false, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListInboundDomains(ctx, storedb.ListInboundDomainsParams{Shard: shard, AfterID: afterID, RowLimit: int64(limit)})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.InboundDomain, len(rows))
	for i, r := range rows {
		out[i] = model.InboundDomain{OrgID: toOrgID(r.OrgID), DomainID: model.NewDomainID(model.UUID(r.ID)), Name: r.Name}
	}
	return out, nil
}

// CreateMailbox implements ports.InboxStore: the address claim and the
// mailbox are inserted together, so a taken address (by a mailbox or an
// alias) is a unique violation and the domain's tenant is pinned by the
// claim's foreign key.
func (v *view) CreateMailbox(ctx context.Context, orgID model.OrgID, mailbox model.Mailbox) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if err := model.CheckMailbox(orgID, &mailbox); err != nil {
		return err
	}
	org, dom, err := domainKey(orgID, mailbox.DomainID)
	if err != nil {
		return err
	}
	id, err := fromModel(mailbox.ID.UUID())
	if err != nil {
		return model.Invalid("id", "malformed mailbox id")
	}
	owner, err := optionalUUID(mailbox.OwnerUserID, model.UserID.UUID)
	if err != nil {
		return model.Invalid("owner_user_id", "malformed user id")
	}
	return v.tenantCall(ctx, "create mailbox", orgID, true, func(q *storedb.Queries) error {
		if err := q.ClaimInboxAddress(ctx, storedb.ClaimInboxAddressParams{
			OrgID: org, DomainID: dom, LocalPart: mailbox.LocalPart, OwnerKind: ownerMailbox, OwnerID: id,
		}); err != nil {
			return err
		}
		return q.CreateMailbox(ctx, storedb.CreateMailboxParams{
			ID: id, OrgID: org, DomainID: dom, LocalPart: mailbox.LocalPart, QuotaBytes: mailbox.QuotaBytes, OwnerUserID: owner,
			Active: mailbox.Active, Status: string(mailbox.Status), StatusReason: nullString(mailbox.StatusReason),
			CreatedAt: mailbox.CreatedAt, UpdatedAt: mailbox.UpdatedAt, RetentionDays: int64(mailbox.RetentionDays),
		})
	})
}

// LockMailboxCreation implements ports.InboxStore with a per-organization
// advisory transaction lock, the pattern of the webhook endpoint limit.
func (v *view) LockMailboxCreation(ctx context.Context, orgID model.OrgID) error {
	org, err := orgParam(orgID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "lock mailbox creation", orgID, true, func(q *storedb.Queries) error {
		return q.LockOrgMailboxCreation(ctx, "concord.mailboxes:"+org.String())
	})
}

// CountMailboxes implements ports.InboxStore.
func (v *view) CountMailboxes(ctx context.Context, orgID model.OrgID) (int, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return 0, err
	}
	var count int64
	err = v.tenantCall(ctx, "count mailboxes", orgID, false, func(q *storedb.Queries) error {
		count, err = q.CountMailboxes(ctx, org)
		return err
	})
	if err != nil {
		return 0, err
	}
	return int(count), nil
}

// mailboxKey parses the keys of a mailbox call; a malformed ID is not
// found.
func mailboxKey(orgID model.OrgID, domainID model.DomainID, id model.MailboxID) (org, dom, mbx uuid.UUID, err error) {
	if org, dom, err = domainKey(orgID, domainID); err != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, err
	}
	if mbx, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, notFound("mailbox")
	}
	return org, dom, mbx, nil
}

// GetMailbox implements ports.InboxStore.
func (v *view) GetMailbox(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.MailboxID) (model.Mailbox, error) {
	org, dom, mbx, err := mailboxKey(orgID, domainID, id)
	if err != nil {
		return model.Mailbox{}, err
	}
	var row storedb.Mailbox
	err = v.tenantCall(ctx, "get mailbox", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetMailbox(ctx, storedb.GetMailboxParams{OrgID: org, DomainID: dom, ID: mbx})
		return err
	})
	if err != nil {
		return model.Mailbox{}, err
	}
	return toMailbox(&row), nil
}

// GetMailboxByLocalPart implements ports.InboxStore.
func (v *view) GetMailboxByLocalPart(ctx context.Context, orgID model.OrgID, domainID model.DomainID, localPart string) (model.Mailbox, error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return model.Mailbox{}, err
	}
	var row storedb.Mailbox
	err = v.tenantCall(ctx, "get mailbox by local part", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetMailboxByLocalPart(ctx, storedb.GetMailboxByLocalPartParams{OrgID: org, DomainID: dom, LocalPart: localPart})
		return err
	})
	if err != nil {
		return model.Mailbox{}, err
	}
	return toMailbox(&row), nil
}

// ListMailboxes implements ports.InboxStore.
func (v *view) ListMailboxes(ctx context.Context, orgID model.OrgID, domainID model.DomainID, page model.PageRequest) (model.Page[model.Mailbox], error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return model.Page[model.Mailbox]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.Mailbox]{}, err
	}
	var rows []storedb.Mailbox
	err = v.tenantCall(ctx, "list mailboxes", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListMailboxes(ctx, storedb.ListMailboxesParams{
			OrgID: org, DomainID: dom, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.Mailbox]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.Mailbox) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.Mailbox) model.Mailbox { return toMailbox(&r) }), nil
}

// checkMailboxUpdate validates the fields UpdateMailbox writes.
func checkMailboxUpdate(mailbox *model.Mailbox) error {
	switch {
	case mailbox.QuotaBytes < model.MinMailboxQuota || mailbox.QuotaBytes > model.MaxMailboxQuota:
		return model.Invalid("quota_bytes", "must be between 1 MiB and 1 TiB")
	case mailbox.UpdatedAt.IsZero():
		return model.Invalid("updated_at", "must be set")
	}
	if err := model.CheckRetentionDays(mailbox.RetentionDays); err != nil {
		return err
	}
	if mailbox.OwnerUserID != "" {
		if _, err := model.ParseUserID(string(mailbox.OwnerUserID)); err != nil {
			return err
		}
	}
	return nil
}

// UpdateMailbox implements ports.InboxStore.
func (v *view) UpdateMailbox(ctx context.Context, orgID model.OrgID, mailbox model.Mailbox) (model.Mailbox, error) {
	if err := checkMailboxUpdate(&mailbox); err != nil {
		return model.Mailbox{}, err
	}
	org, err := orgParam(orgID)
	if err != nil {
		return model.Mailbox{}, err
	}
	id, err := fromModel(mailbox.ID.UUID())
	if err != nil {
		return model.Mailbox{}, notFound("mailbox")
	}
	owner, err := optionalUUID(mailbox.OwnerUserID, model.UserID.UUID)
	if err != nil {
		return model.Mailbox{}, model.Invalid("owner_user_id", "malformed user id")
	}
	var row storedb.Mailbox
	err = v.tenantCall(ctx, "update mailbox", orgID, true, func(q *storedb.Queries) error {
		row, err = q.UpdateMailbox(ctx, storedb.UpdateMailboxParams{
			OrgID: org, ID: id, QuotaBytes: mailbox.QuotaBytes, OwnerUserID: owner, Active: mailbox.Active, UpdatedAt: mailbox.UpdatedAt,
			RetentionDays: int64(mailbox.RetentionDays),
		})
		return err
	})
	if err != nil {
		return model.Mailbox{}, err
	}
	return toMailbox(&row), nil
}

// SetMailboxStatus implements ports.InboxStore.
func (v *view) SetMailboxStatus(ctx context.Context, orgID model.OrgID, id model.MailboxID, report model.MailboxStatusReport) (bool, error) {
	if err := model.CheckMailboxStatusReport(report); err != nil {
		return false, err
	}
	org, err := orgParam(orgID)
	if err != nil {
		return false, err
	}
	mbx, err := fromModel(id.UUID())
	if err != nil {
		return false, notFound("mailbox")
	}
	applied := false
	err = v.tenantCall(ctx, "set mailbox status", orgID, true, func(queries *storedb.Queries) error {
		n, err := queries.SetMailboxStatus(ctx, storedb.SetMailboxStatusParams{
			OrgID: org, ID: mbx, Status: string(report.Status), StatusReason: nullString(report.Reason), ObservedUpdatedAt: report.ObservedUpdatedAt,
		})
		if err != nil {
			return err
		}
		if n > 0 {
			applied = true
			return nil
		}
		exists, err := queries.MailboxExists(ctx, storedb.MailboxExistsParams{OrgID: org, ID: mbx})
		if err == nil && !exists {
			return notFound("mailbox")
		}
		return err
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}

// DeleteMailbox implements ports.InboxStore: the mailbox and then its
// address claim, in one transaction.
func (v *view) DeleteMailbox(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.MailboxID) error {
	org, dom, mbx, err := mailboxKey(orgID, domainID, id)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "delete mailbox", orgID, true, func(q *storedb.Queries) error {
		lp, err := q.DeleteMailbox(ctx, storedb.DeleteMailboxParams{OrgID: org, DomainID: dom, ID: mbx})
		if err != nil {
			return err
		}
		return q.ReleaseInboxAddress(ctx, storedb.ReleaseInboxAddressParams{
			OrgID: org, DomainID: dom, LocalPart: lp, OwnerKind: ownerMailbox, OwnerID: mbx,
		})
	})
}

// CreateAlias implements ports.InboxStore, like CreateMailbox.
func (v *view) CreateAlias(ctx context.Context, orgID model.OrgID, alias model.Alias) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if err := model.CheckAlias(orgID, &alias); err != nil {
		return err
	}
	org, dom, err := domainKey(orgID, alias.DomainID)
	if err != nil {
		return err
	}
	id, err := fromModel(alias.ID.UUID())
	if err != nil {
		return model.Invalid("id", "malformed alias id")
	}
	return v.tenantCall(ctx, "create alias", orgID, true, func(q *storedb.Queries) error {
		if err := q.ClaimInboxAddress(ctx, storedb.ClaimInboxAddressParams{
			OrgID: org, DomainID: dom, LocalPart: alias.LocalPart, OwnerKind: ownerAlias, OwnerID: id,
		}); err != nil {
			return err
		}
		return q.CreateAlias(ctx, storedb.CreateAliasParams{
			ID: id, OrgID: org, DomainID: dom, LocalPart: alias.LocalPart, Targets: alias.Targets, CreatedAt: alias.CreatedAt,
		})
	})
}

// GetAliasByLocalPart implements ports.InboxStore.
func (v *view) GetAliasByLocalPart(ctx context.Context, orgID model.OrgID, domainID model.DomainID, localPart string) (model.Alias, error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return model.Alias{}, err
	}
	var row storedb.Alias
	err = v.tenantCall(ctx, "get alias by local part", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetAliasByLocalPart(ctx, storedb.GetAliasByLocalPartParams{OrgID: org, DomainID: dom, LocalPart: localPart})
		return err
	})
	if err != nil {
		return model.Alias{}, err
	}
	return toAlias(&row), nil
}

// ListAliases implements ports.InboxStore.
func (v *view) ListAliases(ctx context.Context, orgID model.OrgID, domainID model.DomainID, page model.PageRequest) (model.Page[model.Alias], error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return model.Page[model.Alias]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.Alias]{}, err
	}
	var rows []storedb.Alias
	err = v.tenantCall(ctx, "list aliases", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListAliases(ctx, storedb.ListAliasesParams{
			OrgID: org, DomainID: dom, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.Alias]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.Alias) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.Alias) model.Alias { return toAlias(&r) }), nil
}

// DeleteAlias implements ports.InboxStore: the alias and then its address
// claim, in one transaction.
func (v *view) DeleteAlias(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.AliasID) error {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return err
	}
	als, err := fromModel(id.UUID())
	if err != nil {
		return notFound("alias")
	}
	return v.tenantCall(ctx, "delete alias", orgID, true, func(q *storedb.Queries) error {
		lp, err := q.DeleteAlias(ctx, storedb.DeleteAliasParams{OrgID: org, DomainID: dom, ID: als})
		if err != nil {
			return err
		}
		return q.ReleaseInboxAddress(ctx, storedb.ReleaseInboxAddressParams{
			OrgID: org, DomainID: dom, LocalPart: lp, OwnerKind: ownerAlias, OwnerID: als,
		})
	})
}

// CreateInboundRoute implements ports.InboxStore.
func (v *view) CreateInboundRoute(ctx context.Context, orgID model.OrgID, route model.InboundRoute) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if err := model.CheckInboundRoute(orgID, &route); err != nil {
		return err
	}
	org, dom, err := domainKey(orgID, route.DomainID)
	if err != nil {
		return err
	}
	id, err := fromModel(route.ID.UUID())
	if err != nil {
		return model.Invalid("id", "malformed route id")
	}
	return v.tenantCall(ctx, "create inbound route", orgID, true, func(q *storedb.Queries) error {
		return q.CreateInboundRoute(ctx, storedb.CreateInboundRouteParams{
			ID: id, OrgID: org, DomainID: dom, Pattern: route.Pattern, WebhookUrl: route.WebhookURL, StripReplies: route.StripReplies,
			SecretEnc: route.SecretSealed, CreatedAt: route.CreatedAt,
		})
	})
}

// GetInboundRoute implements ports.InboxStore.
func (v *view) GetInboundRoute(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.InboundRouteID) (model.InboundRoute, error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return model.InboundRoute{}, err
	}
	rte, err := fromModel(id.UUID())
	if err != nil {
		return model.InboundRoute{}, notFound("inbound route")
	}
	var row storedb.InboundRoute
	err = v.tenantCall(ctx, "get inbound route", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetInboundRoute(ctx, storedb.GetInboundRouteParams{OrgID: org, DomainID: dom, ID: rte})
		return err
	})
	if err != nil {
		return model.InboundRoute{}, err
	}
	return toInboundRoute(&row), nil
}

// ListInboundRoutes implements ports.InboxStore.
func (v *view) ListInboundRoutes(ctx context.Context, orgID model.OrgID, domainID model.DomainID, page model.PageRequest) (model.Page[model.InboundRoute], error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return model.Page[model.InboundRoute]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.InboundRoute]{}, err
	}
	var rows []storedb.InboundRoute
	err = v.tenantCall(ctx, "list inbound routes", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListInboundRoutes(ctx, storedb.ListInboundRoutesParams{
			OrgID: org, DomainID: dom, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.InboundRoute]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.InboundRoute) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.InboundRoute) model.InboundRoute { return toInboundRoute(&r) }), nil
}

// CountInboundRoutes implements ports.InboxStore.
func (v *view) CountInboundRoutes(ctx context.Context, orgID model.OrgID, domainID model.DomainID) (int, error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return 0, err
	}
	var n int64
	err = v.tenantCall(ctx, "count inbound routes", orgID, false, func(q *storedb.Queries) error {
		n, err = q.CountInboundRoutes(ctx, storedb.CountInboundRoutesParams{OrgID: org, DomainID: dom})
		return err
	})
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// DeleteInboundRoute implements ports.InboxStore.
func (v *view) DeleteInboundRoute(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.InboundRouteID) error {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return err
	}
	rte, err := fromModel(id.UUID())
	if err != nil {
		return notFound("inbound route")
	}
	return v.tenantCall(ctx, "delete inbound route", orgID, true, func(q *storedb.Queries) error {
		n, err := q.DeleteInboundRoute(ctx, storedb.DeleteInboundRouteParams{OrgID: org, DomainID: dom, ID: rte})
		if err == nil && n == 0 {
			return notFound("inbound route")
		}
		return err
	})
}
