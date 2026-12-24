package memory_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/store/memory"
)

func factory(*testing.T) (ports.Stores, ports.Transactor) {
	s := memory.New()
	stores := s.Stores()
	return stores, s
}

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunAll(t, factory)
}

func TestEgressContract(t *testing.T) {
	t.Parallel()
	porttest.RunEgressStoreSuite(t, func(*testing.T) ports.EgressStore { return memory.New() })
}

func TestPing(t *testing.T) {
	t.Parallel()
	s := memory.New()
	require.NoError(t, s.Ping(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.Ping(ctx), context.Canceled)
}

func TestCanceledContext(t *testing.T) {
	t.Parallel()
	store := memory.New()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	now := time.Now()
	org := model.OrgID("org_x")
	errs := make([]error, 0, 32)
	errs = append(errs,
		store.CreateOrganization(ctx, model.Organization{}),
		store.CreateCredential(ctx, org, model.Credential{}),
		store.TouchCredential(ctx, org, "", now),
		store.CreateDomain(ctx, org, model.Domain{}),
		store.PutDNSChecks(ctx, org, "", nil),
		store.AddSuppression(ctx, org, model.Suppression{}),
		store.AddGlobalSuppression(ctx, model.Suppression{}),
		store.RemoveGlobalSuppression(ctx, ""),
		store.RemoveSuppression(ctx, org, "", ""),
		store.CreateMessage(ctx, org, model.Message{}),
		store.AppendEvents(ctx, org, nil),
		store.Complete(ctx, org, model.IdempotencyRecord{}, "", nil, now, time.Hour),
		store.Release(ctx, org, model.IdempotencyRecord{}),
		store.AppendAudit(ctx, org, model.AuditEvent{}),
		store.Enqueue(ctx, org, model.OutboxEntry{}),
		store.Ack(ctx, org, ""),
		store.InTenantTx(ctx, org, func(context.Context, ports.Stores) error { return nil }),
	)
	_, err := store.GetOrganization(ctx, org)
	errs = append(errs, err)
	_, err = store.GetCredentialByKeyID(ctx, "")
	errs = append(errs, err)
	_, err = store.GetCredential(ctx, org, "")
	errs = append(errs, err)
	_, err = store.RevokeCredential(ctx, org, "", now)
	errs = append(errs, err)
	_, err = store.ListCredentials(ctx, org, true, model.PageRequest{})
	errs = append(errs, err)
	_, err = store.GetDomain(ctx, org, "")
	errs = append(errs, err)
	_, err = store.GetDomainByName(ctx, org, "")
	errs = append(errs, err)
	_, err = store.ListDomains(ctx, org, model.PageRequest{})
	errs = append(errs, err)
	_, err = store.UpdateDomainStatus(ctx, org, "", model.DomainActive, now)
	errs = append(errs, err)
	_, err = store.ListDNSChecks(ctx, org, "")
	errs = append(errs, err)
	_, err = store.FindSuppression(ctx, org, "", "")
	errs = append(errs, err)
	_, err = store.FindSuppressions(ctx, org, nil, "")
	errs = append(errs, err)
	_, err = store.ListSuppressions(ctx, org, model.SuppressionFilter{}, model.PageRequest{})
	errs = append(errs, err)
	_, err = store.GetMessage(ctx, org, "")
	errs = append(errs, err)
	_, err = store.ListMessageEvents(ctx, org, "", model.PageRequest{})
	errs = append(errs, err)
	_, _, err = store.Reserve(ctx, org, "op", "k", model.RequestHash{}, now, time.Minute)
	errs = append(errs, err)
	_, err = store.ListAudit(ctx, org, model.AuditFilter{}, model.PageRequest{})
	errs = append(errs, err)
	_, err = store.Claim(ctx, now, time.Minute, 1)
	errs = append(errs, err)
	for i, err := range errs {
		require.ErrorIs(t, err, context.Canceled, "call %d", i)
	}
}

func TestReturnedValuesAreCopies(t *testing.T) {
	t.Parallel()
	store := memory.New()
	ctx := t.Context()
	now := time.Unix(1, 0).UTC()
	org := model.Organization{ID: "org_a", Slug: "a", CreatedAt: now}
	require.NoError(t, store.CreateOrganization(ctx, org))
	c := model.Credential{ID: "key_a", OrgID: org.ID, KeyID: "kid", Scopes: []model.Scope{model.ScopeSendTx}, CreatedAt: now}
	require.NoError(t, store.CreateCredential(ctx, c.OrgID, c))
	c.Scopes[0] = model.ScopeSendMkt
	got, err := store.GetCredential(ctx, org.ID, "key_a")
	require.NoError(t, err)
	assert.Equal(t, model.ScopeSendTx, got.Scopes[0], "input slice not retained")
	got.Scopes[0] = model.ScopeSendMkt
	again, err := store.GetCredential(ctx, org.ID, "key_a")
	require.NoError(t, err)
	assert.Equal(t, model.ScopeSendTx, again.Scopes[0], "output slice not shared")

	m := model.Message{
		ID: "msg_a", OrgID: org.ID, Stream: model.StreamTransactional, CreatedAt: now,
		Recipients: []model.Recipient{{Email: "x@example.org"}},
	}
	require.NoError(t, store.CreateMessage(ctx, m.OrgID, m))
	gm, err := store.GetMessage(ctx, org.ID, "msg_a")
	require.NoError(t, err)
	gm.Recipients[0].Email = "mutated"
	gm2, err := store.GetMessage(ctx, org.ID, "msg_a")
	require.NoError(t, err)
	assert.Equal(t, "x@example.org", gm2.Recipients[0].Email)
}

// TestConcurrentAccess mixes writes and reads under -race. Atomicity of
// uniqueness rules and reservations is checked by the contract suites.
func TestConcurrentAccess(t *testing.T) {
	t.Parallel()
	store := memory.New()
	ctx := t.Context()
	require.NoError(t, store.CreateOrganization(ctx, model.Organization{ID: "org_a", Slug: "a", CreatedAt: time.Unix(1, 0)}))
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			_ = store.CreateCredential(ctx, "org_a", model.Credential{ID: model.CredentialID(fmt.Sprintf("key_%d", i)), OrgID: "org_a", KeyID: fmt.Sprintf("k%d", i), CreatedAt: time.Unix(int64(i), 0)})
			_, _ = store.ListCredentials(ctx, "org_a", true, model.PageRequest{Size: 5})
			_, _, _ = store.Reserve(ctx, "org_a", "SendMessage", fmt.Sprintf("k%d", i%8), model.RequestHash{1}, time.Unix(0, 0), time.Hour)
		})
	}
	wg.Wait()
	page, err := store.ListCredentials(ctx, "org_a", true, model.PageRequest{Size: 100})
	require.NoError(t, err)
	assert.Len(t, page.Items, 64)
}

func TestTransactionMisuse(t *testing.T) {
	t.Parallel()
	store := memory.New()
	ctx := t.Context()
	require.NoError(t, store.CreateOrganization(ctx, model.Organization{ID: "org_a", Slug: "a", CreatedAt: time.Unix(1, 0)}))

	var leaked ports.Stores
	err := store.InTenantTx(ctx, "org_a", func(ctx context.Context, tx ports.Stores) error {
		leaked = tx
		_, err := store.GetOrganization(ctx, "org_a")
		require.ErrorIs(t, err, model.ErrInvalid, "the store's own methods are refused instead of deadlocking")
		require.ErrorIs(t, store.InTenantTx(ctx, "org_a", func(context.Context, ports.Stores) error { return nil }), model.ErrInvalid,
			"transactions do not nest")
		other := memory.New()
		require.NoError(t, other.Ping(ctx), "another store is not affected by this transaction")
		return nil
	})
	require.NoError(t, err)
	_, err = leaked.Organizations.GetOrganization(ctx, "org_a")
	require.ErrorIs(t, err, model.ErrInvalid, "stores of a finished transaction cannot be used")
	got, err := store.GetOrganization(ctx, "org_a")
	require.NoError(t, err)
	assert.Equal(t, model.OrgID("org_a"), got.ID)
}

func TestTransactionsAreSerialized(t *testing.T) {
	t.Parallel()
	store := memory.New()
	ctx := t.Context()
	require.NoError(t, store.CreateOrganization(ctx, model.Organization{ID: "org_a", Slug: "a", CreatedAt: time.Unix(1, 0)}))
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			_ = store.InTenantTx(ctx, "org_a", func(ctx context.Context, tx ports.Stores) error {
				id := model.CredentialID(fmt.Sprintf("key_%d", i))
				if err := tx.Credentials.CreateCredential(ctx, "org_a", model.Credential{ID: id, OrgID: "org_a", KeyID: string(id), CreatedAt: time.Unix(int64(i)+1, 0)}); err != nil {
					return err
				}
				if i%2 == 1 {
					return errors.New("roll back odd transactions")
				}
				return nil
			})
			_, _ = store.ListCredentials(ctx, "org_a", true, model.PageRequest{})
		})
	}
	wg.Wait()
	page, err := store.ListCredentials(ctx, "org_a", true, model.PageRequest{Size: 100})
	require.NoError(t, err)
	assert.Len(t, page.Items, 8, "only the committed half is stored")
}
