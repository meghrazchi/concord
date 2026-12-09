package dnsprovider

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/dnszone/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// hookedProviders lets a test replace single client calls.
type hookedProviders struct {
	ports.DNSProviders
	openErr error
	get     func(ctx context.Context, next ports.DNSZoneClient, zone string) ([]model.ZoneRecord, error)
	del     func(ctx context.Context, next ports.DNSZoneClient, zone string, recs []model.ZoneRecord) error
	app     func(ctx context.Context, next ports.DNSZoneClient, zone string, recs []model.ZoneRecord) error
}

func (h *hookedProviders) Open(provider string, creds map[string]string) (ports.DNSZoneClient, error) {
	if h.openErr != nil {
		return nil, h.openErr
	}
	c, err := h.DNSProviders.Open(provider, creds)
	if err != nil {
		return nil, err
	}
	return &hookedClient{next: c, h: h}, nil
}

type hookedClient struct {
	next ports.DNSZoneClient
	h    *hookedProviders
}

func (c *hookedClient) GetRecords(ctx context.Context, zone string) ([]model.ZoneRecord, error) {
	if c.h.get != nil {
		return c.h.get(ctx, c.next, zone)
	}
	return c.next.GetRecords(ctx, zone)
}

func (c *hookedClient) DeleteRecords(ctx context.Context, zone string, recs []model.ZoneRecord) error {
	if c.h.del != nil {
		return c.h.del(ctx, c.next, zone, recs)
	}
	return c.next.DeleteRecords(ctx, zone, recs)
}

func (c *hookedClient) AppendRecords(ctx context.Context, zone string, recs []model.ZoneRecord) error {
	if c.h.app != nil {
		return c.h.app(ctx, c.next, zone, recs)
	}
	return c.next.AppendRecords(ctx, zone, recs)
}

// hookedDomains fails Plan, ApplyPlan or Verify on demand.
type hookedDomains struct {
	Domains
	planErr, verifyErr error
}

func (h *hookedDomains) Plan(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, []model.DNSRecord, error) {
	if h.planErr != nil {
		return model.Domain{}, nil, h.planErr
	}
	return h.Domains.Plan(ctx, orgID, id)
}

func (h *hookedDomains) ApplyPlan(ctx context.Context, orgID model.OrgID, id model.DomainID) (d model.Domain, plan, withdraw []model.DNSRecord, err error) {
	if h.planErr != nil {
		return model.Domain{}, nil, nil, h.planErr
	}
	return h.Domains.ApplyPlan(ctx, orgID, id)
}

func (h *hookedDomains) Verify(ctx context.Context, p model.Principal, rawID, key string) (model.Domain, []model.DNSCheck, error) {
	if h.verifyErr != nil {
		return model.Domain{}, nil, h.verifyErr
	}
	return h.Domains.Verify(ctx, p, rawID, key)
}

// failingStore fails reads of connections.
type failingStore struct {
	ports.DNSConnectionStore
}

func (failingStore) GetDNSConnection(context.Context, model.OrgID, model.DomainID) (model.DNSConnection, error) {
	return model.DNSConnection{}, model.ErrUnavailable
}

func (failingStore) ListDNSConnections(context.Context, model.OrgID, model.PageRequest) (model.Page[model.DNSConnection], error) {
	return model.Page[model.DNSConnection]{}, model.ErrUnavailable
}

// failingKeys refuses to seal.
type failingKeys struct{ ports.KeyManager }

func (failingKeys) Encrypt(context.Context, []byte, []byte) ([]byte, error) {
	return nil, model.ErrUnavailable
}

func hooked(h *hookedProviders) opt {
	return func(d *Deps) { h.DNSProviders = d.Providers; d.Providers = h }
}

func TestStoreAndKeyFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t, func(d *Deps) { d.Connections = failingStore{d.Connections} })
	bound := model.Principal{OrgID: f.orgA, DomainID: f.domA.ID, Scopes: model.AllScopes()}
	_, err := f.svc.List(t.Context(), bound, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = f.svc.List(t.Context(), f.adminA, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrUnavailable)

	k := newFixture(t, func(d *Deps) { d.Keys = failingKeys{d.Keys} })
	_, err = k.svc.Connect(t.Context(), k.adminA, ConnectInput{
		DomainID: string(k.domA.ID), Provider: memory.Name, Credentials: map[string]string{"api_token": secretToken},
	})
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestConnectReplayAfterDelete(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	in := ConnectInput{
		DomainID: string(f.domA.ID), Provider: memory.Name, Credentials: map[string]string{"api_token": secretToken}, IdempotencyKey: "k-1",
	}
	_, err := f.svc.Connect(t.Context(), f.adminA, in)
	require.NoError(t, err)
	require.NoError(t, f.svc.Delete(t.Context(), f.adminA, string(f.domA.ID), ""))
	_, err = f.svc.Connect(t.Context(), f.adminA, in)
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestApplyDomainFailures(t *testing.T) {
	t.Parallel()
	doms := &hookedDomains{}
	env := newFixture(t, func(d *Deps) { doms.Domains = d.Domains; d.Domains = doms })
	env.connect(env.adminA, env.domA, secretToken)

	doms.planErr = model.ErrUnavailable
	_, err := env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)})
	require.ErrorIs(t, err, model.ErrUnavailable)
	doms.planErr = nil

	doms.verifyErr = model.ErrUnavailable
	res, err := env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)})
	require.NoError(t, err, "the records are written; verification failing is not an apply failure")
	assert.Empty(t, res.Checks)
	assert.False(t, res.Connection.LastAppliedAt.IsZero())
	assert.Contains(t, env.logs.String(), "verification after apply failed")
}

func TestApplyProviderEdgeCases(t *testing.T) {
	t.Parallel()
	hooks := &hookedProviders{}
	env := newFixture(t, hooked(hooks))
	env.zones.AddZone("acme.com", secretToken, model.ZoneRecord{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 mx -all", TTL: 300})
	env.connect(env.adminA, env.domA, secretToken)
	apply := func() error {
		_, err := env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)})
		return err
	}

	hooks.openErr = model.ErrUnavailable
	require.ErrorIs(t, apply(), model.ErrUnavailable)
	hooks.openErr = nil

	hooks.del = func(context.Context, ports.DNSZoneClient, string, []model.ZoneRecord) error {
		return &model.DNSProviderError{Code: model.DNSErrTimeout}
	}
	assert.Equal(t, string(model.DNSErrTimeout), rejection(t, apply()).Metadata[MetadataErrorCode])
	hooks.del = nil

	// An error without a provider code is not stored as a status.
	hooks.get = func(context.Context, ports.DNSZoneClient, string) ([]model.ZoneRecord, error) {
		return nil, errors.New("unclassified")
	}
	require.ErrorIs(t, apply(), model.ErrUnavailable)
	c, err := env.svc.Get(t.Context(), env.adminA, string(env.domA.ID))
	require.NoError(t, err)
	assert.Equal(t, model.DNSErrTimeout, c.LastErrorCode, "the earlier code is kept")

	// The connection is deleted while the provider call runs: the failure
	// cannot be recorded and is only logged.
	hooks.get = func(ctx context.Context, _ ports.DNSZoneClient, _ string) ([]model.ZoneRecord, error) {
		require.NoError(t, env.stores.DNSConnections.DeleteDNSConnection(ctx, env.orgA, env.domA.ID))
		return nil, &model.DNSProviderError{Code: model.DNSErrUnavailable}
	}
	require.Error(t, apply())
	assert.Contains(t, env.logs.String(), "recording the connection state failed")
	hooks.get = nil

	// Deleted during the write: the applied state cannot be stored.
	env.connect(env.adminA, env.domA, secretToken)
	var deleteOnce sync.Once
	hooks.app = func(ctx context.Context, next ports.DNSZoneClient, zone string, recs []model.ZoneRecord) error {
		deleteOnce.Do(func() { require.NoError(t, env.stores.DNSConnections.DeleteDNSConnection(ctx, env.orgA, env.domA.ID)) })
		return next.AppendRecords(ctx, zone, recs)
	}
	require.ErrorIs(t, apply(), model.ErrNotFound)
}

func TestProviderFailureWithCanceledContext(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := f.svc.providerFailure(ctx, f.orgA, f.domA.ID, "test", errors.New("x"))
	require.ErrorIs(t, err, context.Canceled)
}

// TestApplyOutcomeIsNotWrittenOntoAReplacementConnection: the connection is
// deleted and replaced while an apply that loaded it runs. The apply's
// outcome must not land on the replacement.
func TestApplyOutcomeIsNotWrittenOntoAReplacementConnection(t *testing.T) {
	t.Parallel()
	h := &hookedProviders{}
	env := newFixture(t, hooked(h))
	env.connect(env.adminA, env.domA, secretToken)
	var replacement model.DNSConnection
	var once sync.Once
	h.app = func(ctx context.Context, _ ports.DNSZoneClient, _ string, _ []model.ZoneRecord) error {
		once.Do(func() {
			require.NoError(t, env.svc.Delete(ctx, env.adminA, string(env.domA.ID), ""))
			var err error
			replacement, err = env.svc.Connect(ctx, env.adminA, ConnectInput{
				DomainID: string(env.domA.ID), Provider: memory.Name, Credentials: map[string]string{"api_token": secretToken},
			})
			require.NoError(t, err)
		})
		return &model.DNSProviderError{Code: model.DNSErrAuth}
	}
	require.Error(t, env.apply(t))
	got, err := env.svc.Get(t.Context(), env.adminA, string(env.domA.ID))
	require.NoError(t, err)
	assert.Equal(t, replacement.ID, got.ID)
	assert.Equal(t, model.DNSConnectionActive, got.Status, "the old connection's failure is not recorded on the new one")
	assert.Empty(t, got.LastErrorCode)
}
