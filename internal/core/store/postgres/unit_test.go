package postgres

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func TestCursorRoundTrip(t *testing.T) {
	t.Parallel()
	cases := map[string]time.Time{
		"epoch":        time.Unix(0, 0).UTC(),
		"now":          time.Date(2026, 12, 5, 10, 11, 12, 123456000, time.UTC),
		"year 1200":    time.Date(1200, 1, 1, 0, 0, 0, 0, time.UTC),
		"before 1678":  time.Date(1677, 6, 1, 0, 0, 0, 1000, time.UTC),
		"after 2262":   time.Date(2263, 1, 1, 0, 0, 0, 0, time.UTC),
		"year 9999":    time.Date(9999, 12, 31, 23, 59, 59, 999999000, time.UTC),
		"other offset": time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("x", 3600)),
	}
	for name, at := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := cursor{at: at, id: uuid.New()}
			got, err := decodeCursor(encodeCursor(c))
			require.NoError(t, err)
			assert.True(t, at.Equal(got.at), "want %s got %s", at, got.at)
			assert.Equal(t, time.UTC, got.at.Location())
			assert.Equal(t, c.id, got.id)
		})
	}
}

func TestDecodeCursorRejectsMalformed(t *testing.T) {
	t.Parallel()
	valid := encodeCursor(cursor{at: time.Unix(1, 0), id: uuid.New()})
	cases := map[string]string{
		"not base64":   "%%not-a-cursor%%",
		"no separator": "MTIz",
		"bad number":   b64("x." + strings.Repeat("0", 32)),
		"short id":     b64("1." + strings.Repeat("0", 31)),
		"bad hex":      b64("1." + strings.Repeat("z", 32)),
		"too long":     valid + strings.Repeat("A", 200),
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := decodeCursor(c)
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
}

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func FuzzDecodeCursor(f *testing.F) {
	f.Add(encodeCursor(cursor{at: time.Unix(1700000000, 123000), id: uuid.New()}))
	f.Add("")
	f.Add("%%bad%%")
	f.Fuzz(func(t *testing.T, s string) {
		c, err := decodeCursor(s)
		if err != nil {
			require.ErrorIs(t, err, model.ErrInvalid)
			return
		}
		again, err := decodeCursor(encodeCursor(c))
		require.NoError(t, err)
		assert.True(t, c.at.Equal(again.at))
		assert.Equal(t, c.id, again.id)
	})
}

func TestPageStart(t *testing.T) {
	t.Parallel()
	desc, err := pageStart(model.PageRequest{}, true)
	require.NoError(t, err)
	assert.Equal(t, uuid.Max, desc.id)
	assert.True(t, desc.at.After(time.Date(294276, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(-200000, 0, 0)))
	asc, err := pageStart(model.PageRequest{}, false)
	require.NoError(t, err)
	assert.Equal(t, uuid.Nil, asc.id)
	assert.True(t, asc.at.Before(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)))
	_, err = pageStart(model.PageRequest{Cursor: "@"}, true)
	require.ErrorIs(t, err, model.ErrInvalid)
	assert.Equal(t, int32(model.DefaultPageSize+1), pageLimit(model.PageRequest{}))
	assert.Equal(t, int32(model.MaxPageSize+1), pageLimit(model.PageRequest{Size: 1 << 20}))
}

func TestFinishPage(t *testing.T) {
	t.Parallel()
	rows := make([]int, 4)
	for i := range rows {
		rows[i] = i
	}
	key := func(r int) cursor { return cursor{at: time.Unix(int64(r), 0), id: uuid.UUID{byte(r)}} }
	conv := strconv.Itoa

	page := finishPage(rows, model.PageRequest{Size: 3}, key, conv)
	assert.Equal(t, []string{"0", "1", "2"}, page.Items)
	next, err := decodeCursor(page.NextCursor)
	require.NoError(t, err)
	assert.Equal(t, uuid.UUID{2}, next.id, "the cursor is the last returned row")

	page = finishPage(rows[:3], model.PageRequest{Size: 3}, key, conv)
	assert.Len(t, page.Items, 3)
	assert.Empty(t, page.NextCursor, "an exactly full last page has no cursor")

	page = finishPage([]int{}, model.PageRequest{}, key, conv)
	assert.NotNil(t, page.Items)
	assert.Empty(t, page.Items)
}

func TestConversions(t *testing.T) {
	t.Parallel()
	fixedUUID := uuid7(t)

	got, err := optionalUUID(model.DomainID(""), model.DomainID.UUID)
	require.NoError(t, err)
	assert.Nil(t, got)
	got, err = optionalUUID(model.NewDomainID(fixedUUID), model.DomainID.UUID)
	require.NoError(t, err)
	assert.Equal(t, uuid.UUID(fixedUUID), *got)
	_, err = optionalUUID(model.DomainID("dom_bad"), model.DomainID.UUID)
	require.ErrorIs(t, err, model.ErrInvalid)

	assert.Equal(t, model.NewDomainID(fixedUUID), toOptionalDomainID(got))
	assert.Empty(t, toOptionalDomainID(nil))
	assert.Equal(t, model.NewCredentialID(fixedUUID), toOptionalCredentialID(got))
	assert.Empty(t, toOptionalCredentialID(nil))
	assert.Equal(t, model.NewOrgID(fixedUUID), toOptionalOrgID(got))
	assert.Empty(t, toOptionalOrgID(nil))

	org, err := orgParam("")
	require.NoError(t, err)
	assert.Equal(t, uuid.Nil, org)
	_, err = orgParam("org_bad")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = orgUUID("")
	require.ErrorIs(t, err, model.ErrInvalid)

	setting, err := tenantSetting("")
	require.NoError(t, err)
	assert.Empty(t, setting)
	setting, err = tenantSetting(model.NewOrgID(fixedUUID))
	require.NoError(t, err)
	assert.Equal(t, uuid.UUID(fixedUUID).String(), setting)

	now := time.Now()
	assert.Nil(t, nullTime(time.Time{}))
	assert.Equal(t, now, *nullTime(now))
	assert.True(t, optionalTime(nil).IsZero())
	assert.Equal(t, time.UTC, optionalTime(&now).Location())
	assert.Nil(t, nullString(""))
	assert.Equal(t, "x", derefString(nullString("x")))
	assert.Empty(t, derefString(nil))
	assert.Nil(t, nullCode(0))
	assert.Equal(t, 550, derefCode(nullCode(550)))
	assert.Zero(t, derefCode(nil))
	require.ErrorIs(t, requireTime("at", time.Time{}), model.ErrInvalid)
	require.NoError(t, requireTime("at", now))
}

func TestEnumerations(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "all", streamColumn(model.StreamAll))
	assert.Equal(t, "marketing", streamColumn(model.StreamMarketing))
	assert.Equal(t, model.StreamAll, streamFromColumn("all"))
	assert.Equal(t, model.StreamTransactional, streamFromColumn("transactional"))
	assert.Equal(t, "tx.instant.org_X", natsSubject(model.StreamTransactional, "org_X"))
	assert.Equal(t, "mkt.batch.org_X", natsSubject(model.StreamMarketing, "org_X"))

	for _, e := range []model.EventType{
		model.EventQueued, model.EventSent, model.EventDelivered, model.EventDeferred, model.EventBounced, model.EventComplained,
		model.EventUnsubscribed, model.EventOpened, model.EventClicked, model.EventRejected, model.EventSuppressed,
	} {
		assert.True(t, validEventType(e), e)
	}
	assert.False(t, validEventType("exploded"))
	for _, r := range []model.RecipientType{model.RecipientTo, model.RecipientCc, model.RecipientBcc, model.RecipientEnvelope} {
		assert.True(t, validRecipientType(r), r)
	}
	assert.False(t, validRecipientType(""))
	for _, a := range []model.ActorType{model.ActorCredential, model.ActorMCPToken, model.ActorUser, model.ActorSystem} {
		assert.True(t, validActor(a), a)
	}
	assert.False(t, validActor("robot"))
	for _, s := range []model.DNSCheckStatus{model.DNSCheckPending, model.DNSCheckVerified, model.DNSCheckMissing, model.DNSCheckMismatch, model.DNSCheckError} {
		assert.True(t, validCheckStatus(s), s)
	}
	assert.False(t, validCheckStatus("unknown"))
}

func TestMapErr(t *testing.T) {
	t.Parallel()
	pgError := func(code string) error {
		return fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: code, ConstraintName: "c", Message: "secret@example.org", Detail: "Key (email)=(secret@example.org)"})
	}
	cases := map[string]struct {
		err  error
		want error
	}{
		"no rows":           {pgx.ErrNoRows, model.ErrNotFound},
		"unique":            {pgError(codeUniqueViolation), model.ErrConflict},
		"foreign key":       {pgError(codeForeignKeyViolation), model.ErrNotFound},
		"check":             {pgError(codeCheckViolation), model.ErrInvalid},
		"not null":          {pgError(codeNotNullViolation), model.ErrInvalid},
		"text":              {pgError(codeInvalidText), model.ErrInvalid},
		"encoding":          {pgError(codeBadEncoding), model.ErrInvalid},
		"statement timeout": {pgError(codeQueryCanceled), model.ErrUnavailable},
		"serialization":     {pgError(codeSerializationFailure), model.ErrUnavailable},
		"deadlock":          {pgError(codeDeadlock), model.ErrUnavailable},
		"connection class":  {pgError("08006"), model.ErrUnavailable},
		"resources class":   {pgError("53300"), model.ErrUnavailable},
		"shutdown":          {pgError("57P01"), model.ErrUnavailable},
		"privilege":         {pgError("42501"), errInternal},
		"canceled":          {fmt.Errorf("x: %w", context.Canceled), context.Canceled},
		"deadline":          {context.DeadlineExceeded, context.DeadlineExceeded},
		"eof":               {io.ErrUnexpectedEOF, model.ErrUnavailable},
		"connect":           {&pgconn.ConnectError{}, model.ErrUnavailable},
		"model passthrough": {model.Invalid("x", "y"), model.ErrInvalid},
		"conflict sentinel": {model.ErrIdempotencyConflict, model.ErrIdempotencyConflict},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := mapErr("op", tc.err)
			require.ErrorIs(t, got, tc.want)
			assert.NotContains(t, got.Error(), "secret@example.org", "server messages never leak")
		})
	}
	require.NoError(t, mapErr("op", nil))
	other := errors.New("other")
	require.ErrorIs(t, mapErr("op", other), other)
}

func TestPoolConfig(t *testing.T) {
	t.Parallel()
	config, err := poolConfig(PoolConfig{URL: "postgres://app@db.internal:5432/concord"})
	require.NoError(t, err)
	assert.Equal(t, DefaultMaxConns, config.MaxConns)
	assert.Equal(t, int32(0), config.MinConns)
	assert.Equal(t, DefaultMaxConnLifetime, config.MaxConnLifetime)
	assert.Equal(t, DefaultMaxConnLifetime/10, config.MaxConnLifetimeJitter)
	assert.Equal(t, DefaultMaxConnIdleTime, config.MaxConnIdleTime)
	assert.Equal(t, DefaultConnectTimeout, config.ConnConfig.ConnectTimeout)
	assert.Equal(t, "5000ms", config.ConnConfig.RuntimeParams["statement_timeout"])
	assert.Equal(t, "30000ms", config.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"])

	config, err = poolConfig(PoolConfig{
		URL: "postgres://app@db.internal/concord?connect_timeout=2", MaxConns: 7, MinConns: 50,
		MaxConnLifetime: time.Hour, MaxConnIdleTime: time.Minute, StatementTimeout: 1500 * time.Millisecond,
		ConnectTimeout: time.Minute, ApplicationName: "concord-core",
	})
	require.NoError(t, err)
	assert.Equal(t, int32(7), config.MaxConns)
	assert.Equal(t, int32(7), config.MinConns, "min is capped at max")
	assert.Equal(t, time.Hour, config.MaxConnLifetime)
	assert.Equal(t, time.Minute, config.MaxConnIdleTime)
	assert.Equal(t, 2*time.Second, config.ConnConfig.ConnectTimeout, "the URL's connect_timeout wins")
	assert.Equal(t, "1500ms", config.ConnConfig.RuntimeParams["statement_timeout"])
	assert.Equal(t, "concord-core", config.ConnConfig.RuntimeParams["application_name"])

	for _, bad := range []string{"", "postgres://u:hunter2@[::1", "mysql://x"} {
		_, err := poolConfig(PoolConfig{URL: bad})
		require.ErrorIs(t, err, ErrInvalidURL)
		assert.NotContains(t, err.Error(), "hunter2")
		_, err = OpenPool(t.Context(), PoolConfig{URL: bad})
		require.ErrorIs(t, err, ErrInvalidURL)
		require.ErrorIs(t, PoolConfig{URL: bad}.Validate(), ErrInvalidURL)
	}
	require.NoError(t, PoolConfig{URL: "postgres://app@db.internal/concord"}.Validate())
}

func TestMigrationsAreEmbedded(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(Migrations(), ".")
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	for _, e := range entries {
		assert.Regexp(t, `^\d{5}_[a-z0-9_]+\.sql$`, e.Name())
		b, err := fs.ReadFile(Migrations(), e.Name())
		require.NoError(t, err)
		assert.Contains(t, string(b), "-- +goose Up")
		assert.Contains(t, string(b), "-- +goose Down")
		assert.Contains(t, string(b), "SET lock_timeout")
	}
}

func TestMigrateErrors(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.DiscardHandler)
	require.ErrorIs(t, Migrate(t.Context(), "", logger), ErrInvalidURL)
	require.ErrorIs(t, Migrate(t.Context(), "postgres://u:pw@[::1", logger), ErrInvalidURL)
	err := Migrate(t.Context(), unreachable, logger)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.NotContains(t, err.Error(), "secret-pw")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, migrateDownTo(ctx, unreachable, 0, logger), context.Canceled)
}

// unreachable is a server nothing listens on (connection refused at once).
const unreachable = "postgres://concord_app:secret-pw@127.0.0.1:1/concord?connect_timeout=2&sslmode=disable"

func offlineStore(t *testing.T) *Store {
	t.Helper()
	pool, err := OpenPool(t.Context(), PoolConfig{URL: unreachable})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return New(pool, Options{StatementTimeout: time.Second})
}

// TestValidationNeedsNoDatabase checks that invalid input is refused before
// any query, and that an unreachable server is ErrUnavailable.
func TestValidationNeedsNoDatabase(t *testing.T) {
	t.Parallel()
	store := offlineStore(t)
	stores := store.Stores()
	ctx := t.Context()
	org := model.NewOrgID(uuid7(t))
	now := time.Now()
	cred := model.Credential{ID: model.NewCredentialID(uuid7(t)), OrgID: org, KeyID: "k", Kind: model.CredentialLive, CreatedAt: now}
	dom := model.Domain{ID: model.NewDomainID(uuid7(t)), OrgID: org, Name: "d.example", CreatedAt: now}
	msg := model.Message{ID: model.NewMessageID(uuid7(t)), OrgID: org, Stream: model.StreamTransactional, CreatedAt: now}
	sup := model.Suppression{ID: model.NewSuppressionID(uuid7(t)), OrgID: org, Email: "a@example.org", Reason: model.SuppressManual, CreatedAt: now}
	key := model.DKIMKey{OrgID: org, DomainID: dom.ID, Selector: "s", Algorithm: model.DKIMRSASHA256, PublicKey: []byte{1}, PrivateKeySealed: []byte{1}, Status: model.DKIMKeyActive, CreatedAt: now}
	event := model.Event{ID: model.NewEventID(uuid7(t)), OrgID: org, MessageID: msg.ID, Type: model.EventSent, OccurredAt: now}
	audit := model.AuditEvent{ID: model.NewAuditEventID(uuid7(t)), OrgID: org, ActorType: model.ActorSystem, OccurredAt: now}
	entry := model.OutboxEntry{OrgID: org, MessageID: msg.ID, Stream: model.StreamTransactional, CreatedAt: now}
	res := model.IdempotencyRecord{OrgID: org, Operation: "Op", Key: "k", CreatedAt: now}

	invalid := map[string]func() error{
		"org tier": func() error {
			return stores.Organizations.CreateOrganization(ctx, model.Organization{ID: org, Slug: "s", TrustTier: "gold", CreatedAt: now})
		},
		"org quota": func() error {
			return stores.Organizations.CreateOrganization(ctx, model.Organization{ID: org, Slug: "s", DailySendQuota: -1, CreatedAt: now})
		},
		"org id": func() error {
			return stores.Organizations.CreateOrganization(ctx, model.Organization{ID: "org_bad", Slug: "s", CreatedAt: now})
		},
		"credential kind": func() error { c := cred; c.Kind = "root"; return stores.Credentials.CreateCredential(ctx, org, c) },
		"credential scope": func() error {
			c := cred
			c.Scopes = []model.Scope{"god"}
			return stores.Credentials.CreateCredential(ctx, org, c)
		},
		"credential id": func() error { c := cred; c.ID = "key_bad"; return stores.Credentials.CreateCredential(ctx, org, c) },
		"credential domain": func() error {
			c := cred
			c.DomainID = "dom_bad"
			return stores.Credentials.CreateCredential(ctx, org, c)
		},
		"revoke time": func() error {
			_, err := stores.Credentials.RevokeCredential(ctx, org, cred.ID, time.Time{})
			return err
		},
		"touch time": func() error { return stores.Credentials.TouchCredential(ctx, org, cred.ID, time.Time{}) },
		"list cursor": func() error {
			_, err := stores.Credentials.ListCredentials(ctx, org, true, model.PageRequest{Cursor: "@"})
			return err
		},
		"list org":      func() error { _, err := stores.Domains.ListDomains(ctx, "org_bad", model.PageRequest{}); return err },
		"domain status": func() error { d := dom; d.Status = "verified"; return stores.Domains.CreateDomain(ctx, org, d) },
		"domain id":     func() error { d := dom; d.ID = "dom_bad"; return stores.Domains.CreateDomain(ctx, org, d) },
		"activate without time": func() error {
			_, err := stores.Domains.UpdateDomainStatus(ctx, org, dom.ID, model.DomainActive, time.Time{})
			return err
		},
		"check status": func() error {
			return stores.Domains.PutDNSChecks(ctx, org, dom.ID, []model.DNSCheck{{Status: "great"}})
		},
		"too many checks": func() error {
			return stores.Domains.PutDNSChecks(ctx, org, dom.ID, make([]model.DNSCheck, maxDNSChecks+1))
		},
		"domain claim lease": func() error { _, err := stores.Domains.ClaimDomainChecks(ctx, now, 0, now, 1); return err },
		"domain claim limit": func() error { _, err := stores.Domains.ClaimDomainChecks(ctx, now, time.Minute, now, 0); return err },
		"domain claim time": func() error {
			_, err := stores.Domains.ClaimDomainChecks(ctx, time.Time{}, time.Minute, now, 1)
			return err
		},
		"schedule time": func() error {
			return stores.Domains.ScheduleDomainCheck(ctx, org, dom.ID, model.DomainCheckSchedule{Claim: now, CheckedAt: now})
		},
		"schedule failures": func() error {
			return stores.Domains.ScheduleDomainCheck(ctx, org, dom.ID,
				model.DomainCheckSchedule{Claim: now, CheckedAt: now, NextCheckAt: now, Failures: -1})
		},
		"dkim time":          func() error { k := key; k.CreatedAt = time.Time{}; return stores.Domains.PutDKIMKey(ctx, org, k) },
		"suppression id":     func() error { x := sup; x.ID = "sup_bad"; return stores.Suppressions.AddSuppression(ctx, org, x) },
		"suppression stream": func() error { x := sup; x.Stream = "sms"; return stores.Suppressions.AddSuppression(ctx, org, x) },
		"suppression tenant": func() error { _, err := stores.Suppressions.FindSuppression(ctx, "org_bad", "a@b.c", ""); return err },
		"global stream": func() error {
			x := sup
			x.OrgID = ""
			x.Stream = "marketing"
			return stores.Suppressions.AddGlobalSuppression(ctx, x)
		},
		"global id": func() error {
			x := sup
			x.OrgID = ""
			x.ID = "sup_bad"
			return stores.Suppressions.AddGlobalSuppression(ctx, x)
		},
		"global reason": func() error {
			x := sup
			x.OrgID = ""
			x.Reason = "x"
			return stores.Suppressions.AddGlobalSuppression(ctx, x)
		},
		"batch too large": func() error {
			_, err := stores.Suppressions.FindSuppressions(ctx, org, make([]string, ports.MaxSuppressionLookup+1), "")
			return err
		},
		"message recipients": func() error {
			m := msg
			m.Recipients = []model.Recipient{{Email: "a@b.c"}}
			return stores.Messages.CreateMessage(ctx, org, m)
		},
		"message size":       func() error { m := msg; m.SizeBytes = -1; return stores.Messages.CreateMessage(ctx, org, m) },
		"message id":         func() error { m := msg; m.ID = "msg_bad"; return stores.Messages.CreateMessage(ctx, org, m) },
		"message domain":     func() error { m := msg; m.DomainID = "dom_bad"; return stores.Messages.CreateMessage(ctx, org, m) },
		"message credential": func() error { m := msg; m.CredentialID = "key_bad"; return stores.Messages.CreateMessage(ctx, org, m) },
		"event type": func() error {
			e := event
			e.Type = "exploded"
			return stores.Messages.AppendEvents(ctx, org, []model.Event{e})
		},
		"event id": func() error {
			e := event
			e.ID = "evt_bad"
			return stores.Messages.AppendEvents(ctx, org, []model.Event{e})
		},
		"too many events": func() error { return stores.Messages.AppendEvents(ctx, org, make([]model.Event, maxEventsPerAppend+1)) },
		"events cursor": func() error {
			_, err := stores.Messages.ListMessageEvents(ctx, org, msg.ID, model.PageRequest{Cursor: "@"})
			return err
		},
		"reserve time": func() error {
			_, _, err := stores.Idempotency.Reserve(ctx, org, "Op", "k", model.RequestHash{}, time.Time{}, time.Minute)
			return err
		},
		"reserve org": func() error {
			_, _, err := stores.Idempotency.Reserve(ctx, "", "Op", "k", model.RequestHash{}, now, time.Minute)
			return err
		},
		"complete retention":   func() error { return stores.Idempotency.Complete(ctx, org, res, "", nil, now, 0) },
		"release other tenant": func() error { return stores.Idempotency.Release(ctx, model.NewOrgID(uuid7(t)), res) },
		"audit actor":          func() error { a := audit; a.ActorType = "robot"; return stores.Audit.AppendAudit(ctx, org, a) },
		"audit id":             func() error { a := audit; a.ID = "aud_bad"; return stores.Audit.AppendAudit(ctx, org, a) },
		"audit cursor":         func() error { _, err := stores.Audit.ListAudit(ctx, org, model.PageRequest{Cursor: "@"}); return err },
		"outbox id":            func() error { e := entry; e.MessageID = "msg_bad"; return stores.Outbox.Enqueue(ctx, org, e) },
		"outbox time":          func() error { e := entry; e.CreatedAt = time.Time{}; return stores.Outbox.Enqueue(ctx, org, e) },
		"claim time":           func() error { _, err := stores.Outbox.Claim(ctx, time.Time{}, time.Minute, 1); return err },
		"suppressions cursor": func() error {
			_, err := stores.Suppressions.ListSuppressions(ctx, org, model.SuppressionFilter{}, model.PageRequest{Cursor: "@"})
			return err
		},
		"tx org": func() error {
			return store.InTenantTx(ctx, "org_bad", func(context.Context, ports.Stores) error { return nil })
		},
		"tenant tx org": func() error {
			return TenantTx(ctx, store.pool, "org_bad", 0, func(*storedb.Queries) error { return nil })
		},
	}
	for name, call := range invalid {
		t.Run("invalid/"+name, func(t *testing.T) {
			t.Parallel()
			require.ErrorIs(t, call(), model.ErrInvalid)
		})
	}

	notFound := map[string]func() error{
		"org id":        func() error { _, err := stores.Organizations.GetOrganization(ctx, "org_bad"); return err },
		"credential id": func() error { _, err := stores.Credentials.GetCredential(ctx, org, "key_bad"); return err },
		"domain id":     func() error { _, err := stores.Domains.GetDomain(ctx, org, "dom_bad"); return err },
		"message id":    func() error { _, err := stores.Messages.GetMessage(ctx, org, "msg_bad"); return err },
		"event message": func() error {
			e := event
			e.MessageID = "msg_bad"
			return stores.Messages.AppendEvents(ctx, org, []model.Event{e})
		},
		"ack id":         func() error { return stores.Outbox.Ack(ctx, org, "msg_bad") },
		"remove no org":  func() error { return stores.Suppressions.RemoveSuppression(ctx, "", "a@b.c", "") },
		"checks domain":  func() error { _, err := stores.Domains.ListDNSChecks(ctx, org, "dom_bad"); return err },
		"dkim list":      func() error { _, err := stores.Domains.ListDKIMKeys(ctx, org, "dom_bad"); return err },
		"put checks dom": func() error { return stores.Domains.PutDNSChecks(ctx, org, "dom_bad", nil) },
		"dkim domain": func() error {
			k := key
			k.DomainID = "dom_bad"
			return stores.Domains.PutDKIMKey(ctx, org, k)
		},
	}
	for name, call := range notFound {
		t.Run("not found/"+name, func(t *testing.T) {
			t.Parallel()
			require.ErrorIs(t, call(), model.ErrNotFound)
		})
	}

	unavailable := map[string]func() error{
		"ping":        func() error { return store.Ping(ctx) },
		"get org":     func() error { _, err := stores.Organizations.GetOrganization(ctx, org); return err },
		"key lookup":  func() error { _, err := stores.Credentials.GetCredentialByKeyID(ctx, "k"); return err },
		"create cred": func() error { return stores.Credentials.CreateCredential(ctx, org, cred) },
		"claim":       func() error { _, err := stores.Outbox.Claim(ctx, now, time.Minute, 1); return err },
		"tx": func() error {
			return store.InTenantTx(ctx, org, func(context.Context, ports.Stores) error { return nil })
		},
		"tenant tx": func() error {
			return TenantTx(ctx, store.pool, org, 0, func(*storedb.Queries) error { return nil })
		},
	}
	for name, call := range unavailable {
		t.Run("unavailable/"+name, func(t *testing.T) {
			t.Parallel()
			err := call()
			require.ErrorIs(t, err, model.ErrUnavailable)
			assert.NotContains(t, err.Error(), "secret-pw")
		})
	}
}

func TestCanceledContext(t *testing.T) {
	t.Parallel()
	store := offlineStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	called := false
	err := store.InTenantTx(ctx, model.NewOrgID(uuid7(t)), func(context.Context, ports.Stores) error { called = true; return nil })
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, called)
	_, err = store.Stores().Credentials.GetCredentialByKeyID(ctx, "k")
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.Stores().Suppressions.FindSuppressions(ctx, "", nil, "")
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, store.Stores().Messages.AppendEvents(ctx, "", nil), context.Canceled)
	require.ErrorIs(t, store.Stores().Suppressions.RemoveSuppression(ctx, "", "a@b.c", ""), context.Canceled)
	require.ErrorIs(t, store.Stores().Suppressions.RemoveGlobalSuppression(ctx, "a@b.c"), context.Canceled)
	require.ErrorIs(t, TenantTx(ctx, store.pool, "", 0, func(*storedb.Queries) error { return nil }), context.Canceled)
}

func TestInTenantTxArguments(t *testing.T) {
	t.Parallel()
	s := offlineStore(t)
	called := false
	fn := func(context.Context, ports.Stores) error { called = true; return nil }
	require.ErrorIs(t, s.InTenantTx(t.Context(), "", fn), model.ErrInvalid)
	require.ErrorIs(t, s.InTenantTx(t.Context(), model.NewOrgID(uuid7(t)), nil), model.ErrInvalid)
	nested := context.WithValue(t.Context(), txKey{}, s)
	require.ErrorIs(t, s.InTenantTx(nested, model.NewOrgID(uuid7(t)), fn), model.ErrInvalid)
	assert.False(t, called)
}

func TestExecBatch(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	require.NoError(t, execBatch(fakeBatch{}))
	require.ErrorIs(t, execBatch(fakeBatch{errs: []error{nil, boom, errors.New("later")}}), boom)
	require.ErrorIs(t, execBatch(fakeBatch{closeErr: boom}), boom)
}

type fakeBatch struct {
	errs     []error
	closeErr error
}

func (b fakeBatch) Exec(f func(int, error)) {
	for i, err := range b.errs {
		f(i, err)
	}
}

func (b fakeBatch) Close() error { return b.closeErr }

func TestKeptStatuses(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{"sent", "delivered", "bounced", "complained", "suppressed", "rejected"},
		keptStatuses(model.RecipientDeferred), "an MTA deferral keeps a recipient the MTA holds")
	assert.Equal(t, []string{"delivered", "bounced", "complained", "suppressed", "rejected"},
		keptStatuses(model.RecipientSent), "sent never undoes a settled state")
	assert.Empty(t, keptStatuses(model.RecipientDelivered))
	org := model.NewOrgID(model.UUID{3})
	params, _, err := eventParams(org, uuid.UUID{3}, []model.Event{{
		ID: model.NewEventID(model.UUID{1}), OrgID: org, MessageID: model.NewMessageID(model.UUID{2}),
		Type: model.EventSent, Recipient: "a@example.org", OccurredAt: time.Unix(1, 0),
	}})
	require.NoError(t, err)
	assert.Equal(t, keptStatuses(model.RecipientSent), params[0].KeptStatuses)
}
