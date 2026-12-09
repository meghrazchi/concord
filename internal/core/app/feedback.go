package app

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/feedback"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/reputation"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/dnsbl"
)

// FeedbackEnv holds the deliverability feedback settings
// (docs/DELIVERABILITY.md §7): report ingestion, its retention and the
// DNS blocklist watchdog.
type FeedbackEnv struct {
	// ReportTokenSecrets are the HMAC secrets of the per-domain report
	// address tokens (CONCORD_REPORT_TOKEN_SECRETS, comma-separated, at
	// least 32 bytes each; the first derives, all verify). Set, the DNS
	// plan gives every domain its own rua addresses
	// (dmarc+<token>@..., tlsrpt+<token>@...) and reports can be ingested;
	// empty keeps the shared addresses and ingests nothing.
	ReportTokenSecrets string `env:"REPORT_TOKEN_SECRETS"`
	// ReportsToken is the service token the report mailbox and concordctl
	// deliverability import-report present to FeedbackIngestService
	// (CONCORD_REPORTS_TOKEN, at least 32 bytes, different from every other
	// service token). Requires CONCORD_REPORT_TOKEN_SECRETS.
	ReportsToken string `env:"REPORTS_TOKEN"`
	// DNSTLSRPTRUA is the TLS-RPT report address of the DNS plan
	// (CONCORD_DNS_TLSRPT_RUA, default mailto:tlsrpt@concord.example).
	DNSTLSRPTRUA string `env:"DNS_TLSRPT_RUA"`
	// FeedbackDailyQuota bounds the reports stored per domain and 24 hours
	// (CONCORD_FEEDBACK_DAILY_QUOTA, default 200).
	FeedbackDailyQuota int `env:"FEEDBACK_DAILY_QUOTA"`
	// FeedbackPurge runs the 13-month report retention purge in this
	// process (CONCORD_FEEDBACK_PURGE, default true).
	FeedbackPurge bool `env:"FEEDBACK_PURGE" envDefault:"true"`
	// DNSBLZones are the DNS blocklists the watchdog checks every egress IP
	// against (CONCORD_DNSBL_ZONES, comma-separated: spamhaus, barracuda,
	// spamcop or zone names); empty disables the watchdog.
	DNSBLZones string `env:"DNSBL_ZONES"`
	// SpamhausDQSKey is the Spamhaus Data Query Service key
	// (CONCORD_SPAMHAUS_DQS_KEY); without it "spamhaus" queries the public
	// mirror, which refuses queries from public and cloud resolvers.
	SpamhausDQSKey string `env:"SPAMHAUS_DQS_KEY"`
	// DNSBLInterval is the time between two checks (CONCORD_DNSBL_INTERVAL,
	// default 15m, at least 1m).
	DNSBLInterval time.Duration `env:"DNSBL_INTERVAL"`
}

// validateFeedback checks the feedback variables.
func (c *Config) validateFeedback() []error {
	feedbackEnv := c.FeedbackEnv
	var errs []error
	if strings.TrimSpace(feedbackEnv.ReportTokenSecrets) != "" {
		if _, err := feedback.ParseSecrets(feedbackEnv.ReportTokenSecrets); err != nil {
			errs = append(errs, config.Invalid("REPORT_TOKEN_SECRETS", "must be comma-separated secrets of at least 32 bytes each"))
		}
	}
	if feedbackEnv.ReportsToken != "" {
		switch {
		case len(feedbackEnv.ReportsToken) < rpc.MinServiceTokenBytes:
			errs = append(errs, config.Invalid("REPORTS_TOKEN", "must be at least 32 bytes"))
		case feedbackEnv.ReportsToken == c.WorkerToken || feedbackEnv.ReportsToken == c.ConsoleToken || feedbackEnv.ReportsToken == c.EdgeToken:
			errs = append(errs, config.Invalid("REPORTS_TOKEN",
				"must differ from CONCORD_WORKER_TOKEN, CONCORD_CONSOLE_TOKEN and CONCORD_EDGE_TOKEN"))
		case strings.TrimSpace(feedbackEnv.ReportTokenSecrets) == "":
			errs = append(errs, config.Invalid("REPORTS_TOKEN", "requires CONCORD_REPORT_TOKEN_SECRETS"))
		}
	}
	if feedbackEnv.FeedbackDailyQuota < 0 {
		errs = append(errs, config.Invalid("FEEDBACK_DAILY_QUOTA", "must not be negative (0 uses the default, 200)"))
	}
	if strings.TrimSpace(feedbackEnv.DNSBLZones) != "" {
		if _, err := dnsbl.ParseZones(feedbackEnv.DNSBLZones, feedbackEnv.SpamhausDQSKey); err != nil {
			errs = append(errs, config.Invalid("DNSBL_ZONES", "must be spamhaus, barracuda, spamcop or zone names (and CONCORD_SPAMHAUS_DQS_KEY one DNS label)"))
		}
	}
	if feedbackEnv.DNSBLInterval != 0 && feedbackEnv.DNSBLInterval < time.Minute {
		errs = append(errs, config.Invalid("DNSBL_INTERVAL", "must be at least 1m (0 uses the default, 15m)"))
	}
	return errs
}

// reportTokens parses CONCORD_REPORT_TOKEN_SECRETS; nil when unset.
func (c *Config) reportTokens() (*feedback.Tokens, error) {
	if strings.TrimSpace(c.ReportTokenSecrets) == "" {
		return nil, nil //nolint:nilnil // feature off: no codec and no error
	}
	t, err := feedback.ParseSecrets(c.ReportTokenSecrets)
	if err != nil {
		return nil, fmt.Errorf("CONCORD_REPORT_TOKEN_SECRETS: %w", err)
	}
	return t, nil
}

// egressAddrs returns the platform's egress IPs as the warmup last read
// them.
func egressAddrs(w *reputation.Warmup) func() []netip.Addr {
	return func() []netip.Addr {
		ips := w.IPs()
		out := make([]netip.Addr, len(ips))
		for i := range ips {
			out[i] = ips[i].IP
		}
		return out
	}
}

// addFeedback wires the feedback service: the tenant summaries (always;
// a domain without reports has empty summaries), the ingestion RPC (with
// CONCORD_REPORT_TOKEN_SECRETS and CONCORD_REPORTS_TOKEN), the retention
// purge (CONCORD_FEEDBACK_PURGE) and the DNS blocklist watchdog
// (CONCORD_DNSBL_ZONES).
func (c *Core) addFeedback(cfg Config, drivers Drivers, services *rpc.Services, tokens *feedback.Tokens, ids ports.IDGenerator,
	clk clock.Clock, log *slog.Logger,
) error {
	if tokens != nil && cfg.ReportsToken != "" {
		auth, err := rpc.NewServiceToken(rpc.ReportsService, cfg.ReportsToken)
		if err != nil {
			return fmt.Errorf("CONCORD_REPORTS_TOKEN: %w", err)
		}
		services.ReportsAuthenticator = auth
	}
	svc, err := feedback.New(feedback.Deps{
		Tx: drivers.Tx, Domains: drivers.Stores.Domains, Tokens: tokens, IDs: ids, Clock: clk, Signals: c.Reputation,
		PlatformIPs: egressAddrs(c.Warmup), Logger: log, Meter: drivers.Meter,
	}, feedback.Config{DailyQuota: cfg.FeedbackDailyQuota})
	if err != nil {
		return fmt.Errorf("app: feedback: %w", err)
	}
	c.Feedback = svc
	h := rpc.NewFeedbackHandler(svc, log)
	services.Feedback = h
	if services.ReportsAuthenticator != nil {
		services.FeedbackIngest = h
	}
	if cfg.FeedbackPurge {
		if c.FeedbackPurger, err = feedback.NewPurger(drivers.Stores.Feedback, clk, log, 0, 0); err != nil {
			return fmt.Errorf("app: feedback purge: %w", err)
		}
	}
	return c.addWatchdog(cfg, drivers, clk, log)
}

// blocklists adapts a dnsbl.Checker to ports.BlocklistChecker.
type blocklists struct{ c *dnsbl.Checker }

func (b blocklists) CheckBlocklists(ctx context.Context, ips []netip.Addr) []ports.BlocklistResult {
	res := b.c.CheckAll(ctx, ips)
	out := make([]ports.BlocklistResult, len(res))
	for i, r := range res {
		out[i] = ports.BlocklistResult{
			IP: r.IP, List: r.Zone, Listed: r.Status == dnsbl.StatusListed, Failed: r.Status == dnsbl.StatusError,
			Detail: r.Detail,
		}
	}
	return out
}

// addWatchdog wires the DNS blocklist watchdog when CONCORD_DNSBL_ZONES is
// set. It resolves through the system resolver (in the cluster: the
// node-local resolver, which Spamhaus accepts with a DQS key).
func (c *Core) addWatchdog(cfg Config, drivers Drivers, clk clock.Clock, log *slog.Logger) error {
	if strings.TrimSpace(cfg.DNSBLZones) == "" {
		return nil
	}
	zones, err := dnsbl.ParseZones(cfg.DNSBLZones, cfg.SpamhausDQSKey)
	if err != nil {
		return fmt.Errorf("CONCORD_DNSBL_ZONES: %w", err)
	}
	checker, err := dnsbl.NewChecker(net.DefaultResolver, zones)
	if err != nil {
		return fmt.Errorf("app: dnsbl: %w", err)
	}
	c.Watchdog, err = reputation.NewWatchdog(drivers.Egress, c.Warmup, blocklists{checker}, clk, log, drivers.Meter, cfg.DNSBLInterval)
	if err != nil {
		return fmt.Errorf("app: dnsbl watchdog: %w", err)
	}
	return nil
}
