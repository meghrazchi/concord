package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/reputation"
)

// ReputationUseCases is what the reputation handler needs (implemented by
// *reputation.Service).
type ReputationUseCases interface {
	// Status returns the principal's organization's reputation.
	Status(ctx context.Context, p model.Principal) (reputation.Report, error)
}

// ReputationHandler implements corev1connect.ReputationServiceHandler.
type ReputationHandler struct {
	uc  ReputationUseCases
	log *slog.Logger
}

var _ corev1connect.ReputationServiceHandler = (*ReputationHandler)(nil)

// NewReputationHandler returns the ReputationService handler (log may be
// nil).
func NewReputationHandler(uc ReputationUseCases, log *slog.Logger) *ReputationHandler {
	return &ReputationHandler{uc: uc, log: orDiscard(log)}
}

// GetReputation returns the organization's reputation (analytics:read).
func (h *ReputationHandler) GetReputation(ctx context.Context,
	_ *connect.Request[corev1.GetReputationRequest],
) (*connect.Response[corev1.GetReputationResponse], error) {
	const proc = corev1connect.ReputationServiceGetReputationProcedure
	p, err := RequirePrincipal(ctx, model.ScopeAnalyticsRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	status, err := h.uc.Status(ctx, p)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	thresholds := status.Thresholds
	out := &corev1.GetReputationResponse{
		Breakers:    make([]*corev1.Breaker, len(status.Subjects)),
		Volume:      breakerToProto(status.Volume, "", model.OutcomeCounts{}, model.OutcomeCounts{}),
		HourVolume:  status.HourVolume,
		VolumeLimit: status.VolumeLimit,
		Thresholds: &corev1.ReputationThresholds{
			ShortWindow: durationpb.New(thresholds.ShortWindow), LongWindow: durationpb.New(thresholds.LongWindow),
			BounceWarnRate: thresholds.BounceWarn, BounceTripRate: thresholds.BounceTrip,
			ComplaintWarnRate: thresholds.ComplaintWarn, ComplaintTripRate: thresholds.ComplaintTrip,
			MinAttempts: thresholds.MinAttempts, MinDelivered: thresholds.MinDelivered,
			HalfOpenHourlyLimit: int32(min(thresholds.HalfOpenHourlyLimit, 1<<30)), //nolint:gosec // bounded above
		},
		ComputeTime: timestamppb.New(status.At),
	}
	for i := range status.Subjects {
		st := &status.Subjects[i]
		out.Breakers[i] = breakerToProto(st.Breaker, st.DomainName, st.Short, st.Long)
	}
	return connect.NewResponse(out), nil
}

var (
	breakerScopes = map[model.ReputationScope]corev1.BreakerScope{
		model.ScopeOrganization: corev1.BreakerScope_BREAKER_SCOPE_ORGANIZATION,
		model.ScopeDomain:       corev1.BreakerScope_BREAKER_SCOPE_DOMAIN,
		model.ScopeVolume:       corev1.BreakerScope_BREAKER_SCOPE_VOLUME,
	}
	breakerStates = map[model.BreakerState]corev1.BreakerState{
		model.BreakerClosed:   corev1.BreakerState_BREAKER_STATE_CLOSED,
		model.BreakerWarning:  corev1.BreakerState_BREAKER_STATE_WARNING,
		model.BreakerOpen:     corev1.BreakerState_BREAKER_STATE_OPEN,
		model.BreakerHalfOpen: corev1.BreakerState_BREAKER_STATE_HALF_OPEN,
	}
	breakerCauses = map[model.BreakerCause]corev1.BreakerCause{
		model.CauseHardBounceRate: corev1.BreakerCause_BREAKER_CAUSE_HARD_BOUNCE_RATE,
		model.CauseComplaintRate:  corev1.BreakerCause_BREAKER_CAUSE_COMPLAINT_RATE,
		model.CauseVolumeSpike:    corev1.BreakerCause_BREAKER_CAUSE_VOLUME_SPIKE,
		model.CauseOperator:       corev1.BreakerCause_BREAKER_CAUSE_OPERATOR,
		model.CauseDMARCFailures:  corev1.BreakerCause_BREAKER_CAUSE_DMARC_FAILURES,
	}
)

func breakerToProto(b model.Breaker, domainName string, short, long model.OutcomeCounts) *corev1.Breaker {
	out := &corev1.Breaker{
		Scope: breakerScopes[b.Subject.Scope], Stream: identStreamToProto(b.Subject.Stream),
		DomainId: string(b.Subject.DomainID), DomainName: domainName,
		State: breakerStates[b.State], Cause: breakerCauses[b.Cause],
		SinceTime: identTimestamp(b.Since), ReviewRequired: b.ReviewRequired,
		Trips:       int32(min(b.Trips, 1<<30)), //nolint:gosec // bounded above
		ShortWindow: outcomesToProto(short), LongWindow: outcomesToProto(long),
	}
	if b.State == model.BreakerOpen && !b.ReviewRequired {
		out.CooldownEndTime = identTimestamp(b.CooldownUntil)
	}
	return out
}

func outcomesToProto(c model.OutcomeCounts) *corev1.OutcomeCounts {
	return &corev1.OutcomeCounts{
		Delivered: c.Delivered, Bounced: c.Bounced, HardBounced: c.HardBounced,
		Complained: c.Complained, Deferred: c.Deferred,
	}
}
