package rpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/settings"
)

// fakeDisputes records what the admin handler passes to the use cases.
type fakeDisputes struct {
	staff    settings.Staff
	status   model.DisputeStatus
	after    model.DisputeID
	limit    int
	resolved domain.ResolveInput
	fail     error
}

var opened = time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)

func sampleDispute(status model.DisputeStatus) model.DomainDispute {
	return model.DomainDispute{
		ID: "dsp_01JE5Z3W3Q8V7K2N4M6P8R0T2V", OrgID: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2B", Name: "acme.test", Contact: "ada@acme.test",
		Token: "secrettoken", Status: status, CreatedAt: opened, ResolvedBy: "staff_ada", Reason: "proof", Ticket: "ABUSE-1",
	}
}

func (f *fakeDisputes) ListDisputes(_ context.Context, staff settings.Staff, status model.DisputeStatus, after model.DisputeID, limit int) ([]model.DomainDispute, model.DisputeID, error) {
	f.staff, f.status, f.after, f.limit = staff, status, after, limit
	return []model.DomainDispute{sampleDispute(model.DisputeOpen)}, "dsp_next", f.fail
}

func (f *fakeDisputes) GetDispute(_ context.Context, staff settings.Staff, _ model.DisputeID) (domain.DisputeView, error) {
	f.staff = staff
	return domain.DisputeView{
		Dispute: sampleDispute(model.DisputeOpen), DomainExists: true, DomainStatus: model.DomainActive, DomainVerified: true,
		OwnerOrgID: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A", OpenerEvidence: domain.EvidenceMissing, OwnerEvidence: domain.EvidenceVerified,
	}, f.fail
}

func (f *fakeDisputes) ResolveDispute(_ context.Context, staff settings.Staff, in domain.ResolveInput) (model.DomainDispute, error) {
	f.staff, f.resolved = staff, in
	return sampleDispute(in.Decision.Status()), f.fail
}

func disputeAdmin(t *testing.T, uc rpc.StaffDisputeUseCases) corev1connect.AdminServiceClient {
	t.Helper()
	adminAuth, err := rpc.NewServiceToken(rpc.AdminService, adminToken)
	require.NoError(t, err)
	mux := http.NewServeMux()
	handler := rpc.NewAdminHandler(nil, nil)
	if uc != nil {
		handler.WithDomainDisputes(uc)
	}
	require.NoError(t, rpc.Mount(mux, rpc.Services{Authenticator: tenantAuth{}, AdminAuthenticator: adminAuth, Admin: handler}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewAdminServiceClient(srv.Client(), srv.URL)
}

func TestStaffListsShowsAndResolvesDisputes(t *testing.T) {
	t.Parallel()
	fake := &fakeDisputes{}
	admin := disputeAdmin(t, fake)
	ctx := t.Context()

	listed, err := admin.ListDomainDisputes(ctx, withToken(&corev1.ListDomainDisputesRequest{
		StaffId: "staff_ada", Status: corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_OPEN, PageSize: 5, PageToken: "dsp_prev",
	}, adminToken))
	require.NoError(t, err)
	assert.Equal(t, "staff_ada", fake.staff.ID)
	assert.Equal(t, model.DisputeOpen, fake.status)
	assert.Equal(t, model.DisputeID("dsp_prev"), fake.after)
	assert.Equal(t, 5, fake.limit)
	require.Len(t, listed.Msg.GetDisputes(), 1)
	row := listed.Msg.GetDisputes()[0]
	assert.Equal(t, "org_01JE5Z3W3Q8V7K2N4M6P8R0T2B", row.GetOrgId())
	assert.Equal(t, "ada@acme.test", row.GetContact())
	assert.Equal(t, corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_OPEN, row.GetDispute().GetStatus())
	assert.Equal(t, "dsp_next", listed.Msg.GetNextPageToken())
	assert.NotContains(t, listed.Msg.String(), "secrettoken", "the token is the opener's evidence, never listed")

	_, err = admin.ListDomainDisputes(ctx, withToken(&corev1.ListDomainDisputesRequest{StaffId: "staff_ada"}, adminToken))
	require.NoError(t, err)
	assert.Empty(t, fake.status, "unspecified lists every status")

	shown, err := admin.GetDomainDispute(ctx, withToken(&corev1.GetDomainDisputeRequest{DisputeId: "dsp_01JE5Z3W3Q8V7K2N4M6P8R0T2V", StaffId: "staff_ada"}, adminToken))
	require.NoError(t, err)
	assert.True(t, shown.Msg.GetDomainExists())
	assert.True(t, shown.Msg.GetDomainVerified())
	assert.Equal(t, corev1.DomainStatus_DOMAIN_STATUS_ACTIVE, shown.Msg.GetDomainStatus())
	assert.Equal(t, corev1.DisputeEvidence_DISPUTE_EVIDENCE_MISSING, shown.Msg.GetOpenerEvidence())
	assert.Equal(t, corev1.DisputeEvidence_DISPUTE_EVIDENCE_VERIFIED, shown.Msg.GetOwnerEvidence())
	assert.Equal(t, "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A", shown.Msg.GetOwnerOrgId())

	for decision, want := range map[corev1.DisputeDecision]model.DisputeDecision{
		corev1.DisputeDecision_DISPUTE_DECISION_TRANSFER:    model.DecisionTransfer,
		corev1.DisputeDecision_DISPUTE_DECISION_REJECT:      model.DecisionReject,
		corev1.DisputeDecision_DISPUTE_DECISION_UNSPECIFIED: "",
	} {
		resolved, err := admin.ResolveDomainDispute(ctx, withToken(&corev1.ResolveDomainDisputeRequest{
			DisputeId: "dsp_01JE5Z3W3Q8V7K2N4M6P8R0T2V", Decision: decision, Reason: "proof", Ticket: "ABUSE-1", StaffId: "staff_ada",
		}, adminToken))
		require.NoError(t, err)
		assert.Equal(t, want, fake.resolved.Decision)
		assert.Equal(t, "ABUSE-1", resolved.Msg.GetDispute().GetTicket())
		assert.Equal(t, "proof", fake.resolved.Reason)
	}
}

func TestStaffDisputeRPCsRefuseBadCallers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	admin := disputeAdmin(t, &fakeDisputes{})
	_, err := admin.ListDomainDisputes(ctx, withToken(&corev1.ListDomainDisputesRequest{StaffId: "s"}, "wrong"))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "a tenant key or wrong token cannot reach staff RPCs")

	for name, call := range map[string]func() error{
		"get bad id": func() error {
			_, err := admin.GetDomainDispute(ctx, withToken(&corev1.GetDomainDisputeRequest{DisputeId: "nope", StaffId: "s"}, adminToken))
			return err
		},
		"resolve bad id": func() error {
			_, err := admin.ResolveDomainDispute(ctx, withToken(&corev1.ResolveDomainDisputeRequest{DisputeId: "nope", StaffId: "s"}, adminToken))
			return err
		},
	} {
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(call()), name)
	}

	failing := disputeAdmin(t, &fakeDisputes{fail: model.ErrNotFound})
	_, err = failing.ListDomainDisputes(ctx, withToken(&corev1.ListDomainDisputesRequest{StaffId: "s"}, adminToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = failing.GetDomainDispute(ctx, withToken(&corev1.GetDomainDisputeRequest{DisputeId: "dsp_01JE5Z3W3Q8V7K2N4M6P8R0T2V", StaffId: "s"}, adminToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = failing.ResolveDomainDispute(ctx, withToken(&corev1.ResolveDomainDisputeRequest{DisputeId: "dsp_01JE5Z3W3Q8V7K2N4M6P8R0T2V", StaffId: "s"}, adminToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	unwired := disputeAdmin(t, nil)
	_, err = unwired.ListDomainDisputes(ctx, withToken(&corev1.ListDomainDisputesRequest{StaffId: "s"}, adminToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "without the dispute store the RPCs answer NOT_FOUND")
}
