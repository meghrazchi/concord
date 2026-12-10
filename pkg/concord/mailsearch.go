package concord

import (
	"context"
	"iter"
	"time"
)

// MailHit is a message found by SearchMail. The body is never returned.
type MailHit struct {
	MailboxID     string     `json:"mailbox_id"`
	MessageID     string     `json:"message_id"`
	ThreadID      *string    `json:"thread_id,omitempty"`
	Folder        *string    `json:"folder,omitempty"`
	FromName      *string    `json:"from_name,omitempty"`
	FromAddress   *string    `json:"from_address,omitempty"`
	Subject       string     `json:"subject"`
	ReceivedAt    *time.Time `json:"received_at,omitempty"`
	Unread        bool       `json:"unread"`
	Starred       bool       `json:"starred"`
	HasAttachment bool       `json:"has_attachment"`
	SizeBytes     int64      `json:"size_bytes"`
}

// SearchMail returns one page of the mail delivered to the mailboxes the
// key may read, matching query (GET /v1/mail/search; the language is in
// docs/INBOX.md section 7). An empty query lists the newest mail. A
// malformed query fails with an *Error whose Reason is INVALID_ARGUMENT and
// whose message names the problem. Paging reaches the first 1000 results,
// and a cursor is valid only for the query that produced it. Requires the
// mail:search scope.
func (c *Client) SearchMail(ctx context.Context, query string, o *ListOptions) (*Page[MailHit], error) {
	values := o.values()
	values.Set("q", query)
	return getPage[MailHit](ctx, c, "/v1/mail/search", values)
}

// SearchedMail iterates over all the results of a mail search.
func (c *Client) SearchedMail(ctx context.Context, query string, o *ListOptions) iter.Seq2[MailHit, error] {
	return paginate(o, func(lo *ListOptions) (*Page[MailHit], error) { return c.SearchMail(ctx, query, lo) })
}
