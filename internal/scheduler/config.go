// Package scheduler is concord-scheduler (ARCHITECTURE.md section 4.5): an
// adapter without database access that asks the Mail Core for due schedules,
// runs each under the fencing epoch the claim returned, and keeps the lease
// alive while it runs. The core owns every schedule, decides what a run
// sends (through the normal send path and every policy gate), and rejects a
// stale epoch, so replicas of this service need no coordination: two of
// them claiming at once never receive the same schedule, and one that
// stalled past its lease changes nothing when it wakes up.
package scheduler

import (
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/meghrazchi/concord/internal/platform/config"
)

// ServiceName is the default CONCORD_SERVICE_NAME of the binary.
const ServiceName = "concord-scheduler"

// minTokenBytes matches the core's minimum service token length.
const minTokenBytes = 32

// maxClaimBatch is the most schedules the core leases in one claim.
const maxClaimBatch = 200

// Config is concord-scheduler's configuration. Variables carry the CONCORD_
// prefix.
type Config struct {
	config.Base

	// CoreURL is the Mail Core base URL (CONCORD_CORE_URL).
	CoreURL string `env:"CORE_URL"`
	// SchedulerToken is the service token presented to SchedulerService
	// (CONCORD_SCHEDULER_TOKEN, the same value the core is configured with).
	// Never logged.
	SchedulerToken string `env:"SCHEDULER_TOKEN"`

	// PollInterval is the time between two claims
	// (CONCORD_SCHEDULER_POLL_INTERVAL).
	PollInterval time.Duration `env:"SCHEDULER_POLL_INTERVAL" envDefault:"5s"`
	// PollJitter spreads the polls of replicas: each wait is the interval
	// plus or minus this fraction of it (CONCORD_SCHEDULER_POLL_JITTER, 0 to
	// 0.9).
	PollJitter float64 `env:"SCHEDULER_POLL_JITTER" envDefault:"0.2"`
	// ClaimBatch is how many schedules one claim asks for
	// (CONCORD_SCHEDULER_CLAIM_BATCH).
	ClaimBatch int `env:"SCHEDULER_CLAIM_BATCH" envDefault:"20"`
	// Concurrency bounds the runs in flight in this replica
	// (CONCORD_SCHEDULER_CONCURRENCY). A claim never asks for more than the
	// free slots.
	Concurrency int `env:"SCHEDULER_CONCURRENCY" envDefault:"8"`
	// RunTimeout bounds one ExecuteScheduleRun call
	// (CONCORD_SCHEDULER_RUN_TIMEOUT). It must exceed the core's lease so a
	// run the core is still finishing is not abandoned by its caller.
	RunTimeout time.Duration `env:"SCHEDULER_RUN_TIMEOUT" envDefault:"5m"`
	// RenewInterval is how often the lease of a running schedule is
	// extended (CONCORD_SCHEDULER_RENEW_INTERVAL); it must be well below the
	// core's lease (two minutes).
	RenewInterval time.Duration `env:"SCHEDULER_RENEW_INTERVAL" envDefault:"30s"`
	// CallTimeout bounds one claim or renew call
	// (CONCORD_SCHEDULER_CALL_TIMEOUT).
	CallTimeout time.Duration `env:"SCHEDULER_CALL_TIMEOUT" envDefault:"15s"`
	// ShutdownGrace is how long a stopping replica waits for its runs
	// (CONCORD_SCHEDULER_SHUTDOWN_GRACE); a run cut short is claimed again
	// by another replica once its lease ends.
	ShutdownGrace time.Duration `env:"SCHEDULER_SHUTDOWN_GRACE" envDefault:"25s"`
}

// Validate checks the scheduler variables (config.Load validates the
// embedded Base separately). Messages never echo the token or the URL.
func (c *Config) Validate() error {
	var errs []error
	if u, err := url.Parse(c.CoreURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, config.Invalid("CORE_URL", "must be an http(s) URL, for example http://core:8080"))
	}
	if len(c.SchedulerToken) < minTokenBytes {
		errs = append(errs, config.Invalid("SCHEDULER_TOKEN", "must be at least 32 bytes"))
	}
	if c.PollJitter < 0 || c.PollJitter > 0.9 {
		errs = append(errs, config.Invalid("SCHEDULER_POLL_JITTER", "must be between 0 and 0.9"))
	}
	if c.ClaimBatch < 1 || c.ClaimBatch > maxClaimBatch {
		errs = append(errs, config.Invalid("SCHEDULER_CLAIM_BATCH", fmt.Sprintf("must be between 1 and %d", maxClaimBatch)))
	}
	if c.Concurrency < 1 || c.Concurrency > 1000 {
		errs = append(errs, config.Invalid("SCHEDULER_CONCURRENCY", "must be between 1 and 1000"))
	}
	for _, setting := range []struct {
		key      string
		value    time.Duration
		min, max time.Duration
	}{
		{"SCHEDULER_POLL_INTERVAL", c.PollInterval, 100 * time.Millisecond, time.Minute},
		{"SCHEDULER_RUN_TIMEOUT", c.RunTimeout, 3 * time.Minute, time.Hour},
		{"SCHEDULER_RENEW_INTERVAL", c.RenewInterval, time.Second, time.Minute},
		{"SCHEDULER_CALL_TIMEOUT", c.CallTimeout, time.Second, time.Minute},
		{"SCHEDULER_SHUTDOWN_GRACE", c.ShutdownGrace, time.Second, 10 * time.Minute},
	} {
		if setting.value < setting.min || setting.value > setting.max {
			errs = append(errs, config.Invalid(setting.key, fmt.Sprintf("must be between %s and %s", setting.min, setting.max)))
		}
	}
	return errors.Join(errs...)
}
