package deliveryresult_test

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/deliveryresult"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/reputation"
)

type recObserver struct {
	mu  sync.Mutex
	obs []reputation.Observation
	err error
}

func (r *recObserver) Observe(_ context.Context, obs []reputation.Observation) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.obs = append(r.obs, obs...)
	return r.err
}

func (f *fixture) withObserver(t *testing.T, tx ports.Transactor, o deliveryresult.Observer) *deliveryresult.Service {
	t.Helper()
	svc, err := deliveryresult.New(deliveryresult.Deps{
		Tx: tx, Suppressions: f.store, Codec: f.codec, Clock: f.clock,
		Logger: slog.New(slog.NewTextHandler(f.logs, nil)), Observer: o,
	})
	require.NoError(t, err)
	return svc
}

func TestRecordObservesNewOutcomes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	obs := &recObserver{}
	svc := f.withObserver(t, f.store, obs)
	batch := []deliveryresult.Result{
		{EventKey: "o1", Kind: deliveryresult.KindDelivered, ReturnPath: f.rp(t, orgA, msgA, 0), SMTPCode: 250},
		{EventKey: "o2", Kind: deliveryresult.KindBounce, ReturnPath: f.rp(t, orgA, msgA, 1), SMTPCode: 550, Enhanced: "5.1.1"},
		{EventKey: "o3", Kind: deliveryresult.KindBounce, ReturnPath: f.rp(t, orgA, msgA, 1), SMTPCode: 554, Enhanced: "5.7.1", Diagnostic: "blocked"},
		{EventKey: "o4", Kind: deliveryresult.KindExpiration, ReturnPath: f.rp(t, orgA, msgA, 0)},
		{EventKey: "o5", Kind: deliveryresult.KindTransientFailure, ReturnPath: f.rp(t, orgA, msgA, 0), SMTPCode: 451},
		{EventKey: "o6", Kind: deliveryresult.KindFeedback, ReturnPath: f.rp(t, orgB, msgB, 0), FeedbackType: "abuse"},
		{EventKey: "o7", Kind: deliveryresult.KindBounce, ReturnPath: f.rp(t, orgA, ghost, 0), SMTPCode: 550},
	}
	_, err := svc.Record(t.Context(), batch)
	require.NoError(t, err)
	require.Len(t, obs.obs, 2)
	assert.Equal(t, reputation.Observation{
		OrgID: orgA, DomainID: domA, Stream: model.StreamMarketing, Pool: model.PoolProbation,
		Counts: model.OutcomeCounts{Delivered: 1, Bounced: 3, HardBounced: 1, Deferred: 1},
	}, obs.obs[0])
	assert.Equal(t, reputation.Observation{
		OrgID: orgB, DomainID: domB, Stream: model.StreamTransactional, Pool: model.PoolProbation,
		Counts: model.OutcomeCounts{Complained: 1},
	}, obs.obs[1])

	_, err = svc.Record(t.Context(), batch)
	require.NoError(t, err)
	assert.Len(t, obs.obs, 2, "a redelivered batch is not counted twice")
}

func TestRecordObserverFailureIsLogged(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	svc := f.withObserver(t, f.store, &recObserver{err: model.ErrUnavailable})
	sum, err := svc.Record(t.Context(), []deliveryresult.Result{
		{EventKey: "o1", Kind: deliveryresult.KindDelivered, ReturnPath: f.rp(t, orgA, msgA, 0), SMTPCode: 250},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, sum.Recorded)
	assert.Contains(t, f.logs.String(), "counting delivery outcomes for reputation failed")
	assert.NotContains(t, f.logs.String(), "example.org")
}

func TestRecordObservesCommittedOrgsOnFailure(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	obs := &recObserver{}
	svc := f.withObserver(t, failOrgTx{inner: f.store, fail: orgB}, obs)
	_, err := svc.Record(t.Context(), []deliveryresult.Result{
		{EventKey: "o1", Kind: deliveryresult.KindDelivered, ReturnPath: f.rp(t, orgA, msgA, 0), SMTPCode: 250},
		{EventKey: "o2", Kind: deliveryresult.KindDelivered, ReturnPath: f.rp(t, orgB, msgB, 0), SMTPCode: 250},
	})
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.Len(t, obs.obs, 1)
	assert.Equal(t, orgA, obs.obs[0].OrgID)
	assert.Equal(t, model.PoolProbation, obs.obs[0].Pool, "the pool comes from the organization")
}

func TestRecordObservesWithoutOrganization(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	obs := &recObserver{}
	svc := f.withObserver(t, noOrgTx{inner: f.store}, obs)
	_, err := svc.Record(t.Context(), []deliveryresult.Result{
		{EventKey: "o1", Kind: deliveryresult.KindDelivered, ReturnPath: f.rp(t, orgA, msgA, 0), SMTPCode: 250},
	})
	require.NoError(t, err)
	require.Len(t, obs.obs, 1)
	assert.Empty(t, obs.obs[0].Pool)
}

// failOrgTx fails the transaction of one organization.
type failOrgTx struct {
	inner ports.Transactor
	fail  model.OrgID
}

func (t failOrgTx) InTenantTx(ctx context.Context, org model.OrgID, fn func(context.Context, ports.Stores) error) error {
	if org == t.fail {
		return model.ErrUnavailable
	}
	return t.inner.InTenantTx(ctx, org, fn)
}

// noOrgTx hides the organization (its lookup fails).
type noOrgTx struct{ inner ports.Transactor }

func (t noOrgTx) InTenantTx(ctx context.Context, org model.OrgID, fn func(context.Context, ports.Stores) error) error {
	return t.inner.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		tx.Organizations = missingOrgs{tx.Organizations}
		return fn(ctx, tx)
	})
}

type missingOrgs struct{ ports.OrganizationStore }

func (missingOrgs) GetOrganization(context.Context, model.OrgID) (model.Organization, error) {
	return model.Organization{}, model.ErrNotFound
}
