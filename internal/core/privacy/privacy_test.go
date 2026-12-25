package privacy_test

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/privacy"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// failingBlobs cannot store anything.
type failingBlobs struct{ ports.BlobStore }

func (failingBlobs) Put(context.Context, model.OrgID, string, io.Reader, int64) (int64, error) {
	return 0, model.ErrUnavailable
}

type fixture struct {
	store   *memory.Store
	clk     *clock.Manual
	blobs   ports.BlobStore
	service *privacy.Service
	runner  *privacy.Runner
	org     model.OrgID
	admin   model.Principal
}

func newFixture(t *testing.T, blobs ports.BlobStore) *fixture {
	t.Helper()
	clk := clock.NewManual(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	store := memory.New()
	ids := idgen.New(clk)
	recorder := audit.NewRecorder(ids, clk)
	stores := store.Stores()
	uuid, err := ids.NewUUID()
	require.NoError(t, err)
	org := model.NewOrgID(uuid)
	require.NoError(t, stores.Organizations.CreateOrganization(t.Context(), model.Organization{ID: org, Slug: "acme", Name: "Acme", CreatedAt: clk.Now()}))

	service, err := privacy.NewService(privacy.Deps{Tx: store, Exports: stores.Privacy, Blobs: blobs, IDs: ids, Clock: clk, Audit: recorder})
	require.NoError(t, err)
	runner, err := privacy.NewRunner(privacy.RunnerDeps{Tx: store, Exports: stores.Privacy, Blobs: blobs, Clock: clk, Audit: recorder})
	require.NoError(t, err)
	return &fixture{
		store: store, clk: clk, blobs: blobs, service: service, runner: runner, org: org,
		admin: model.Principal{OrgID: org, CredentialID: "key_admin", Kind: model.CredentialLive, Scopes: []model.Scope{model.ScopePrivacyExport}},
	}
}

func (f *fixture) run(t *testing.T) int {
	t.Helper()
	n, err := f.runner.RunOnce(t.Context())
	require.NoError(t, err)
	return n
}

func (f *fixture) actions(t *testing.T) []string {
	t.Helper()
	page, err := f.store.Stores().Audit.ListAudit(t.Context(), f.org, model.AuditFilter{Action: "privacy."}, model.PageRequest{Size: 100})
	require.NoError(t, err)
	actions := make([]string, 0, len(page.Items))
	for i := range page.Items {
		actions = append(actions, page.Items[i].Action)
	}
	return actions
}

func files(t *testing.T, content []byte) []string {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
	require.NoError(t, err)
	names := make([]string, 0, len(archive.File))
	for _, file := range archive.File {
		names = append(names, file.Name)
	}
	return names
}

func TestExportLifecycle(t *testing.T) {
	t.Parallel()
	rig := newFixture(t, blobmemory.New())
	ctx := t.Context()

	created, err := rig.service.Create(ctx, rig.admin, model.ExportOrganization)
	require.NoError(t, err)
	assert.Equal(t, model.ExportPending, created.Status)
	again, err := rig.service.Create(ctx, rig.admin, model.ExportOrganization)
	require.NoError(t, err)
	assert.Equal(t, created.ID, again.ID, "a pending export is not duplicated")
	_, _, err = rig.service.Download(ctx, rig.admin, string(created.ID))
	require.ErrorIs(t, err, model.ErrConflict)

	assert.Equal(t, 1, rig.run(t))
	export, content, err := rig.service.Download(ctx, rig.admin, string(created.ID))
	require.NoError(t, err)
	assert.Equal(t, int64(len(content)), export.SizeBytes)
	assert.Subset(t, files(t, content), []string{"organization.json", "audit_log.json", "api_keys.json", "suppressions.json"})

	rig.clk.Advance(model.ExportLifetime + time.Second)
	_, _, err = rig.service.Download(ctx, rig.admin, string(created.ID))
	require.ErrorIs(t, err, model.ErrNotFound, "an expired archive is not served, even before it is deleted")
	assert.Equal(t, 1, rig.run(t))
	_, err = rig.blobs.Get(ctx, rig.org, export.BlobKey)
	require.ErrorIs(t, err, model.ErrNotFound)
	gone, err := rig.service.Get(ctx, rig.admin, string(created.ID))
	require.NoError(t, err)
	assert.Equal(t, model.ExportExpired, gone.Status)
	assert.ElementsMatch(t, []string{
		privacy.ActionExportRequest, privacy.ActionExportDone, privacy.ActionExportDownload, privacy.ActionExportExpired,
	}, rig.actions(t))
}

func TestExportPermissions(t *testing.T) {
	t.Parallel()
	rig := newFixture(t, blobmemory.New())
	ctx := t.Context()
	viewer := model.Principal{OrgID: rig.org, Kind: model.CredentialSession, UserID: "usr_viewer", CredentialID: "key_viewer"}
	sendKey := model.Principal{OrgID: rig.org, CredentialID: "key_send", Kind: model.CredentialLive}

	_, err := rig.service.Create(ctx, sendKey, model.ExportOrganization)
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = rig.service.Create(ctx, viewer, model.ExportOrganization)
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = rig.service.Create(ctx, rig.admin, model.ExportUser)
	require.ErrorIs(t, err, model.ErrPermissionDenied, "a key is not a person")
	_, err = rig.service.Create(ctx, rig.admin, "everything")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = rig.service.List(ctx, sendKey, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)

	organizationExport, err := rig.service.Create(ctx, rig.admin, model.ExportOrganization)
	require.NoError(t, err)
	own, err := rig.service.Create(ctx, viewer, model.ExportUser)
	require.NoError(t, err)
	_, err = rig.service.Get(ctx, viewer, string(organizationExport.ID))
	require.ErrorIs(t, err, model.ErrNotFound)
	page, err := rig.service.List(ctx, viewer, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, own.ID, page.Items[0].ID)

	assert.Equal(t, 2, rig.run(t))
	_, content, err := rig.service.Download(ctx, viewer, string(own.ID))
	require.NoError(t, err)
	assert.NotContains(t, files(t, content), "api_keys.json", "a person's export holds only their own data")
}

func TestExportFailsAfterItsAttempts(t *testing.T) {
	t.Parallel()
	rig := newFixture(t, failingBlobs{blobmemory.New()})
	ctx := t.Context()
	created, err := rig.service.Create(ctx, rig.admin, model.ExportOrganization)
	require.NoError(t, err)

	assert.Equal(t, 1, rig.run(t))
	assert.Equal(t, 0, rig.run(t), "a failed attempt waits for its lease to pass")
	for range 3 {
		rig.clk.Advance(time.Hour)
		rig.run(t)
	}
	failed, err := rig.service.Get(ctx, rig.admin, string(created.ID))
	require.NoError(t, err)
	assert.Equal(t, model.ExportFailed, failed.Status)
	assert.Equal(t, model.ExportFailureInternal, failed.FailureCode)
}

func TestConstructorsRequireTheirDependencies(t *testing.T) {
	t.Parallel()
	_, err := privacy.NewService(privacy.Deps{})
	require.Error(t, err)
	_, err = privacy.NewRunner(privacy.RunnerDeps{})
	require.Error(t, err)
}

func TestUserExportHoldsTheAccount(t *testing.T) {
	t.Parallel()
	rig := newFixture(t, blobmemory.New())
	ctx := t.Context()
	stores := rig.store.Stores()
	people := memory.NewIdentity(stores.Organizations)
	user := model.User{ID: "usr_ana", Email: "ana@example.com", PasswordHash: "argon-secret-hash", CreatedAt: rig.clk.Now()}
	require.NoError(t, people.CreateUser(ctx, user))
	require.NoError(t, people.AddMembership(ctx, model.Membership{OrgID: rig.org, UserID: user.ID, Role: model.RoleOwner, CreatedAt: rig.clk.Now()}))
	runner, err := privacy.NewRunner(privacy.RunnerDeps{
		Tx: rig.store, Exports: stores.Privacy, Identity: people, Blobs: rig.blobs, Clock: rig.clk, Audit: audit.NewRecorder(idgen.New(rig.clk), rig.clk),
	})
	require.NoError(t, err)
	rig.runner = runner
	session := model.Principal{
		OrgID: rig.org, Kind: model.CredentialSession, UserID: user.ID, CredentialID: "key_ana", Scopes: []model.Scope{model.ScopePrivacyExport},
	}

	require.NoError(t, stores.Domains.CreateDomain(ctx, rig.org, model.Domain{ID: "dom_1", OrgID: rig.org, Name: "acme.example", CreatedAt: rig.clk.Now()}))
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, rig.org, model.Mailbox{ID: "mbx_1", OrgID: rig.org, DomainID: "dom_1", LocalPart: "desk", QuotaBytes: 1 << 30, Status: model.MailboxActive, Active: true, CreatedAt: rig.clk.Now(), UpdatedAt: rig.clk.Now()}))
	require.NoError(t, stores.Inbox.CreateAlias(ctx, rig.org, model.Alias{ID: "als_1", OrgID: rig.org, DomainID: "dom_1", LocalPart: "sales", Targets: []string{"desk@acme.example"}, CreatedAt: rig.clk.Now()}))
	require.NoError(t, stores.Templates.CreateTemplate(ctx, rig.org, model.Template{ID: "tpl_1", OrgID: rig.org, Slug: "welcome", Name: "Welcome", Stream: model.StreamTransactional, CreatedAt: rig.clk.Now()}))

	own, err := rig.service.Create(ctx, session, model.ExportUser)
	require.NoError(t, err)
	organizationExport, err := rig.service.Create(ctx, session, model.ExportOrganization)
	require.NoError(t, err)
	assert.Equal(t, 2, rig.run(t))

	for id, want := range map[model.PrivacyExportID][]string{
		own.ID:                {"audit_log.json", "profile.json", "memberships.json", "sessions.json", "passkeys.json", "security_events.json"},
		organizationExport.ID: {"members.json", "invitations.json", "contacts.json", "templates.json", "campaigns.json", "webhooks.json"},
	} {
		_, content, err := rig.service.Download(ctx, session, string(id))
		require.NoError(t, err)
		assert.Subset(t, files(t, content), want)
		assert.NotContains(t, text(t, content), "argon-secret-hash", "no password hash is ever exported")
		assert.Contains(t, text(t, content), "usr_ana")
		if id == organizationExport.ID {
			for _, value := range []string{"desk@acme.example", "sales@acme.example", "welcome"} {
				assert.Contains(t, text(t, content), value)
			}
		}
	}
}

// text is the content of every file of the archive.
func text(t *testing.T, content []byte) string {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
	require.NoError(t, err)
	var out bytes.Buffer
	for _, file := range archive.File {
		reader, err := file.Open()
		require.NoError(t, err)
		_, err = io.Copy(&out, reader)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
	}
	return out.String()
}

func TestRunStopsWithItsContext(t *testing.T) {
	t.Parallel()
	f := newFixture(t, blobmemory.New())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, f.runner.Run(ctx))
}
