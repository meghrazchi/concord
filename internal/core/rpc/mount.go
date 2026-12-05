package rpc

import (
	"errors"
	"net/http"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// DefaultReadMaxBytes bounds one MessageService request message (raw
// submissions arrive in 1 MiB frames; a SendMessage with attachments stays
// below the 25 MiB message limit plus encoding overhead).
const DefaultReadMaxBytes = 40 << 20

// IdentityReadMaxBytes bounds one request message of the credential, domain,
// suppression, audit and webhook services, whose messages are small.
// Connect reads a unary body before the authentication interceptor runs, so
// this is also the most an unauthenticated caller can make the core buffer
// per request.
const IdentityReadMaxBytes = 1 << 20

// DeliveryEventsReadMaxBytes bounds one DeliveryEventService request (500
// results with diagnostics).
const DeliveryEventsReadMaxBytes = 4 << 20

// Services are the Mail Core handlers Mount serves. Nil handlers are not
// mounted.
type Services struct {
	// Authenticator resolves bearer keys; required.
	Authenticator Authenticator
	// Credentials serves CredentialService.
	Credentials corev1connect.CredentialServiceHandler
	// Domains serves DomainService.
	Domains corev1connect.DomainServiceHandler
	// Suppressions serves SuppressionService.
	Suppressions corev1connect.SuppressionServiceHandler
	// Audit serves AuditService.
	Audit corev1connect.AuditServiceHandler
	// Messages serves MessageService.
	Messages corev1connect.MessageServiceHandler
	// Webhooks serves WebhookService.
	Webhooks corev1connect.WebhookServiceHandler

	// ServiceAuthenticator authenticates platform services; required when
	// a service-only handler is set.
	ServiceAuthenticator ServiceAuthenticator
	// DeliveryEvents serves DeliveryEventService behind the service
	// interceptor (tenant credentials are refused).
	DeliveryEvents corev1connect.DeliveryEventServiceHandler
}

// Mount registers every non-nil handler of s on mux behind the
// authentication interceptor, which runs after any interceptor passed in
// opts (so tracing and metrics see authentication failures). Requests are
// bounded by IdentityReadMaxBytes, MessageService requests by
// DefaultReadMaxBytes; a connect.WithReadMaxBytes in opts overrides both.
func Mount(mux *http.ServeMux, s Services, opts ...connect.HandlerOption) error {
	if mux == nil || s.Authenticator == nil {
		return errors.New("rpc: a mux and an Authenticator are required")
	}
	withLimit := func(limit int) []connect.HandlerOption {
		out := make([]connect.HandlerOption, 0, len(opts)+2)
		out = append(out, connect.WithReadMaxBytes(limit))
		out = append(out, opts...)
		return append(out, connect.WithInterceptors(NewAuthInterceptor(s.Authenticator)))
	}
	all := withLimit(IdentityReadMaxBytes)
	if s.Credentials != nil {
		mux.Handle(corev1connect.NewCredentialServiceHandler(s.Credentials, all...))
	}
	if s.Domains != nil {
		mux.Handle(corev1connect.NewDomainServiceHandler(s.Domains, all...))
	}
	if s.Suppressions != nil {
		mux.Handle(corev1connect.NewSuppressionServiceHandler(s.Suppressions, all...))
	}
	if s.Audit != nil {
		mux.Handle(corev1connect.NewAuditServiceHandler(s.Audit, all...))
	}
	if s.Webhooks != nil {
		mux.Handle(corev1connect.NewWebhookServiceHandler(s.Webhooks, all...))
	}
	if s.Messages != nil {
		mux.Handle(corev1connect.NewMessageServiceHandler(s.Messages, withLimit(DefaultReadMaxBytes)...))
	}
	if s.DeliveryEvents != nil {
		if s.ServiceAuthenticator == nil {
			return errors.New("rpc: DeliveryEvents requires a ServiceAuthenticator")
		}
		svc := make([]connect.HandlerOption, 0, len(opts)+2)
		svc = append(svc, connect.WithReadMaxBytes(DeliveryEventsReadMaxBytes))
		svc = append(svc, opts...)
		svc = append(svc, connect.WithInterceptors(serviceInterceptor{auth: s.ServiceAuthenticator}))
		mux.Handle(corev1connect.NewDeliveryEventServiceHandler(s.DeliveryEvents, svc...))
	}
	return nil
}
