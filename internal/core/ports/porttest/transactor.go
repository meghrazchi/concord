package porttest

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// errAbort is returned by transaction functions that must roll back.
var errAbort = errors.New("porttest: abort")

// wrap annotates a non-nil err with op.
func wrap(op string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

// txFixture is the state a transaction suite case starts from.
type txFixture struct {
	org, other model.Organization
	cred       model.Credential
	msg        model.Message
	domain     model.Domain
}

func newTxFixture(t *testing.T, s ports.Stores) txFixture {
	t.Helper()
	ctx := t.Context()
	f := txFixture{org: newOrg(t, s), other: newOrg(t, s)}
	f.cred = newCredential(t, f.org.ID, 0)
	require.NoError(t, s.Credentials.CreateCredential(ctx, f.org.ID, f.cred))
	f.msg = storedMessage(ctx, t, s, f.org.ID)
	f.domain = newDomain(t, f.org.ID, 0)
	require.NoError(t, s.Domains.CreateDomain(ctx, f.org.ID, f.domain))
	return f
}

// sendWrites performs the writes of a send inside tx (message row, outbox
// entry, idempotency completion) plus an update of every other kind of row.
func sendWrites(ctx context.Context, t *testing.T, tx ports.Stores, f txFixture, m model.Message) error {
	t.Helper()
	hash := model.RequestHash(sha256.Sum256([]byte("send")))
	res, reserved, err := tx.Idempotency.Reserve(ctx, f.org.ID, "SendMessage", "tx-key", hash, at(1), model.IdempotencyLease)
	if err != nil || !reserved {
		return errors.Join(err, errors.New("porttest: key not reserved"))
	}
	return errors.Join(
		tx.Messages.CreateMessage(ctx, f.org.ID, m),
		tx.Outbox.Enqueue(ctx, f.org.ID, newOutboxEntry(m, 1)),
		tx.Idempotency.Complete(ctx, f.org.ID, res, string(m.ID), []byte(`{}`), at(2), model.IdempotencyTTL),
		tx.Messages.AppendEvents(ctx, f.org.ID, []model.Event{newEvent(t, f.msg, model.EventDelivered, "ana@example.org", 3)}),
		tx.Suppressions.AddSuppression(ctx, f.org.ID, newSuppression(t, f.org.ID, "tx@example.org", model.StreamAll, model.SuppressManual, 1)),
		tx.Audit.AppendAudit(ctx, f.org.ID, newAudit(t, f.org.ID, 1)),
		tx.Credentials.TouchCredential(ctx, f.org.ID, f.cred.ID, at(4)),
		func() error {
			_, err := tx.Credentials.RevokeCredential(ctx, f.org.ID, f.cred.ID, at(5))
			return wrap("revoke", err)
		}(),
		func() error {
			_, err := tx.Domains.UpdateDomainStatus(ctx, f.org.ID, f.domain.ID, model.DomainActive, at(6))
			return wrap("update domain status", err)
		}(),
		tx.Domains.PutDNSChecks(ctx, f.org.ID, f.domain.ID, []model.DNSCheck{{Status: model.DNSCheckVerified, Observed: []string{"v=spf1 -all"}, CheckedAt: at(6)}}),
	)
}

// assertSendWritten reports whether the writes of sendWrites are visible.
func assertSendWritten(t *testing.T, s ports.Stores, f txFixture, m model.Message, want bool) {
	t.Helper()
	ctx := t.Context()
	_, err := s.Messages.GetMessage(ctx, f.org.ID, m.ID)
	assert.Equal(t, want, err == nil, "message row")
	claimed, err := s.Outbox.Claim(ctx, at(100), time.Minute, 10)
	require.NoError(t, err)
	assert.Equal(t, want, len(claimed) == 1, "outbox entry")
	_, reserved, err := s.Idempotency.Reserve(ctx, f.org.ID, "SendMessage", "tx-key", model.RequestHash(sha256.Sum256([]byte("send"))), at(3), model.IdempotencyLease)
	require.NoError(t, err)
	assert.Equal(t, !want, reserved, "idempotency completion")
	got, err := s.Messages.GetMessage(ctx, f.org.ID, f.msg.ID)
	require.NoError(t, err)
	assert.Equal(t, want, recipient(t, got, "ana@example.org").Status == model.RecipientDelivered, "recipient status")
	_, err = s.Suppressions.FindSuppression(ctx, f.org.ID, "tx@example.org", model.StreamAll)
	assert.Equal(t, want, err == nil, "suppression")
	audit, err := s.Audit.ListAudit(ctx, f.org.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Equal(t, want, len(audit.Items) == 1, "audit event")
	cred, err := s.Credentials.GetCredential(ctx, f.org.ID, f.cred.ID)
	require.NoError(t, err)
	assert.Equal(t, want, cred.Revoked(), "credential revocation")
	assert.Equal(t, want, !cred.LastUsedAt.IsZero(), "credential touch")
	d, err := s.Domains.GetDomain(ctx, f.org.ID, f.domain.ID)
	require.NoError(t, err)
	assert.Equal(t, want, d.Status == model.DomainActive, "domain status")
	checks, err := s.Domains.ListDNSChecks(ctx, f.org.ID, f.domain.ID)
	require.NoError(t, err)
	assert.Equal(t, want, len(checks) == 1, "dns checks")
}

// RunTransactorSuite checks ports.Transactor.
func RunTransactorSuite(t *testing.T, newDriver TxFactory) {
	t.Helper()

	t.Run("commit makes every write visible", func(t *testing.T) {
		s, tr := newDriver(t)
		f := newTxFixture(t, s)
		m := newMessage(t, f.org.ID)
		err := tr.InTenantTx(t.Context(), f.org.ID, func(ctx context.Context, tx ports.Stores) error {
			if err := sendWrites(ctx, t, tx, f, m); err != nil {
				return err
			}
			_, err := tx.Messages.GetMessage(ctx, f.org.ID, m.ID)
			return wrap("read own write", err) // reads inside the transaction see its own writes
		})
		require.NoError(t, err)
		assertSendWritten(t, s, f, m, true)
	})

	t.Run("an error rolls back every write", func(t *testing.T) {
		s, tr := newDriver(t)
		f := newTxFixture(t, s)
		m := newMessage(t, f.org.ID)
		err := tr.InTenantTx(t.Context(), f.org.ID, func(ctx context.Context, tx ports.Stores) error {
			require.NoError(t, sendWrites(ctx, t, tx, f, m))
			return errAbort
		})
		require.ErrorIs(t, err, errAbort, "fn's error is returned")
		assertSendWritten(t, s, f, m, false)
	})

	t.Run("a panic rolls back and propagates", func(t *testing.T) {
		s, tr := newDriver(t)
		f := newTxFixture(t, s)
		m := newMessage(t, f.org.ID)
		assert.PanicsWithValue(t, "boom", func() {
			err := tr.InTenantTx(t.Context(), f.org.ID, func(ctx context.Context, tx ports.Stores) error {
				require.NoError(t, sendWrites(ctx, t, tx, f, m))
				panic("boom")
			})
			t.Errorf("InTenantTx returned %v instead of propagating the panic", err)
		})
		assertSendWritten(t, s, f, m, false)
		require.NoError(t, tr.InTenantTx(t.Context(), f.org.ID, func(context.Context, ports.Stores) error { return nil }),
			"the driver is usable after a panic")
	})

	t.Run("calls are bound to the tenant", func(t *testing.T) {
		s, tr := newDriver(t)
		f := newTxFixture(t, s)
		ctx := t.Context()
		otherCred := newCredential(t, f.other.ID, 0)
		require.NoError(t, s.Credentials.CreateCredential(ctx, f.other.ID, otherCred))
		otherMsg := storedMessage(ctx, t, s, f.other.ID)
		require.NoError(t, s.Outbox.Enqueue(ctx, f.other.ID, newOutboxEntry(otherMsg, 0)))
		require.NoError(t, s.Outbox.Enqueue(ctx, f.org.ID, newOutboxEntry(f.msg, 0)))
		require.NoError(t, s.Suppressions.AddGlobalSuppression(ctx, newSuppression(t, "", "trap@example.org", model.StreamAll, model.SuppressHardBounce, 0)))
		otherDomain := newDomain(t, f.other.ID, 0)
		require.NoError(t, s.Domains.CreateDomain(ctx, f.other.ID, otherDomain))
		for _, d := range []*model.Domain{&f.domain, new(storedDomain(ctx, t, s, f.other.ID, 0, model.DomainPaused))} {
			k := newDKIMKey(*d, "rot", model.DKIMRSASHA256, 0)
			k.Status = model.DKIMKeyPending
			require.NoError(t, s.Domains.PutDKIMKey(ctx, d.OrgID, k))
		}

		err := tr.InTenantTx(ctx, f.org.ID, func(ctx context.Context, tx ports.Stores) error {
			_, err := tx.Organizations.GetOrganization(ctx, f.other.ID)
			require.ErrorIs(t, err, model.ErrNotFound)
			got, err := tx.Organizations.GetOrganization(ctx, f.org.ID)
			require.NoError(t, err)
			assert.Equal(t, f.org.ID, got.ID)

			_, err = tx.Credentials.GetCredentialByKeyID(ctx, otherCred.KeyID)
			require.ErrorIs(t, err, model.ErrNotFound, "key lookup sees only the tenant")
			_, err = tx.Credentials.GetCredentialByKeyID(ctx, f.cred.KeyID)
			require.NoError(t, err)

			_, err = tx.Credentials.RevokeCredential(ctx, f.other.ID, otherCred.ID, at(9))
			require.ErrorIs(t, err, model.ErrNotFound)
			require.ErrorIs(t, tx.Credentials.CreateCredential(ctx, f.other.ID, newCredential(t, f.other.ID, 1)), model.ErrNotFound)
			_, err = tx.Messages.GetMessage(ctx, f.other.ID, otherMsg.ID)
			require.ErrorIs(t, err, model.ErrNotFound)
			require.ErrorIs(t, tx.Outbox.Ack(ctx, f.other.ID, otherMsg.ID), model.ErrNotFound)
			require.ErrorIs(t, tx.Suppressions.AddGlobalSuppression(ctx, newSuppression(t, "", "g@example.org", model.StreamAll, model.SuppressHardBounce, 0)),
				model.ErrNotFound, "no platform-wide writes inside a tenant transaction")
			require.ErrorIs(t, tx.Suppressions.RemoveGlobalSuppression(ctx, "trap@example.org"), model.ErrNotFound)
			sup, err := tx.Suppressions.FindSuppression(ctx, f.org.ID, "trap@example.org", model.StreamTransactional)
			require.NoError(t, err, "platform-wide entries still block inside a transaction")
			assert.Empty(t, sup.OrgID)

			claimed, err := tx.Outbox.Claim(ctx, at(10), time.Minute, 10)
			require.NoError(t, err)
			require.Len(t, claimed, 1, "claim sees only the tenant")
			assert.Equal(t, f.msg.ID, claimed[0].MessageID)

			domains, err := tx.Domains.ClaimDomainChecks(ctx, at(10), time.Minute, at(0), 10)
			require.NoError(t, err)
			require.Len(t, domains, 1, "the domain claim sees only the tenant")
			assert.Equal(t, f.domain.ID, domains[0].ID)

			due, err := tx.Domains.ListDKIMRotationDue(ctx, model.DKIMRotationQuery{ActiveBefore: at(10), RetiredBefore: at(10), Limit: 10})
			require.NoError(t, err)
			require.Len(t, due, 1, "the rotation scan sees only the tenant")
			assert.Equal(t, f.domain.ID, due[0].DomainID)

			_, err = tx.Domains.LookupDomainByName(ctx, otherDomain.Name)
			require.ErrorIs(t, err, model.ErrNotFound, "the name lookup sees only the tenant")
			own, err := tx.Domains.LookupDomainByName(ctx, f.domain.Name)
			require.NoError(t, err)
			assert.Equal(t, f.domain.ID, own.ID)
			return nil
		})
		require.NoError(t, err)
		got, err := s.Credentials.GetCredential(ctx, f.other.ID, otherCred.ID)
		require.NoError(t, err)
		assert.False(t, got.Revoked(), "the other organization is unchanged")
		page, err := s.Credentials.ListCredentials(ctx, f.other.ID, true, model.PageRequest{})
		require.NoError(t, err)
		assert.Len(t, page.Items, 1)
	})

	t.Run("a locked domain waits for the transaction", func(t *testing.T) {
		s, tr := newDriver(t)
		f := newTxFixture(t, s)
		ctx := t.Context()
		locked, release := make(chan struct{}), make(chan struct{})
		first := make(chan error, 1)
		go func() {
			first <- tr.InTenantTx(ctx, f.org.ID, func(ctx context.Context, tx ports.Stores) error {
				defer func() { <-release }()
				defer close(locked)
				d, err := tx.Domains.LockDomain(ctx, f.org.ID, f.domain.ID)
				if err != nil {
					return wrap("lock", err)
				}
				if d.ID != f.domain.ID || d.Status != model.DomainPending {
					return fmt.Errorf("porttest: locked %v", d)
				}
				_, err = tx.Domains.UpdateDomainStatus(ctx, f.org.ID, f.domain.ID, model.DomainActive, at(1))
				return wrap("update", err)
			})
		}()
		<-locked
		second := make(chan model.Domain, 1)
		secondErr := make(chan error, 1)
		go func() {
			var got model.Domain
			secondErr <- tr.InTenantTx(ctx, f.org.ID, func(ctx context.Context, tx ports.Stores) error {
				var err error
				got, err = tx.Domains.LockDomain(ctx, f.org.ID, f.domain.ID)
				return wrap("lock", err)
			})
			second <- got
		}()
		select {
		case err := <-secondErr:
			t.Fatalf("the second lock did not wait for the first transaction: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		close(release)
		require.NoError(t, <-first)
		require.NoError(t, <-secondErr)
		assert.Equal(t, model.DomainActive, (<-second).Status, "the waiting lock reads the committed status")
	})

	t.Run("invalid input", func(t *testing.T) {
		_, tr := newDriver(t)
		called := false
		fn := func(context.Context, ports.Stores) error { called = true; return nil }
		require.ErrorIs(t, tr.InTenantTx(t.Context(), "", fn), model.ErrInvalid)
		require.ErrorIs(t, tr.InTenantTx(t.Context(), missingOrg(t), nil), model.ErrInvalid)
		assert.False(t, called)
	})

	t.Run("a canceled context runs nothing", func(t *testing.T) {
		s, tr := newDriver(t)
		org := newOrg(t, s)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		called := false
		err := tr.InTenantTx(ctx, org.ID, func(context.Context, ports.Stores) error { called = true; return nil })
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, called)
	})
}
