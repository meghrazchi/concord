//go:build integration

package postgres

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/store/postgres/pgtest"
)

// TestRetentionStorePerOrganization runs the retention suite with the
// per-organization retention, which only the migrator sets today.
func TestRetentionStorePerOrganization(t *testing.T) {
	t.Parallel()
	var dbs sync.Map // *Store -> database name; the suite's cases run in parallel
	porttest.RunRetentionStoreSuite(t, func(t *testing.T) (ports.Stores, ports.Transactor) {
		t.Helper()
		s, db := newStore(t)
		dbs.Store(s, db)
		stores := s.Stores()
		return stores, s
	}, func(t *testing.T, st ports.Stores, org model.OrgID, days int) {
		t.Helper()
		v, ok := st.Retention.(*view)
		require.True(t, ok)
		db, ok := dbs.Load(v.s)
		require.True(t, ok)
		setTxBodyPurgeDays(t, db.(string), org, days)
	})
}

// setTxBodyPurgeDays sets an organization's retention as the migrator.
func setTxBodyPurgeDays(t *testing.T, db string, org model.OrgID, days int) {
	t.Helper()
	u, err := orgUUID(org)
	require.NoError(t, err)
	_, err = pgtest.Pool(t, server.SuperDSN(db)).Exec(t.Context(),
		"UPDATE organizations SET tx_body_purge_days = $2 WHERE id = $1", u, days)
	require.NoError(t, err)
}

// ageMessage moves a message's created_at back by days, as the migrator.
func ageMessage(t *testing.T, db string, m model.Message, days int) {
	t.Helper()
	id, err := fromModel(m.ID.UUID())
	require.NoError(t, err)
	_, err = pgtest.Pool(t, server.SuperDSN(db)).Exec(t.Context(),
		"UPDATE messages SET created_at = created_at - make_interval(days => $2) WHERE id = $1", id, days)
	require.NoError(t, err)
}

// TestBodyPurgeFunction checks concord_list_purgeable_bodies end to end:
// the default retention, a queued message kept until the 90-day ceiling,
// the CHECK on the retention, and that the function spans tenants for the
// platform but one tenant inside a tenant transaction.
func TestBodyPurgeFunction(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	ctx := t.Context()
	orgA, msgA, _ := seedTenant(t, store) // msgA: one recipient, "sent"
	orgB, msgB, _ := seedTenant(t, store)
	stores := store.Stores()
	for _, m := range []model.Message{msgA, msgB} {
		id, err := fromModel(m.ID.UUID())
		require.NoError(t, err)
		_, err = pgtest.Pool(t, server.SuperDSN(db)).Exec(ctx,
			"UPDATE messages SET blob_key = 'mime/' || id::text || '.eml' WHERE id = $1", id)
		require.NoError(t, err)
	}
	now := time.Now().UTC()
	purgeable, err := stores.Retention.ListPurgeableBodies(ctx, now, 10)
	require.NoError(t, err)
	assert.Empty(t, purgeable, "new messages keep their bodies")

	ageMessage(t, db, msgA, 31)
	ageMessage(t, db, msgB, 31)
	// msgB's recipient is queued again (a message still waiting).
	b, err := fromModel(msgB.ID.UUID())
	require.NoError(t, err)
	_, err = pgtest.Pool(t, server.SuperDSN(db)).Exec(ctx, "UPDATE message_recipients SET status = 'queued' WHERE message_id = $1", b)
	require.NoError(t, err)
	purgeable, err = stores.Retention.ListPurgeableBodies(ctx, now, 10)
	require.NoError(t, err)
	require.Len(t, purgeable, 1, "a queued message is not purged before the ceiling")
	assert.Equal(t, model.PurgeCandidate{
		OrgID: orgA, MessageID: msgA.ID, Stream: model.StreamTransactional, BlobKey: "mime/" + b2s(t, msgA) + ".eml",
	}, purgeable[0])

	ageMessage(t, db, msgB, 59) // 90 days old
	purgeable, err = stores.Retention.ListPurgeableBodies(ctx, now, 10)
	require.NoError(t, err)
	require.Len(t, purgeable, 2, "the 90-day ceiling applies to waiting messages")
	assert.Equal(t, msgB.ID, purgeable[0].MessageID, "oldest first")

	require.NoError(t, store.InTenantTx(ctx, orgA, func(ctx context.Context, tx ports.Stores) error {
		cs, err := tx.Retention.ListPurgeableBodies(ctx, now, 10)
		require.NoError(t, err)
		require.Len(t, cs, 1, "a tenant transaction lists its own organization only")
		assert.Equal(t, orgA, cs[0].OrgID)
		require.ErrorIs(t, tx.Retention.MarkBodyPurged(ctx, orgB, msgB.ID, cs[0].BlobKey, now), model.ErrNotFound)
		return tx.Retention.MarkBodyPurged(ctx, orgA, msgA.ID, cs[0].BlobKey, now)
	}))
	got, err := stores.Messages.GetMessage(ctx, orgA, msgA.ID)
	require.NoError(t, err)
	assert.Empty(t, got.BlobKey)
	assert.WithinDuration(t, now, got.BodyPurgedAt, time.Millisecond) // timing: compares stored timestamps, not elapsed time

	setTxBodyPurgeDays(t, db, orgB, 0)
	u, err := orgUUID(orgB)
	require.NoError(t, err)
	_, err = pgtest.Pool(t, server.SuperDSN(db)).Exec(ctx, "UPDATE organizations SET tx_body_purge_days = 91 WHERE id = $1", u)
	require.Error(t, err, "the retention is at most 90 days")
	_, err = pgtest.Pool(t, server.SuperDSN(db)).Exec(ctx, "UPDATE organizations SET tx_body_purge_days = -1 WHERE id = $1", u)
	require.Error(t, err, "the retention is not negative")
	var days int
	require.NoError(t, pgtest.Pool(t, server.SuperDSN(db)).QueryRow(ctx,
		"SELECT tx_body_purge_days FROM organizations WHERE id = $1", u).Scan(&days))
	assert.Zero(t, days)
}

func b2s(t *testing.T, m model.Message) string {
	t.Helper()
	u, err := fromModel(m.ID.UUID())
	require.NoError(t, err)
	return u.String()
}

// TestBodyPurgeRoleIsNarrow checks that the purge widens nothing but what
// the listing reads: concord_platform reads no addresses or content and
// writes nothing new, the function is not callable by PUBLIC, and
// concord_app still cannot reach another tenant's messages directly.
func TestBodyPurgeRoleIsNarrow(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	orgA, _, _ := seedTenant(t, store)
	orgB, msgB, _ := seedTenant(t, store)
	ctx := t.Context()
	super := server.SuperDSN(db)
	for _, stmt := range []string{
		"SELECT email FROM message_recipients",
		"SELECT from_address FROM messages",
		"SELECT name FROM organizations",
		"UPDATE messages SET blob_key = NULL",
		"UPDATE messages SET body_purged_at = now()",
		"UPDATE organizations SET tx_body_purge_days = 90",
		"UPDATE message_recipients SET status = 'bounced'",
		"DELETE FROM message_blobs",
		"DELETE FROM organizations",
	} {
		requireDenied(t, asPlatform(t, super, stmt), "concord_platform: %s", stmt)
	}
	require.NoError(t, asPlatform(t, super, "SELECT org_id, message_id, status FROM message_recipients"))
	require.NoError(t, asPlatform(t, super, "SELECT id, tx_body_purge_days FROM organizations"))

	sp := pgtest.Pool(t, super)
	var publicExec, appExec bool
	require.NoError(t, sp.QueryRow(ctx,
		`SELECT has_function_privilege('public', 'concord_list_purgeable_bodies(timestamptz, bigint)', 'EXECUTE')`).Scan(&publicExec))
	assert.False(t, publicExec)
	require.NoError(t, sp.QueryRow(ctx,
		`SELECT has_function_privilege('concord_app', 'concord_list_purgeable_bodies(timestamptz, bigint)', 'EXECUTE')`).Scan(&appExec))
	assert.True(t, appExec)
	var owner string
	require.NoError(t, sp.QueryRow(ctx,
		`SELECT pg_get_userbyid(proowner) FROM pg_proc WHERE proname = 'concord_list_purgeable_bodies'`).Scan(&owner))
	assert.Equal(t, "concord_platform", owner)

	app := pgtest.Pool(t, server.AppDSN(db))
	b, err := fromModel(msgB.ID.UUID())
	require.NoError(t, err)
	require.NoError(t, inTenant(t, app, orgA, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE messages SET blob_key = NULL, body_purged_at = now() WHERE id = $1", b)
		require.NoError(t, err)
		assert.Zero(t, tag.RowsAffected(), "org A cannot purge org B's message")
		var n int
		require.NoError(t, tx.QueryRow(ctx, "SELECT count(*) FROM organizations WHERE tx_body_purge_days >= 0").Scan(&n))
		assert.Equal(t, 1, n, "org A sees only its own retention")
		return nil
	}))
	require.ErrorIs(t, store.Stores().Retention.MarkBodyPurged(ctx, orgA, msgB.ID, "k", time.Now()), model.ErrNotFound)
	got, err := store.Stores().Messages.GetMessage(ctx, orgB, msgB.ID)
	require.NoError(t, err)
	assert.True(t, got.BodyPurgedAt.IsZero())
}
