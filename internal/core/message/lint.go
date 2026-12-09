package message

import (
	"context"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
)

// ContentLinter scores a message's content for an organization without
// sending it (policy.Engine).
type ContentLinter interface {
	// LintContent returns the content verdict of raw for org.
	LintContent(ctx context.Context, org model.OrgID, raw []byte) (policy.ContentReport, error)
}

// LintRequest is a draft to lint: the content fields of SendRequest.
type LintRequest struct {
	// From is "Name <addr>" or "addr".
	From string
	// To and Cc are optional; a placeholder recipient is used when both
	// are empty.
	To, Cc []string
	// Subject is the subject line.
	Subject string
	// Text and HTML are the bodies; at least one is required.
	Text, HTML string
	// Headers are extra allow-listed headers.
	Headers []Header
	// Stream is the stream; StreamAll means transactional.
	Stream model.Stream
}

// lintPlaceholder addresses a draft without recipients (RFC 2606).
const lintPlaceholder = "recipient@example.com"

// LintMessage assembles the draft exactly as SendMessage would and returns
// its content verdict for the caller's organization (ADR-023 policy v2).
// Nothing is stored, queued or counted. It requires the stream's scope.
func (s *Service) LintMessage(ctx context.Context, req *LintRequest) (policy.ContentReport, error) {
	if s.d.Lint == nil {
		return policy.ContentReport{}, fmt.Errorf("message: content lint is not configured: %w", model.ErrUnavailable)
	}
	stream, err := normalizeStream(req.Stream)
	if err != nil {
		return policy.ContentReport{}, err
	}
	principal, err := s.d.Authorize(ctx, model.StreamScope(stream))
	if err != nil {
		return policy.ContentReport{}, err
	}
	to := req.To
	if len(to) == 0 && len(req.Cc) == 0 {
		to = []string{lintPlaceholder}
	}
	draft, err := compose(&SendRequest{
		From: req.From, To: to, Cc: req.Cc, Subject: req.Subject, Text: req.Text, HTML: req.HTML,
		Headers: req.Headers, IdempotencyKey: "lint", Stream: stream,
	})
	if err != nil {
		return policy.ContentReport{}, err
	}
	u, err := s.d.IDs.NewUUID()
	if err != nil {
		return policy.ContentReport{}, fmt.Errorf("message: id: %w", err)
	}
	content := buildMIME(draft, model.NewMessageID(u), s.d.Clock.Now())
	if int64(len(content)) > s.d.MaxMessageBytes {
		return policy.ContentReport{}, tooLarge(s.d.MaxMessageBytes)
	}
	rep, err := s.d.Lint.LintContent(ctx, principal.OrgID, content)
	if err != nil {
		return policy.ContentReport{}, fmt.Errorf("message: lint: %w", err)
	}
	return rep, nil
}
