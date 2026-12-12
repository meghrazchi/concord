package app

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/tracking"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// trackingEnabled reports whether click and open tracking is configured
// (both the keyring and the tracking host are set).
func (c *Config) trackingEnabled() bool {
	return strings.TrimSpace(c.TrackingSecrets) != "" && strings.TrimSpace(c.DNSTrackingHost) != ""
}

// validateTracking checks the tracking variables: the keyring and the host
// come together, and the keyring parses.
func (c *Config) validateTracking() []error {
	secrets, host := strings.TrimSpace(c.TrackingSecrets), strings.TrimSpace(c.DNSTrackingHost)
	var errs []error
	switch {
	case secrets == "" && host == "":
	case secrets == "":
		errs = append(errs, config.Invalid("TRACKING_SECRETS", "is required with CONCORD_DNS_TRACKING_HOST"))
	case host == "":
		errs = append(errs, config.Invalid("DNS_TRACKING_HOST", "is required with CONCORD_TRACKING_SECRETS"))
	default:
		if _, err := tracking.ParseSecrets(secrets); err != nil {
			errs = append(errs, config.Invalid("TRACKING_SECRETS", "must be comma-separated secrets of at least 32 bytes each"))
		}
		if name, err := domain.NormalizeName(strings.TrimSuffix(host, ".")); err != nil || !strings.Contains(name, ".") {
			errs = append(errs, config.Invalid("DNS_TRACKING_HOST", "must be a host name such as track.example.com"))
		}
	}
	if c.TrackingTokenTTL < 0 {
		errs = append(errs, config.Invalid("TRACKING_TOKEN_TTL", "must not be negative (0 uses the default, 8760h)"))
	}
	return errs
}

// buildTracking builds the rewriter the delivery path uses and the use case
// behind the edge's /c and /o routes. Both are nil unless
// CONCORD_TRACKING_SECRETS and CONCORD_DNS_TRACKING_HOST are set. The
// platform's unsubscribe URLs are never rewritten.
func buildTracking(cfg Config, drivers Drivers, ids ports.IDGenerator, clk clock.Clock, log *slog.Logger,
) (*tracking.Rewriter, *tracking.Service, error) {
	if !cfg.trackingEnabled() {
		return nil, nil, nil
	}
	codec, err := tracking.ParseSecrets(cfg.TrackingSecrets)
	if err != nil {
		return nil, nil, fmt.Errorf("CONCORD_TRACKING_SECRETS: %w", err)
	}
	var never []string
	if cfg.unsubscribeEnabled() {
		never = append(never, strings.TrimSuffix(strings.TrimSpace(cfg.UnsubscribeBaseURL), "/")+unsubscribe.PathPrefix)
	}
	rewriter, err := tracking.NewRewriter(tracking.RewriterDeps{
		Codec: codec, Now: clk.Now, TokenTTL: cfg.TrackingTokenTTL, NeverRewrite: never, Meter: drivers.Meter,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("app: tracking: %w", err)
	}
	svc, err := tracking.NewService(tracking.ServiceDeps{
		Tx: drivers.Tx, Codec: codec, IDs: ids, Clock: clk, Logger: log, Meter: drivers.Meter,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("app: tracking: %w", err)
	}
	return rewriter, svc, nil
}
