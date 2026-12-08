package model

import (
	"net/netip"
	"slices"
	"strings"
	"time"
)

// Egress pools (docs/DELIVERABILITY.md §4.1, ADR-008). KumoMTA receives the
// pool name in X-Concord-Pool; "dedicated" becomes PoolDedicatedPrefix plus
// the organization ID there and in the egress inventory.
const (
	PoolProbation = "probation"
	PoolTx        = "tx"
	PoolMkt       = "mkt"
	PoolDedicated = "dedicated"
	// PoolDedicatedPrefix starts the inventory name of a dedicated pool:
	// ded_<org id>.
	PoolDedicatedPrefix = "ded_"
)

// PoolFor selects the egress pool of a message. Only verified and
// enterprise organizations reach the shared or dedicated pools; every other
// tier (probation, suspended, empty or unknown) falls back to probation,
// never to a better reputation.
func PoolFor(tier TrustTier, stream Stream) string {
	switch {
	case tier == TrustEnterpriseDedicated:
		return PoolDedicated
	case tier != TrustVerified:
		return PoolProbation
	case stream == StreamMarketing:
		return PoolMkt
	default:
		return PoolTx
	}
}

// InventoryPool is the inventory (and KumoMTA) name of the pool PoolFor
// selects for org: the dedicated pool is ded_<org id>.
func InventoryPool(org OrgID, tier TrustTier, stream Stream) string {
	p := PoolFor(tier, stream)
	if p == PoolDedicated {
		return PoolDedicatedPrefix + string(org)
	}
	return p
}

// ValidPoolName reports whether name may name an inventory pool:
// probation, tx, mkt or ded_<org id>.
func ValidPoolName(name string) bool {
	switch name {
	case PoolProbation, PoolTx, PoolMkt:
		return true
	}
	org, ok := strings.CutPrefix(name, PoolDedicatedPrefix)
	if !ok {
		return false
	}
	_, err := ParseOrgID(org)
	return err == nil
}

// EgressStatus is the lifecycle state of an egress IP.
type EgressStatus string

// Egress IP states (PLAN.md §3 block 16).
const (
	// EgressWarming: sending within the daily warmup caps.
	EgressWarming EgressStatus = "warming"
	// EgressActive: warmed; sending without warmup caps.
	EgressActive EgressStatus = "active"
	// EgressPaused: taken out of its pool by an operator.
	EgressPaused EgressStatus = "paused"
	// EgressDraining: leaving its pool (DNSBL listing, replacement).
	EgressDraining EgressStatus = "draining"
	// EgressQuarantined: listed on a blocklist; never sends.
	EgressQuarantined EgressStatus = "quarantined"
	// EgressRetired: removed from the inventory.
	EgressRetired EgressStatus = "retired"
)

var egressStatuses = []EgressStatus{EgressWarming, EgressActive, EgressPaused, EgressDraining, EgressQuarantined, EgressRetired}

// Valid reports whether s is a known status.
func (s EgressStatus) Valid() bool { return slices.Contains(egressStatuses, s) }

// CanSend reports whether an IP in s carries mail.
func (s EgressStatus) CanSend() bool { return s == EgressWarming || s == EgressActive }

// MaxEgressIPs bounds the egress inventory.
const MaxEgressIPs = 1024

// EgressIP is one egress IP of the inventory (platform data, no tenant).
type EgressIP struct {
	// ID identifies the IP.
	ID UUID
	// IP is the address.
	IP netip.Addr
	// Pool is the inventory pool (ValidPoolName).
	Pool string
	// Hostname is the PTR name, also the EHLO name and the KumoMTA source.
	Hostname string
	// Status is the lifecycle state.
	Status EgressStatus
	// WarmupStartedAt is when warmup started; zero for an IP that never
	// warmed.
	WarmupStartedAt time.Time
	// WarmupStage is the index into the warmup schedule's daily caps.
	WarmupStage int
	// StageDay is the UTC day (midnight) the stage was last decided.
	StageDay time.Time
	// UpdatedAt is the last change.
	UpdatedAt time.Time
}

// Validate checks the fields an inventory entry needs.
func (e EgressIP) Validate() error {
	switch {
	case !e.IP.IsValid() || e.IP.IsUnspecified() || e.IP.IsLoopback() || e.IP.IsMulticast():
		return Invalid("ip", "must be a unicast address")
	case !ValidPoolName(e.Pool):
		return Invalid("pool", "must be probation, tx, mkt or ded_<org id>")
	case !validHostname(e.Hostname):
		return Invalid("hostname", "must be a fully qualified host name")
	case !e.Status.Valid():
		return Invalid("status", "is not a known egress status")
	case e.WarmupStage < 0:
		return Invalid("warmup_stage", "must not be negative")
	}
	return nil
}

// validHostname reports whether h is a lower-case FQDN of at most 253
// bytes with at least two labels.
func validHostname(h string) bool {
	if len(h) > 253 || !strings.Contains(h, ".") {
		return false
	}
	for label := range strings.SplitSeq(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// ISPFamily groups recipient domains by mailbox provider for warmup caps.
type ISPFamily string

// ISP families (PLAN.md §3 block 16).
const (
	ISPGmail     ISPFamily = "gmail"
	ISPMicrosoft ISPFamily = "microsoft"
	ISPYahoo     ISPFamily = "yahoo"
	ISPICloud    ISPFamily = "icloud"
	ISPOther     ISPFamily = "other"
)

// ISPFamilies lists every family, other last.
func ISPFamilies() []ISPFamily {
	return []ISPFamily{ISPGmail, ISPMicrosoft, ISPYahoo, ISPICloud, ISPOther}
}

// ispDomains maps the consumer domains of the major providers to their
// family. Business domains hosted by a provider (Google Workspace,
// Microsoft 365) are "other": telling them apart needs an MX lookup, which
// the send path does not make. KumoMTA's per-site shaping covers them.
var ispDomains = map[string]ISPFamily{
	"gmail.com": ISPGmail, "googlemail.com": ISPGmail,
	"outlook.com": ISPMicrosoft, "hotmail.com": ISPMicrosoft, "live.com": ISPMicrosoft, "msn.com": ISPMicrosoft,
	"outlook.de": ISPMicrosoft, "hotmail.de": ISPMicrosoft, "hotmail.co.uk": ISPMicrosoft, "hotmail.fr": ISPMicrosoft,
	"live.de": ISPMicrosoft, "live.co.uk": ISPMicrosoft, "live.fr": ISPMicrosoft,
	"yahoo.com": ISPYahoo, "ymail.com": ISPYahoo, "rocketmail.com": ISPYahoo, "aol.com": ISPYahoo,
	"yahoo.de": ISPYahoo, "yahoo.co.uk": ISPYahoo, "yahoo.fr": ISPYahoo, "aim.com": ISPYahoo,
	"icloud.com": ISPICloud, "me.com": ISPICloud, "mac.com": ISPICloud,
}

// ISPFamilyOf returns the family of a recipient address or domain.
func ISPFamilyOf(addrOrDomain string) ISPFamily {
	d := addrOrDomain
	if at := strings.LastIndexByte(d, '@'); at >= 0 {
		d = d[at+1:]
	}
	if f, ok := ispDomains[strings.TrimSuffix(strings.ToLower(d), ".")]; ok {
		return f
	}
	return ISPOther
}

// MaxWarmupStages bounds a warmup schedule.
const MaxWarmupStages = 120

// WarmupSchedule is the daily cap per ISP family of one warming IP, by
// stage. Stage 0 is the first day; an IP whose stage passes the last one is
// warm (active).
type WarmupSchedule struct {
	// DailyCaps holds the cap per ISP family and IP for each stage.
	DailyCaps []int
}

// Validate checks that the caps are positive and never decrease.
func (w WarmupSchedule) Validate() error {
	if len(w.DailyCaps) == 0 || len(w.DailyCaps) > MaxWarmupStages {
		return Invalid("daily_caps", "must list between 1 and 120 stages")
	}
	for i, c := range w.DailyCaps {
		if c <= 0 || (i > 0 && c < w.DailyCaps[i-1]) {
			return Invalid("daily_caps", "must be positive and never decrease")
		}
	}
	return nil
}

// Stages is the number of stages.
func (w WarmupSchedule) Stages() int { return len(w.DailyCaps) }

// Cap returns the cap of stage (clamped to the schedule).
func (w WarmupSchedule) Cap(stage int) int {
	if len(w.DailyCaps) == 0 {
		return 0
	}
	return w.DailyCaps[min(max(stage, 0), len(w.DailyCaps)-1)]
}

// DefaultWarmupSchedule is the standard ramp (docs/DELIVERABILITY.md §4.2):
// 50 messages per ISP family on day one, then about 1.5–2× a day to 100,000
// per family on the 25th stage. Holds after a day that was not clean
// stretch it to the usual 30 days or more.
func DefaultWarmupSchedule() WarmupSchedule {
	return WarmupSchedule{DailyCaps: []int{
		50, 100, 200, 300, 500, 750, 1000, 1500, 2000, 3000,
		4000, 5000, 7500, 10000, 15000, 20000, 25000, 30000, 40000, 50000,
		60000, 70000, 80000, 90000, 100000,
	}}
}

// Day returns the UTC midnight of t.
func Day(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// WarmupVerdict is the daily warmup decision for an IP.
type WarmupVerdict string

// Warmup verdicts (docs/DELIVERABILITY.md §4.2).
const (
	// WarmupAdvance: the previous day was clean; the next stage applies.
	WarmupAdvance WarmupVerdict = "advance"
	// WarmupHold: the previous day was not clean enough (or had too little
	// traffic to tell); the stage stays.
	WarmupHold WarmupVerdict = "hold"
	// WarmupBackOff: the previous day passed a breaker threshold; the
	// previous stage applies.
	WarmupBackOff WarmupVerdict = "back_off"
)

// Valid reports whether v is a known verdict.
func (v WarmupVerdict) Valid() bool {
	return v == WarmupAdvance || v == WarmupHold || v == WarmupBackOff
}

// WarmupDecision is one IP's warmup decision for a day.
type WarmupDecision struct {
	// IPID is the egress IP.
	IPID UUID
	// Day is the UTC day the decision applies to (midnight).
	Day time.Time
	// FromStage is the stage the decision was taken from.
	FromStage int
	// ToStage is the stage that applies on Day.
	ToStage int
	// Status is the IP's status on Day (active once the schedule ends).
	Status EgressStatus
	// Verdict is the decision.
	Verdict WarmupVerdict
	// DailyCap is the cap per ISP family on Day.
	DailyCap int
	// Outcomes are the pool's outcomes on the previous day.
	Outcomes OutcomeCounts
	// DecidedAt is when the decision was taken.
	DecidedAt time.Time
}

// Validate checks the decision.
func (d WarmupDecision) Validate() error {
	switch {
	case d.IPID == NilUUID:
		return Invalid("ip_id", "is required")
	case d.Day.IsZero() || !d.Day.Equal(Day(d.Day)):
		return Invalid("day", "must be a UTC midnight")
	case d.FromStage < 0 || d.ToStage < 0:
		return Invalid("stage", "must not be negative")
	case !d.Status.Valid():
		return Invalid("status", "is not a known egress status")
	case !d.Verdict.Valid():
		return Invalid("verdict", "is not a known verdict")
	case d.DailyCap < 0 || !d.Outcomes.Valid():
		return Invalid("outcomes", "must not be negative")
	case d.DecidedAt.IsZero():
		return Invalid("decided_at", "is required")
	}
	return nil
}
