package rpc

import (
	"errors"
	"net/http"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// DefaultReadMaxBytes bounds one request message (raw submissions arrive in
// 1 MiB frames; a SendMessage with attachments stays below the 25 MiB
// message limit plus encoding overhead). Callers may override it with
// connect.WithReadMaxBytes in Mount's options.
const DefaultReadMaxBytes = 40 << 20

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
}

// Mount registers every non-nil handler of s on mux behind the
// authentication interceptor, which runs after any interceptor passed in
// opts (so tracing and metrics see authentication failures).
func Mount(mux *http.ServeMux, s Services, opts ...connect.HandlerOption) error {
	if mux == nil || s.Authenticator == nil {
		return errors.New("rpc: a mux and an Authenticator are required")
	}
	all := make([]connect.HandlerOption, 0, len(opts)+2)
	all = append(all, connect.WithReadMaxBytes(DefaultReadMaxBytes))
	all = append(all, opts...)
	all = append(all, connect.WithInterceptors(NewAuthInterceptor(s.Authenticator)))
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
	if s.Messages != nil {
		mux.Handle(corev1connect.NewMessageServiceHandler(s.Messages, all...))
	}
	return nil
}
