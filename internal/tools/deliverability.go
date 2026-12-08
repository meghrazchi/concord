package tools

import (
	"context"
	"encoding/json"
	"time"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// ScopeAnalyticsRead is the scope of deliverability.health.
const ScopeAnalyticsRead = "analytics:read"

type outcomesOut struct {
	Delivered   int64 `json:"delivered"`
	Bounced     int64 `json:"bounced"`
	HardBounced int64 `json:"hard_bounced"`
	Complained  int64 `json:"complained"`
	Deferred    int64 `json:"deferred"`
}

type breakerOut struct {
	Scope          string      `json:"scope"`
	Stream         string      `json:"stream"`
	Domain         string      `json:"domain,omitempty"`
	State          string      `json:"state"`
	Cause          string      `json:"cause,omitempty"`
	CooldownUntil  string      `json:"cooldown_until,omitempty"`
	ReviewRequired bool        `json:"review_required"`
	Trips          int32       `json:"trips"`
	Last5Minutes   outcomesOut `json:"last_5_minutes"`
	Last24Hours    outcomesOut `json:"last_24_hours"`
}

type healthOutput struct {
	// Status sums the breakers up: healthy, warning, recovering (some
	// half-open), paused (some open) or held (waiting for review).
	Status      string       `json:"status"`
	Breakers    []breakerOut `json:"breakers"`
	HourVolume  int64        `json:"hour_volume"`
	VolumeLimit int64        `json:"volume_limit"`
	Thresholds  struct {
		BounceTripRate      float64 `json:"bounce_trip_rate"`
		ComplaintTripRate   float64 `json:"complaint_trip_rate"`
		HalfOpenHourlyLimit int32   `json:"half_open_hourly_limit"`
	} `json:"thresholds"`
}

var (
	breakerScopeOut = map[corev1.BreakerScope]string{
		corev1.BreakerScope_BREAKER_SCOPE_ORGANIZATION: "organization",
		corev1.BreakerScope_BREAKER_SCOPE_DOMAIN:       "domain",
		corev1.BreakerScope_BREAKER_SCOPE_VOLUME:       "volume",
	}
	breakerStateOut = map[corev1.BreakerState]string{
		corev1.BreakerState_BREAKER_STATE_CLOSED:    "closed",
		corev1.BreakerState_BREAKER_STATE_WARNING:   "warning",
		corev1.BreakerState_BREAKER_STATE_OPEN:      "open",
		corev1.BreakerState_BREAKER_STATE_HALF_OPEN: "half_open",
	}
	breakerCauseOut = map[corev1.BreakerCause]string{
		corev1.BreakerCause_BREAKER_CAUSE_HARD_BOUNCE_RATE: "hard_bounce_rate",
		corev1.BreakerCause_BREAKER_CAUSE_COMPLAINT_RATE:   "complaint_rate",
		corev1.BreakerCause_BREAKER_CAUSE_VOLUME_SPIKE:     "volume_spike",
		corev1.BreakerCause_BREAKER_CAUSE_OPERATOR:         "operator",
		corev1.BreakerCause_BREAKER_CAUSE_DMARC_FAILURES:   "dmarc_failures",
	}
	// statusRank orders the summary status by severity.
	statusRank = map[string]int{"healthy": 0, "warning": 1, "recovering": 2, "paused": 3, "held": 4}
)

func toOutcomesOut(c *corev1.OutcomeCounts) outcomesOut {
	return outcomesOut{
		Delivered: c.GetDelivered(), Bounced: c.GetBounced(), HardBounced: c.GetHardBounced(),
		Complained: c.GetComplained(), Deferred: c.GetDeferred(),
	}
}

func toBreakerOut(b *corev1.Breaker) breakerOut {
	out := breakerOut{
		Scope: breakerScopeOut[b.GetScope()], Stream: "all", Domain: b.GetDomainName(),
		State: breakerStateOut[b.GetState()], Cause: breakerCauseOut[b.GetCause()],
		ReviewRequired: b.GetReviewRequired(), Trips: b.GetTrips(),
		Last5Minutes: toOutcomesOut(b.GetShortWindow()), Last24Hours: toOutcomesOut(b.GetLongWindow()),
	}
	if b.GetStream() != corev1.Stream_STREAM_UNSPECIFIED {
		out.Stream = streamName(b.GetStream())
	}
	if t := b.GetCooldownEndTime(); t != nil {
		out.CooldownUntil = t.AsTime().UTC().Format(time.RFC3339)
	}
	return out
}

// breakerStatus is the summary status one breaker implies.
func breakerStatus(b *corev1.Breaker) string {
	switch b.GetState() {
	case corev1.BreakerState_BREAKER_STATE_OPEN:
		if b.GetReviewRequired() {
			return "held"
		}
		return "paused"
	case corev1.BreakerState_BREAKER_STATE_HALF_OPEN:
		return "recovering"
	case corev1.BreakerState_BREAKER_STATE_WARNING:
		return "warning"
	default:
		return "healthy"
	}
}

func deliverabilityHealth(client corev1connect.ReputationServiceClient) Tool {
	return Tool{
		Name:  "deliverability.health",
		Title: "Check sending reputation",
		Description: "Returns your organization's sending reputation: the circuit breaker of each stream and of " +
			"each sending domain's streams, with delivered, bounced, hard-bounced, complained and deferred counts " +
			"for the last 5 minutes and 24 hours, the volume anomaly hold, and an overall status (healthy, " +
			"warning, recovering, paused or held). Use it when sends are refused with SENDING_PAUSED or when " +
			"asked whether mail is at risk of landing in spam. A paused breaker resumes by itself at a reduced " +
			"rate after its cool-down; a held one needs a review by Concord support. Read-only.",
		Scope:        ScopeAnalyticsRead,
		Risk:         RiskRead,
		InputSchema:  mustSchema("deliverability.health.input"),
		OutputSchema: mustSchema("deliverability.health.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in struct{}
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			resp, err := client.GetReputation(ctx, coreRequest(call, &corev1.GetReputationRequest{}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			m := resp.Msg
			out := healthOutput{
				Status: "healthy", Breakers: make([]breakerOut, 0, len(m.GetBreakers())+1),
				HourVolume: m.GetHourVolume(), VolumeLimit: m.GetVolumeLimit(),
			}
			out.Thresholds.BounceTripRate = m.GetThresholds().GetBounceTripRate()
			out.Thresholds.ComplaintTripRate = m.GetThresholds().GetComplaintTripRate()
			out.Thresholds.HalfOpenHourlyLimit = m.GetThresholds().GetHalfOpenHourlyLimit()
			all := append([]*corev1.Breaker{m.GetVolume()}, m.GetBreakers()...)
			for _, b := range all {
				if b == nil {
					continue
				}
				if s := breakerStatus(b); statusRank[s] > statusRank[out.Status] {
					out.Status = s
				}
				out.Breakers = append(out.Breakers, toBreakerOut(b))
			}
			return out, nil
		},
	}
}
