// Package webhookhttp is the production ports.WebhookPoster: it posts signed
// webhook deliveries over HTTPS to customer endpoints, with the SSRF
// defenses of docs/THREAT_MODEL.md T12:
//
//   - every connection is checked on the IP actually dialed (net.Dialer
//     Control with a netguard.Policy), so a host that resolved to a public
//     address at creation cannot later rebind to an internal one;
//   - redirects are never followed (a 3xx is a failed delivery);
//   - no proxy from the environment is used, and the response body is read
//     only up to a small limit;
//   - plain http is refused unless the policy allows private addresses
//     (development).
//
// Errors never include the URL, the host or the dialed address (the URL may
// carry tokens chosen by the customer): transport failures are reduced to a
// fixed category (dns, connect, tls, timeout, blocked).
package webhookhttp

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/netguard"
)

// maxResponseBytes bounds how much of a response body is read (and
// discarded) so connections can be reused without trusting the receiver.
const maxResponseBytes = 64 << 10

// Config configures a Poster.
type Config struct {
	// Policy decides which addresses may be dialed.
	Policy netguard.Policy
	// AllowHTTP accepts http:// URLs (development only).
	AllowHTTP bool
	// DialTimeout bounds one TCP connect (default 5s).
	DialTimeout time.Duration
	// RootCAs replaces the system roots (tests).
	RootCAs *x509.CertPool
}

// Poster implements ports.WebhookPoster. It is safe for concurrent use.
type Poster struct {
	client    *http.Client
	allowHTTP bool
}

var _ ports.WebhookPoster = (*Poster)(nil)

// New returns a Poster.
func New(cfg Config) *Poster {
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 5 * time.Second
	}
	dialer := &net.Dialer{Timeout: cfg.DialTimeout, Control: cfg.Policy.Control}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: cfg.RootCAs},
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           100,
		MaxIdleConnsPerHost:    4,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    cfg.DialTimeout,
		ResponseHeaderTimeout:  30 * time.Second,
		MaxResponseHeaderBytes: 16 << 10,
	}
	return &Poster{
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		allowHTTP: cfg.AllowHTTP,
	}
}

func unavailable(why string, err error) error {
	if err == nil {
		return fmt.Errorf("webhookhttp: %s: %w", why, model.ErrUnavailable)
	}
	return fmt.Errorf("webhookhttp: %s: %w: %w", why, model.ErrUnavailable, err)
}

// Post implements ports.WebhookPoster. The caller's context bounds the whole
// request.
func (p *Poster) Post(ctx context.Context, req ports.WebhookRequest) (ports.WebhookResponse, error) {
	u, err := url.Parse(req.URL)
	if err != nil || !p.schemeAllowed(u.Scheme) || u.Host == "" || u.User != nil {
		return ports.WebhookResponse{}, unavailable("the endpoint URL is not allowed", nil)
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(req.Body))
	if err != nil {
		return ports.WebhookResponse{}, unavailable("building the request", nil)
	}
	for k, v := range req.Headers {
		hr.Header.Set(k, v)
	}
	resp, err := p.client.Do(hr)
	if err != nil {
		return ports.WebhookResponse{}, transportError(err)
	}
	defer func() { _ = resp.Body.Close() }()                                //nolint:gosec // close error is not actionable
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes)) //nolint:errcheck,gosec // the status is all that matters
	return ports.WebhookResponse{StatusCode: resp.StatusCode}, nil
}

func (p *Poster) schemeAllowed(scheme string) bool {
	return scheme == "https" || (scheme == "http" && p.allowHTTP)
}

// transportError reduces a client error to a fixed category. The errors of
// net/http, net and crypto/tls name the host, the dialed address or the
// certificate's names, and the dispatcher logs this error, so only the
// category and detail-free sentinels (ErrUnavailable, netguard.ErrBlocked,
// the context errors) are kept.
func transportError(err error) error {
	switch {
	case errors.Is(err, netguard.ErrBlocked):
		return unavailable("blocked address", netguard.ErrBlocked)
	case errors.Is(err, context.DeadlineExceeded):
		return unavailable("timeout", context.DeadlineExceeded)
	case errors.Is(err, context.Canceled):
		return unavailable("canceled", context.Canceled)
	}
	var (
		dnsErr *net.DNSError
		netErr net.Error
		opErr  *net.OpError
	)
	switch {
	case errors.As(err, &dnsErr):
		return unavailable("dns lookup failed", nil)
	case isTLSFailure(err):
		return unavailable("tls handshake failed", nil)
	case errors.As(err, &netErr) && netErr.Timeout():
		return unavailable("timeout", nil)
	case errors.As(err, &opErr) && opErr.Op == "dial":
		return unavailable("connect failed", nil)
	default:
		return unavailable("request failed", nil)
	}
}

// isTLSFailure reports whether err is a failed TLS handshake or
// certificate verification.
func isTLSFailure(err error) bool {
	var (
		verifyErr  *tls.CertificateVerificationError
		alertErr   tls.AlertError
		hostErr    x509.HostnameError
		authErr    x509.UnknownAuthorityError
		invalidErr x509.CertificateInvalidError
		recordErr  tls.RecordHeaderError
	)
	return errors.As(err, &verifyErr) || errors.As(err, &alertErr) || errors.As(err, &hostErr) ||
		errors.As(err, &authErr) || errors.As(err, &invalidErr) || errors.As(err, &recordErr)
}
