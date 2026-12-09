package httpapi

import (
	"net/http"
	"strings"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

type suppressionJSON struct {
	ID        string  `json:"id"`
	Email     string  `json:"email"`
	Stream    string  `json:"stream"`
	Reason    string  `json:"reason"`
	CreatedAt *string `json:"created_at"`
}

func toSuppression(s *corev1.Suppression) suppressionJSON {
	return suppressionJSON{
		ID: s.GetId(), Email: s.GetEmail(), Stream: streamName(s.GetStream()),
		Reason: enumName(s.GetReason().String(), "SUPPRESSION_REASON_"), CreatedAt: rfc3339(s.GetCreateTime()),
	}
}

func parseSuppressionReason(s string) (corev1.SuppressionReason, bool) {
	if s == "" {
		return corev1.SuppressionReason_SUPPRESSION_REASON_MANUAL, true
	}
	v, ok := corev1.SuppressionReason_value["SUPPRESSION_REASON_"+strings.ToUpper(s)]
	if !ok || v == 0 {
		return 0, false
	}
	return corev1.SuppressionReason(v), true
}

// streamQuery parses the optional ?stream= parameter.
func streamQuery(w http.ResponseWriter, r *http.Request) (corev1.Stream, bool) {
	st, ok := parseStream(r.URL.Query().Get("stream"))
	if !ok {
		invalid(w, r, "stream", "stream must be transactional or marketing.")
	}
	return st, ok
}

// listSuppressions lists suppressions. The core lists by reason only, so
// ?email is answered with a point lookup and ?stream filters the returned
// page; ?reason is an extension that is passed through to the core.
func (a *API) listSuppressions(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	stream, ok := streamQuery(w, r)
	if !ok {
		return
	}
	query := r.URL.Query()
	if email := query.Get("email"); email != "" {
		if !validEmailParam(email) {
			invalid(w, r, "email", "email is not a valid address.")
			return
		}
		res, ok := call(a, w, r, &corev1.CheckSuppressionRequest{Email: email, Stream: stream}, a.suppress.CheckSuppression)
		if !ok {
			return
		}
		data := []suppressionJSON{}
		if res.GetSuppressed() && res.GetSuppression() != nil {
			data = append(data, toSuppression(res.GetSuppression()))
		}
		writeJSON(w, r, http.StatusOK, newPage(data, ""))
		return
	}
	var why corev1.SuppressionReason
	if v := query.Get("reason"); v != "" {
		if why, ok = parseSuppressionReason(v); !ok {
			invalid(w, r, "reason", "reason is not a known suppression reason.")
			return
		}
	}
	res, ok := call(a, w, r, &corev1.ListSuppressionsRequest{
		Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}, Reason: why,
	}, a.suppress.ListSuppressions)
	if !ok {
		return
	}
	data := make([]suppressionJSON, 0, len(res.GetSuppressions()))
	for _, s := range res.GetSuppressions() {
		if stream != corev1.Stream_STREAM_UNSPECIFIED && s.GetStream() != stream {
			continue
		}
		data = append(data, toSuppression(s))
	}
	writeJSON(w, r, http.StatusOK, newPage(data, res.GetPage().GetNextPageToken()))
}

type addSuppressionRequest struct {
	Email  string `json:"email"`
	Stream string `json:"stream"`
	Reason string `json:"reason"`
}

func (a *API) addSuppression(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in addSuppressionRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if !validEmailParam(in.Email) {
		invalid(w, r, "email", "email is not a valid address.")
		return
	}
	stream, ok := parseStream(in.Stream)
	if !ok {
		invalid(w, r, "stream", "stream must be transactional or marketing.")
		return
	}
	why, ok := parseSuppressionReason(in.Reason)
	if !ok {
		invalid(w, r, "reason", "reason is not a known suppression reason.")
		return
	}
	res, ok := call(a, w, r, &corev1.AddSuppressionRequest{
		Email: in.Email, Stream: stream, Reason: why, IdempotencyKey: key,
	}, a.suppress.AddSuppression)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, toSuppression(res.GetSuppression()))
}

func (a *API) removeSuppression(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	email := r.PathValue("email")
	if !validEmailParam(email) {
		invalid(w, r, "email", "email is not a valid address.")
		return
	}
	stream, ok := streamQuery(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.RemoveSuppressionRequest{Email: email, Stream: stream, IdempotencyKey: key}, a.suppress.RemoveSuppression); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) checkSuppression(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	email := r.URL.Query().Get("email")
	if !validEmailParam(email) {
		invalid(w, r, "email", "email is required and must be a valid address.")
		return
	}
	stream, ok := streamQuery(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.CheckSuppressionRequest{Email: email, Stream: stream}, a.suppress.CheckSuppression)
	if !ok {
		return
	}
	out := struct {
		Suppressed bool    `json:"suppressed"`
		Reason     *string `json:"reason"`
		Since      *string `json:"since"`
	}{Suppressed: res.GetSuppressed()}
	if s := res.GetSuppression(); res.GetSuppressed() && s != nil {
		out.Reason = nonEmpty(enumName(s.GetReason().String(), "SUPPRESSION_REASON_"))
		out.Since = rfc3339(s.GetCreateTime())
	}
	writeJSON(w, r, http.StatusOK, out)
}
