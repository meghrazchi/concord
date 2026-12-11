package seedtest

import (
	"fmt"
	"time"
)

// SeedPlacement is where the message of one pool landed at one seed.
type SeedPlacement struct {
	// Seed is the seed's name, never its address.
	Seed string `json:"seed"`
	// Folder is "inbox", "spam", "missing" or "other:<name>".
	Folder string `json:"folder"`
	// LatencyMillis is the time from the end of the submission to the poll
	// that found the message (at most one poll interval too long); 0 for a
	// missing message.
	LatencyMillis int64 `json:"latency_ms"`
	// Auth is what the provider wrote in Authentication-Results; absent for
	// a missing message.
	Auth *AuthSummary `json:"auth,omitempty"`
	// AuthPassed is true when Auth is SPF, DKIM and DMARC pass with an
	// aligned DKIM signature.
	AuthPassed bool `json:"auth_passed"`
	// Deleted is true when the test message was removed from the seed
	// mailbox after it was read.
	Deleted bool `json:"deleted"`
	// Error is the last problem reaching the seed (connect, sign-in,
	// search), without credentials; set mainly for a missing message.
	Error string `json:"error,omitempty"`
}

// bad is true for a placement that counts against the threshold: spam or
// missing. A message in another folder (a Gmail category, for example) is
// reported but does not count.
func (p SeedPlacement) bad() bool { return p.Folder == FolderSpam || p.Folder == FolderMissing }

// PoolReport is the outcome for one egress pool.
type PoolReport struct {
	Pool   string `json:"pool"`
	Stream string `json:"stream"`
	// Tag is the unique test id in the subject of the message.
	Tag string `json:"tag"`
	// SendError is why the message could not be submitted; the seeds are
	// then not polled.
	SendError string          `json:"send_error,omitempty"`
	Seeds     []SeedPlacement `json:"seeds"`
	// BadFraction is the share of seeds where the message is in spam or
	// missing.
	BadFraction float64  `json:"bad_fraction"`
	Failures    []string `json:"failures,omitempty"`
}

// Report is the result of one run of the seed-inbox test.
type Report struct {
	GeneratedAt     time.Time    `json:"generated_at"`
	DeadlineSeconds float64      `json:"deadline_seconds"`
	MaxBadFraction  float64      `json:"max_bad_fraction"`
	DeleteAfterRead bool         `json:"delete_after_read"`
	Pools           []PoolReport `json:"pools"`
	Passed          bool         `json:"passed"`
	// Failures lists every reason the run failed, one line each.
	Failures []string `json:"failures,omitempty"`
}

// evaluate decides the verdict of one pool. A pool fails when
//   - its message could not be submitted,
//   - any message that arrived is not SPF, DKIM and DMARC pass with an
//     aligned DKIM signature (always, whatever the threshold), or
//   - the share of seeds with the message in spam or missing is above
//     maxBadFraction.
func (p *PoolReport) evaluate(maxBadFraction float64) {
	p.Failures = nil
	if p.SendError != "" {
		p.Failures = append(p.Failures, fmt.Sprintf("pool %s: the message was not sent: %s", p.Pool, p.SendError))
		return
	}
	bad := 0
	for _, seed := range p.Seeds {
		if seed.bad() {
			bad++
		}
		if seed.Auth != nil && !seed.AuthPassed {
			p.Failures = append(p.Failures, fmt.Sprintf(
				"pool %s at %s: authentication is not pass and aligned (spf=%s dkim=%s dmarc=%s dkim_aligned=%t)",
				p.Pool, seed.Seed, seed.Auth.SPF, seed.Auth.DKIM, seed.Auth.DMARC, seed.Auth.DKIMAligned))
		}
	}
	if len(p.Seeds) > 0 {
		p.BadFraction = float64(bad) / float64(len(p.Seeds))
	}
	if p.BadFraction > maxBadFraction {
		p.Failures = append(p.Failures, fmt.Sprintf(
			"pool %s: %d of %d seeds have it in spam or missing (%.0f%%, allowed %.0f%%)",
			p.Pool, bad, len(p.Seeds), p.BadFraction*100, maxBadFraction*100))
	}
}

// Evaluate fills in every pool's verdict and the run's. A run without pools
// fails: a test that tested nothing must not pass.
func (r *Report) Evaluate() {
	r.Failures = nil
	for index := range r.Pools {
		r.Pools[index].evaluate(r.MaxBadFraction)
		r.Failures = append(r.Failures, r.Pools[index].Failures...)
	}
	if len(r.Pools) == 0 {
		r.Failures = append(r.Failures, "no pool was tested")
	}
	r.Passed = len(r.Failures) == 0
}
