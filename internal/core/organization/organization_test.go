package organization_test

import (
	"context"
	"crypto/rand"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/organization"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

// invalidations records the organizations whose cache was dropped.
type invalidations struct {
	mu   sync.Mutex
	orgs []model.OrgID
}

func (i *invalidations) InvalidateOrg(_ context.Context, org model.OrgID) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.orgs = append(i.orgs, org)
}

func (i *invalidations) seen() []model.OrgID {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]model.OrgID(nil), i.orgs...)
}

type fixture struct {
	store *memory.Store
	blobs *blobmemory.Store
	clock *clock.Manual
	inval *invalidations
	svc   *organization.Service
	org   model.OrgID
	other model.OrgID
	owner model.UserID
	audit *audit.Recorder
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	clk := clock.NewManual(epoch)
	fix := &fixture{store: memory.New(), blobs: blobmemory.New(), clock: clk, inval: &invalidations{}}
	fix.audit = audit.NewRecorder(idgen.New(clk), clk)
	var err error
	plans, err := plan.Default()
	require.NoError(t, err)
	fix.svc, err = organization.New(organization.Deps{Tx: fix.store, Audit: fix.audit, Clock: clk, Invalidator: fix.inval, Plans: plans})
	require.NoError(t, err)
	fix.org = fix.newOrg(t, "acme")
	fix.other = fix.newOrg(t, "other")
	fix.owner = model.NewUserID(uuid7(t))
	return fix
}

func (fix *fixture) newOrg(t *testing.T, slug string) model.OrgID {
	t.Helper()
	id := model.NewOrgID(uuid7(t))
	require.NoError(t, fix.store.CreateOrganization(t.Context(), model.Organization{
		ID: id, Slug: slug, Name: slug, TrustTier: model.TrustVerified, CreatedAt: epoch.Add(-365 * day),
	}))
	return id
}

func uuid7(t *testing.T) model.UUID {
	t.Helper()
	u, err := model.NewUUIDv7(epoch, rand.Reader)
	require.NoError(t, err)
	return u
}

// actions returns the audit actions of org, newest first.
func (fix *fixture) actions(t *testing.T, org model.OrgID) []string {
	t.Helper()
	page, err := fix.store.Stores().Audit.ListAudit(t.Context(), org, model.PageRequest{Size: 100})
	require.NoError(t, err)
	out := make([]string, 0, len(page.Items))
	for i := range page.Items {
		out = append(out, page.Items[i].Action)
	}
	return out
}

func TestNewRequiresEveryDependency(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	good := organization.Deps{Tx: fix.store, Audit: fix.audit, Clock: fix.clock, Invalidator: fix.inval}
	for name, mutate := range map[string]func(d *organization.Deps){
		"Tx":          func(d *organization.Deps) { d.Tx = nil },
		"Audit":       func(d *organization.Deps) { d.Audit = nil },
		"Clock":       func(d *organization.Deps) { d.Clock = nil },
		"Invalidator": func(d *organization.Deps) { d.Invalidator = nil },
	} {
		d := good
		mutate(&d)
		_, err := organization.New(d)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), name)
	}
}

func TestUpdateChangesTheFieldsAndIsAudited(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	name, days := "Acme Inc", 7
	got, err := fix.svc.Update(t.Context(), fix.org, fix.owner, model.OrganizationUpdate{Name: &name, TxBodyPurgeDays: &days}, "req-1")
	require.NoError(t, err)
	assert.Equal(t, "Acme Inc", got.Name)
	assert.Equal(t, 7, got.TxBodyPurgeDays)
	assert.Equal(t, []string{organization.ActionUpdate}, fix.actions(t, fix.org))
	assert.Empty(t, fix.actions(t, fix.other), "another organization's log is untouched")
	assert.Empty(t, fix.inval.seen(), "an update does not end authentications")

	back, err := fix.svc.Get(t.Context(), fix.org)
	require.NoError(t, err)
	assert.Equal(t, got.Name, back.Name)
}

func TestUpdateRefusesBadInputWithoutAnAuditEvent(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	empty, long, tooMany := "  ", strings.Repeat("x", model.MaxOrganizationNameLen+1), 91
	for name, update := range map[string]model.OrganizationUpdate{
		"nothing":        {},
		"empty name":     {Name: &empty},
		"long name":      {Name: &long},
		"too many days":  {TxBodyPurgeDays: &tooMany},
		"good and wrong": {Name: new(string), TxBodyPurgeDays: &tooMany},
	} {
		_, err := fix.svc.Update(t.Context(), fix.org, fix.owner, update, "")
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
	assert.Empty(t, fix.actions(t, fix.org))
}

func TestUpdateOfAMissingOrDeletedOrganizationIsNotFound(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	name := "New"
	_, err := fix.svc.Update(t.Context(), model.NewOrgID(uuid7(t)), fix.owner, model.OrganizationUpdate{Name: &name}, "")
	require.ErrorIs(t, err, model.ErrNotFound)

	_, err = fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
	require.NoError(t, err)
	_, err = fix.svc.Update(t.Context(), fix.org, fix.owner, model.OrganizationUpdate{Name: &name}, "")
	require.ErrorIs(t, err, model.ErrNotFound, "a deletion-pending organization cannot be edited")
}

func TestRequestDeletionLocksAtOnceAndEndsAuthentications(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	got, err := fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "req-2")
	require.NoError(t, err)
	assert.True(t, got.Deleted())
	assert.True(t, got.Locked())
	assert.Equal(t, epoch.Add(model.DeletionGracePeriod), got.PurgeAfter())
	assert.Equal(t, []model.OrgID{fix.org}, fix.inval.seen(), "the cache is dropped after the commit")
	assert.Equal(t, []string{organization.ActionDeleteRequest}, fix.actions(t, fix.org))

	fix.clock.Advance(day)
	again, err := fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
	require.NoError(t, err)
	assert.Equal(t, got.DeletedAt, again.DeletedAt, "asking again never extends the grace period")

	other, err := fix.svc.Get(t.Context(), fix.other)
	require.NoError(t, err)
	assert.False(t, other.Locked())
}

func TestSuspendResumeIsAuditedByTheServiceAndInvalidates(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	got, err := fix.svc.Suspend(t.Context(), fix.org, "admin", model.SuspendAbuse, "req-3")
	require.NoError(t, err)
	assert.True(t, got.Suspended())
	assert.Equal(t, model.TrustSuspended, got.TrustTier)
	assert.Equal(t, model.SuspendAbuse, got.SuspensionCode)

	fix.clock.Advance(time.Minute)
	got, err = fix.svc.Resume(t.Context(), fix.org, "admin", "")
	require.NoError(t, err)
	assert.False(t, got.Locked())
	assert.Equal(t, model.TrustVerified, got.TrustTier, "the tier it had comes back")

	assert.Equal(t, []string{organization.ActionResume, organization.ActionSuspendPrefix + "abuse"}, fix.actions(t, fix.org))
	assert.Equal(t, []model.OrgID{fix.org, fix.org}, fix.inval.seen())

	page, err := fix.store.Stores().Audit.ListAudit(t.Context(), fix.org, model.PageRequest{Size: 10})
	require.NoError(t, err)
	assert.Equal(t, model.ActorSystem, page.Items[0].ActorType)
	assert.Equal(t, "admin", page.Items[0].ActorID)
}

func TestSetPlanIsAuditedAndValidated(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	got, err := fix.svc.SetPlan(t.Context(), fix.org, "admin", "starter", "req-9")
	require.NoError(t, err)
	assert.Equal(t, "starter", got.Plan)
	assert.Equal(t, []string{organization.ActionSetPlanPrefix + "starter"}, fix.actions(t, fix.org))

	_, err = fix.svc.SetPlan(t.Context(), fix.org, "admin", "platinum", "")
	require.ErrorIs(t, err, model.ErrInvalid, "a plan outside the catalog is refused")
	_, err = fix.svc.SetPlan(t.Context(), fix.org, " ", "growth", "")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fix.svc.SetPlan(t.Context(), model.NewOrgID(uuid7(t)), "admin", "growth", "")
	require.ErrorIs(t, err, model.ErrNotFound)
	assert.Equal(t, []string{organization.ActionSetPlanPrefix + "starter"}, fix.actions(t, fix.org), "refused changes leave no trace")

	withoutCatalog, err := organization.New(organization.Deps{Tx: fix.store, Audit: fix.audit, Clock: fix.clock, Invalidator: fix.inval})
	require.NoError(t, err)
	_, err = withoutCatalog.SetPlan(t.Context(), fix.org, "admin", "growth", "")
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestSuspendRefusesBadInput(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.svc.Suspend(t.Context(), fix.org, "admin", "because", "")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fix.svc.Suspend(t.Context(), fix.org, " ", model.SuspendAbuse, "")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fix.svc.Suspend(t.Context(), model.NewOrgID(uuid7(t)), "admin", model.SuspendAbuse, "")
	require.ErrorIs(t, err, model.ErrNotFound)
	assert.Empty(t, fix.inval.seen(), "a refused change invalidates nothing")
	assert.Empty(t, fix.actions(t, fix.org))
}

func TestSuspensionAndDeletionHoldTheLockIndependently(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.svc.Suspend(t.Context(), fix.org, "admin", model.SuspendLegal, "")
	require.NoError(t, err)
	_, err = fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
	require.NoError(t, err)

	got, err := fix.svc.Resume(t.Context(), fix.org, "admin", "")
	require.NoError(t, err)
	assert.True(t, got.Locked(), "the pending deletion still holds the lock")

	got, err = fix.svc.Restore(t.Context(), fix.org, "admin", "")
	require.NoError(t, err)
	assert.False(t, got.Locked())
	assert.Equal(t, model.TrustVerified, got.TrustTier)
}

func TestRestoreIsRefusedAfterTheGracePeriod(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
	require.NoError(t, err)

	fix.clock.Advance(model.DeletionGracePeriod - time.Second)
	got, err := fix.svc.Restore(t.Context(), fix.org, "admin", "")
	require.NoError(t, err, "restoring just before the end of the grace period works")
	assert.False(t, got.Deleted())

	_, err = fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
	require.NoError(t, err)
	fix.clock.Advance(model.DeletionGracePeriod)
	_, err = fix.svc.Restore(t.Context(), fix.org, "admin", "")
	require.ErrorIs(t, err, model.ErrConflict, "from the end of the grace period the purge may be running")
}

// TestEveryOrganizationStateChangeIsClassified is the class guard: a method
// added to ports.OrganizationStore must be placed on one of the lists, so
// whoever adds a state change decides whether the organization's cached
// authentications must end, and wires the Service to do it.
func TestEveryOrganizationStateChangeIsClassified(t *testing.T) {
	t.Parallel()
	invalidates := map[string]bool{
		"SuspendOrganization": true, "ResumeOrganization": true,
		"MarkOrganizationDeleted": true, "RestoreOrganization": true,
	}
	noEffectOnAuthentication := map[string]bool{
		"CreateOrganization": true, "GetOrganization": true, "UpdateOrganization": true, "SetOrganizationPlan": true,
	}
	typ := reflect.TypeFor[ports.OrganizationStore]()
	for i := range typ.NumMethod() {
		name := typ.Method(i).Name
		assert.NotEqualf(t, invalidates[name], noEffectOnAuthentication[name],
			"ports.OrganizationStore.%s is not classified: does it change whether the organization's credentials may authenticate?", name)
	}
}

// TestEveryInvalidatingChangeInvalidates proves the "invalidates" half of
// the guard against the Service.
func TestEveryInvalidatingChangeInvalidates(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	steps := map[string]func() error{
		"SuspendOrganization": func() error {
			_, err := fix.svc.Suspend(t.Context(), fix.org, "admin", model.SuspendPayment, "")
			return err
		},
		"ResumeOrganization": func() error { _, err := fix.svc.Resume(t.Context(), fix.org, "admin", ""); return err },
		"MarkOrganizationDeleted": func() error {
			_, err := fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, "acme", "")
			return err
		},
		"RestoreOrganization": func() error { _, err := fix.svc.Restore(t.Context(), fix.org, "admin", ""); return err },
	}
	for name, step := range steps {
		before := len(fix.inval.seen())
		require.NoError(t, step(), name)
		assert.Len(t, fix.inval.seen(), before+1, name)
	}
}

// planRecorder is a ports.PlanEvents that keeps what it was told, or fails.
type planRecorder struct {
	changes []model.PlanChange
	err     error
}

func (r *planRecorder) PlanChanged(_ context.Context, _ ports.Stores, change model.PlanChange) error {
	r.changes = append(r.changes, change)
	return r.err
}

func TestSetPlanPublishesOnlyRealChanges(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	events := &planRecorder{}
	plans, err := plan.Default()
	require.NoError(t, err)
	svc, err := organization.New(organization.Deps{
		Tx: fix.store, Audit: fix.audit, Clock: fix.clock, Invalidator: fix.inval, Plans: plans, Events: events,
	})
	require.NoError(t, err)

	for _, name := range []string{"starter", "starter", "growth"} {
		_, err = svc.SetPlan(t.Context(), fix.org, "admin", name, "")
		require.NoError(t, err)
	}
	assert.Equal(t, []model.PlanChange{
		{OrgID: fix.org, From: "", To: "starter", At: epoch},
		{OrgID: fix.org, From: "starter", To: "growth", At: epoch},
	}, events.changes)

	events.err = errors.New("outbox down")
	_, err = svc.SetPlan(t.Context(), fix.org, "admin", "scale", "")
	require.ErrorContains(t, err, "outbox down")
	got, err := svc.Get(t.Context(), fix.org)
	require.NoError(t, err)
	assert.Equal(t, "growth", got.Plan, "the change rolls back with its event")
}
