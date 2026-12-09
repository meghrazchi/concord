package webhook

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/netguard"
)

// MaxURLLen bounds an endpoint URL in bytes.
const MaxURLLen = 2048

// URLPolicy decides which endpoint URLs are accepted.
type URLPolicy struct {
	// AllowInsecure accepts http:// URLs and loopback, private, CGNAT and
	// unique-local addresses (CONCORD_WEBHOOK_ALLOW_INSECURE, development
	// only; the composition root refuses it when CONCORD_ENV=prod).
	AllowInsecure bool
}

// Addresses returns the address policy the delivery driver must enforce on
// every connection (DNS rebinding defense).
func (p URLPolicy) Addresses() netguard.Policy { return netguard.Policy{AllowPrivate: p.AllowInsecure} }

func badURL(why string) error { return model.Invalid("url", why) }

// ParseURL checks the syntax of an endpoint URL without resolving it:
// absolute https (http only with AllowInsecure), a host, no user
// information, no fragment, at most MaxURLLen bytes. It returns the URL in
// canonical form and the host name or IP literal.
func (p URLPolicy) ParseURL(raw string) (canonical, host string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > MaxURLLen {
		return "", "", badURL(fmt.Sprintf("must be an absolute https URL of at most %d characters", MaxURLLen))
	}
	if strings.ContainsFunc(raw, func(r rune) bool { return r < 0x21 || r == 0x7f }) {
		return "", "", badURL("must not contain spaces or control characters")
	}
	parsed, err := url.Parse(raw)
	if err != nil || !parsed.IsAbs() || parsed.Opaque != "" {
		return "", "", badURL("must be an absolute https URL")
	}
	if err := p.checkParts(parsed, raw); err != nil {
		return "", "", err
	}
	host = parsed.Hostname()
	if _, err := netip.ParseAddr(host); err == nil {
		return parsed.String(), host, nil
	}
	if p.AllowInsecure && strings.EqualFold(host, "localhost") {
		return parsed.String(), "localhost", nil
	}
	name, err := model.NormalizeDomain(host)
	if err != nil {
		return "", "", badURL("must have a valid host name")
	}
	return parsed.String(), name, nil
}

// checkParts checks the scheme, user information, fragment, host presence
// and port of a parsed absolute URL.
func (p URLPolicy) checkParts(parsed *url.URL, raw string) error {
	switch {
	case parsed.Scheme == "https":
	case parsed.Scheme == "http" && p.AllowInsecure:
	default:
		return badURL("must use https")
	}
	if parsed.User != nil {
		return badURL("must not contain credentials; authenticate with the signature")
	}
	if parsed.Fragment != "" || strings.Contains(raw, "#") {
		return badURL("must not contain a fragment")
	}
	if parsed.Hostname() == "" {
		return badURL("must have a host")
	}
	if port := parsed.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return badURL("has an invalid port")
		}
	}
	return nil
}

// CheckHost resolves host (unless it is an IP literal) and refuses it when
// any address is outside the policy, so an endpoint can never point at
// internal services. The delivery driver checks the connected address again
// on every request.
func (p URLPolicy) CheckHost(ctx context.Context, r ports.HostResolver, host string) error {
	addrs := []netip.Addr{}
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = append(addrs, a)
	} else if p.AllowInsecure && host == "localhost" {
		// ParseURL admits localhost only under AllowInsecure; it is loopback
		// by definition (RFC 6761), whatever the resolver says.
		addrs = append(addrs, netip.IPv6Loopback(), netip.MustParseAddr("127.0.0.1"))
	} else {
		resolved, err := r.LookupIP(ctx, host)
		switch {
		case errors.Is(err, model.ErrNotFound):
			return badURL("the host does not resolve")
		case errors.Is(err, model.ErrInvalid):
			return badURL("must have a valid host name")
		case err != nil:
			return fmt.Errorf("webhook: resolving the endpoint host: %w", err)
		}
		addrs = resolved
	}
	if err := p.Addresses().CheckAll(addrs); err != nil {
		return badURL("must resolve to public addresses only; private, loopback, link-local and reserved ranges are refused")
	}
	return nil
}

// ParseEvents validates and de-duplicates event types, preserving order.
func ParseEvents(in []string) ([]model.WebhookEventType, error) {
	if len(in) == 0 {
		return nil, model.Invalid("events", "at least one event type is required")
	}
	out := make([]model.WebhookEventType, 0, len(in))
	for _, raw := range in {
		t := model.WebhookEventType(strings.TrimSpace(raw))
		if !t.Valid() {
			return nil, model.Invalid("events", "unknown event type; see docs/API.md §5 for the list")
		}
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out, nil
}
