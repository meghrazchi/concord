package worker

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/mailq"
)

// ServiceName is the default CONCORD_SERVICE_NAME of the binary.
const ServiceName = "concord-worker"

// minTokenBytes matches the core's minimum service token length.
const minTokenBytes = 32

// Config is concord-worker's configuration. Variables carry the CONCORD_
// prefix.
type Config struct {
	config.Base

	// CoreURL is the Mail Core base URL (CONCORD_CORE_URL).
	CoreURL string `env:"CORE_URL"`
	// WorkerToken is the service token presented to the core's
	// service-only RPCs, DeliveryService and (through the KumoMTA log hook)
	// DeliveryEventService (CONCORD_WORKER_TOKEN, the same value the core
	// is configured with).
	// Never logged.
	WorkerToken string `env:"WORKER_TOKEN"`
	// NATSURL lists the NATS servers (CONCORD_NATS_URL). Never logged.
	NATSURL string `env:"NATS_URL"`
	// NATSCredsFile is an optional NATS credentials file
	// (CONCORD_NATS_CREDS_FILE).
	NATSCredsFile string `env:"NATS_CREDS_FILE"`

	// Lanes selects the consumed streams (CONCORD_WORKER_LANES,
	// comma-separated "tx" and "mkt"), so transactional and marketing
	// workers can run as separate deployments.
	Lanes []string `env:"WORKER_LANES" envDefault:"tx,mkt" envSeparator:","`
	// TxConcurrency bounds the transactional deliveries in flight
	// (CONCORD_WORKER_TX_CONCURRENCY).
	TxConcurrency int `env:"WORKER_TX_CONCURRENCY" envDefault:"32"`
	// MktConcurrency bounds the marketing deliveries in flight
	// (CONCORD_WORKER_MKT_CONCURRENCY).
	MktConcurrency int `env:"WORKER_MKT_CONCURRENCY" envDefault:"16"`
	// OrgInFlight bounds one organization's deliveries in flight per lane
	// in this replica (CONCORD_WORKER_ORG_INFLIGHT).
	OrgInFlight int `env:"WORKER_ORG_INFLIGHT" envDefault:"4"`
	// OrgMaxAckPending bounds one organization's unacknowledged entries per
	// lane across every replica, including those waiting for a delayed
	// redelivery (CONCORD_WORKER_ORG_MAX_ACK_PENDING).
	OrgMaxAckPending int `env:"WORKER_ORG_MAX_ACK_PENDING" envDefault:"1000"`
	// MaxDeliver is the attempt from which the worker asks the core to
	// give up: attempt MaxDeliver and later ones are final, so the core
	// bounces what is still pending (CONCORD_WORKER_MAX_DELIVER).
	MaxDeliver int `env:"WORKER_MAX_DELIVER" envDefault:"8"`
	// FinalRetries is how many more times a final attempt is retried when
	// it ends without an outcome from the core (core unreachable, call
	// failed, worker interrupted or crashed). Only after attempt
	// MaxDeliver+FinalRetries is the entry dead-lettered
	// (CONCORD_WORKER_FINAL_RETRIES). The give-up is decided here, not by
	// the server's max deliveries, so an interrupted final attempt is
	// always redelivered.
	FinalRetries int `env:"WORKER_FINAL_RETRIES" envDefault:"24"`
	// CallTimeout bounds one DeliverMessage call
	// (CONCORD_WORKER_CALL_TIMEOUT, at most mailq.MaxDeliverCallTimeout,
	// which the core's DeliveryService is served for).
	CallTimeout time.Duration `env:"WORKER_CALL_TIMEOUT" envDefault:"60s"`
	// BackoffMin and BackoffMax bound the doubling redelivery delay
	// (CONCORD_WORKER_BACKOFF_MIN, _MAX).
	BackoffMin time.Duration `env:"WORKER_BACKOFF_MIN" envDefault:"30s"`
	// BackoffMax caps the redelivery delay.
	BackoffMax time.Duration `env:"WORKER_BACKOFF_MAX" envDefault:"1h"`
	// TxDiscoverInterval and MktDiscoverInterval are how often the stream
	// is scanned for organizations with waiting entries
	// (CONCORD_WORKER_TX_DISCOVER_INTERVAL, _MKT_DISCOVER_INTERVAL).
	// Transactional publishes also wake the lane at once.
	TxDiscoverInterval time.Duration `env:"WORKER_TX_DISCOVER_INTERVAL" envDefault:"1s"`
	// MktDiscoverInterval is the marketing scan period.
	MktDiscoverInterval time.Duration `env:"WORKER_MKT_DISCOVER_INTERVAL" envDefault:"1s"`
	// ConsumerInactiveThreshold removes an organization's consumer after
	// this long without pulls (CONCORD_WORKER_CONSUMER_INACTIVE_THRESHOLD).
	ConsumerInactiveThreshold time.Duration `env:"WORKER_CONSUMER_INACTIVE_THRESHOLD" envDefault:"1h"`
}

// AckWait is how long the server waits for an outcome before redelivering:
// the call timeout plus a margin for the ack itself.
func (c *Config) AckWait() time.Duration { return c.CallTimeout + 30*time.Second }

// lastAttempt is the attempt after which an entry is dead-lettered.
func (c *Config) lastAttempt() uint64 {
	return uint64(max(c.MaxDeliver, 1) + max(c.FinalRetries, 0))
}

// lanes returns the selected lanes, transactional first.
func (c *Config) lanes() []mailq.Lane {
	var out []mailq.Lane
	for _, l := range mailq.Lanes {
		if slices.Contains(c.Lanes, l.Short()) {
			out = append(out, l)
		}
	}
	return out
}

// conn is the NATS connection configuration.
func (c *Config) conn() mailq.ConnConfig {
	return mailq.ConnConfig{URL: c.NATSURL, CredsFile: c.NATSCredsFile, Name: c.ServiceName}
}

// Validate checks the worker variables (config.Load validates the embedded
// Base separately). Messages never echo the token or the URLs.
func (c *Config) Validate() error {
	var errs []error
	if u, err := url.Parse(c.CoreURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, config.Invalid("CORE_URL", "must be an http(s) URL, for example http://core:8080"))
	}
	if len(c.WorkerToken) < minTokenBytes {
		errs = append(errs, config.Invalid("WORKER_TOKEN", "must be at least 32 bytes"))
	}
	if err := c.conn().Validate(c.Env == config.EnvProd); err != nil {
		errs = append(errs, config.Invalid("NATS_URL", err.Error()))
	}
	for _, l := range c.Lanes {
		if l != "tx" && l != "mkt" {
			errs = append(errs, config.Invalid("WORKER_LANES", "must list tx and/or mkt"))
			break
		}
	}
	if len(c.lanes()) == 0 {
		errs = append(errs, config.Invalid("WORKER_LANES", "must select at least one lane"))
	}
	errs = append(errs, c.validateLimits()...)
	return errors.Join(errs...)
}

func (c *Config) validateLimits() []error {
	var errs []error
	for _, n := range []struct {
		key      string
		value, a int
		b        int
	}{
		{"WORKER_TX_CONCURRENCY", c.TxConcurrency, 1, 10000},
		{"WORKER_MKT_CONCURRENCY", c.MktConcurrency, 1, 10000},
		{"WORKER_ORG_INFLIGHT", c.OrgInFlight, 1, 10000},
		{"WORKER_ORG_MAX_ACK_PENDING", c.OrgMaxAckPending, 1, 1000000},
		{"WORKER_MAX_DELIVER", c.MaxDeliver, 1, 100},
		{"WORKER_FINAL_RETRIES", c.FinalRetries, 0, 1000},
	} {
		if n.value < n.a || n.value > n.b {
			errs = append(errs, config.Invalid(n.key, fmt.Sprintf("must be between %d and %d", n.a, n.b)))
		}
	}
	if c.OrgMaxAckPending < c.OrgInFlight {
		errs = append(errs, config.Invalid("WORKER_ORG_MAX_ACK_PENDING", "must be at least CONCORD_WORKER_ORG_INFLIGHT"))
	}
	for _, setting := range []struct {
		key      string
		value    time.Duration
		min, max time.Duration
	}{
		{"WORKER_CALL_TIMEOUT", c.CallTimeout, time.Second, mailq.MaxDeliverCallTimeout},
		{"WORKER_BACKOFF_MIN", c.BackoffMin, 10 * time.Millisecond, 24 * time.Hour},
		{"WORKER_BACKOFF_MAX", c.BackoffMax, 10 * time.Millisecond, 24 * time.Hour},
		{"WORKER_TX_DISCOVER_INTERVAL", c.TxDiscoverInterval, 10 * time.Millisecond, time.Minute},
		{"WORKER_MKT_DISCOVER_INTERVAL", c.MktDiscoverInterval, 10 * time.Millisecond, time.Minute},
		{"WORKER_CONSUMER_INACTIVE_THRESHOLD", c.ConsumerInactiveThreshold, time.Minute, 7 * 24 * time.Hour},
	} {
		if setting.value < setting.min || setting.value > setting.max {
			errs = append(errs, config.Invalid(setting.key, fmt.Sprintf("must be between %s and %s", setting.min, setting.max)))
		}
	}
	if c.BackoffMax < c.BackoffMin {
		errs = append(errs, config.Invalid("WORKER_BACKOFF_MAX", "must be at least CONCORD_WORKER_BACKOFF_MIN"))
	}
	return errs
}

// laneNames renders the selected lanes for logs.
func (c *Config) laneNames() string {
	names := make([]string, 0, 2)
	for _, l := range c.lanes() {
		names = append(names, l.Short())
	}
	return strings.Join(names, ",")
}
