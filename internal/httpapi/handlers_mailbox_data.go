package httpapi

import (
	"net/http"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// dataRequestKinds are the kinds the API accepts, by their wire name.
var dataRequestKinds = map[string]corev1.MailboxDataRequestKind{
	"erase":  corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_ERASE,
	"export": corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_EXPORT,
}

// mailboxDataRequestJSON is an erase or export request. download_url is a
// bearer credential of a completed export: it is the only place it is
// returned and it is never logged.
type mailboxDataRequestJSON struct {
	ID           string  `json:"id"`
	DomainID     string  `json:"domain_id"`
	MailboxID    string  `json:"mailbox_id"`
	Kind         string  `json:"kind"`
	Status       string  `json:"status"`
	CreatedAt    *string `json:"created_at"`
	CompletedAt  *string `json:"completed_at"`
	MessageCount int64   `json:"message_count"`
	SizeBytes    int64   `json:"size_bytes"`
	DownloadURL  *string `json:"download_url"`
	ExpiresAt    *string `json:"expires_at"`
	FailureCode  *string `json:"failure_code"`
}

func toMailboxDataRequest(r *corev1.MailboxDataRequest) mailboxDataRequestJSON {
	return mailboxDataRequestJSON{
		ID: r.GetId(), DomainID: r.GetDomainId(), MailboxID: r.GetMailboxId(),
		Kind:      enumName(r.GetKind().String(), "MAILBOX_DATA_REQUEST_KIND_"),
		Status:    enumName(r.GetStatus().String(), "MAILBOX_DATA_REQUEST_STATUS_"),
		CreatedAt: rfc3339(r.GetCreateTime()), CompletedAt: rfc3339(r.GetCompleteTime()),
		MessageCount: r.GetMessageCount(), SizeBytes: r.GetSizeBytes(), DownloadURL: nonEmpty(r.GetDownloadUrl()),
		ExpiresAt: rfc3339(r.GetExpireTime()), FailureCode: nonEmpty(r.GetFailureCode()),
	}
}

type createMailboxDataRequestBody struct {
	Kind string `json:"kind"`
}

func (a *API) createMailboxDataRequest(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, mbx, ok := domainAndSub(w, r, "mailbox_id")
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	var in createMailboxDataRequestBody
	if !decodeJSON(w, r, &in) {
		return
	}
	kind, known := dataRequestKinds[in.Kind]
	if !known {
		invalid(w, r, "kind", "kind is required: erase or export.")
		return
	}
	res, ok := call(a, w, r, &corev1.CreateMailboxDataRequestRequest{
		DomainId: id, MailboxId: mbx, Kind: kind, IdempotencyKey: key,
	}, a.inbox.CreateMailboxDataRequest)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusAccepted, toMailboxDataRequest(res.GetRequest()))
}

func (a *API) getMailboxDataRequest(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, mbx, ok := domainAndSub(w, r, "mailbox_id")
	if !ok {
		return
	}
	requestID, ok := subID(w, r, "request_id")
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetMailboxDataRequestRequest{DomainId: id, MailboxId: mbx, RequestId: requestID},
		a.inbox.GetMailboxDataRequest)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toMailboxDataRequest(res.GetRequest()))
}

func (a *API) listMailboxDataRequests(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, mbx, ok := domainAndSub(w, r, "mailbox_id")
	if !ok {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListMailboxDataRequestsRequest{
		DomainId: id, MailboxId: mbx, Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor},
	}, a.inbox.ListMailboxDataRequests)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetRequests(), toMailboxDataRequest), res.GetPage().GetNextPageToken()))
}
