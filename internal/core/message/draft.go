package message

import (
	"context"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// draftSender and draftRecipient address a draft that has no real
// recipient yet (RFC 2606 names).
const (
	draftSender    = "Draft <draft@example.com>"
	draftRecipient = "recipient@example.com"
)

// DraftMIME assembles a subject and bodies exactly as SendMessage would, from
// and to placeholder addresses, so the content rules can score a draft
// that is not a message yet (a rendered template). Nothing is stored.
func DraftMIME(stream model.Stream, subject, text, html string, id model.MessageID, date time.Time) ([]byte, error) {
	draft, err := compose(&SendRequest{
		From: draftSender, To: []string{draftRecipient}, Subject: subject, Text: text, HTML: html,
		IdempotencyKey: "draft", Stream: stream,
	})
	if err != nil {
		return nil, err
	}
	return buildMIME(draft, id, date), nil
}

// RenderedTemplate is a template rendered for one send.
type RenderedTemplate struct {
	// Subject is the subject line.
	Subject string
	// Text is the plain-text part.
	Text string
	// HTML is the HTML part.
	HTML string
}

// TemplateRenderer renders the published version of a template for a send
// (template.Service). It is called after the caller was authorized for the
// stream.
type TemplateRenderer interface {
	// RenderForSend renders the template with the given slug for org on
	// stream. Errors carry the reasons TEMPLATE_NOT_FOUND, TEMPLATE_INVALID
	// and TEMPLATE_VARIABLE_MISSING.
	RenderForSend(ctx context.Context, org model.OrgID, stream model.Stream, slug string, variables map[string]any) (RenderedTemplate, error)
}
