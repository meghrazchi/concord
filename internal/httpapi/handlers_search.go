package httpapi

import (
	"net/http"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// maxSearchQueryLen bounds the q parameter; the core enforces the exact
// limits of the search language (1024 bytes) and names the problem.
const maxSearchQueryLen = 4096

type mailHitJSON struct {
	MailboxID     string  `json:"mailbox_id"`
	MessageID     string  `json:"message_id"`
	ThreadID      *string `json:"thread_id"`
	Folder        *string `json:"folder"`
	FromName      *string `json:"from_name"`
	FromAddress   *string `json:"from_address"`
	Subject       string  `json:"subject"`
	ReceivedAt    *string `json:"received_at"`
	Unread        bool    `json:"unread"`
	Starred       bool    `json:"starred"`
	HasAttachment bool    `json:"has_attachment"`
	SizeBytes     int64   `json:"size_bytes"`
}

func toMailHit(h *corev1.MailHit) mailHitJSON {
	return mailHitJSON{
		MailboxID: h.GetMailboxId(), MessageID: h.GetMessageId(), ThreadID: nonEmpty(h.GetThreadId()),
		Folder: nonEmpty(h.GetFolder()), FromName: nonEmpty(h.GetFromName()), FromAddress: nonEmpty(h.GetFromAddress()),
		Subject: h.GetSubject(), ReceivedAt: rfc3339(h.GetReceiveTime()), Unread: h.GetUnread(), Starred: h.GetStarred(),
		HasAttachment: h.GetHasAttachment(), SizeBytes: h.GetSizeBytes(),
	}
}

// mailSearchPage is a page of hits with the engine's estimate of all
// matches.
type mailSearchPage struct {
	page[mailHitJSON]
	EstimatedTotal int32 `json:"estimated_total"`
}

// searchMail answers GET /v1/mail/search (mail:search). The query, the
// scope and the pagination are the core's: the adapter only passes the
// credential on.
func (a *API) searchMail(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	text := r.URL.Query().Get("q")
	if len(text) > maxSearchQueryLen {
		invalid(w, r, "q", "q is too long.")
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.SearchMailRequest{Query: text, Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}},
		a.inbox.SearchMail)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, mailSearchPage{
		page:           newPage(mapSlice(res.GetHits(), toMailHit), res.GetPage().GetNextPageToken()),
		EstimatedTotal: res.GetEstimatedTotal(),
	})
}
