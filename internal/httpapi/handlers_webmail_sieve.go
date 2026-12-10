package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/webmail"
)

// Sieve through the webmail proxy (docs/INBOX.md section 6.4).
//
// SieveScript/set carries a blobId, not the script, so the script is checked
// at two points: when it is uploaded (upload) and again, from Stalwart's own
// copy of the blob, before a SieveScript/set that names it is forwarded
// (checkSieveScripts). Blobs are content addressed, so the copy checked is
// the copy Stalwart then stores.

// sieveMediaType is the one content type the upload accepts.
const sieveMediaType = "application/sieve"

// sieveUploadReplyLimit bounds the small JSON answer to an upload.
const sieveUploadReplyLimit = 4 << 10

// upload stores one Sieve script as a blob of the signed-in mailbox. Nothing
// else may be uploaded: no attachments (webmail sends through the proxy's
// own paths) and nothing to a shared account.
func (p *webmailProxy) upload(w http.ResponseWriter, r *http.Request) {
	mailbox, ok := p.signIn(w, r, endpointUpload)
	if !ok {
		return
	}
	session, ok := p.sessionOf(w, r, mailbox, endpointUpload)
	if !ok {
		return
	}
	if r.PathValue("account_id") != session.AccountID {
		p.metrics.request(r.Context(), endpointUpload, outcomeRejected)
		p.metrics.rejection(r.Context(), webmail.RejectWrongAccount)
		writeProblem(w, r, 0, reason.UnauthorizedScope, "Upload is only for the signed-in mailbox.", "", 0)
		return
	}
	if mediaType, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.TrimSpace(strings.ToLower(mediaType)) != sieveMediaType {
		p.metrics.request(r.Context(), endpointUpload, outcomeRejected)
		writeProblem(w, r, http.StatusUnsupportedMediaType, reason.InvalidArgument, "Only Sieve scripts (application/sieve) can be uploaded.", "", 0)
		return
	}
	script, err := io.ReadAll(http.MaxBytesReader(w, r.Body, webmail.MaxSieveScriptBytes))
	if err != nil {
		p.metrics.request(r.Context(), endpointUpload, outcomeRejected)
		p.metrics.rejection(r.Context(), webmail.RejectSieveScript)
		writeProblem(w, r, http.StatusRequestEntityTooLarge, reason.MessageTooLarge, "The script is larger than the limit.", "", 0)
		return
	}
	if err := webmail.ValidateSieve(script); err != nil {
		p.metrics.request(r.Context(), endpointUpload, outcomeRejected)
		p.metrics.rejection(r.Context(), webmail.RejectSieveScript)
		writeSieveProblem(w, r, err)
		return
	}
	target := strings.NewReplacer("{accountId}", url.PathEscape(session.AccountID)).Replace(session.UploadURL)
	response, ok := p.fetchTyped(w, r, endpointUpload, mailbox, http.MethodPost, p.joinPath(target), bytes.NewReader(script), sieveMediaType)
	if !ok {
		return
	}
	defer closeQuietly(response.Body)
	payload, err := io.ReadAll(io.LimitReader(response.Body, sieveUploadReplyLimit+1))
	if err != nil || len(payload) > sieveUploadReplyLimit {
		p.upstreamFailed(w, r, endpointUpload, "unreadable_response")
		return
	}
	p.metrics.request(r.Context(), endpointUpload, outcomeOK)
	writeJSONBytes(w, http.StatusCreated, payload)
}

// checkSieveScripts completes the checks of a SieveScript/set that
// ValidateRequest could not make from the request alone: every blob it stores
// is read back from Stalwart and validated, and the scripts it creates must
// fit the per-mailbox count. On false it has written the answer.
func (p *webmailProxy) checkSieveScripts(w http.ResponseWriter, r *http.Request, mailbox webmailMailbox, session webmail.Session, checked webmail.Checked) bool {
	for _, blobID := range checked.SieveBlobIDs {
		script, found, ok := p.readSieveBlob(w, r, mailbox, session, blobID)
		if !ok {
			return false
		}
		if !found {
			p.metrics.request(r.Context(), endpointAPI, outcomeRejected)
			p.metrics.rejection(r.Context(), webmail.RejectSieveScript)
			writeProblem(w, r, 0, reason.InvalidArgument, "A script's blob was not uploaded by this mailbox.", "", 0)
			return false
		}
		if err := webmail.ValidateSieve(script); err != nil {
			p.metrics.request(r.Context(), endpointAPI, outcomeRejected)
			p.metrics.rejection(r.Context(), webmail.RejectSieveScript)
			writeSieveProblem(w, r, err)
			return false
		}
	}
	if checked.SieveCreates == 0 {
		return true
	}
	existing, ok := p.countSieveScripts(w, r, mailbox, session)
	if !ok {
		return false
	}
	if existing+checked.SieveCreates > webmail.MaxSieveScripts {
		p.metrics.request(r.Context(), endpointAPI, outcomeRejected)
		p.metrics.rejection(r.Context(), webmail.RejectSieveScript)
		writeProblem(w, r, 0, reason.QuotaExceeded, "A mailbox may keep at most "+strconv.Itoa(webmail.MaxSieveScripts)+" Sieve scripts.", "", 0)
		return false
	}
	return true
}

// readSieveBlob fetches a blob of the mailbox's own account, at most one
// script long. found is false when Stalwart has no such blob.
func (p *webmailProxy) readSieveBlob(w http.ResponseWriter, r *http.Request, mailbox webmailMailbox, session webmail.Session, blobID string) (script []byte, found, ok bool) {
	if !webmail.ValidBlobID(blobID) {
		return nil, false, true
	}
	target := strings.NewReplacer(
		"{accountId}", url.PathEscape(session.AccountID), "{blobId}", url.PathEscape(blobID),
		"{type}", url.QueryEscape(sieveMediaType), "{name}", "script.sieve",
	).Replace(session.DownloadURL)
	response, status, reached := p.send(r.Context(), mailbox, http.MethodGet, p.joinPath(target), nil, "")
	if !reached {
		if status == http.StatusNotFound {
			return nil, false, true
		}
		p.upstreamFailed(w, r, endpointAPI, "sieve_blob")
		return nil, false, false
	}
	defer closeQuietly(response.Body)
	// One byte over the limit is enough for ValidateSieve to refuse it.
	script, err := io.ReadAll(io.LimitReader(response.Body, webmail.MaxSieveScriptBytes+1))
	if err != nil {
		p.upstreamFailed(w, r, endpointAPI, "sieve_blob")
		return nil, false, false
	}
	return script, true, true
}

// countSieveScripts asks Stalwart how many scripts the mailbox keeps.
func (p *webmailProxy) countSieveScripts(w http.ResponseWriter, r *http.Request, mailbox webmailMailbox, session webmail.Session) (count int, ok bool) {
	query, err := json.Marshal(map[string]any{
		"using": []string{webmail.CapabilityCore, webmail.CapabilitySieve},
		"methodCalls": []any{
			[]any{"SieveScript/query", map[string]any{"accountId": session.AccountID, "calculateTotal": true}, "count"},
		},
	})
	if err != nil {
		p.upstreamFailed(w, r, endpointAPI, "sieve_count")
		return 0, false
	}
	response, ok := p.fetch(w, r, endpointAPI, mailbox, http.MethodPost, p.joinPath(session.APIURL), bytes.NewReader(query))
	if !ok {
		return 0, false
	}
	defer closeQuietly(response.Body)
	var answer struct {
		MethodResponses []json.RawMessage `json:"methodResponses"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, webmailMaxSessionBytes)).Decode(&answer); err != nil || len(answer.MethodResponses) != 1 {
		p.upstreamFailed(w, r, endpointAPI, "sieve_count")
		return 0, false
	}
	var triple []json.RawMessage
	var result struct {
		Total int      `json:"total"`
		IDs   []string `json:"ids"`
	}
	if json.Unmarshal(answer.MethodResponses[0], &triple) != nil || len(triple) != 3 || json.Unmarshal(triple[1], &result) != nil {
		p.upstreamFailed(w, r, endpointAPI, "sieve_count")
		return 0, false
	}
	return max(result.Total, len(result.IDs)), true
}

// writeSieveProblem answers a script ValidateSieve refused.
func writeSieveProblem(w http.ResponseWriter, r *http.Request, err error) {
	sieveErr, isSieve := webmail.AsSieveError(err)
	if !isSieve {
		writeProblem(w, r, 0, reason.InvalidArgument, "The Sieve script is not accepted.", "", 0)
		return
	}
	if sieveErr.Kind == webmail.SieveTooLarge {
		writeProblem(w, r, 0, reason.MessageTooLarge, sieveErr.Detail, "", 0)
		return
	}
	writeProblem(w, r, 0, reason.InvalidArgument, sieveErr.Detail, "", 0)
}
