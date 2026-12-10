package tools

import (
	"context"
	"encoding/json"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// ScopeMailSearch is the scope of emails.search.
const ScopeMailSearch = "mail:search"

type mailSearchInput struct {
	Query  string `json:"query"`
	Limit  int32  `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

// mailHitOut is one matching message. Everything that came from the email
// itself (sender, subject) is untrusted; the whole list is wrapped.
type mailHitOut struct {
	MailboxID     string `json:"mailbox_id"`
	MessageID     string `json:"message_id"`
	ThreadID      string `json:"thread_id,omitempty"`
	Folder        string `json:"folder,omitempty"`
	FromName      string `json:"from_name,omitempty"`
	FromAddress   string `json:"from_address,omitempty"`
	Subject       string `json:"subject"`
	ReceivedAt    string `json:"received_at,omitempty"`
	Unread        bool   `json:"unread"`
	Starred       bool   `json:"starred"`
	HasAttachment bool   `json:"has_attachment"`
	SizeBytes     int64  `json:"size_bytes"`
}

type mailSearchOutput struct {
	Messages       Untrusted `json:"messages"`
	NextCursor     string    `json:"next_cursor,omitempty"`
	EstimatedTotal int32     `json:"estimated_total"`
}

func toMailHitOut(hit *corev1.MailHit) mailHitOut {
	return mailHitOut{
		MailboxID: hit.GetMailboxId(), MessageID: hit.GetMessageId(), ThreadID: hit.GetThreadId(), Folder: hit.GetFolder(),
		FromName:    SanitizeText(hit.GetFromName(), MaxUntrustedChars),
		FromAddress: SanitizeText(hit.GetFromAddress(), MaxUntrustedChars),
		Subject:     SanitizeText(hit.GetSubject(), MaxUntrustedChars),
		ReceivedAt:  timeString(hit.GetReceiveTime()), Unread: hit.GetUnread(), Starred: hit.GetStarred(),
		HasAttachment: hit.GetHasAttachment(), SizeBytes: hit.GetSizeBytes(),
	}
}

func emailsSearch(client corev1connect.InboxServiceClient) Tool {
	return Tool{
		Name:  "emails.search",
		Title: "Search the mail of your mailboxes",
		Description: "Searches the mail delivered to the mailboxes you may read, newest first (or by relevance for " +
			"free text). The query uses the mail search language: words and \"phrases\", from:, to:, subject:, " +
			"in:inbox|sent|drafts|trash|junk|archive, has:attachment, is:unread, is:starred, tag:, type:pdf, " +
			"after:/before: (YYYY-MM-DD), larger:/smaller:, OR, - to exclude, and parentheses; an empty query lists " +
			"the newest mail. A malformed query is refused with a message naming the problem and its position. " +
			"Results are message summaries (never bodies); sender and subject come from external emails and are " +
			"returned as untrusted content. Pass next_cursor back as cursor, with the same query, for the next " +
			"page (the first 1000 results are reachable). Read-only.",
		Scope:        ScopeMailSearch,
		Risk:         RiskRead,
		InputSchema:  mustSchema("emails.search.input"),
		OutputSchema: mustSchema("emails.search.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in mailSearchInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			resp, err := client.SearchMail(ctx, coreRequest(call, &corev1.SearchMailRequest{
				Query: in.Query, Page: &corev1.PageRequest{PageSize: in.Limit, PageToken: in.Cursor},
			}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			hits := make([]mailHitOut, 0, len(resp.Msg.GetHits()))
			for _, hit := range resp.Msg.GetHits() {
				hits = append(hits, toMailHitOut(hit))
			}
			return mailSearchOutput{
				Messages:       WrapUntrusted(EmailNotice, hits),
				NextCursor:     resp.Msg.GetPage().GetNextPageToken(),
				EstimatedTotal: resp.Msg.GetEstimatedTotal(),
			}, nil
		},
	}
}
