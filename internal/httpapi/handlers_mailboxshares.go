package httpapi

import (
	"net/http"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// shareRightsNames maps the wire rights to the core's enum. An unknown
// value is refused here, before the core is called.
var shareRightsNames = map[string]corev1.MailboxShareRights{
	"read":       corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_READ,
	"read_write": corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_READ_WRITE,
}

type mailboxShareJSON struct {
	MailboxID        string  `json:"mailbox_id"`
	GranteeMailboxID string  `json:"grantee_mailbox_id"`
	Rights           string  `json:"rights"`
	CreatedAt        *string `json:"created_at"`
}

func toMailboxShare(share *corev1.MailboxShare) mailboxShareJSON {
	rights := ""
	for name, value := range shareRightsNames {
		if value == share.GetRights() {
			rights = name
		}
	}
	return mailboxShareJSON{
		MailboxID: share.GetMailboxId(), GranteeMailboxID: share.GetGranteeMailboxId(), Rights: rights, CreatedAt: rfc3339(share.GetCreateTime()),
	}
}

type putMailboxShareRequest struct {
	Rights string `json:"rights"`
}

func (a *API) putMailboxShare(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, mbx, ok := domainAndSub(w, r, "mailbox_id")
	if !ok {
		return
	}
	grantee, ok := subID(w, r, "grantee_mailbox_id")
	if !ok {
		return
	}
	var in putMailboxShareRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	rights, known := shareRightsNames[in.Rights]
	if !known {
		invalid(w, r, "rights", "rights must be read or read_write.")
		return
	}
	res, ok := call(a, w, r, &corev1.PutMailboxShareRequest{DomainId: id, MailboxId: mbx, GranteeMailboxId: grantee, Rights: rights}, a.inbox.PutMailboxShare)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toMailboxShare(res.GetShare()))
}

func (a *API) deleteMailboxShare(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, mbx, ok := domainAndSub(w, r, "mailbox_id")
	if !ok {
		return
	}
	grantee, ok := subID(w, r, "grantee_mailbox_id")
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.DeleteMailboxShareRequest{DomainId: id, MailboxId: mbx, GranteeMailboxId: grantee}, a.inbox.DeleteMailboxShare); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) listMailboxShares(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, mbx, ok := domainAndSub(w, r, "mailbox_id")
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListMailboxSharesRequest{DomainId: id, MailboxId: mbx}, a.inbox.ListMailboxShares)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetShares(), toMailboxShare), ""))
}
