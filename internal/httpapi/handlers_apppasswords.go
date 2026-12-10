package httpapi

import (
	"net/http"
	"unicode/utf8"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// maxDeviceLabelBytes keeps the adapter's input small; the core
// counts the 64 characters of a label.
const maxDeviceLabelBytes = 4 * 64

type appPasswordJSON struct {
	ID         string  `json:"id"`
	MailboxID  string  `json:"mailbox_id"`
	Label      string  `json:"label"`
	CreatedAt  *string `json:"created_at"`
	LastUsedAt *string `json:"last_used_at"`
	RevokedAt  *string `json:"revoked_at"`
}

func toAppPassword(a *corev1.AppPassword) appPasswordJSON {
	return appPasswordJSON{
		ID: a.GetId(), MailboxID: a.GetMailboxId(), Label: a.GetLabel(), CreatedAt: rfc3339(a.GetCreateTime()),
		LastUsedAt: rfc3339(a.GetLastUsedTime()), RevokedAt: rfc3339(a.GetRevokeTime()),
	}
}

type createdAppPasswordJSON struct {
	AppPassword appPasswordJSON `json:"app_password"`
	// Secret is shown once; it is the only place it is ever returned.
	Secret string `json:"secret"`
}

type createAppPasswordRequest struct {
	Label string `json:"label"`
}

func (a *API) createAppPassword(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, mbx, ok := domainAndSub(w, r, "mailbox_id")
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in createAppPasswordRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Label == "" || len(in.Label) > maxDeviceLabelBytes || !utf8.ValidString(in.Label) {
		invalid(w, r, "label", "label is required: the device name, at most 64 characters.")
		return
	}
	res, ok := call(a, w, r, &corev1.CreateAppPasswordRequest{
		DomainId: id, MailboxId: mbx, Label: in.Label, IdempotencyKey: key,
	}, a.inbox.CreateAppPassword)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, createdAppPasswordJSON{AppPassword: toAppPassword(res.GetAppPassword()), Secret: res.GetSecret()})
}

func (a *API) listAppPasswords(w http.ResponseWriter, r *http.Request) {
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
	res, ok := call(a, w, r, &corev1.ListAppPasswordsRequest{
		DomainId: id, MailboxId: mbx, Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor},
	}, a.inbox.ListAppPasswords)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetAppPasswords(), toAppPassword), res.GetPage().GetNextPageToken()))
}

func (a *API) revokeAppPassword(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, mbx, ok := domainAndSub(w, r, "mailbox_id")
	if !ok {
		return
	}
	apw, ok := subID(w, r, "app_password_id")
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.RevokeAppPasswordRequest{DomainId: id, MailboxId: mbx, AppPasswordId: apw, IdempotencyKey: key}, a.inbox.RevokeAppPassword); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
