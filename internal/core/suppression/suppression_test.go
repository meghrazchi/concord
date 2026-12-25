package suppression_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/core/suppression"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var epoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type fixture struct {
	stores ports.Stores
	svc    *suppression.Service
	ids    *idgen.Generator
	clock  *clock.Manual
	orgA   model.OrgID
	orgB   model.OrgID
	adminA model.Principal
	adminB model.Principal
}

func newFixture(t *testing.T, mutate ...func(*suppression.Deps)) fixture {
	t.Helper()
	memStore := memory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	d := suppression.Deps{
		Suppressions: memStore.Stores().Suppressions, Tx: memStore, Idempotency: memStore.Stores().Idempotency,
		IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk),
	}
	for _, fn := range mutate {
		fn(&d)
	}
	svc, err := suppression.New(d)
	require.NoError(t, err)
	fixture := fixture{stores: memStore.Stores(), svc: svc, ids: ids, clock: clk}
	for i, slug := range []string{"acme", "globex"} {
		u, err := ids.NewUUID()
		require.NoError(t, err)
		id := model.NewOrgID(u)
		require.NoError(t, fixture.stores.Organizations.CreateOrganization(t.Context(), model.Organization{
			ID: id, Slug: slug, Name: slug, TrustTier: model.TrustProbation, CreatedAt: epoch,
		}))
		p := model.Principal{OrgID: id, CredentialID: "key_x", Kind: model.CredentialLive, Scopes: model.AllScopes()}
		if i == 0 {
			fixture.orgA, fixture.adminA = id, p
		} else {
			fixture.orgB, fixture.adminB = id, p
		}
	}
	return fixture
}

func TestAddCheckRemove(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	added, err := fixture.svc.Add(ctx, fixture.adminA, suppression.AddInput{Email: " Bob@Example.COM ", Detail: "asked by phone", IdempotencyKey: "k1"})
	require.NoError(t, err)
	assert.Equal(t, "Bob@example.com", added.Email)
	assert.Equal(t, model.SuppressManual, added.Reason)
	assert.Equal(t, model.StreamAll, added.Stream)
	assert.Equal(t, fixture.orgA, added.OrgID)
	assert.Equal(t, epoch, added.CreatedAt)

	again, err := fixture.svc.Add(ctx, fixture.adminA, suppression.AddInput{Email: "bob@example.com", Reason: model.SuppressUnsubscribed})
	require.NoError(t, err)
	assert.Equal(t, added.ID, again.ID, "adding an existing entry returns it")

	got, ok, err := fixture.svc.Check(ctx, fixture.adminA, "bob@example.com", model.StreamMarketing)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, added.ID, got.ID)

	_, ok, err = fixture.svc.Check(ctx, fixture.adminB, "bob@example.com", model.StreamAll)
	require.NoError(t, err)
	assert.False(t, ok, "entries are per organization")

	mkt, err := fixture.svc.Add(ctx, fixture.adminA, suppression.AddInput{Email: "bob@example.com", Stream: model.StreamMarketing, Reason: model.SuppressUnsubscribed})
	require.NoError(t, err)
	assert.NotEqual(t, added.ID, mkt.ID, "a stream entry is separate from the every-stream entry")

	require.NoError(t, fixture.svc.Remove(ctx, fixture.adminA, suppression.RemoveInput{Email: "bob@example.com", IdempotencyKey: "rm-1"}))
	require.NoError(t, fixture.svc.Remove(ctx, fixture.adminA, suppression.RemoveInput{Email: "bob@example.com", IdempotencyKey: "rm-1"}), "a retried removal succeeds")
	err = fixture.svc.Remove(ctx, fixture.adminA, suppression.RemoveInput{Email: "bob@example.com"})
	require.ErrorIs(t, err, model.ErrNotFound)

	_, ok, err = fixture.svc.Check(ctx, fixture.adminA, "bob@example.com", model.StreamTransactional)
	require.NoError(t, err)
	assert.False(t, ok)
	_, ok, err = fixture.svc.Check(ctx, fixture.adminA, "bob@example.com", model.StreamMarketing)
	require.NoError(t, err)
	assert.True(t, ok)

	page, err := fixture.stores.Audit.ListAudit(ctx, fixture.orgA, model.AuditFilter{}, model.PageRequest{})
	require.NoError(t, err)
	actions := make([]string, 0, len(page.Items))
	for i := range page.Items {
		actions = append(actions, page.Items[i].Action)
	}
	assert.ElementsMatch(t, []string{suppression.ActionAdd, suppression.ActionAdd, suppression.ActionRemove}, actions)
}

func TestPlatformEntries(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	u, err := fixture.ids.NewUUID()
	require.NoError(t, err)
	require.NoError(t, fixture.stores.Suppressions.AddGlobalSuppression(ctx, model.Suppression{
		ID: model.NewSuppressionID(u), Email: "trap@example.com", Reason: model.SuppressHardBounce,
		Stream: model.StreamAll, Detail: "550 5.1.1 user unknown (org X)", CreatedAt: epoch,
	}))
	got, ok, err := fixture.svc.Check(ctx, fixture.adminB, "trap@example.com", model.StreamTransactional)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Empty(t, got.Detail, "platform diagnostics are not shown to tenants")
	err = fixture.svc.Remove(ctx, fixture.adminB, suppression.RemoveInput{Email: "trap@example.com"})
	require.ErrorIs(t, err, model.ErrNotFound, "platform entries cannot be removed by tenants")
}

func TestProtectedEntries(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	u, err := fixture.ids.NewUUID()
	require.NoError(t, err)
	require.NoError(t, fixture.stores.Suppressions.AddSuppression(ctx, fixture.orgA, model.Suppression{
		ID: model.NewSuppressionID(u), OrgID: fixture.orgA, Email: "angry@example.com", Reason: model.SuppressComplaint,
		Stream: model.StreamAll, CreatedAt: epoch,
	}))
	err = fixture.svc.Remove(ctx, fixture.adminA, suppression.RemoveInput{Email: "angry@example.com"})
	var rej *model.RejectionError
	require.ErrorAs(t, err, &rej)
	assert.Equal(t, reason.UnauthorizedScope, rej.Reason)
	_, ok, err := fixture.svc.Check(ctx, fixture.adminA, "angry@example.com", model.StreamAll)
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestList(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	for _, e := range []string{"a@example.com", "b@example.com"} {
		_, err := fixture.svc.Add(ctx, fixture.adminA, suppression.AddInput{Email: e})
		require.NoError(t, err)
		fixture.clock.Advance(time.Second)
	}
	_, err := fixture.svc.Add(ctx, fixture.adminA, suppression.AddInput{Email: "c@example.com", Reason: model.SuppressUnsubscribed})
	require.NoError(t, err)

	page, err := fixture.svc.List(ctx, fixture.adminA, model.SuppressionFilter{}, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 3)
	assert.Equal(t, "c@example.com", page.Items[0].Email, "newest first")
	page, err = fixture.svc.List(ctx, fixture.adminA, model.SuppressionFilter{Reason: model.SuppressUnsubscribed}, model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)
	page, err = fixture.svc.List(ctx, fixture.adminB, model.SuppressionFilter{}, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)

	_, err = fixture.svc.List(ctx, fixture.adminA, model.SuppressionFilter{Reason: "bogus"}, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fixture.svc.List(ctx, fixture.adminA, model.SuppressionFilter{}, model.PageRequest{Cursor: "!!"})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestScopesAndValidation(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	reader := model.Principal{OrgID: fixture.orgA, Scopes: []model.Scope{model.ScopeSuppressionRead}}
	none := model.Principal{OrgID: fixture.orgA, Scopes: []model.Scope{model.ScopeSendTx}}
	type call func(ctx context.Context, p model.Principal) error
	check := func(email string, stream model.Stream) call {
		return func(ctx context.Context, p model.Principal) error {
			_, _, err := fixture.svc.Check(ctx, p, email, stream)
			return err
		}
	}
	add := func(in suppression.AddInput) call {
		return func(ctx context.Context, p model.Principal) error { _, err := fixture.svc.Add(ctx, p, in); return err }
	}
	remove := func(in suppression.RemoveInput) call {
		return func(ctx context.Context, p model.Principal) error { return fixture.svc.Remove(ctx, p, in) }
	}
	list := func(ctx context.Context, p model.Principal) error {
		_, err := fixture.svc.List(ctx, p, model.SuppressionFilter{}, model.PageRequest{})
		return err
	}
	tests := []struct {
		name    string
		p       model.Principal
		call    call
		wantErr error
	}{
		{"check without scope", none, check("a@example.com", model.StreamAll), model.ErrPermissionDenied},
		{"check without principal", model.Principal{}, check("a@example.com", model.StreamAll), model.ErrUnauthenticated},
		{"check bad email", fixture.adminA, check("not-an-email", model.StreamAll), model.ErrInvalid},
		{"check bad stream", fixture.adminA, check("a@example.com", "bulk"), model.ErrInvalid},
		{"list without scope", none, list, model.ErrPermissionDenied},
		{"add read-only", reader, add(suppression.AddInput{Email: "a@example.com"}), model.ErrPermissionDenied},
		{"add bad email", fixture.adminA, add(suppression.AddInput{Email: "a@"}), model.ErrInvalid},
		{"add bad stream", fixture.adminA, add(suppression.AddInput{Email: "a@example.com", Stream: "bulk"}), model.ErrInvalid},
		{"add hard bounce", fixture.adminA, add(suppression.AddInput{Email: "a@example.com", Reason: model.SuppressHardBounce}), model.ErrInvalid},
		{"add long detail", fixture.adminA, add(suppression.AddInput{Email: "a@example.com", Detail: strings.Repeat("x", 501)}), model.ErrInvalid},
		{"add control detail", fixture.adminA, add(suppression.AddInput{Email: "a@example.com", Detail: "a\x00b"}), model.ErrInvalid},
		{"add bad key", fixture.adminA, add(suppression.AddInput{Email: "a@example.com", IdempotencyKey: "a b"}), model.ErrInvalid},
		{"remove read-only", reader, remove(suppression.RemoveInput{Email: "a@example.com"}), model.ErrPermissionDenied},
		{"remove bad email", fixture.adminA, remove(suppression.RemoveInput{Email: "x"}), model.ErrInvalid},
		{"remove bad stream", fixture.adminA, remove(suppression.RemoveInput{Email: "a@example.com", Stream: "bulk"}), model.ErrInvalid},
		{"remove bad key", fixture.adminA, remove(suppression.RemoveInput{Email: "a@example.com", IdempotencyKey: "a b"}), model.ErrInvalid},
		{"remove other tenant's entry", fixture.adminB, remove(suppression.RemoveInput{Email: "seed@example.com"}), model.ErrNotFound},
	}
	_, err := fixture.svc.Add(t.Context(), fixture.adminA, suppression.AddInput{Email: "seed@example.com"})
	require.NoError(t, err)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.ErrorIs(t, tt.call(t.Context(), tt.p), tt.wantErr)
		})
	}
}

type flakyStore struct {
	ports.SuppressionStore
	findErr error
}

func (s flakyStore) FindSuppression(ctx context.Context, orgID model.OrgID, email string, stream model.Stream) (model.Suppression, error) {
	if s.findErr != nil {
		return model.Suppression{}, s.findErr
	}
	return s.SuppressionStore.FindSuppression(ctx, orgID, email, stream)
}

type failingIDs struct{}

func (failingIDs) NewUUID() (model.UUID, error) { return model.NilUUID, errors.New("no entropy") }

func TestFailures(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t, func(d *suppression.Deps) {
		d.Suppressions = flakyStore{SuppressionStore: d.Suppressions, findErr: errors.New("db down")}
	})
	_, _, err := fixture.svc.Check(t.Context(), fixture.adminA, "a@example.com", model.StreamAll)
	require.ErrorContains(t, err, "check")
	_, err = fixture.svc.Add(t.Context(), fixture.adminA, suppression.AddInput{Email: "a@example.com"})
	require.ErrorContains(t, err, "find")
	_, err = fixture.svc.List(t.Context(), fixture.adminA, model.SuppressionFilter{}, model.PageRequest{})
	require.NoError(t, err)

	fixture = newFixture(t, func(d *suppression.Deps) { d.IDs = failingIDs{} })
	_, err = fixture.svc.Add(t.Context(), fixture.adminA, suppression.AddInput{Email: "a@example.com"})
	require.ErrorContains(t, err, "new id")

	fixture = newFixture(t)
	_, err = fixture.svc.Add(t.Context(), model.Principal{OrgID: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V", Scopes: model.AllScopes()},
		suppression.AddInput{Email: "a@example.com"})
	require.ErrorIs(t, err, model.ErrNotFound, "the organization must exist")

	_, err = suppression.New(suppression.Deps{})
	require.Error(t, err)
}

// racingStore reports no entry on the first lookup, as if a concurrent Add
// had not committed yet, so Add hits the store's uniqueness rule.
type racingStore struct {
	ports.SuppressionStore
	calls *int
}

func (s racingStore) FindSuppression(ctx context.Context, orgID model.OrgID, email string, stream model.Stream) (model.Suppression, error) {
	*s.calls++
	if *s.calls == 1 {
		return model.Suppression{}, model.ErrNotFound
	}
	return s.SuppressionStore.FindSuppression(ctx, orgID, email, stream)
}

func TestAddRace(t *testing.T) {
	t.Parallel()
	calls := 0
	f := newFixture(t, func(d *suppression.Deps) {
		d.Suppressions = racingStore{SuppressionStore: d.Suppressions, calls: &calls}
	})
	first, err := f.svc.Add(t.Context(), f.adminA, suppression.AddInput{Email: "a@example.com"})
	require.NoError(t, err)
	calls = 0
	second, err := f.svc.Add(t.Context(), f.adminA, suppression.AddInput{Email: "a@example.com"})
	require.NoError(t, err)
	assert.Equal(t, first.ID, second.ID, "the loser of a race returns the winner's entry")
}
