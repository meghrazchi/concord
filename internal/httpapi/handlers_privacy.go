package httpapi

import (
	"mime"
	"net/http"
	"strconv"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

type auditEventJSON struct {
	ID           string  `json:"id"`
	ActorType    string  `json:"actor_type"`
	ActorID      string  `json:"actor_id"`
	Action       string  `json:"action"`
	ToolName     string  `json:"tool_name,omitempty"`
	ArgsSHA256   string  `json:"args_sha256,omitempty"`
	ResultReason string  `json:"result_reason"`
	DurationMS   int64   `json:"duration_ms"`
	RequestID    string  `json:"request_id,omitempty"`
	OccurredAt   *string `json:"occurred_at"`
}

func toAuditEvent(e *corev1.AuditEvent) auditEventJSON {
	return auditEventJSON{
		ID: e.GetId(), ActorType: e.GetActorType(), ActorID: e.GetActorId(), Action: e.GetAction(), ToolName: e.GetToolName(),
		ArgsSHA256: e.GetArgsSha256(), ResultReason: e.GetResultReason(), DurationMS: e.GetDuration().AsDuration().Milliseconds(),
		RequestID: e.GetRequestId(), OccurredAt: rfc3339(e.GetOccurTime()),
	}
}

// instantParam reads an optional RFC 3339 query parameter.
func instantParam(w http.ResponseWriter, r *http.Request, name string) (*timestamppb.Timestamp, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return nil, true
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		invalid(w, r, name, name+" must be an RFC 3339 time, for example 2026-12-01T00:00:00Z.")
		return nil, false
	}
	return timestamppb.New(at), true
}

// listAuditEvents serves GET /v1/audit (audit:read): the organization's
// audit log, newest first.
func (a *API) listAuditEvents(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	from, ok := instantParam(w, r, "from")
	if !ok {
		return
	}
	to, ok := instantParam(w, r, "to")
	if !ok {
		return
	}
	query := r.URL.Query()
	res, ok := call(a, w, r, &corev1.ListEventsRequest{
		Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor},
		Filter: &corev1.AuditFilter{
			ActorType: query.Get("actor_type"), ActorId: query.Get("actor_id"), Action: query.Get("action"),
			FromTime: from, ToTime: to,
		},
	}, a.audit.ListEvents)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetEvents(), toAuditEvent), res.GetPage().GetNextPageToken()))
}

type privacyExportJSON struct {
	ID          string  `json:"id"`
	Subject     string  `json:"subject"`
	Status      string  `json:"status"`
	SizeBytes   int64   `json:"size_bytes"`
	FailureCode *string `json:"failure_code"`
	CreatedAt   *string `json:"created_at"`
	CompletedAt *string `json:"completed_at"`
	ExpiresAt   *string `json:"expires_at"`
}

func toPrivacyExport(e *corev1.PrivacyExport) privacyExportJSON {
	return privacyExportJSON{
		ID: e.GetId(), Subject: e.GetSubject(), Status: e.GetStatus(), SizeBytes: e.GetSizeBytes(),
		FailureCode: nonEmpty(e.GetFailureCode()), CreatedAt: rfc3339(e.GetCreateTime()),
		CompletedAt: rfc3339(e.GetCompleteTime()), ExpiresAt: rfc3339(e.GetExpireTime()),
	}
}

// createPrivacyExport serves POST /v1/privacy/exports: queues an export of
// the organization (privacy:export) or of the signed-in user.
func (a *API) createPrivacyExport(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	var in struct {
		Subject string `json:"subject"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	res, ok := call(a, w, r, &corev1.CreateExportRequest{Subject: in.Subject}, a.privacy.CreateExport)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusAccepted, toPrivacyExport(res.GetExport()))
}

func (a *API) listPrivacyExports(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListExportsRequest{Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}}, a.privacy.ListExports)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetExports(), toPrivacyExport), res.GetPage().GetNextPageToken()))
}

func (a *API) getPrivacyExport(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetExportRequest{ExportId: id}, a.privacy.GetExport)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toPrivacyExport(res.GetExport()))
}

// downloadPrivacyExport serves GET /v1/privacy/exports/{id}/download: the
// ZIP archive, to the same caller rights that see the export.
func (a *API) downloadPrivacyExport(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.DownloadExportRequest{ExportId: id}, a.privacy.DownloadExport)
	if !ok {
		return
	}
	content := res.GetContent()
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": res.GetFileName()}))
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	writeBody(w, content)
}
