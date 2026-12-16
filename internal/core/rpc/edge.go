package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/tracking"
)

// EdgeService is the service principal allowed to call EdgeService (the
// edge role of concord-api, authenticated with CONCORD_EDGE_TOKEN).
const EdgeService = "concord-edge"

// UnsubscribeUseCases is what the edge handler needs for one-click
// unsubscribe (implemented by *unsubscribe.Service).
type UnsubscribeUseCases interface {
	// Check verifies a token without side effects.
	Check(ctx context.Context, token string) error
	// Unsubscribe records the unsubscription a token names.
	Unsubscribe(ctx context.Context, token, requestID string) (already bool, err error)
}

// MTASTSUseCases is what the edge handler needs for MTA-STS hosting
// (implemented by *domain.Service).
type MTASTSUseCases interface {
	// MTASTSPolicyFor returns the policy of a verified domain.
	MTASTSPolicyFor(ctx context.Context, name string) (domain.MTASTSPolicy, error)
}

// MailClientUseCases is what the edge handler needs for mail-client
// autoconfig (implemented by *domain.Service).
type MailClientUseCases interface {
	// MailClientServersFor returns the servers of a domain with inbound
	// mail.
	MailClientServersFor(ctx context.Context, name string) ([]domain.MailClientServer, error)
}

// TrackingUseCases is what the edge handler needs for click and open
// tracking (implemented by *tracking.Service).
type TrackingUseCases interface {
	// Click resolves a click token to its destination and records the click.
	Click(ctx context.Context, req tracking.Request) (string, error)
	// Open records an open.
	Open(ctx context.Context, req tracking.Request) error
}

// ContactConfirmUseCases is what the edge handler needs for the double
// opt-in of contacts (implemented by *contact.Service).
type ContactConfirmUseCases interface {
	// Confirm completes the double opt-in a token names.
	Confirm(ctx context.Context, token string) (already bool, err error)
}

// EdgeHandler implements corev1connect.EdgeServiceHandler. It is mounted
// behind the service interceptor over the edge authenticator, never the
// tenant one.
type EdgeHandler struct {
	unsub   UnsubscribeUseCases
	mtasts  MTASTSUseCases
	client  MailClientUseCases
	track   TrackingUseCases
	confirm ContactConfirmUseCases
	billing BillingWebhookUseCases
	log     *slog.Logger
}

var _ corev1connect.EdgeServiceHandler = (*EdgeHandler)(nil)

// NewEdgeHandler returns the EdgeService handler. unsub is nil when the
// platform's unsubscribe headers are not configured (no token was ever
// issued, so every token is unknown); log may be nil.
func NewEdgeHandler(unsub UnsubscribeUseCases, mtasts MTASTSUseCases, client MailClientUseCases, log *slog.Logger) *EdgeHandler {
	return &EdgeHandler{unsub: unsub, mtasts: mtasts, client: client, log: orDiscard(log)}
}

// WithTracking turns on RecordClick and RecordOpen. Without it (tracking is
// not configured: no token was ever issued) both answer NOT_FOUND. It
// returns h.
func (h *EdgeHandler) WithTracking(track TrackingUseCases) *EdgeHandler {
	h.track = track
	return h
}

// WithContactConfirmation turns on ConfirmContact. Without it (no keyring is
// configured: no token was ever issued) it answers NOT_FOUND. It returns h.
func (h *EdgeHandler) WithContactConfirmation(confirm ContactConfirmUseCases) *EdgeHandler {
	h.confirm = confirm
	return h
}

// ConfirmContact completes the double opt-in of the contact a token names.
func (h *EdgeHandler) ConfirmContact(ctx context.Context, req *connect.Request[corev1.ConfirmContactRequest]) (*connect.Response[corev1.ConfirmContactResponse], error) {
	const proc = corev1connect.EdgeServiceConfirmContactProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if h.confirm == nil {
		return nil, identFail(ctx, h.log, proc, model.ErrNotFound)
	}
	already, err := h.confirm.Confirm(ctx, req.Msg.GetToken())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ConfirmContactResponse{AlreadyConfirmed: already}), nil
}

// requireEdge admits only the edge service principal. The service
// interceptor is the only one that sets a service principal, so a tenant
// key never gets here even if the service were mounted behind the tenant
// interceptor, and the name check keeps the worker and console tokens out.
func requireEdge(ctx context.Context) error {
	svc, err := RequireServicePrincipal(ctx)
	if err != nil {
		return err
	}
	if svc.Name != EdgeService {
		return model.ErrPermissionDenied
	}
	return nil
}

// CheckUnsubscribeToken verifies an unsubscribe token for the edge.
func (h *EdgeHandler) CheckUnsubscribeToken(ctx context.Context, req *connect.Request[corev1.CheckUnsubscribeTokenRequest]) (*connect.Response[corev1.CheckUnsubscribeTokenResponse], error) {
	const proc = corev1connect.EdgeServiceCheckUnsubscribeTokenProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if h.unsub == nil {
		return nil, identFail(ctx, h.log, proc, model.ErrNotFound)
	}
	if err := h.unsub.Check(ctx, req.Msg.GetToken()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CheckUnsubscribeTokenResponse{}), nil
}

// Unsubscribe records a one-click unsubscription for the edge.
func (h *EdgeHandler) Unsubscribe(ctx context.Context, req *connect.Request[corev1.UnsubscribeRequest]) (*connect.Response[corev1.UnsubscribeResponse], error) {
	const proc = corev1connect.EdgeServiceUnsubscribeProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if h.unsub == nil {
		return nil, identFail(ctx, h.log, proc, model.ErrNotFound)
	}
	already, err := h.unsub.Unsubscribe(ctx, req.Msg.GetToken(), req.Msg.GetRequestId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.UnsubscribeResponse{AlreadyUnsubscribed: already}), nil
}

// GetMTASTSPolicy returns a verified domain's MTA-STS policy for the edge.
func (h *EdgeHandler) GetMTASTSPolicy(ctx context.Context, req *connect.Request[corev1.GetMTASTSPolicyRequest]) (*connect.Response[corev1.GetMTASTSPolicyResponse], error) {
	const proc = corev1connect.EdgeServiceGetMTASTSPolicyProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	p, err := h.mtasts.MTASTSPolicyFor(ctx, req.Msg.GetDomain())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetMTASTSPolicyResponse{
		Policy: p.Text, Id: p.ID, MaxAgeSeconds: uint32(max(p.MaxAge, 0)), //nolint:gosec // G115: at most MTASTSEnforceMaxAge
	}), nil
}

var mailClientProtocols = map[domain.MailClientProtocol]corev1.MailClientProtocol{
	domain.MailProtocolIMAP: corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_IMAP,
	domain.MailProtocolPOP3: corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_POP3,
	domain.MailProtocolSMTP: corev1.MailClientProtocol_MAIL_CLIENT_PROTOCOL_SMTP,
}

var mailClientSecurities = map[domain.MailClientSecurity]corev1.MailClientSecurity{
	domain.MailSecurityTLS:      corev1.MailClientSecurity_MAIL_CLIENT_SECURITY_TLS,
	domain.MailSecurityStartTLS: corev1.MailClientSecurity_MAIL_CLIENT_SECURITY_STARTTLS,
}

// GetMailClientConfig returns the mail-client servers of a domain with
// inbound mail for the edge.
func (h *EdgeHandler) GetMailClientConfig(ctx context.Context, req *connect.Request[corev1.GetMailClientConfigRequest]) (*connect.Response[corev1.GetMailClientConfigResponse], error) {
	const proc = corev1connect.EdgeServiceGetMailClientConfigProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	servers, err := h.client.MailClientServersFor(ctx, req.Msg.GetDomain())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.MailClientServer, 0, len(servers))
	for _, server := range servers {
		out = append(out, &corev1.MailClientServer{
			Protocol: mailClientProtocols[server.Protocol], Host: server.Host,
			Port: uint32(server.Port), Security: mailClientSecurities[server.Security],
		})
	}
	return connect.NewResponse(&corev1.GetMailClientConfigResponse{Servers: out}), nil
}

// trackingRequest converts the wire request.
func trackingRequest(in *corev1.TrackingRequest) tracking.Request {
	return tracking.Request{
		Token: in.GetToken(), Host: in.GetHost(), UserAgent: in.GetUserAgent(), DeclaredPrefetch: in.GetDeclaredPrefetch(),
	}
}

// RecordClick resolves a click token and records the click for the edge.
func (h *EdgeHandler) RecordClick(ctx context.Context, req *connect.Request[corev1.RecordClickRequest]) (*connect.Response[corev1.RecordClickResponse], error) {
	const proc = corev1connect.EdgeServiceRecordClickProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if h.track == nil {
		return nil, identFail(ctx, h.log, proc, model.ErrNotFound)
	}
	url, err := h.track.Click(ctx, trackingRequest(req.Msg.GetRequest()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RecordClickResponse{Url: url}), nil
}

// RecordOpen records an open for the edge.
func (h *EdgeHandler) RecordOpen(ctx context.Context, req *connect.Request[corev1.RecordOpenRequest]) (*connect.Response[corev1.RecordOpenResponse], error) {
	const proc = corev1connect.EdgeServiceRecordOpenProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if h.track == nil {
		return nil, identFail(ctx, h.log, proc, model.ErrNotFound)
	}
	if err := h.track.Open(ctx, trackingRequest(req.Msg.GetRequest())); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RecordOpenResponse{}), nil
}
