package httpapi

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// Billing webhook limits.
const (
	// billingWebhookPath is where the billing provider posts its events.
	billingWebhookPath = "/webhooks/stripe"
	// MaxBillingWebhookBytes caps a billing webhook body. Provider events
	// are a few KiB; the cap is far above that and far below anything that
	// costs memory.
	MaxBillingWebhookBytes = 256 << 10
	// maxBillingSignatureBytes caps the signature header (the core parses at
	// most 2048 bytes of it).
	maxBillingSignatureBytes = 2048
	// billingSignatureHeader is the header the provider signs in.
	billingSignatureHeader = "Stripe-Signature"
)

// DefaultBillingWebhookRateLimit is the per-client-address limit of the
// billing webhook: the provider delivers from a few addresses and retries
// bursts after an outage, far above the one-click limit. A request that is
// not signed costs one HMAC and is refused before it reaches the store.
var DefaultBillingWebhookRateLimit = RateLimit{Rate: 50, Burst: 200}

// edgeBodyLimit caps a request body at MaxEdgeBodyBytes, or at
// MaxBillingWebhookBytes for the billing webhook.
func edgeBodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			limit := int64(MaxEdgeBodyBytes)
			if r.URL.Path == billingWebhookPath {
				limit = MaxBillingWebhookBytes
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

// billingWebhook serves POST /webhooks/stripe on the unsubscribe host: it
// hands the raw body and the signature header to the core, which verifies,
// de-duplicates and applies the event. The edge decides nothing: a 2xx means
// the core has the event (applied or already seen), 400 that the signature
// did not verify (the provider does not retry a 400 forever and an attacker
// learns nothing), and 503 that the core could not take it, so the provider
// retries.
func (e *Edge) billingWebhook(w http.ResponseWriter, r *http.Request) {
	signature := r.Header.Get(billingSignatureHeader)
	if signature == "" || len(signature) > maxBillingSignatureBytes {
		edgeText(w, http.StatusBadRequest, "Missing or malformed signature.\n")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			edgeText(w, http.StatusRequestEntityTooLarge, "Request body too large.\n")
			return
		}
		edgeText(w, http.StatusBadRequest, "Unreadable request body.\n")
		return
	}
	res, err := edgeCall(e, r, &corev1.HandleBillingWebhookRequest{Body: body, Signature: signature}, e.core.HandleBillingWebhook)
	if err != nil {
		e.billingWebhookFailure(w, r, err)
		return
	}
	e.log.InfoContext(r.Context(), "billing webhook handled", "event_type", res.GetEventType(), "outcome", res.GetOutcome(),
		"request_id", requestIDFrom(r.Context()))
	edgeText(w, http.StatusOK, "ok\n")
}

// billingWebhookFailure maps a failed core call: INVALID_ARGUMENT is a
// signature that does not verify (400), NOT_FOUND a deployment without
// webhooks (the uniform 404), anything else a core that is down (503).
func (e *Edge) billingWebhookFailure(w http.ResponseWriter, r *http.Request, err error) {
	if connect.CodeOf(err) == connect.CodeInvalidArgument {
		edgeText(w, http.StatusBadRequest, "Signature verification failed.\n")
		return
	}
	if connect.CodeOf(err) == connect.CodeNotFound {
		edgeNotFound(w)
		return
	}
	e.log.WarnContext(r.Context(), "billing webhook core call failed", "code", connect.CodeOf(err).String(),
		"request_id", requestIDFrom(r.Context()))
	w.Header().Set("Retry-After", strconv.Itoa(defaultRetryAfter503))
	edgeText(w, http.StatusServiceUnavailable, "Service temporarily unavailable; try again shortly.\n")
}
