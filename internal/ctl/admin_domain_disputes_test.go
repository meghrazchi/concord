package ctl_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/ctl"
)

// fakeAdminDisputes answers the staff dispute RPCs and keeps the requests.
type fakeAdminDisputes struct {
	fakeAdminSettings
	listed   *corev1.ListDomainDisputesRequest
	shown    *corev1.GetDomainDisputeRequest
	resolved *corev1.ResolveDomainDisputeRequest
	next     string
}

func staffDispute(status corev1.DomainDisputeStatus) *corev1.StaffDomainDispute {
	return &corev1.StaffDomainDispute{
		Dispute: &corev1.DomainDispute{Id: "dsp_1", Name: "acme.test", Status: status, CreateTime: timestamppb.New(time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC))},
		OrgId:   "org_b", Contact: "ada@acme.test",
	}
}

func (f *fakeAdminDisputes) ListDomainDisputes(_ context.Context, r *connect.Request[corev1.ListDomainDisputesRequest]) (*connect.Response[corev1.ListDomainDisputesResponse], error) {
	f.note("dispute-list", "", r.Header())
	f.listed = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.ListDomainDisputesResponse{
		Disputes: []*corev1.StaffDomainDispute{staffDispute(corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_OPEN)}, NextPageToken: f.next,
	}), nil
}

func (f *fakeAdminDisputes) GetDomainDispute(_ context.Context, r *connect.Request[corev1.GetDomainDisputeRequest]) (*connect.Response[corev1.GetDomainDisputeResponse], error) {
	f.note("dispute-show", "", r.Header())
	f.shown = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.GetDomainDisputeResponse{
		Dispute: staffDispute(corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_OPEN), DomainExists: r.Msg.GetDisputeId() != "dsp_free",
		DomainStatus: corev1.DomainStatus_DOMAIN_STATUS_ACTIVE, DomainVerified: true, OwnerOrgId: "org_a",
		OpenerEvidence: corev1.DisputeEvidence_DISPUTE_EVIDENCE_VERIFIED, OwnerEvidence: corev1.DisputeEvidence_DISPUTE_EVIDENCE_MISSING,
	}), nil
}

func (f *fakeAdminDisputes) ResolveDomainDispute(_ context.Context, r *connect.Request[corev1.ResolveDomainDisputeRequest]) (*connect.Response[corev1.ResolveDomainDisputeResponse], error) {
	f.note("dispute-resolve", "", r.Header())
	f.resolved = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	done := staffDispute(corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_TRANSFERRED)
	done.ResolvedBy, done.Ticket = r.Msg.GetStaffId(), r.Msg.GetTicket()
	return connect.NewResponse(&corev1.ResolveDomainDisputeResponse{Dispute: done}), nil
}

func TestAdminDomainDisputeActions(t *testing.T) {
	t.Parallel()
	core := &fakeAdminDisputes{next: "dsp_2"}
	env := map[string]string{"CONCORD_CORE_URL": disputeServer(t, core) + "/", "CONCORD_ADMIN_TOKEN": adminToken}

	code, out, errOut := runAdmin(t, env, "domains", "dispute", "list", "--staff", "staff_ada", "--status", "open", "--limit", "5", "--after", "dsp_0")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "dsp_1 acme.test open opened by org_b at 2026-12-16T09:00:00Z")
	assert.Contains(t, out, "next: dsp_2")
	assert.Equal(t, "Bearer "+adminToken, core.auth)
	assert.Equal(t, corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_OPEN, core.listed.GetStatus())
	assert.Equal(t, int32(5), core.listed.GetPageSize())
	assert.Equal(t, "dsp_0", core.listed.GetPageToken())
	assert.Equal(t, "staff_ada", core.listed.GetStaffId())

	code, out, errOut = runAdmin(t, env, "domains", "dispute", "show", "--staff", "staff_ada", "dsp_1")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "registered by org_a: status active, verified true")
	assert.Contains(t, out, "opener's token: verified")
	assert.Contains(t, out, "owner's token: missing")
	code, out, errOut = runAdmin(t, env, "domains", "dispute", "show", "--staff", "staff_ada", "dsp_free")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "no domain is registered under the name")

	code, out, errOut = runAdmin(t, env, "domains", "dispute", "resolve", "--staff", "staff_ada", "--decision", "transfer", "--reason", "proved control", "--ticket", "ABUSE-9", "dsp_1")
	require.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "dispute resolved: dsp_1 acme.test transferred")
	assert.Equal(t, corev1.DisputeDecision_DISPUTE_DECISION_TRANSFER, core.resolved.GetDecision())
	assert.Equal(t, "proved control", core.resolved.GetReason())
	assert.Equal(t, "ABUSE-9", core.resolved.GetTicket())
}

func TestAdminDomainDisputeRefusalsAndUsage(t *testing.T) {
	t.Parallel()
	core := &fakeAdminDisputes{fakeAdminSettings: fakeAdminSettings{fakeAdmin: fakeAdmin{err: connect.NewError(connect.CodeFailedPrecondition, assert.AnError)}}}
	env := map[string]string{"CONCORD_CORE_URL": disputeServer(t, core), "CONCORD_ADMIN_TOKEN": adminToken}

	code, _, errOut := runAdmin(t, env, "domains", "dispute", "resolve", "--staff", "s", "--decision", "reject", "--reason", "r", "--ticket", "T", "dsp_1")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "failed_precondition")
	assert.NotContains(t, errOut, adminToken)

	for name, args := range map[string][]string{
		"no action":         {"domains"},
		"no dispute":        {"domains", "unknown"},
		"unknown action":    {"domains", "dispute", "frobnicate"},
		"no staff":          {"domains", "dispute", "list"},
		"bad status":        {"domains", "dispute", "list", "--staff", "s", "--status", "maybe"},
		"show no id":        {"domains", "dispute", "show", "--staff", "s"},
		"list with id":      {"domains", "dispute", "list", "--staff", "s", "dsp_1"},
		"resolve no choice": {"domains", "dispute", "resolve", "--staff", "s", "--reason", "r", "--ticket", "T", "dsp_1"},
		"resolve bad":       {"domains", "dispute", "resolve", "--staff", "s", "--decision", "maybe", "--reason", "r", "--ticket", "T", "dsp_1"},
		"resolve no reason": {"domains", "dispute", "resolve", "--staff", "s", "--decision", "reject", "--ticket", "T", "dsp_1"},
		"resolve no ticket": {"domains", "dispute", "resolve", "--staff", "s", "--decision", "reject", "--reason", "r", "dsp_1"},
	} {
		code, _, _ := runAdmin(t, env, args...)
		assert.Equal(t, ctl.ExitUsage, code, name)
	}
	code, out, _ := runAdmin(t, env, "domains", "help")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "resolve")
	code, out, _ = runAdmin(t, env, "domains", "dispute", "help")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "DISPUTE_STATE_CONFLICT")
	code, _, errOut = runAdmin(t, map[string]string{}, "domains", "dispute", "list", "--staff", "s")
	assert.Equal(t, ctl.ExitUsage, code)
	assert.Contains(t, errOut, "CONCORD_CORE_URL")
}

func disputeServer(t *testing.T, core *fakeAdminDisputes) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewAdminServiceHandler(core))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}
