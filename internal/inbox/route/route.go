// Package route posts parsed inbound mail to the webhook of an inbound
// route (docs/INBOX.md §5), signed exactly like Concord's other webhooks
// (pkg/webhook.Sign: X-Concord-Signature and X-Concord-Event-Id).
//
// The URL is customer input, so the client is SSRF-safe
// (docs/THREAT_MODEL.md T12): https only, every dialed address checked by
// internal/platform/netguard (defeating DNS rebinding), no redirects, no
// proxy, bounded time and a bounded read of the answer. URLs, secrets and
// payloads are never logged or put in errors.
package route

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/meghrazchi/concord/internal/platform/netguard"
	"github.com/meghrazchi/concord/pkg/webhook"
)

// Defaults.
const (
	// DefaultTimeout bounds one delivery.
	DefaultTimeout = 10 * time.Second
	// maxResponseBytes bounds the answer body read (and discarded).
	maxResponseBytes = 64 << 10
	// UserAgent identifies the poster.
	UserAgent = "Concord-Inbound/1"
)

// Outcomes of a delivery (the concord_inbox_route_deliveries_total
// outcome label).
const (
	OutcomeDelivered = "delivered"
	OutcomeRejected  = "rejected" // the receiver answered 4xx or 5xx
	OutcomeBlocked   = "blocked"  // the URL is not allowed (scheme or address)
	OutcomeFailed    = "failed"   // transport failure or timeout
)

// Error is a failed delivery. It never contains the URL.
type Error struct {
	// Outcome is OutcomeRejected, OutcomeBlocked or OutcomeFailed.
	Outcome string
	// Status is the receiver's HTTP status for OutcomeRejected.
	Status int
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return "route: the receiver answered " + strconv.Itoa(e.Status)
	}
	return "route: delivery " + e.Outcome
}

// Config configures a Poster.
type Config struct {
	// Policy decides which addresses may be dialed; the zero value is the
	// production policy (public unicast only).
	Policy netguard.Policy
	// AllowHTTP also allows http:// URLs (development only).
	AllowHTTP bool
	// Timeout bounds one delivery (default DefaultTimeout).
	Timeout time.Duration
	// Now is the clock of the signature timestamp (default time.Now).
	Now func() time.Time
}

// Poster delivers signed payloads. It is safe for concurrent use.
type Poster struct {
	client    *http.Client
	allowHTTP bool
	now       func() time.Time
}

// New returns a Poster.
func New(cfg Config) *Poster {
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second, Control: cfg.Policy.Control}
	tr := &http.Transport{
		Proxy: nil, DialContext: dialer.DialContext, TLSHandshakeTimeout: 5 * time.Second,
		ResponseHeaderTimeout: cfg.Timeout, MaxIdleConns: 50, IdleConnTimeout: 90 * time.Second,
		MaxResponseHeaderBytes: 64 << 10, ForceAttemptHTTP2: true,
	}
	return &Poster{
		client: &http.Client{
			Transport: tr, Timeout: cfg.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		allowHTTP: cfg.AllowHTTP, now: cfg.Now,
	}
}

// Post sends body to rawURL signed with secret. A 2xx answer is success; a
// redirect, any other status, a blocked address or a transport failure is
// an *Error.
func (p *Poster) Post(ctx context.Context, rawURL string, secret []byte, eventID string, body []byte) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && (u.Scheme != "http" || !p.allowHTTP)) {
		return &Error{Outcome: OutcomeBlocked}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return &Error{Outcome: OutcomeBlocked}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set(webhook.EventIDHeader, eventID)
	req.Header.Set(webhook.SignatureHeader, webhook.Sign(secret, body, p.now()))
	resp, err := p.client.Do(req)
	if err != nil {
		if errors.Is(err, netguard.ErrBlocked) {
			return &Error{Outcome: OutcomeBlocked}
		}
		return &Error{Outcome: OutcomeFailed}
	}
	defer func() { _ = resp.Body.Close() }() //nolint:gosec // close error is not actionable
	// Drained only so the connection can be reused; a read error changes
	// nothing about the outcome.
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes)); err != nil {
		resp.Close = true
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &Error{Outcome: OutcomeRejected, Status: resp.StatusCode}
	}
	return nil
}

// OutcomeOf returns the outcome label of a Post result.
func OutcomeOf(err error) string {
	if err == nil {
		return OutcomeDelivered
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Outcome
	}
	return OutcomeFailed
}
