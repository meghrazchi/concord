package httpapi

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// Tracking edge (docs/DELIVERABILITY.md, "Click and open tracking"): the
// links.<domain> hosts of customers that turned tracking on serve
// GET /c/{token} and GET /o/{token}. The edge validates nothing but the
// token's alphabet and size: the core opens the token, finds the message and
// its domain, checks that the request came to that domain's tracking host,
// and records the event.
const (
	trackingHostLabel = "links."
	clickPrefix       = "/c/"
	openPrefix        = "/o/"
	// MaxTrackingToken bounds a tracking token path segment (the core's
	// limit).
	MaxTrackingToken = 1024
	// maxUserAgent is how much of a User-Agent the edge sends to the core,
	// which classifies and drops it.
	maxUserAgent = 512
)

// transparentGIF is the 43-byte 1x1 transparent GIF of the open pixel.
var transparentGIF = []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\xff\xff\x00\x00\x00!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")

// trackingRequest is the request as the core's classification needs it.
func trackingRequest(r *http.Request, token string) *corev1.TrackingRequest {
	agent := r.UserAgent()
	if len(agent) > maxUserAgent {
		agent = agent[:maxUserAgent]
	}
	return &corev1.TrackingRequest{
		Token: token, Host: normalizeHost(r.Host), UserAgent: agent, DeclaredPrefetch: declaresPrefetch(r),
	}
}

// declaresPrefetch reports whether the request says it is a prefetch
// (Purpose: prefetch, Sec-Purpose: prefetch, X-Moz: prefetch, X-Purpose:
// preview).
func declaresPrefetch(r *http.Request) bool {
	for _, name := range []string{"Purpose", "Sec-Purpose", "X-Moz", "X-Purpose"} {
		v := strings.ToLower(r.Header.Get(name))
		if strings.Contains(v, "prefetch") || strings.Contains(v, "preview") {
			return true
		}
	}
	return false
}

// validTrackingToken accepts the base64url alphabet only, up to
// MaxTrackingToken bytes.
func validTrackingToken(tok string) bool {
	return len(tok) <= MaxTrackingToken && validTokenSyntax(tok, MaxTrackingToken)
}

// click serves GET /c/{token}: a 302 to the destination sealed in the token.
// A token that is not valid gets a plain 404 and never a redirect, so the
// endpoint cannot be turned into an open redirect; a HEAD (link checkers)
// is answered without recording anything or revealing the destination.
func (e *Edge) click(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	if !validTrackingToken(tok) {
		edgeNotFound(w)
		return
	}
	if r.Method == http.MethodHead {
		edgeText(w, http.StatusOK, "")
		return
	}
	res, err := edgeCall(e, r, &corev1.RecordClickRequest{Request: trackingRequest(r, tok)}, e.core.RecordClick)
	if err != nil {
		e.edgeFailure(w, r, err)
		return
	}
	destination := res.GetUrl()
	if !redirectable(destination) {
		e.log.WarnContext(r.Context(), "edge refused a destination the core returned", "request_id", requestIDFrom(r.Context()))
		edgeNotFound(w)
		return
	}
	h := w.Header()
	h.Set("Location", destination)
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", "0")
	w.WriteHeader(http.StatusFound)
}

// redirectable is the edge's own check of a destination before it becomes a
// Location header: an absolute http(s) URL with a host and no control
// character, even though the core only returns URLs it sealed itself.
func redirectable(destination string) bool {
	if destination == "" || len(destination) > MaxTrackingToken {
		return false
	}
	for i := range len(destination) {
		if c := destination[i]; c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	u, err := url.Parse(destination)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

// open serves GET /o/{token}: the 1x1 transparent GIF, whatever the token.
// A pixel that cannot be recorded (invalid token, core down) is still an
// image, so a mail client never shows a broken one; the open is just not
// counted.
func (e *Edge) open(w http.ResponseWriter, r *http.Request) {
	if tok := r.PathValue("token"); validTrackingToken(tok) && r.Method != http.MethodHead {
		if _, err := edgeCall(e, r, &corev1.RecordOpenRequest{Request: trackingRequest(r, tok)}, e.core.RecordOpen); err != nil {
			e.logOpenFailure(r, err)
		}
	}
	h := w.Header()
	h.Set("Content-Type", "image/gif")
	h.Set("Content-Length", strconv.Itoa(len(transparentGIF)))
	h.Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	h.Set("Pragma", "no-cache")
	h.Set("Expires", "0")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		writeBody(w, transparentGIF)
	}
}

// logOpenFailure logs why an open was not recorded: nothing for an invalid
// token (a forged or expired pixel is routine), a warning for a core
// failure.
func (e *Edge) logOpenFailure(r *http.Request, err error) {
	if connect.CodeOf(err) == connect.CodeNotFound {
		return
	}
	e.log.WarnContext(r.Context(), "edge could not record an open", "code", connect.CodeOf(err).String(),
		"request_id", requestIDFrom(r.Context()))
}
