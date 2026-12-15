package rpc_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/schedule"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var schedulerToken = strings.Repeat("c", 40)

// acceptingSender accepts every message.
type acceptingSender struct{}

func (acceptingSender) SendScheduled(_ context.Context, _ model.Principal, req *message.SendRequest) (message.Result, error) {
	return message.Result{Recipients: []message.RecipientResult{{Email: req.To[0], Status: model.RecipientQueued}}}, nil
}

type scheduleClients struct {
	tenant    corev1connect.ScheduleServiceClient
	scheduler corev1connect.SchedulerServiceClient
	stack     *identStack
	clock     func(time.Duration)
}

func newScheduleServer(t *testing.T) scheduleClients {
	t.Helper()
	stack := newIdentStack(t)
	stores := stack.store.Stores()
	clk := clock.NewManual(identEpoch)
	ids := idgen.New(clk)
	svc, err := schedule.New(schedule.Deps{
		Schedules: stores.Schedules, Domains: stores.Domains, Tx: stack.store, Idempotency: stores.Idempotency, Sender: acceptingSender{},
		IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk), Logger: slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)
	auth, err := rpc.NewServiceToken(rpc.SchedulerService, schedulerToken)
	require.NoError(t, err)
	handler := rpc.NewScheduleHandler(svc, svc, nil)
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: stack.creds, Schedules: handler, Scheduler: handler, SchedulerAuthenticator: auth,
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return scheduleClients{
		tenant:    corev1connect.NewScheduleServiceClient(server.Client(), server.URL),
		scheduler: corev1connect.NewSchedulerServiceClient(server.Client(), server.URL),
		stack:     stack,
		clock:     func(d time.Duration) { clk.Advance(d) },
	}
}

func scheduleRequest(domainID string, runAt time.Time) *corev1.CreateScheduleRequest {
	return &corev1.CreateScheduleRequest{
		DomainId: domainID, Kind: corev1.ScheduleKind_SCHEDULE_KIND_ONE_OFF, RunTime: timestamppb.New(runAt),
		Payload: &corev1.SchedulePayload{
			From: "news@acme.com", Recipients: []*corev1.ScheduleRecipient{{Email: "ada@example.org"}}, Subject: "Hi", Text: "Hello",
			Tags: []string{"promo"},
		},
		IdempotencyKey: "create-1",
	}
}

func TestScheduleLifecycleOverRPC(t *testing.T) {
	t.Parallel()
	clients := newScheduleServer(t)
	ctx := t.Context()
	domain := clients.stack.activeDomain(t, "acme.com")

	created, err := clients.tenant.CreateSchedule(ctx, identAuthed(clients.stack.adminA, scheduleRequest(domain, identEpoch.Add(time.Hour))))
	require.NoError(t, err)
	id := created.Msg.GetSchedule().GetId()
	assert.Equal(t, corev1.ScheduleStatus_SCHEDULE_STATUS_ACTIVE, created.Msg.GetSchedule().GetStatus())
	assert.Equal(t, []string{"promo"}, created.Msg.GetSchedule().GetPayload().GetTags())

	got, err := clients.tenant.GetSchedule(ctx, identAuthed(clients.stack.adminA, &corev1.GetScheduleRequest{Id: id}))
	require.NoError(t, err)
	assert.Equal(t, id, got.Msg.GetSchedule().GetId())
	listed, err := clients.tenant.ListSchedules(ctx, identAuthed(clients.stack.adminA, &corev1.ListSchedulesRequest{}))
	require.NoError(t, err)
	assert.Len(t, listed.Msg.GetSchedules(), 1)

	paused, err := clients.tenant.PauseSchedule(ctx, identAuthed(clients.stack.adminA, &corev1.PauseScheduleRequest{Id: id}))
	require.NoError(t, err)
	assert.Equal(t, corev1.ScheduleStatus_SCHEDULE_STATUS_PAUSED, paused.Msg.GetSchedule().GetStatus())
	resumed, err := clients.tenant.ResumeSchedule(ctx, identAuthed(clients.stack.adminA, &corev1.ResumeScheduleRequest{Id: id}))
	require.NoError(t, err)
	assert.Equal(t, corev1.ScheduleStatus_SCHEDULE_STATUS_ACTIVE, resumed.Msg.GetSchedule().GetStatus())
	canceled, err := clients.tenant.CancelSchedule(ctx, identAuthed(clients.stack.adminA, &corev1.CancelScheduleRequest{Id: id}))
	require.NoError(t, err)
	assert.Equal(t, corev1.ScheduleStatus_SCHEDULE_STATUS_CANCELED, canceled.Msg.GetSchedule().GetStatus())

	_, err = clients.tenant.PauseSchedule(ctx, identAuthed(clients.stack.adminA, &corev1.PauseScheduleRequest{Id: id}))
	requireReason(t, err, reason.ScheduleState)
}

func TestScheduleCreateRefusesBadInput(t *testing.T) {
	t.Parallel()
	clients := newScheduleServer(t)
	domain := clients.stack.activeDomain(t, "acme.com")
	cases := map[string]func(*corev1.CreateScheduleRequest){
		"no kind":           func(r *corev1.CreateScheduleRequest) { r.Kind = corev1.ScheduleKind_SCHEDULE_KIND_UNSPECIFIED },
		"bad local time":    func(r *corev1.CreateScheduleRequest) { r.LocalRunTime = "tomorrow" },
		"invalid timestamp": func(r *corev1.CreateScheduleRequest) { r.RunTime = &timestamppb.Timestamp{Seconds: 1 << 60} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			req := scheduleRequest(domain, identEpoch.Add(time.Hour))
			mutate(req)
			_, err := clients.tenant.CreateSchedule(t.Context(), identAuthed(clients.stack.adminA, req))
			requireReason(t, err, reason.InvalidArgument)
		})
	}
}

func TestScheduleRPCsNeedScopes(t *testing.T) {
	t.Parallel()
	clients := newScheduleServer(t)
	_, err := clients.tenant.ListSchedules(t.Context(), connect.NewRequest(&corev1.ListSchedulesRequest{}))
	requireReason(t, err, reason.Unauthenticated)
}

func TestSchedulerRPCsClaimExecuteAndFence(t *testing.T) {
	t.Parallel()
	clients := newScheduleServer(t)
	ctx := t.Context()
	domain := clients.stack.activeDomain(t, "acme.com")
	created, err := clients.tenant.CreateSchedule(ctx, identAuthed(clients.stack.adminA, scheduleRequest(domain, identEpoch.Add(time.Minute))))
	require.NoError(t, err)
	clients.clock(2 * time.Minute)

	claimed, err := clients.scheduler.ClaimDueSchedules(ctx, bearer(schedulerToken, &corev1.ClaimDueSchedulesRequest{Limit: 10}))
	require.NoError(t, err)
	require.Len(t, claimed.Msg.GetClaims(), 1)
	claim := claimed.Msg.GetClaims()[0]
	assert.Equal(t, created.Msg.GetSchedule().GetId(), claim.GetScheduleId())
	assert.Equal(t, int64(1), claim.GetLeaseEpoch())
	assert.Equal(t, corev1.ScheduleKind_SCHEDULE_KIND_ONE_OFF, claim.GetKind())

	renewed, err := clients.scheduler.RenewScheduleLease(ctx, bearer(schedulerToken, &corev1.RenewScheduleLeaseRequest{
		OrgId: claim.GetOrgId(), ScheduleId: claim.GetScheduleId(), LeaseEpoch: claim.GetLeaseEpoch(),
	}))
	require.NoError(t, err)
	assert.NotNil(t, renewed.Msg.GetLeaseUntilTime())

	_, err = clients.scheduler.ExecuteScheduleRun(ctx, bearer(schedulerToken, &corev1.ExecuteScheduleRunRequest{
		OrgId: claim.GetOrgId(), ScheduleId: claim.GetScheduleId(), LeaseEpoch: claim.GetLeaseEpoch() + 1,
	}))
	requireReason(t, err, reason.LeaseStale)

	ran, err := clients.scheduler.ExecuteScheduleRun(ctx, bearer(schedulerToken, &corev1.ExecuteScheduleRunRequest{
		OrgId: claim.GetOrgId(), ScheduleId: claim.GetScheduleId(), LeaseEpoch: claim.GetLeaseEpoch(),
	}))
	require.NoError(t, err)
	assert.Equal(t, corev1.ScheduleRunOutcome_SCHEDULE_RUN_OUTCOME_SENT, ran.Msg.GetOutcome())
	assert.Equal(t, int32(1), ran.Msg.GetSentCount())
	assert.Equal(t, corev1.ScheduleStatus_SCHEDULE_STATUS_COMPLETED, ran.Msg.GetStatus())

	_, err = clients.scheduler.RenewScheduleLease(ctx, bearer(schedulerToken, &corev1.RenewScheduleLeaseRequest{
		OrgId: "bad", ScheduleId: claim.GetScheduleId(), LeaseEpoch: 1,
	}))
	requireReason(t, err, reason.InvalidArgument)
	_, err = clients.scheduler.ExecuteScheduleRun(ctx, bearer(schedulerToken, &corev1.ExecuteScheduleRunRequest{OrgId: "bad"}))
	requireReason(t, err, reason.InvalidArgument)
}

func TestSchedulerRPCsRefuseOtherCallers(t *testing.T) {
	t.Parallel()
	clients := newScheduleServer(t)
	ctx := t.Context()

	_, err := clients.scheduler.ClaimDueSchedules(ctx, bearer("", &corev1.ClaimDueSchedulesRequest{Limit: 1}))
	requireReason(t, err, reason.Unauthenticated)
	_, err = clients.scheduler.ClaimDueSchedules(ctx, identAuthed(clients.stack.adminA, &corev1.ClaimDueSchedulesRequest{Limit: 1}))
	requireReason(t, err, reason.Unauthenticated)

	handler := rpc.NewScheduleHandler(nil, nil, nil)
	other := rpc.WithServicePrincipal(ctx, rpc.ServicePrincipal{Name: rpc.WorkerService})
	_, err = handler.ClaimDueSchedules(other, connect.NewRequest(&corev1.ClaimDueSchedulesRequest{Limit: 1}))
	requireReason(t, err, reason.UnauthorizedScope)
	_, err = handler.ExecuteScheduleRun(other, connect.NewRequest(&corev1.ExecuteScheduleRunRequest{}))
	requireReason(t, err, reason.UnauthorizedScope)
	_, err = handler.RenewScheduleLease(other, connect.NewRequest(&corev1.RenewScheduleLeaseRequest{}))
	requireReason(t, err, reason.UnauthorizedScope)
}

func TestMountSchedulerRequiresItsAuthenticator(t *testing.T) {
	t.Parallel()
	handler := rpc.NewScheduleHandler(nil, nil, nil)
	err := rpc.Mount(http.NewServeMux(), rpc.Services{Authenticator: identStubAuth{}, Scheduler: handler})
	require.Error(t, err)
}

// activeDomain creates a domain of organization A and marks it verified.
func (stack *identStack) activeDomain(t *testing.T, name string) string {
	t.Helper()
	created, err := stack.domains.CreateDomain(t.Context(), identAuthed(stack.adminA, &corev1.CreateDomainRequest{Name: name}))
	require.NoError(t, err)
	id := created.Msg.GetDomain().GetId()
	_, err = stack.store.Stores().Domains.UpdateDomainStatus(t.Context(), stack.orgA, model.DomainID(id), model.DomainActive, identEpoch)
	require.NoError(t, err)
	return id
}
