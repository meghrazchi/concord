package rpc_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/idgen"
	keysmem "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/organization"
	rlmem "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var adminToken = strings.Repeat("a", 32)

const memberPassword = "correct horse battery"

// orgStack is the console, organization and admin services over one memory
// store and the real credential service, so a suspension can be seen ending
// an authenticated key.
type orgStack struct {
	identity corev1connect.IdentityServiceClient
	orgs     corev1connect.OrganizationServiceClient
	admin    corev1connect.AdminServiceClient
	creds    *credential.Service
	store    *memory.Store
	clock    *clock.Manual
	mail     *inbox
}

func newOrgStack(t *testing.T) *orgStack {
	t.Helper()
	clk := clock.NewManual(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	store := memory.New()
	keys, err := keysmem.New(nil)
	require.NoError(t, err)
	ids := idgen.New(clk)
	rec := audit.NewRecorder(ids, clk)
	box := &inbox{}
	params := credential.Params{Memory: 64, Time: 1, Threads: 1}
	identities, err := identity.New(identity.Deps{
		Store: memory.NewIdentity(store.Stores().Organizations),
		Tx:    store, Audit: rec, Keys: keys, Limiter: rlmem.New(clk), Mailer: box, IDs: ids, Clock: clk,
		Logger: slog.New(slog.DiscardHandler), Spawn: func(step func()) { step() },
	}, identity.Config{Argon2: params})
	require.NoError(t, err)
	creds, err := credential.New(credential.Deps{
		Credentials: store.Stores().Credentials, Organizations: store.Stores().Organizations, Domains: store.Stores().Domains,
		Idempotency: store.Stores().Idempotency, Tx: store, Keys: keys, IDs: ids, Clock: clk, Audit: rec,
		Logger: slog.New(slog.DiscardHandler), Config: credential.Config{Argon2: params},
	})
	require.NoError(t, err)
	orgSvc, err := organization.New(organization.Deps{Tx: store, Audit: rec, Clock: clk, Invalidator: creds})
	require.NoError(t, err)

	auditLog, err := audit.NewService(audit.Deps{
		Tx: store, Idempotency: store.Stores().Idempotency, IDs: ids, Clock: clk, Events: store.Stores().Audit,
	})
	require.NoError(t, err)

	console, err := rpc.NewServiceToken(rpc.ConsoleService, consoleToken)
	require.NoError(t, err)
	admin, err := rpc.NewServiceToken(rpc.AdminService, adminToken)
	require.NoError(t, err)
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: creds, ConsoleAuthenticator: console, AdminAuthenticator: admin,
		Identity:     rpc.NewConsoleHandler(identities, nil),
		Organization: rpc.NewOrganizationHandler(orgSvc, identities, nil),
		Admin:        rpc.NewAdminHandler(orgSvc, nil).WithAudit(auditLog),
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &orgStack{
		identity: corev1connect.NewIdentityServiceClient(srv.Client(), srv.URL),
		orgs:     corev1connect.NewOrganizationServiceClient(srv.Client(), srv.URL),
		admin:    corev1connect.NewAdminServiceClient(srv.Client(), srv.URL),
		creds:    creds, store: store, clock: clk, mail: box,
	}
}

// signUp registers a verified user and returns a session token.
func (stack *orgStack) signUp(t *testing.T, email string) string {
	t.Helper()
	ctx := t.Context()
	_, err := stack.identity.SignUp(ctx, withToken(&corev1.SignUpRequest{Email: email, Password: memberPassword}, consoleToken))
	require.NoError(t, err)
	_, err = stack.identity.VerifyEmail(ctx, withToken(&corev1.VerifyEmailRequest{Token: stack.mail.token(t, email)}, consoleToken))
	require.NoError(t, err)
	res, err := stack.identity.Login(ctx, withToken(&corev1.LoginRequest{Email: email, Password: memberPassword}, consoleToken))
	require.NoError(t, err)
	return res.Msg.GetSession().GetToken()
}

// team creates organization "acme" owned by a new owner, with a developer
// and an outsider who is in no organization. It returns their sessions.
func (stack *orgStack) team(t *testing.T) (orgID, owner, developer, outsider string) {
	t.Helper()
	ctx := t.Context()
	owner = stack.signUp(t, "owner@example.com")
	developer = stack.signUp(t, "dev@example.com")
	outsider = stack.signUp(t, "outsider@example.com")
	created, err := stack.identity.CreateOrganization(ctx, withToken(&corev1.CreateOrganizationRequest{SessionToken: owner, Slug: "acme", Name: "Acme"}, consoleToken))
	require.NoError(t, err)
	orgID = created.Msg.GetMembership().GetOrgId()
	_, err = stack.identity.CreateInvitation(ctx, withToken(&corev1.CreateInvitationRequest{SessionToken: owner, OrgId: orgID, Email: "dev@example.com", Role: "developer"}, consoleToken))
	require.NoError(t, err)
	_, err = stack.identity.AcceptInvitation(ctx, withToken(&corev1.AcceptInvitationRequest{SessionToken: developer, Token: stack.mail.token(t, "dev@example.com")}, consoleToken))
	require.NoError(t, err)
	return orgID, owner, developer, outsider
}

// key issues an API key of the organization and returns its secret.
func (stack *orgStack) key(t *testing.T, orgID string) string {
	t.Helper()
	admin := model.Principal{OrgID: model.OrgID(orgID), CredentialID: "key_seed", Kind: model.CredentialLive, Scopes: model.AllScopes()}
	created, err := stack.creds.Create(t.Context(), admin, credential.CreateInput{Name: "key", Kind: model.CredentialLive, Scopes: []string{"send:tx"}})
	require.NoError(t, err)
	return created.Secret
}

func TestOrganizationServiceAuthorization(t *testing.T) {
	t.Parallel()
	stack := newOrgStack(t)
	orgID, owner, developer, outsider := stack.team(t)
	ctx := t.Context()
	newName := "Acme Inc"

	for name, token := range map[string]string{"none": "", "admin token": adminToken, "tenant key": "concord_live_abc"} {
		_, err := stack.orgs.GetOrganization(ctx, withToken(&corev1.GetOrganizationRequest{SessionToken: owner, OrgId: orgID}, token))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
	}

	got, err := stack.orgs.GetOrganization(ctx, withToken(&corev1.GetOrganizationRequest{SessionToken: developer, OrgId: orgID}, consoleToken))
	require.NoError(t, err)
	assert.Equal(t, "acme", got.Msg.GetOrganization().GetSlug())

	_, err = stack.orgs.UpdateOrganization(ctx, withToken(&corev1.UpdateOrganizationRequest{SessionToken: developer, OrgId: orgID, Name: &newName}, consoleToken))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "a developer cannot update the organization")
	_, err = stack.orgs.UpdateOrganization(ctx, withToken(&corev1.UpdateOrganizationRequest{SessionToken: outsider, OrgId: orgID, Name: &newName}, consoleToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a non-member learns nothing")
	_, err = stack.orgs.GetOrganization(ctx, withToken(&corev1.GetOrganizationRequest{SessionToken: outsider, OrgId: orgID}, consoleToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	days := int32(7)
	updated, err := stack.orgs.UpdateOrganization(ctx, withToken(&corev1.UpdateOrganizationRequest{
		SessionToken: owner, OrgId: orgID, Name: &newName, TxBodyPurgeDays: &days,
		Client: &corev1.ClientInfo{RequestId: "req-1"},
	}, consoleToken))
	require.NoError(t, err)
	assert.Equal(t, "Acme Inc", updated.Msg.GetOrganization().GetName())
	assert.Equal(t, int32(7), updated.Msg.GetOrganization().GetTxBodyPurgeDays())

	tooMany := int32(91)
	_, err = stack.orgs.UpdateOrganization(ctx, withToken(&corev1.UpdateOrganizationRequest{SessionToken: owner, OrgId: orgID, TxBodyPurgeDays: &tooMany}, consoleToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = stack.orgs.UpdateOrganization(ctx, withToken(&corev1.UpdateOrganizationRequest{SessionToken: owner, OrgId: "not-an-org"}, consoleToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestOrganizationDeletionIsForTheOwnerAndLocksAtOnce(t *testing.T) {
	t.Parallel()
	stack := newOrgStack(t)
	orgID, owner, developer, outsider := stack.team(t)
	ctx := t.Context()
	secret := stack.key(t, orgID)
	_, err := stack.creds.Authenticate(ctx, secret)
	require.NoError(t, err, "the key works before the deletion request")

	del := func(session, slug string) error {
		_, err := stack.orgs.DeleteOrganization(ctx, withToken(&corev1.DeleteOrganizationRequest{SessionToken: session, OrgId: orgID, ConfirmSlug: slug}, consoleToken))
		return err
	}
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(del(developer, "acme")))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(del(outsider, "acme")))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(del(owner, "wrong")), "the slug confirms")
	_, err = stack.creds.Authenticate(ctx, secret)
	require.NoError(t, err, "refused requests change nothing")

	res, err := stack.orgs.DeleteOrganization(ctx, withToken(&corev1.DeleteOrganizationRequest{SessionToken: owner, OrgId: orgID, ConfirmSlug: "acme"}, consoleToken))
	require.NoError(t, err)
	assert.Equal(t, stack.clock.Now().Add(model.DeletionGracePeriod).UTC(), res.Msg.GetOrganization().GetPurgeTime().AsTime())

	_, err = stack.creds.Authenticate(ctx, secret)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the cached key stops working at once")

	// The owner can no longer change the organization; staff can restore it.
	name := "New"
	_, err = stack.orgs.UpdateOrganization(ctx, withToken(&corev1.UpdateOrganizationRequest{SessionToken: owner, OrgId: orgID, Name: &name}, consoleToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	_, err = stack.admin.RestoreOrganization(ctx, withToken(&corev1.RestoreOrganizationRequest{OrgId: orgID}, adminToken))
	require.NoError(t, err)
	_, err = stack.creds.Authenticate(ctx, secret)
	require.NoError(t, err, "the key works again after the restore")

	stack.clock.Advance(time.Hour)
	require.NoError(t, del(owner, "acme"))
	stack.clock.Advance(model.DeletionGracePeriod)
	_, err = stack.admin.RestoreOrganization(ctx, withToken(&corev1.RestoreOrganizationRequest{OrgId: orgID}, adminToken))
	assert.Equal(t, connect.CodeAlreadyExists, connect.CodeOf(err), "no restore once the grace period has ended")
}

func TestAdminServiceSuspendsAndResumes(t *testing.T) {
	t.Parallel()
	stack := newOrgStack(t)
	orgID, owner, _, _ := stack.team(t)
	ctx := t.Context()
	secret := stack.key(t, orgID)
	_, err := stack.creds.Authenticate(ctx, secret)
	require.NoError(t, err)

	for name, token := range map[string]string{"none": "", "console token": consoleToken, "tenant key": secret} {
		_, err := stack.admin.SuspendOrganization(ctx, withToken(&corev1.SuspendOrganizationRequest{OrgId: orgID, Code: corev1.SuspensionCode_SUSPENSION_CODE_ABUSE}, token))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
	}
	_, err = stack.creds.Authenticate(ctx, secret)
	require.NoError(t, err, "refused calls suspend nothing")

	_, err = stack.admin.SuspendOrganization(ctx, withToken(&corev1.SuspendOrganizationRequest{OrgId: orgID}, adminToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "a code is required")
	_, err = stack.admin.SuspendOrganization(ctx, withToken(&corev1.SuspendOrganizationRequest{OrgId: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A", Code: corev1.SuspensionCode_SUSPENSION_CODE_ABUSE}, adminToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	res, err := stack.admin.SuspendOrganization(ctx, withToken(&corev1.SuspendOrganizationRequest{
		OrgId: orgID, Code: corev1.SuspensionCode_SUSPENSION_CODE_PAYMENT, RequestId: "req-9",
	}, adminToken))
	require.NoError(t, err)
	assert.True(t, res.Msg.GetOrganization().GetSuspended())
	_, err = stack.creds.Authenticate(ctx, secret)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "a suspension ends the cached authentication at once")

	got, err := stack.orgs.GetOrganization(ctx, withToken(&corev1.GetOrganizationRequest{SessionToken: owner, OrgId: orgID}, consoleToken))
	require.NoError(t, err)
	assert.True(t, got.Msg.GetOrganization().GetSuspended(), "members see why they are locked out")

	_, err = stack.admin.ResumeOrganization(ctx, withToken(&corev1.ResumeOrganizationRequest{OrgId: orgID}, adminToken))
	require.NoError(t, err)
	_, err = stack.creds.Authenticate(ctx, secret)
	require.NoError(t, err)

	page, err := stack.store.Stores().Audit.ListAudit(ctx, model.OrgID(orgID), model.AuditFilter{}, model.PageRequest{Size: 100})
	require.NoError(t, err)
	actions := map[string]string{}
	for i := range page.Items {
		actions[page.Items[i].Action] = page.Items[i].ActorID
	}
	assert.Equal(t, rpc.AdminService, actions["organization.suspend.payment"], "staff actions name the service")
	assert.Equal(t, rpc.AdminService, actions["organization.resume"])
}

func TestAdminAndOrganizationMountsNeedTheirAuthenticators(t *testing.T) {
	t.Parallel()
	require.Error(t, rpc.Mount(http.NewServeMux(), rpc.Services{Authenticator: tenantAuth{}, Admin: rpc.NewAdminHandler(nil, nil)}))
	require.Error(t, rpc.Mount(http.NewServeMux(), rpc.Services{Authenticator: tenantAuth{}, Organization: rpc.NewOrganizationHandler(nil, nil, nil)}))
}

func TestAdminListsTheAuditLogAndAnAccountIsErased(t *testing.T) {
	t.Parallel()
	stack := newOrgStack(t)
	ctx := t.Context()
	orgID, owner, developer, _ := stack.team(t)

	_, err := stack.identity.EraseAccount(ctx, withToken(&corev1.EraseAccountRequest{
		SessionToken: owner, ConfirmEmail: "owner@example.com", CurrentPassword: memberPassword,
	}, consoleToken))
	require.Error(t, err, "the only owner cannot be erased")
	_, err = stack.identity.EraseAccount(ctx, withToken(&corev1.EraseAccountRequest{
		SessionToken: developer, ConfirmEmail: "dev@example.com", CurrentPassword: memberPassword,
	}, consoleToken))
	require.NoError(t, err)

	request := &corev1.ListAuditEventsRequest{
		StaffId: "staff_1", OrganizationId: orgID, Filter: &corev1.AuditFilter{Action: "identity.account_erase"},
	}
	res, err := stack.admin.ListAuditEvents(ctx, withToken(request, adminToken))
	require.NoError(t, err)
	require.Len(t, res.Msg.GetEvents(), 1)
	assert.Equal(t, orgID, res.Msg.GetEvents()[0].GetOrganizationId())

	all, err := stack.admin.ListAuditEvents(ctx, withToken(&corev1.ListAuditEventsRequest{StaffId: "staff_1"}, adminToken))
	require.NoError(t, err)
	assert.NotEmpty(t, all.Msg.GetEvents())

	_, err = stack.admin.ListAuditEvents(ctx, withToken(request, consoleToken))
	require.Error(t, err, "only the staff identity reads every organization")
	_, err = stack.admin.ListAuditEvents(ctx, withToken(&corev1.ListAuditEventsRequest{OrganizationId: "nope"}, adminToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}
