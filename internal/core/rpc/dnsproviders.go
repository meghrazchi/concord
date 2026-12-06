package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/dnsprovider"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// DNSProviderUseCases is what the DNS provider handler needs (implemented
// by *dnsprovider.Service).
type DNSProviderUseCases interface {
	// Providers lists the enabled providers.
	Providers(p model.Principal) ([]ports.DNSProviderInfo, error)
	// Connect stores a connection.
	Connect(ctx context.Context, p model.Principal, in dnsprovider.ConnectInput) (model.DNSConnection, error)
	// Get returns a domain's connection.
	Get(ctx context.Context, p model.Principal, domainID string) (model.DNSConnection, error)
	// List lists connections.
	List(ctx context.Context, p model.Principal, page model.PageRequest) (model.Page[model.DNSConnection], error)
	// Delete deletes a domain's connection.
	Delete(ctx context.Context, p model.Principal, domainID, idempotencyKey string) error
	// Apply applies a domain's DNS plan.
	Apply(ctx context.Context, p model.Principal, in dnsprovider.ApplyInput) (model.DNSApplyResult, error)
}

// DNSProviderHandler implements corev1connect.DNSProviderServiceHandler.
type DNSProviderHandler struct {
	uc  DNSProviderUseCases
	log *slog.Logger
}

var _ corev1connect.DNSProviderServiceHandler = (*DNSProviderHandler)(nil)

// NewDNSProviderHandler returns the DNSProviderService handler (log may be
// nil).
func NewDNSProviderHandler(uc DNSProviderUseCases, log *slog.Logger) *DNSProviderHandler {
	return &DNSProviderHandler{uc: uc, log: orDiscard(log)}
}

// ListDNSProviders lists the enabled providers.
func (h *DNSProviderHandler) ListDNSProviders(ctx context.Context, _ *connect.Request[corev1.ListDNSProvidersRequest]) (
	*connect.Response[corev1.ListDNSProvidersResponse], error,
) {
	const proc = corev1connect.DNSProviderServiceListDNSProvidersProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	infos, err := h.uc.Providers(p)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.DNSProvider, len(infos))
	for i, info := range infos {
		fields := make([]*corev1.DNSCredentialField, len(info.Fields))
		for j, f := range info.Fields {
			fields[j] = &corev1.DNSCredentialField{Name: f.Name, Description: f.Description, Required: f.Required}
		}
		out[i] = &corev1.DNSProvider{Name: info.Name, Title: info.Title, Fields: fields}
	}
	return connect.NewResponse(&corev1.ListDNSProvidersResponse{Providers: out}), nil
}

// ConnectDNSProvider stores a connection after checking the credentials.
func (h *DNSProviderHandler) ConnectDNSProvider(ctx context.Context, req *connect.Request[corev1.ConnectDNSProviderRequest]) (
	*connect.Response[corev1.ConnectDNSProviderResponse], error,
) {
	const proc = corev1connect.DNSProviderServiceConnectDNSProviderProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	c, err := h.uc.Connect(ctx, p, dnsprovider.ConnectInput{
		DomainID: req.Msg.GetDomainId(), Provider: req.Msg.GetProvider(), Zone: req.Msg.GetZone(),
		Credentials: req.Msg.GetCredentials(), IdempotencyKey: req.Msg.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ConnectDNSProviderResponse{Connection: identDNSConnection(&c)}), nil
}

// GetDNSProviderConnection returns a domain's connection.
func (h *DNSProviderHandler) GetDNSProviderConnection(ctx context.Context, req *connect.Request[corev1.GetDNSProviderConnectionRequest]) (
	*connect.Response[corev1.GetDNSProviderConnectionResponse], error,
) {
	const proc = corev1connect.DNSProviderServiceGetDNSProviderConnectionProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	c, err := h.uc.Get(ctx, p, req.Msg.GetDomainId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetDNSProviderConnectionResponse{Connection: identDNSConnection(&c)}), nil
}

// ListDNSProviderConnections lists the organization's connections.
func (h *DNSProviderHandler) ListDNSProviderConnections(ctx context.Context, req *connect.Request[corev1.ListDNSProviderConnectionsRequest]) (
	*connect.Response[corev1.ListDNSProviderConnectionsResponse], error,
) {
	const proc = corev1connect.DNSProviderServiceListDNSProviderConnectionsProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.List(ctx, p, identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.DNSProviderConnection, len(page.Items))
	for i := range page.Items {
		out[i] = identDNSConnection(&page.Items[i])
	}
	return connect.NewResponse(&corev1.ListDNSProviderConnectionsResponse{Connections: out, Page: identPageResponse(page.NextCursor)}), nil
}

// DeleteDNSProviderConnection deletes a domain's connection.
func (h *DNSProviderHandler) DeleteDNSProviderConnection(ctx context.Context, req *connect.Request[corev1.DeleteDNSProviderConnectionRequest]) (
	*connect.Response[corev1.DeleteDNSProviderConnectionResponse], error,
) {
	const proc = corev1connect.DNSProviderServiceDeleteDNSProviderConnectionProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if err := h.uc.Delete(ctx, p, req.Msg.GetDomainId(), req.Msg.GetIdempotencyKey()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DeleteDNSProviderConnectionResponse{}), nil
}

// ApplyDNSPlan applies (or dry-runs) a domain's DNS plan.
func (h *DNSProviderHandler) ApplyDNSPlan(ctx context.Context, req *connect.Request[corev1.ApplyDNSPlanRequest]) (
	*connect.Response[corev1.ApplyDNSPlanResponse], error,
) {
	const proc = corev1connect.DNSProviderServiceApplyDNSPlanProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	res, err := h.uc.Apply(ctx, p, dnsprovider.ApplyInput{
		DomainID: req.Msg.GetDomainId(), DryRun: req.Msg.GetDryRun(), IdempotencyKey: req.Msg.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	changes := make([]*corev1.DNSApplyChange, len(res.Changes))
	for i := range res.Changes {
		c := &res.Changes[i]
		changes[i] = &corev1.DNSApplyChange{
			Record: identRecord(&c.Record), Action: applyActions[c.Action], PreviousValues: c.Previous,
			Reason: c.Reason, Detail: c.Detail,
		}
	}
	return connect.NewResponse(&corev1.ApplyDNSPlanResponse{
		Domain: identDomain(&res.Domain), Connection: identDNSConnection(&res.Connection), DryRun: res.DryRun,
		Changes: changes, Checks: identChecks(res.Checks),
	}), nil
}

var connectionStatuses = map[model.DNSConnectionStatus]corev1.DNSConnectionStatus{
	model.DNSConnectionActive:  corev1.DNSConnectionStatus_DNS_CONNECTION_STATUS_ACTIVE,
	model.DNSConnectionFailing: corev1.DNSConnectionStatus_DNS_CONNECTION_STATUS_FAILING,
}

var providerErrors = map[model.DNSProviderErrorCode]corev1.DNSProviderError{
	model.DNSErrAuth:         corev1.DNSProviderError_DNS_PROVIDER_ERROR_AUTH_FAILED,
	model.DNSErrZoneNotFound: corev1.DNSProviderError_DNS_PROVIDER_ERROR_ZONE_NOT_FOUND,
	model.DNSErrRateLimited:  corev1.DNSProviderError_DNS_PROVIDER_ERROR_RATE_LIMITED,
	model.DNSErrTimeout:      corev1.DNSProviderError_DNS_PROVIDER_ERROR_TIMEOUT,
	model.DNSErrUnavailable:  corev1.DNSProviderError_DNS_PROVIDER_ERROR_PROVIDER_UNAVAILABLE,
	model.DNSErrRejected:     corev1.DNSProviderError_DNS_PROVIDER_ERROR_CHANGE_REJECTED,
	model.DNSErrIncomplete:   corev1.DNSProviderError_DNS_PROVIDER_ERROR_CHANGE_INCOMPLETE,
	model.DNSErrPartial:      corev1.DNSProviderError_DNS_PROVIDER_ERROR_PARTIALLY_APPLIED,
}

var applyActions = map[model.DNSApplyAction]corev1.DNSApplyAction{
	model.DNSApplyCreate:    corev1.DNSApplyAction_DNS_APPLY_ACTION_CREATE,
	model.DNSApplyUpdate:    corev1.DNSApplyAction_DNS_APPLY_ACTION_UPDATE,
	model.DNSApplyUnchanged: corev1.DNSApplyAction_DNS_APPLY_ACTION_UNCHANGED,
	model.DNSApplyConflict:  corev1.DNSApplyAction_DNS_APPLY_ACTION_CONFLICT,
	model.DNSApplySkip:      corev1.DNSApplyAction_DNS_APPLY_ACTION_SKIP,
}

// identDNSConnection converts a connection. The sealed credentials are
// never copied.
func identDNSConnection(c *model.DNSConnection) *corev1.DNSProviderConnection {
	return &corev1.DNSProviderConnection{
		Id: string(c.ID), DomainId: string(c.DomainID), Provider: c.Provider, Zone: c.Zone,
		Status: connectionStatuses[c.Status], LastError: providerErrors[c.LastErrorCode],
		LastApplyTime: identTimestamp(c.LastAppliedAt), CreateTime: identTimestamp(c.CreatedAt), UpdateTime: identTimestamp(c.UpdatedAt),
	}
}
