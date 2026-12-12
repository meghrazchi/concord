package rpc_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestIdentUpdateDomainPausesAndResumes(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	seeded := stack.seedA()
	ctx := t.Context()
	paused, resumed := true, false

	got, err := stack.domains.UpdateDomain(ctx, identAuthed(stack.adminA, &corev1.UpdateDomainRequest{DomainId: seeded.domainID, Paused: &paused}))
	require.NoError(t, err)
	assert.Equal(t, corev1.DomainStatus_DOMAIN_STATUS_PAUSED, got.Msg.GetDomain().GetStatus())

	got, err = stack.domains.UpdateDomain(ctx, identAuthed(stack.adminA, &corev1.UpdateDomainRequest{DomainId: seeded.domainID, Paused: &resumed}))
	require.NoError(t, err)
	assert.Equal(t, corev1.DomainStatus_DOMAIN_STATUS_PENDING, got.Msg.GetDomain().GetStatus(), "its records are not published")

	_, err = stack.domains.UpdateDomain(ctx, identAuthed(stack.adminA, &corev1.UpdateDomainRequest{DomainId: seeded.domainID}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "an empty update is refused")
}

func TestIdentUpdateDomainSwitchesTheDKIMMode(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	seeded := stack.seedA()
	ctx := t.Context()
	direct, delegated := corev1.DKIMMode_DKIM_MODE_DIRECT, corev1.DKIMMode_DKIM_MODE_DELEGATED

	got, err := stack.domains.GetDomain(ctx, identAuthed(stack.adminA, &corev1.GetDomainRequest{DomainId: seeded.domainID}))
	require.NoError(t, err)
	assert.Equal(t, corev1.DKIMMode_DKIM_MODE_DIRECT, got.Msg.GetDomain().GetDkimMode(), "this platform has no _dk zone: domains publish directly")

	updated, err := stack.domains.UpdateDomain(ctx, identAuthed(stack.adminA, &corev1.UpdateDomainRequest{DomainId: seeded.domainID, DkimMode: &direct}))
	require.NoError(t, err)
	assert.Equal(t, corev1.DKIMMode_DKIM_MODE_DIRECT, updated.Msg.GetDomain().GetDkimMode())

	_, err = stack.domains.UpdateDomain(ctx, identAuthed(stack.adminA, &corev1.UpdateDomainRequest{DomainId: seeded.domainID, DkimMode: &delegated}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "delegated DKIM needs the platform's _dk zone")

	unspecified := corev1.DKIMMode_DKIM_MODE_UNSPECIFIED
	_, err = stack.domains.UpdateDomain(ctx, identAuthed(stack.adminA, &corev1.UpdateDomainRequest{DomainId: seeded.domainID, DkimMode: &unspecified}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "an unknown mode is refused")
}

func TestIdentDeleteDomainRevokesItsCredentials(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	seeded := stack.seedA()
	ctx := t.Context()

	bound, err := stack.credentials.CreateCredential(ctx, identAuthed(stack.adminA, &corev1.CreateCredentialRequest{
		Name: "bound", Kind: corev1.CredentialKind_CREDENTIAL_KIND_LIVE, Scopes: []string{"send:tx"}, DomainId: seeded.domainID,
	}))
	require.NoError(t, err)
	secret := bound.Msg.GetSecret()
	_, err = stack.creds.Authenticate(ctx, secret)
	require.NoError(t, err, "the bound key authenticates before the delete (and is cached)")

	_, err = stack.domains.DeleteDomain(ctx, identAuthed(stack.adminB, &corev1.DeleteDomainRequest{DomainId: seeded.domainID}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "another tenant cannot delete it")

	_, err = stack.domains.DeleteDomain(ctx, identAuthed(stack.adminA, &corev1.DeleteDomainRequest{DomainId: seeded.domainID}))
	require.NoError(t, err)

	_, err = stack.domains.GetDomain(ctx, identAuthed(stack.adminA, &corev1.GetDomainRequest{DomainId: seeded.domainID}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = stack.creds.Authenticate(ctx, secret)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the cached key stops working at once")
}

func TestIdentDeleteDomainIsRefusedWhileInUse(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	seeded := stack.seedA()
	ctx := t.Context()
	id, err := model.ParseDomainID(seeded.domainID)
	require.NoError(t, err)
	require.NoError(t, stack.store.Stores().Inbox.CreateMailbox(ctx, stack.orgA, model.Mailbox{
		ID: model.NewMailboxID(model.UUID{7}), OrgID: stack.orgA, DomainID: id, LocalPart: "ana",
		QuotaBytes: model.DefaultMailboxQuota, Active: true, Status: model.MailboxProvisioning, CreatedAt: identEpoch, UpdatedAt: identEpoch,
	}))

	_, err = stack.domains.DeleteDomain(ctx, identAuthed(stack.adminA, &corev1.DeleteDomainRequest{DomainId: seeded.domainID}))
	identRequireReason(t, err, reason.DomainInUse)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

func TestIdentDomainLifecycleNeedsDNSWrite(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	seeded := stack.seedA()
	readOnly, _ := stack.createKey(stack.adminA, "dns:read")
	ctx := t.Context()
	paused := true

	_, err := stack.domains.UpdateDomain(ctx, identAuthed(readOnly, &corev1.UpdateDomainRequest{DomainId: seeded.domainID, Paused: &paused}))
	identRequireReason(t, err, reason.UnauthorizedScope)
	_, err = stack.domains.DeleteDomain(ctx, identAuthed(readOnly, &corev1.DeleteDomainRequest{DomainId: seeded.domainID}))
	identRequireReason(t, err, reason.UnauthorizedScope)
	_, err = stack.domains.DeleteDomain(ctx, identAuthed("", &corev1.DeleteDomainRequest{DomainId: seeded.domainID}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

func TestIdentUpdateDomainSetsBIMIAndExplainsItsAbsenceFromThePlan(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	seeded := stack.seedA()
	ctx := t.Context()
	logo, certificate := "https://brand.example.com/logo.svg", "https://brand.example.com/vmc.pem"

	updated, err := stack.domains.UpdateDomain(ctx, identAuthed(stack.adminA, &corev1.UpdateDomainRequest{
		DomainId: seeded.domainID, BimiLogoUrl: &logo, BimiCertificateUrl: &certificate,
	}))
	require.NoError(t, err)
	assert.Equal(t, logo, updated.Msg.GetDomain().GetBimiLogoUrl())
	assert.Equal(t, certificate, updated.Msg.GetDomain().GetBimiCertificateUrl())

	plan, err := stack.domains.GetDNSPlan(ctx, identAuthed(stack.adminA, &corev1.GetDNSPlanRequest{DomainId: seeded.domainID}))
	require.NoError(t, err)
	assert.Contains(t, plan.Msg.GetBimiNotice(), "BIMI is withheld", "DMARC is not observed yet")
	for _, record := range plan.Msg.GetRecords() {
		assert.NotEqual(t, corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_BIMI, record.GetPurpose())
	}

	insecure := "http://brand.example.com/logo.svg"
	_, err = stack.domains.UpdateDomain(ctx, identAuthed(stack.adminA, &corev1.UpdateDomainRequest{DomainId: seeded.domainID, BimiLogoUrl: &insecure}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "only https URLs are accepted")

	_, err = stack.domains.UpdateDomain(ctx, identAuthed(stack.adminB, &corev1.UpdateDomainRequest{DomainId: seeded.domainID, BimiLogoUrl: &logo}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "another tenant cannot change it")
}
