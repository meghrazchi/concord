package message

import (
	"context"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Validate applies the rules of SendMessage to req without sending: the
// sender, recipients, subject, bodies, headers, tags and idempotency key.
// Schedules use it to refuse a payload that could never be sent, at create
// time.
func Validate(req *SendRequest) error {
	_, err := compose(req)
	return err
}

// SendScheduled accepts a message that a schedule sends, for the principal
// the schedule runs as. It is SendMessage after authentication: the same
// validation, idempotency, policy gates and ledger, with the source
// "scheduler". The principal is built by the core (see CredentialScheduler),
// never from a request, and must hold the stream's scope. Errors: those of
// SendMessage, and model.ErrPermissionDenied for a principal without the
// scope or without an organization.
func (s *Service) SendScheduled(ctx context.Context, principal model.Principal, req *SendRequest) (Result, error) {
	stream, err := normalizeStream(req.Stream)
	if err != nil {
		return Result{}, err
	}
	if principal.OrgID == "" || !principal.HasScope(model.StreamScope(stream)) {
		return Result{}, fmt.Errorf("message: scheduled send: %w", model.ErrPermissionDenied)
	}
	return s.send(ctx, principal, model.SourceScheduler, req)
}
