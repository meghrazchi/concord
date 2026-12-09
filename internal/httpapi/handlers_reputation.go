package httpapi

import (
	"net/http"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

type outcomesJSON struct {
	Delivered   int64 `json:"delivered"`
	Bounced     int64 `json:"bounced"`
	HardBounced int64 `json:"hard_bounced"`
	Complained  int64 `json:"complained"`
	Deferred    int64 `json:"deferred"`
}

type breakerJSON struct {
	Scope          string       `json:"scope"`
	Stream         string       `json:"stream"`
	DomainID       *string      `json:"domain_id"`
	DomainName     *string      `json:"domain_name"`
	State          string       `json:"state"`
	Cause          *string      `json:"cause"`
	Since          *string      `json:"since"`
	CooldownUntil  *string      `json:"cooldown_until"`
	ReviewRequired bool         `json:"review_required"`
	Trips          int32        `json:"trips"`
	ShortWindow    outcomesJSON `json:"short_window"`
	LongWindow     outcomesJSON `json:"long_window"`
}

type thresholdsJSON struct {
	ShortWindowSeconds  int64   `json:"short_window_seconds"`
	LongWindowSeconds   int64   `json:"long_window_seconds"`
	BounceWarnRate      float64 `json:"bounce_warn_rate"`
	BounceTripRate      float64 `json:"bounce_trip_rate"`
	ComplaintWarnRate   float64 `json:"complaint_warn_rate"`
	ComplaintTripRate   float64 `json:"complaint_trip_rate"`
	MinAttempts         int64   `json:"min_attempts"`
	MinDelivered        int64   `json:"min_delivered"`
	HalfOpenHourlyLimit int32   `json:"half_open_hourly_limit"`
}

type reputationJSON struct {
	Breakers    []breakerJSON  `json:"breakers"`
	Volume      breakerJSON    `json:"volume"`
	HourVolume  int64          `json:"hour_volume"`
	VolumeLimit int64          `json:"volume_limit"`
	Thresholds  thresholdsJSON `json:"thresholds"`
	ComputedAt  string         `json:"computed_at"`
}

var (
	breakerScopeNames = map[corev1.BreakerScope]string{
		corev1.BreakerScope_BREAKER_SCOPE_ORGANIZATION: "organization",
		corev1.BreakerScope_BREAKER_SCOPE_DOMAIN:       "domain",
		corev1.BreakerScope_BREAKER_SCOPE_VOLUME:       "volume",
	}
	breakerStateNames = map[corev1.BreakerState]string{
		corev1.BreakerState_BREAKER_STATE_CLOSED:    "closed",
		corev1.BreakerState_BREAKER_STATE_WARNING:   "warning",
		corev1.BreakerState_BREAKER_STATE_OPEN:      "open",
		corev1.BreakerState_BREAKER_STATE_HALF_OPEN: "half_open",
	}
	breakerCauseNames = map[corev1.BreakerCause]string{
		corev1.BreakerCause_BREAKER_CAUSE_HARD_BOUNCE_RATE: "hard_bounce_rate",
		corev1.BreakerCause_BREAKER_CAUSE_COMPLAINT_RATE:   "complaint_rate",
		corev1.BreakerCause_BREAKER_CAUSE_VOLUME_SPIKE:     "volume_spike",
		corev1.BreakerCause_BREAKER_CAUSE_OPERATOR:         "operator",
		corev1.BreakerCause_BREAKER_CAUSE_DMARC_FAILURES:   "dmarc_failures",
	}
)

func toOutcomes(c *corev1.OutcomeCounts) outcomesJSON {
	return outcomesJSON{
		Delivered: c.GetDelivered(), Bounced: c.GetBounced(), HardBounced: c.GetHardBounced(),
		Complained: c.GetComplained(), Deferred: c.GetDeferred(),
	}
}

func optTime(t *timestamppb.Timestamp) *string {
	if t == nil {
		return nil
	}
	s := t.AsTime().UTC().Format(time.RFC3339)
	return &s
}

func optString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func toBreaker(breaker *corev1.Breaker) breakerJSON {
	stream := "all"
	if breaker.GetStream() != corev1.Stream_STREAM_UNSPECIFIED {
		stream = streamName(breaker.GetStream())
	}
	return breakerJSON{
		Scope: breakerScopeNames[breaker.GetScope()], Stream: stream,
		DomainID: optString(breaker.GetDomainId()), DomainName: optString(breaker.GetDomainName()),
		State: breakerStateNames[breaker.GetState()], Cause: optString(breakerCauseNames[breaker.GetCause()]),
		Since: optTime(breaker.GetSinceTime()), CooldownUntil: optTime(breaker.GetCooldownEndTime()),
		ReviewRequired: breaker.GetReviewRequired(), Trips: breaker.GetTrips(),
		ShortWindow: toOutcomes(breaker.GetShortWindow()), LongWindow: toOutcomes(breaker.GetLongWindow()),
	}
}

// getReputation serves GET /v1/reputation (analytics:read): the circuit
// breakers of the organization's streams and sending domains, their
// rolling outcomes, the volume anomaly hold and the thresholds applied.
func (a *API) getReputation(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	res, ok := call(a, w, r, &corev1.GetReputationRequest{}, a.reputation.GetReputation)
	if !ok {
		return
	}
	th := res.GetThresholds()
	out := reputationJSON{
		Breakers: make([]breakerJSON, 0, len(res.GetBreakers())), Volume: toBreaker(res.GetVolume()),
		HourVolume: res.GetHourVolume(), VolumeLimit: res.GetVolumeLimit(),
		Thresholds: thresholdsJSON{
			ShortWindowSeconds: int64(th.GetShortWindow().AsDuration() / time.Second),
			LongWindowSeconds:  int64(th.GetLongWindow().AsDuration() / time.Second),
			BounceWarnRate:     th.GetBounceWarnRate(), BounceTripRate: th.GetBounceTripRate(),
			ComplaintWarnRate: th.GetComplaintWarnRate(), ComplaintTripRate: th.GetComplaintTripRate(),
			MinAttempts: th.GetMinAttempts(), MinDelivered: th.GetMinDelivered(),
			HalfOpenHourlyLimit: th.GetHalfOpenHourlyLimit(),
		},
		ComputedAt: res.GetComputeTime().AsTime().UTC().Format(time.RFC3339),
	}
	for _, b := range res.GetBreakers() {
		out.Breakers = append(out.Breakers, toBreaker(b))
	}
	writeJSON(w, r, http.StatusOK, out)
}
