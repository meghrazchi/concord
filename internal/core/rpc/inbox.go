package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
)

// InboxService is the service principal name of concord-inbox
// (CONCORD_INBOX_TOKEN).
const InboxService = "concord-inbox"

// InboxUseCases is what the inbox handlers need (implemented by
// *inbox.Service).
type InboxUseCases interface {
	AppPasswordUseCases
	MailboxShareUseCases
	MailboxDataUseCases
	PurgedOrganizationUseCases
	GetSettings(ctx context.Context, p model.Principal, domainID string) (model.InboundSettings, error)
	UpdateSettings(ctx context.Context, p model.Principal, domainID string, enabled bool, key string) (model.InboundSettings, error)
	CreateMailbox(ctx context.Context, p model.Principal, in inbox.CreateMailboxInput) (inbox.MailboxView, error)
	GetMailbox(ctx context.Context, p model.Principal, domainID, id string) (inbox.MailboxView, error)
	ListMailboxes(ctx context.Context, p model.Principal, domainID string, page model.PageRequest) (model.Page[inbox.MailboxView], error)
	UpdateMailbox(ctx context.Context, p model.Principal, in inbox.UpdateMailboxInput) (inbox.MailboxView, error)
	DeleteMailbox(ctx context.Context, p model.Principal, domainID, id, key string) error
	CreateAlias(ctx context.Context, p model.Principal, in inbox.CreateAliasInput) (inbox.AliasView, error)
	ListAliases(ctx context.Context, p model.Principal, domainID string, page model.PageRequest) (model.Page[inbox.AliasView], error)
	DeleteAlias(ctx context.Context, p model.Principal, domainID, id, key string) error
	CreateRoute(ctx context.Context, p model.Principal, in inbox.CreateRouteInput) (inbox.CreatedRoute, error)
	GetRoute(ctx context.Context, p model.Principal, domainID, id string) (model.InboundRoute, error)
	ListRoutes(ctx context.Context, p model.Principal, domainID string, page model.PageRequest) (model.Page[model.InboundRoute], error)
	DeleteRoute(ctx context.Context, p model.Principal, domainID, id, key string) error

	ListInboundDomains(ctx context.Context, shard string, page model.PageRequest) (model.Page[model.InboundDomain], error)
	ListDomainMailboxes(ctx context.Context, orgID, domainID string, page model.PageRequest) (model.Page[inbox.MailboxView], error)
	ListDomainAliases(ctx context.Context, orgID, domainID string, page model.PageRequest) (model.Page[inbox.AliasView], bool, error)
	ReportMailboxStatus(ctx context.Context, orgID, mailboxID string, r model.MailboxStatusReport) (bool, error)
	ResolveRecipient(ctx context.Context, address string) (inbox.Resolution, error)
	SearchMail(ctx context.Context, p model.Principal, in inbox.MailSearchInput) (inbox.MailSearchResult, error)
}

// InboxHandler implements InboxServiceHandler (tenant) and
// InboxSyncServiceHandler (inbox service principal only).
type InboxHandler struct {
	uc  InboxUseCases
	log *slog.Logger
}

var (
	_ corev1connect.InboxServiceHandler     = (*InboxHandler)(nil)
	_ corev1connect.InboxSyncServiceHandler = (*InboxHandler)(nil)
)

// NewInboxHandler returns the inbox handlers (log may be nil).
func NewInboxHandler(uc InboxUseCases, log *slog.Logger) *InboxHandler {
	return &InboxHandler{uc: uc, log: orDiscard(log)}
}

var mailboxStatuses = map[model.MailboxStatus]corev1.MailboxStatus{
	model.MailboxProvisioning: corev1.MailboxStatus_MAILBOX_STATUS_PROVISIONING,
	model.MailboxActive:       corev1.MailboxStatus_MAILBOX_STATUS_ACTIVE,
	model.MailboxFailed:       corev1.MailboxStatus_MAILBOX_STATUS_FAILED,
}

var recipientKinds = map[inbox.RecipientKind]corev1.RecipientKind{
	inbox.RecipientUnknown: corev1.RecipientKind_RECIPIENT_KIND_UNKNOWN,
	inbox.RecipientMailbox: corev1.RecipientKind_RECIPIENT_KIND_MAILBOX,
	inbox.RecipientAlias:   corev1.RecipientKind_RECIPIENT_KIND_ALIAS,
	inbox.RecipientRoute:   corev1.RecipientKind_RECIPIENT_KIND_ROUTE,
}

func optTimestamp(t interface{ IsZero() bool }, ts *timestamppb.Timestamp) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return ts
}

func toSettings(s *model.InboundSettings) *corev1.InboundSettings {
	return &corev1.InboundSettings{
		DomainId: string(s.DomainID), Enabled: s.Enabled, Shard: s.Shard,
		UpdateTime: optTimestamp(s.UpdatedAt, timestamppb.New(s.UpdatedAt)),
	}
}

func toMailbox(m *inbox.MailboxView) *corev1.Mailbox {
	return &corev1.Mailbox{
		Id: string(m.ID), DomainId: string(m.DomainID), LocalPart: m.LocalPart, Address: m.Address,
		QuotaBytes: m.QuotaBytes, OwnerUserId: string(m.OwnerUserID), Active: m.Active,
		Status: mailboxStatuses[m.Status], StatusReason: m.StatusReason,
		CreateTime: identTimestamp(m.CreatedAt), UpdateTime: timestamppb.New(m.UpdatedAt),
		RetentionDays: int32(m.RetentionDays), //nolint:gosec // G115: bounded by model.MaxRetentionDays
	}
}

func optionalInt(v *int32) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}

func toMailboxes(items []inbox.MailboxView) []*corev1.Mailbox {
	out := make([]*corev1.Mailbox, len(items))
	for i := range items {
		out[i] = toMailbox(&items[i])
	}
	return out
}

func toAlias(a *inbox.AliasView) *corev1.Alias {
	return &corev1.Alias{
		Id: string(a.ID), DomainId: string(a.DomainID), LocalPart: a.LocalPart, Address: a.Address,
		Targets: append([]string{}, a.Targets...), CreateTime: identTimestamp(a.CreatedAt),
	}
}

func toAliases(items []inbox.AliasView) []*corev1.Alias {
	out := make([]*corev1.Alias, len(items))
	for i := range items {
		out[i] = toAlias(&items[i])
	}
	return out
}

func toRoute(r *model.InboundRoute) *corev1.InboundRoute {
	return &corev1.InboundRoute{
		Id: string(r.ID), DomainId: string(r.DomainID), MatchPattern: r.Pattern, WebhookUrl: r.WebhookURL,
		StripReplies: r.StripReplies, CreateTime: identTimestamp(r.CreatedAt),
	}
}

// ---- InboxService ----

// GetInboundSettings implements InboxServiceHandler.
func (h *InboxHandler) GetInboundSettings(ctx context.Context, req *connect.Request[corev1.GetInboundSettingsRequest]) (*connect.Response[corev1.GetInboundSettingsResponse], error) {
	const proc = corev1connect.InboxServiceGetInboundSettingsProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	s, err := h.uc.GetSettings(ctx, p, req.Msg.GetDomainId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetInboundSettingsResponse{Settings: toSettings(&s)}), nil
}

// UpdateInboundSettings implements InboxServiceHandler.
func (h *InboxHandler) UpdateInboundSettings(ctx context.Context, req *connect.Request[corev1.UpdateInboundSettingsRequest]) (*connect.Response[corev1.UpdateInboundSettingsResponse], error) {
	const proc = corev1connect.InboxServiceUpdateInboundSettingsProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	s, err := h.uc.UpdateSettings(ctx, p, req.Msg.GetDomainId(), req.Msg.GetEnabled(), req.Msg.GetIdempotencyKey())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.UpdateInboundSettingsResponse{Settings: toSettings(&s)}), nil
}

// CreateMailbox implements InboxServiceHandler.
func (h *InboxHandler) CreateMailbox(ctx context.Context, req *connect.Request[corev1.CreateMailboxRequest]) (*connect.Response[corev1.CreateMailboxResponse], error) {
	const proc = corev1connect.InboxServiceCreateMailboxProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	m, err := h.uc.CreateMailbox(ctx, p, inbox.CreateMailboxInput{
		DomainID: req.Msg.GetDomainId(), LocalPart: req.Msg.GetLocalPart(), QuotaBytes: req.Msg.GetQuotaBytes(),
		OwnerUserID: req.Msg.GetOwnerUserId(), IdempotencyKey: req.Msg.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateMailboxResponse{Mailbox: toMailbox(&m)}), nil
}

// GetMailbox implements InboxServiceHandler.
func (h *InboxHandler) GetMailbox(ctx context.Context, req *connect.Request[corev1.GetMailboxRequest]) (*connect.Response[corev1.GetMailboxResponse], error) {
	const proc = corev1connect.InboxServiceGetMailboxProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	m, err := h.uc.GetMailbox(ctx, p, req.Msg.GetDomainId(), req.Msg.GetMailboxId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetMailboxResponse{Mailbox: toMailbox(&m)}), nil
}

// ListMailboxes implements InboxServiceHandler.
func (h *InboxHandler) ListMailboxes(ctx context.Context, req *connect.Request[corev1.ListMailboxesRequest]) (*connect.Response[corev1.ListMailboxesResponse], error) {
	const proc = corev1connect.InboxServiceListMailboxesProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.ListMailboxes(ctx, p, req.Msg.GetDomainId(), identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ListMailboxesResponse{Mailboxes: toMailboxes(page.Items), Page: identPageResponse(page.NextCursor)}), nil
}

// UpdateMailbox implements InboxServiceHandler.
func (h *InboxHandler) UpdateMailbox(ctx context.Context, req *connect.Request[corev1.UpdateMailboxRequest]) (*connect.Response[corev1.UpdateMailboxResponse], error) {
	const proc = corev1connect.InboxServiceUpdateMailboxProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	in := inbox.UpdateMailboxInput{
		DomainID: req.Msg.GetDomainId(), MailboxID: req.Msg.GetMailboxId(), IdempotencyKey: req.Msg.GetIdempotencyKey(),
		QuotaBytes: req.Msg.QuotaBytes, Active: req.Msg.Active, OwnerUserID: req.Msg.OwnerUserId,
		RetentionDays: optionalInt(req.Msg.RetentionDays),
	}
	m, err := h.uc.UpdateMailbox(ctx, p, in)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.UpdateMailboxResponse{Mailbox: toMailbox(&m)}), nil
}

// DeleteMailbox implements InboxServiceHandler.
func (h *InboxHandler) DeleteMailbox(ctx context.Context, req *connect.Request[corev1.DeleteMailboxRequest]) (*connect.Response[corev1.DeleteMailboxResponse], error) {
	const proc = corev1connect.InboxServiceDeleteMailboxProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if err := h.uc.DeleteMailbox(ctx, p, req.Msg.GetDomainId(), req.Msg.GetMailboxId(), req.Msg.GetIdempotencyKey()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DeleteMailboxResponse{}), nil
}

// CreateAlias implements InboxServiceHandler.
func (h *InboxHandler) CreateAlias(ctx context.Context, req *connect.Request[corev1.CreateAliasRequest]) (*connect.Response[corev1.CreateAliasResponse], error) {
	const proc = corev1connect.InboxServiceCreateAliasProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	a, err := h.uc.CreateAlias(ctx, p, inbox.CreateAliasInput{
		DomainID: req.Msg.GetDomainId(), LocalPart: req.Msg.GetLocalPart(), Targets: req.Msg.GetTargets(),
		IdempotencyKey: req.Msg.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateAliasResponse{Alias: toAlias(&a)}), nil
}

// ListAliases implements InboxServiceHandler.
func (h *InboxHandler) ListAliases(ctx context.Context, req *connect.Request[corev1.ListAliasesRequest]) (*connect.Response[corev1.ListAliasesResponse], error) {
	const proc = corev1connect.InboxServiceListAliasesProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.ListAliases(ctx, p, req.Msg.GetDomainId(), identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ListAliasesResponse{Aliases: toAliases(page.Items), Page: identPageResponse(page.NextCursor)}), nil
}

// DeleteAlias implements InboxServiceHandler.
func (h *InboxHandler) DeleteAlias(ctx context.Context, req *connect.Request[corev1.DeleteAliasRequest]) (*connect.Response[corev1.DeleteAliasResponse], error) {
	const proc = corev1connect.InboxServiceDeleteAliasProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if err := h.uc.DeleteAlias(ctx, p, req.Msg.GetDomainId(), req.Msg.GetAliasId(), req.Msg.GetIdempotencyKey()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DeleteAliasResponse{}), nil
}

// CreateInboundRoute implements InboxServiceHandler.
func (h *InboxHandler) CreateInboundRoute(ctx context.Context, req *connect.Request[corev1.CreateInboundRouteRequest]) (*connect.Response[corev1.CreateInboundRouteResponse], error) {
	const proc = corev1connect.InboxServiceCreateInboundRouteProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	c, err := h.uc.CreateRoute(ctx, p, inbox.CreateRouteInput{
		DomainID: req.Msg.GetDomainId(), Pattern: req.Msg.GetMatchPattern(), WebhookURL: req.Msg.GetWebhookUrl(),
		StripReplies: req.Msg.GetStripReplies(), IdempotencyKey: req.Msg.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateInboundRouteResponse{Route: toRoute(&c.Route), SigningSecret: c.Secret}), nil
}

// GetInboundRoute implements InboxServiceHandler.
func (h *InboxHandler) GetInboundRoute(ctx context.Context, req *connect.Request[corev1.GetInboundRouteRequest]) (*connect.Response[corev1.GetInboundRouteResponse], error) {
	const proc = corev1connect.InboxServiceGetInboundRouteProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	r, err := h.uc.GetRoute(ctx, p, req.Msg.GetDomainId(), req.Msg.GetRouteId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetInboundRouteResponse{Route: toRoute(&r)}), nil
}

// ListInboundRoutes implements InboxServiceHandler.
func (h *InboxHandler) ListInboundRoutes(ctx context.Context, req *connect.Request[corev1.ListInboundRoutesRequest]) (*connect.Response[corev1.ListInboundRoutesResponse], error) {
	const proc = corev1connect.InboxServiceListInboundRoutesProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.ListRoutes(ctx, p, req.Msg.GetDomainId(), identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.InboundRoute, len(page.Items))
	for i := range page.Items {
		out[i] = toRoute(&page.Items[i])
	}
	return connect.NewResponse(&corev1.ListInboundRoutesResponse{Routes: out, Page: identPageResponse(page.NextCursor)}), nil
}

// DeleteInboundRoute implements InboxServiceHandler.
func (h *InboxHandler) DeleteInboundRoute(ctx context.Context, req *connect.Request[corev1.DeleteInboundRouteRequest]) (*connect.Response[corev1.DeleteInboundRouteResponse], error) {
	const proc = corev1connect.InboxServiceDeleteInboundRouteProcedure
	p, err := RequirePrincipal(ctx, model.ScopeInboxWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if err := h.uc.DeleteRoute(ctx, p, req.Msg.GetDomainId(), req.Msg.GetRouteId(), req.Msg.GetIdempotencyKey()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DeleteInboundRouteResponse{}), nil
}

// ---- InboxSyncService ----

// requireInbox checks the caller is the inbox service principal.
func requireInbox(ctx context.Context) error {
	svc, err := RequireServicePrincipal(ctx)
	if err != nil {
		return err
	}
	if svc.Name != InboxService {
		return model.ErrPermissionDenied
	}
	return nil
}

// ListInboundDomains implements InboxSyncServiceHandler.
func (h *InboxHandler) ListInboundDomains(ctx context.Context, req *connect.Request[corev1.ListInboundDomainsRequest]) (*connect.Response[corev1.ListInboundDomainsResponse], error) {
	const proc = corev1connect.InboxSyncServiceListInboundDomainsProcedure
	if err := requireInbox(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	pg := req.Msg.GetPage()
	page, err := h.uc.ListInboundDomains(ctx, req.Msg.GetShard(), model.PageRequest{Size: int(pg.GetPageSize()), Cursor: pg.GetPageToken()})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.InboundDomain, len(page.Items))
	for i, d := range page.Items {
		out[i] = &corev1.InboundDomain{OrgId: string(d.OrgID), DomainId: string(d.DomainID), Name: d.Name}
	}
	return connect.NewResponse(&corev1.ListInboundDomainsResponse{Domains: out, Page: identPageResponse(page.NextCursor)}), nil
}

// ListDomainMailboxes implements InboxSyncServiceHandler.
func (h *InboxHandler) ListDomainMailboxes(ctx context.Context, req *connect.Request[corev1.ListDomainMailboxesRequest]) (*connect.Response[corev1.ListDomainMailboxesResponse], error) {
	const proc = corev1connect.InboxSyncServiceListDomainMailboxesProcedure
	if err := requireInbox(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.ListDomainMailboxes(ctx, req.Msg.GetOrgId(), req.Msg.GetDomainId(), identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	ids := make([]model.MailboxID, len(page.Items))
	for i := range page.Items {
		ids[i] = page.Items[i].ID
	}
	hashes, err := h.uc.ListMailboxAppPasswords(ctx, req.Msg.GetOrgId(), ids)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	shares, err := h.uc.ListSharesOfMailboxes(ctx, req.Msg.GetOrgId(), ids)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ListDomainMailboxesResponse{
		Mailboxes: toMailboxes(page.Items), Page: identPageResponse(page.NextCursor), AppPasswords: toAppPasswordHashes(page.Items, hashes),
		MailboxShares: toMailboxShareGrants(page.Items, shares),
	}), nil
}

// ListDomainAliases implements InboxSyncServiceHandler.
func (h *InboxHandler) ListDomainAliases(ctx context.Context, req *connect.Request[corev1.ListDomainAliasesRequest]) (*connect.Response[corev1.ListDomainAliasesResponse], error) {
	const proc = corev1connect.InboxSyncServiceListDomainAliasesProcedure
	if err := requireInbox(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, routes, err := h.uc.ListDomainAliases(ctx, req.Msg.GetOrgId(), req.Msg.GetDomainId(), identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ListDomainAliasesResponse{
		Aliases: toAliases(page.Items), Page: identPageResponse(page.NextCursor), HasRoutes: routes,
	}), nil
}

var reportStatuses = map[corev1.MailboxStatus]model.MailboxStatus{
	corev1.MailboxStatus_MAILBOX_STATUS_ACTIVE: model.MailboxActive,
	corev1.MailboxStatus_MAILBOX_STATUS_FAILED: model.MailboxFailed,
}

// ReportMailboxStatus implements InboxSyncServiceHandler.
func (h *InboxHandler) ReportMailboxStatus(ctx context.Context, req *connect.Request[corev1.ReportMailboxStatusRequest]) (*connect.Response[corev1.ReportMailboxStatusResponse], error) {
	const proc = corev1connect.InboxSyncServiceReportMailboxStatusProcedure
	if err := requireInbox(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	r := model.MailboxStatusReport{Status: reportStatuses[req.Msg.GetStatus()], Reason: req.Msg.GetStatusReason()}
	if ts := req.Msg.GetObservedUpdateTime(); ts != nil {
		r.ObservedUpdatedAt = ts.AsTime()
	}
	applied, err := h.uc.ReportMailboxStatus(ctx, req.Msg.GetOrgId(), req.Msg.GetMailboxId(), r)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ReportMailboxStatusResponse{Applied: applied}), nil
}

// ResolveRecipient implements InboxSyncServiceHandler. The response carries
// a route's signing secret; it is never logged.
func (h *InboxHandler) ResolveRecipient(ctx context.Context, req *connect.Request[corev1.ResolveRecipientRequest]) (*connect.Response[corev1.ResolveRecipientResponse], error) {
	const proc = corev1connect.InboxSyncServiceResolveRecipientProcedure
	if err := requireInbox(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	res, err := h.uc.ResolveRecipient(ctx, req.Msg.GetAddress())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := &corev1.ResolveRecipientResponse{
		Kind: recipientKinds[res.Kind], OrgId: string(res.OrgID), DomainId: string(res.DomainID), MailboxId: string(res.MailboxID),
	}
	for _, id := range res.AliasMailboxIDs {
		out.AliasMailboxIds = append(out.AliasMailboxIds, string(id))
	}
	if res.Route != nil {
		out.Route = &corev1.RouteTarget{
			RouteId: string(res.Route.ID), WebhookUrl: res.Route.WebhookURL, SigningSecret: res.Route.Secret,
			StripReplies: res.Route.StripReplies,
		}
	}
	return connect.NewResponse(out), nil
}

// SearchMail implements InboxServiceHandler.
func (h *InboxHandler) SearchMail(ctx context.Context, req *connect.Request[corev1.SearchMailRequest]) (*connect.Response[corev1.SearchMailResponse], error) {
	const proc = corev1connect.InboxServiceSearchMailProcedure
	p, err := RequirePrincipal(ctx, model.ScopeMailSearch)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	result, err := h.uc.SearchMail(ctx, p, inbox.MailSearchInput{Query: req.Msg.GetQuery(), Page: identPageRequest(req.Msg.GetPage())})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	hits := make([]*corev1.MailHit, len(result.Hits))
	for i := range result.Hits {
		hit := &result.Hits[i]
		hits[i] = &corev1.MailHit{
			MailboxId: hit.MailboxID, MessageId: hit.MessageID, ThreadId: hit.ThreadID, Folder: hit.Folder,
			FromName: hit.FromName, FromAddress: hit.FromAddress, Subject: hit.Subject,
			ReceiveTime: timestamppb.New(hit.ReceivedAt), Unread: hit.Unread, Starred: hit.Starred,
			HasAttachment: hit.HasAttachment, SizeBytes: hit.SizeBytes,
		}
	}
	return connect.NewResponse(&corev1.SearchMailResponse{
		Hits: hits, Page: identPageResponse(result.NextCursor), EstimatedTotal: int32(result.EstimatedTotal), //nolint:gosec // bounded by search.MaxWindow
	}), nil
}
