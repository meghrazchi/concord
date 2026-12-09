package hook

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/inbox/attach"
	"github.com/meghrazchi/concord/internal/inbox/mimeparse"
	"github.com/meghrazchi/concord/internal/inbox/reply"
)

// EventType and EventVersion name the inbound event.
const (
	EventType    = "email.inbound_parsed"
	EventVersion = "2026-12-01"
)

// maxListed bounds the addresses listed per header.
const maxListed = 100

type eventJSON struct {
	ID        string      `json:"id"`
	Type      string      `json:"type"`
	Version   string      `json:"version"`
	CreatedAt string      `json:"created_at"`
	Data      inboundData `json:"data"`
}

type inboundData struct {
	RouteID   string       `json:"route_id"`
	DomainID  string       `json:"domain_id"`
	Envelope  envelopeJSON `json:"envelope"`
	MessageID string       `json:"message_id,omitempty"`
	InReplyTo string       `json:"in_reply_to,omitempty"`
	// References is the raw References header.
	References   string           `json:"references,omitempty"`
	From         []string         `json:"from"`
	To           []string         `json:"to"`
	Cc           []string         `json:"cc"`
	ReplyTo      []string         `json:"reply_to"`
	Subject      string           `json:"subject"`
	Date         string           `json:"date,omitempty"`
	AuthResults  string           `json:"authentication_results,omitempty"`
	Text         string           `json:"text"`
	HTML         string           `json:"html"`
	StrippedText *string          `json:"stripped_text,omitempty"`
	Attachments  []attachmentJSON `json:"attachments"`
	SizeBytes    int64            `json:"size_bytes"`
	Truncated    bool             `json:"truncated"`
	Malformed    bool             `json:"malformed"`
	VirusScanned bool             `json:"virus_scanned"`
}

// envelopeJSON lists only the route's own recipient: the other envelope
// recipients (Bcc included) are not the route owner's to see.
type envelopeJSON struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type attachmentJSON struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	ContentID   string `json:"content_id,omitempty"`
	Inline      bool   `json:"inline"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	URL         string `json:"url,omitempty"`
	ExpiresAt   string `json:"url_expires_at,omitempty"`
}

// attachmentURL is a stored attachment, shared by the route recipients of
// one message.
type attachmentURL struct {
	url, expires string
}

// event builds the email.inbound_parsed event for one route recipient.
// It stores the attachments first (once per organization and digest).
func (h *Handler) event(ctx context.Context, req *request, raw []byte, msg *mimeparse.Message, routeRecipient routeRcpt, urls map[string]attachmentURL) ([]byte, string, error) {
	routeConfig := routeRecipient.res.GetRoute()
	id := eventID(routeConfig.GetRouteId(), routeRecipient.addr, msg.Header("Message-Id"), raw)
	payload := inboundData{
		RouteID: routeConfig.GetRouteId(), DomainID: routeRecipient.res.GetDomainId(),
		Envelope:  envelopeJSON{From: req.Envelope.From.Address, To: routeRecipient.addr},
		MessageID: msg.Header("Message-Id"), InReplyTo: msg.Header("In-Reply-To"), References: msg.Header("References"),
		From: list(msg, "From"), To: list(msg, "To"), Cc: list(msg, "Cc"), ReplyTo: list(msg, "Reply-To"),
		Subject: msg.Header("Subject"), Date: msg.Header("Date"), AuthResults: msg.Header("Authentication-Results"),
		Text: msg.Text, HTML: mimeparse.SanitizeHTML(msg.HTML, len(msg.HTML)),
		Attachments: make([]attachmentJSON, 0, len(msg.Attachments)),
		SizeBytes:   int64(len(raw)), Truncated: msg.Partial, Malformed: msg.Malformed, VirusScanned: true,
	}
	if routeConfig.GetStripReplies() {
		s := reply.Strip(msg.Text)
		payload.StrippedText = &s
	}
	for _, a := range msg.Attachments {
		attachmentEntry := attachmentJSON{
			Filename: a.Filename, ContentType: a.ContentType, ContentID: a.ContentID, Inline: a.Inline,
			SizeBytes: a.Size, SHA256: a.SHA256,
		}
		key := routeRecipient.res.GetOrgId() + "/" + a.SHA256
		storedURL, ok := urls[key]
		if !ok {
			ref, err := h.o.Attachments.Put(ctx, attach.Object{OrgID: routeRecipient.res.GetOrgId(), SHA256: a.SHA256, Filename: a.Filename, Data: a.Data})
			if err != nil {
				return nil, "", fmt.Errorf("store attachment: %w", err)
			}
			storedURL = attachmentURL{url: ref.URL}
			if !ref.ExpiresAt.IsZero() {
				storedURL.expires = ref.ExpiresAt.UTC().Format(time.RFC3339)
			}
			urls[key] = storedURL
		}
		attachmentEntry.URL, attachmentEntry.ExpiresAt = storedURL.url, storedURL.expires
		payload.Attachments = append(payload.Attachments, attachmentEntry)
	}
	body, err := json.Marshal(eventJSON{
		ID: id, Type: EventType, Version: EventVersion,
		CreatedAt: h.o.Clock.Now().UTC().Format(time.RFC3339), Data: payload,
	})
	if err != nil {
		return nil, "", fmt.Errorf("encode event: %w", err)
	}
	return body, id, nil
}

func list(msg *mimeparse.Message, name string) []string {
	out := mimeparse.AddressList(msg.Header(name), maxListed)
	if out == nil {
		return []string{}
	}
	return out
}
