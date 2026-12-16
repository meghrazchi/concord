package rpc_test

import (
	"context"
	"crypto/rand"
	"log/slog"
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
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credits"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// creditKeyAuth maps a bearer key to its principal.
type creditKeyAuth map[string]model.Principal

func (auth creditKeyAuth) Authenticate(_ context.Context, key string) (model.Principal, error) {
	principal, ok := auth[key]
	if !ok {
		return model.Principal{}, model.ErrUnauthenticated
	}
	return principal, nil
}

type creditStack struct {
	tenant corev1connect.CreditServiceClient
	admin  corev1connect.AdminServiceClient
	orgA   model.Organization
	orgB   model.Organization
}

const (
	readerKey = "reader-a"
	otherKey  = "reader-b"
	noScope   = "noscope-a"
)

func newCreditStack(t *testing.T, wired bool) *creditStack {
	t.Helper()
	epoch := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	clk := clock.NewManual(epoch)
	store := memory.New()
	newOrg := func(slug string) model.Organization {
		u, err := model.NewUUIDv7(epoch, rand.Reader)
		require.NoError(t, err)
		org := model.Organization{ID: model.NewOrgID(u), Slug: slug, Name: slug, TrustTier: model.TrustVerified, DailySendQuota: 2000, CreatedAt: epoch.Add(-time.Hour)}
		require.NoError(t, store.CreateOrganization(t.Context(), org))
		return org
	}
	orgA, orgB := newOrg("acme"), newOrg("globex")
	recorder := audit.NewRecorder(idgen.New(clk), clk)
	catalog, err := settings.New(settings.Deps{Settings: store, Orgs: store, Tx: store, Audit: recorder, Clock: clk})
	require.NoError(t, err)
	service, err := credits.New(credits.Deps{
		Tx: store, Credits: store.Stores().Credits, Orgs: store.Stores().Organizations, Settings: catalog, Audit: recorder, IDs: idgen.New(clk), Clock: clk,
	}, credits.Config{})
	require.NoError(t, err)
	adminAuth, err := rpc.NewServiceToken(rpc.AdminService, adminToken)
	require.NoError(t, err)
	principalOf := func(org model.Organization, scopes ...model.Scope) model.Principal {
		return model.Principal{OrgID: org.ID, CredentialID: model.NewCredentialID(model.UUID{1}), Kind: model.CredentialLive, Scopes: scopes}
	}
	log := slog.New(slog.DiscardHandler)
	admin := rpc.NewAdminHandler(nil, log)
	if wired {
		admin.WithCredits(service)
	}
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: creditKeyAuth{
			readerKey: principalOf(orgA, model.ScopeCreditsRead), otherKey: principalOf(orgB, model.ScopeCreditsRead), noScope: principalOf(orgA, model.ScopeSettingsRead),
		},
		AdminAuthenticator: adminAuth,
		Credits:            rpc.NewCreditHandler(service, log),
		Admin:              admin,
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &creditStack{
		tenant: corev1connect.NewCreditServiceClient(srv.Client(), srv.URL),
		admin:  corev1connect.NewAdminServiceClient(srv.Client(), srv.URL),
		orgA:   orgA, orgB: orgB,
	}
}

func (stack *creditStack) grant(t *testing.T, org model.Organization, amount int64, key string) *corev1.GrantCreditResponse {
	t.Helper()
	got, err := stack.admin.GrantCredit(t.Context(), withToken(&corev1.GrantCreditRequest{
		OrgId: string(org.ID), Amount: amount, Reason: "Goodwill after an outage", Ticket: "SUP-1", IdempotencyKey: key, StaffId: "staff_ada",
		ExpireTime: timestamppb.New(time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC)),
	}, adminToken))
	require.NoError(t, err)
	return got.Msg
}

func TestCreditService_organizationsReadOnlyTheirOwnLedger(t *testing.T) {
	t.Parallel()
	stack := newCreditStack(t, true)
	granted := stack.grant(t, stack.orgA, 1200, "a-1")
	assert.True(t, granted.GetCreated())
	assert.Equal(t, "gift", granted.GetEntry().GetKind())
	assert.Equal(t, int64(1200), granted.GetEntry().GetBalanceAfter())
	assert.NotNil(t, granted.GetEntry().GetExpireTime())

	got, err := stack.tenant.GetCredits(t.Context(), withToken(&corev1.GetCreditsRequest{}, readerKey))
	require.NoError(t, err)
	assert.Equal(t, int64(1200), got.Msg.GetBalance())
	assert.Equal(t, "usd", got.Msg.GetCurrency())
	assert.Equal(t, int64(1200), got.Msg.GetNextExpiryAmount())
	assert.NotNil(t, got.Msg.GetNextExpiryTime())

	listed, err := stack.tenant.ListCreditLedger(t.Context(), withToken(&corev1.ListCreditLedgerRequest{PageSize: 10}, readerKey))
	require.NoError(t, err)
	require.Len(t, listed.Msg.GetEntries(), 1)
	assert.Equal(t, granted.GetEntry().GetId(), listed.Msg.GetEntries()[0].GetId())
	assert.Equal(t, "staff", listed.Msg.GetEntries()[0].GetActorType())

	other, err := stack.tenant.GetCredits(t.Context(), withToken(&corev1.GetCreditsRequest{}, otherKey))
	require.NoError(t, err)
	assert.Zero(t, other.Msg.GetBalance(), "the other organization has nothing")
	assert.Nil(t, other.Msg.GetNextExpiryTime())
	otherList, err := stack.tenant.ListCreditLedger(t.Context(), withToken(&corev1.ListCreditLedgerRequest{}, otherKey))
	require.NoError(t, err)
	assert.Empty(t, otherList.Msg.GetEntries())

	_, err = stack.tenant.GetCredits(t.Context(), withToken(&corev1.GetCreditsRequest{}, noScope))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "settings:read is not credits:read")
	_, err = stack.tenant.ListCreditLedger(t.Context(), withToken(&corev1.ListCreditLedgerRequest{}, noScope))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = stack.tenant.GetCredits(t.Context(), withToken(&corev1.GetCreditsRequest{}, "unknown"))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = stack.tenant.ListCreditLedger(t.Context(), withToken(&corev1.ListCreditLedgerRequest{PageToken: "!"}, readerKey))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestAdminService_creditsAreStaffOnlyAndScopedToTheNamedOrganization(t *testing.T) {
	t.Parallel()
	stack := newCreditStack(t, true)
	granted := stack.grant(t, stack.orgA, 900, "a-1")
	repeated := stack.grant(t, stack.orgA, 900, "a-1")
	assert.False(t, repeated.GetCreated(), "a repeated key adds nothing")
	assert.Equal(t, granted.GetEntry().GetId(), repeated.GetEntry().GetId())

	staffLedger := func(org model.Organization) *corev1.ListOrganizationCreditLedgerResponse {
		got, err := stack.admin.ListOrganizationCreditLedger(t.Context(), withToken(&corev1.ListOrganizationCreditLedgerRequest{OrgId: string(org.ID), StaffId: "staff_ada"}, adminToken))
		require.NoError(t, err)
		return got.Msg
	}
	assert.Equal(t, int64(900), staffLedger(stack.orgA).GetBalance())
	assert.Empty(t, staffLedger(stack.orgB).GetEntries(), "the ledger of the other organization holds none of A's entries")

	reverseRequest := &corev1.ReverseCreditEntryRequest{
		OrgId: string(stack.orgB.ID), EntryId: granted.GetEntry().GetId(), Reason: "Granted by mistake", Ticket: "SUP-2", IdempotencyKey: "rev-b", StaffId: "staff_ada",
	}
	_, err := stack.admin.ReverseCreditEntry(t.Context(), withToken(reverseRequest, adminToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "an entry of A cannot be reversed by naming B")
	assert.Equal(t, int64(900), staffLedger(stack.orgA).GetBalance())

	reverseRequest.OrgId, reverseRequest.IdempotencyKey = string(stack.orgA.ID), "rev-a"
	reversed, err := stack.admin.ReverseCreditEntry(t.Context(), withToken(reverseRequest, adminToken))
	require.NoError(t, err)
	assert.Equal(t, "reversal", reversed.Msg.GetEntry().GetKind())
	assert.Equal(t, granted.GetEntry().GetId(), reversed.Msg.GetEntry().GetReverses())
	assert.Zero(t, staffLedger(stack.orgA).GetBalance())

	reverseRequest.IdempotencyKey = "rev-a-2"
	_, err = stack.admin.ReverseCreditEntry(t.Context(), withToken(reverseRequest, adminToken))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, string(reason.CreditEntryNotReversible), rejectionReason(t, err))

	_, err = stack.admin.GrantCredit(t.Context(), withToken(&corev1.GrantCreditRequest{
		OrgId: string(stack.orgA.ID), Amount: settings.DefaultMaxGiftCreditPerGrant + 1, Reason: "Too much", Ticket: "SUP-3", IdempotencyKey: "big", StaffId: "staff_ada",
	}, adminToken))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.Equal(t, string(reason.CreditGrantTooLarge), rejectionReason(t, err))
}

func TestAdminService_creditCallsRefuseWhatTheyMust(t *testing.T) {
	t.Parallel()
	stack := newCreditStack(t, true)
	ctx := t.Context()
	valid := func() *corev1.GrantCreditRequest {
		return &corev1.GrantCreditRequest{OrgId: string(stack.orgA.ID), Amount: 5, Reason: "Welcome", Ticket: "SUP-1", IdempotencyKey: "k", StaffId: "staff_ada"}
	}

	_, err := stack.admin.GrantCredit(ctx, withToken(valid(), "wrong"))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = stack.admin.GrantCredit(ctx, withToken(valid(), readerKey))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "an organization key is not the admin token")
	_, err = stack.admin.ReverseCreditEntry(ctx, withToken(&corev1.ReverseCreditEntryRequest{}, readerKey))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = stack.admin.ListOrganizationCreditLedger(ctx, withToken(&corev1.ListOrganizationCreditLedgerRequest{}, readerKey))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	badOrg := valid()
	badOrg.OrgId = "acme"
	_, err = stack.admin.GrantCredit(ctx, withToken(badOrg, adminToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	noStaff := valid()
	noStaff.StaffId = ""
	_, err = stack.admin.GrantCredit(ctx, withToken(noStaff, adminToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = stack.admin.ReverseCreditEntry(ctx, withToken(&corev1.ReverseCreditEntryRequest{OrgId: string(stack.orgA.ID), EntryId: "gift_1", StaffId: "staff_ada"}, adminToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = stack.admin.ReverseCreditEntry(ctx, withToken(&corev1.ReverseCreditEntryRequest{OrgId: "x", EntryId: "cre_x", StaffId: "staff_ada"}, adminToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = stack.admin.ListOrganizationCreditLedger(ctx, withToken(&corev1.ListOrganizationCreditLedgerRequest{OrgId: "x", StaffId: "staff_ada"}, adminToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	unwired := newCreditStack(t, false)
	_, err = unwired.admin.GrantCredit(ctx, withToken(&corev1.GrantCreditRequest{OrgId: string(unwired.orgA.ID), StaffId: "staff_ada"}, adminToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}
