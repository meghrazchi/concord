package hook

import (
	"context"

	"github.com/meghrazchi/concord/internal/inbox/mimeparse"
	"github.com/meghrazchi/concord/internal/inbox/searchindex"
	"github.com/meghrazchi/concord/internal/search"
)

// index queues the message for search under each mailbox it is delivered
// to. It is best effort and cannot fail the delivery: the indexer is
// optional, queuing never blocks, and everything that goes wrong after is
// logged and counted by the feeder.
func (h *Handler) index(ctx context.Context, raw []byte, mailboxes []mailboxRcpt) {
	if h.o.Indexer == nil || len(mailboxes) == 0 {
		return
	}
	msg := mimeparse.Parse(raw, h.o.Limits)
	messageID := searchindex.MessageID(raw)
	receivedAt := h.o.Clock.Now()
	for _, target := range mailboxes {
		ref := search.Ref{OrgID: target.orgID, MailboxID: target.mailboxID, MessageID: messageID}
		h.o.Indexer.Enqueue(ctx, searchindex.NewDocument(ref, msg, int64(len(raw)), receivedAt))
	}
}
