package audit_test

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
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type fixture struct {
	stores ports.Stores
	tx     ports.Transactor
	clock  *clock.Manual
	ids    *idgen.Generator
	svc    *audit.Service
	org    model.OrgID
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	m := memory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	svc, err := audit.NewService(audit.Deps{Tx: m, Idempotency: m.Stores().Idempotency, IDs: ids, Clock: clk})
	require.NoError(t, err)
	u, err := ids.NewUUID()
	require.NoError(t, err)
	org := model.NewOrgID(u)
	require.NoError(t, m.Stores().Organizations.CreateOrganization(t.Context(), model.Organization{
		ID: org, Slug: "acme-" + strings.ToLower(u.String()[:8]), Name: "Acme", TrustTier: model.TrustProbation, CreatedAt: epoch,
	}))
	return fixture{stores: m.Stores(), tx: m, clock: clk, ids: ids, svc: svc, org: org}
}

func (f fixture) principal(kind model.CredentialKind) model.Principal {
	return model.Principal{OrgID: f.org, CredentialID: "key_01JE5Z3W3Q8V7K2N4M6P8R0T2V", Kind: kind}
}

func validInput() audit.RecordInput {
	return audit.RecordInput{Entry: audit.Entry{
		Action:       "mcp.tool_call",
		ToolName:     "send.transactional",
		ArgsSHA256:   strings.Repeat("ab", 32),
		ResultReason: "SUPPRESSED",
		Duration:     120 * time.Millisecond,
		RequestID:    "req-123",
	}}
}

func TestRecordEvent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	in := validInput()
	id, err := f.svc.RecordEvent(ctx, f.principal(model.CredentialMCP), in)
	require.NoError(t, err)
	_, err = model.ParseAuditEventID(string(id))
	require.NoError(t, err)

	page, err := f.stores.Audit.ListAudit(ctx, f.org, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	ev := page.Items[0]
	assert.Equal(t, id, ev.ID)
	assert.Equal(t, model.ActorMCPToken, ev.ActorType)
	assert.Equal(t, "key_01JE5Z3W3Q8V7K2N4M6P8R0T2V", ev.ActorID)
	assert.Equal(t, "mcp.tool_call", ev.Action)
	assert.Equal(t, "send.transactional", ev.ToolName)
	assert.Equal(t, "SUPPRESSED", ev.ResultReason)
	assert.Equal(t, 120*time.Millisecond, ev.Duration)
	assert.Equal(t, "req-123", ev.RequestID)
	assert.Equal(t, epoch, ev.OccurredAt)

	in.ResultReason = audit.ResultPending
	in.IdempotencyKey += "-pending"
	_, err = f.svc.RecordEvent(ctx, f.principal(model.CredentialLive), in)
	require.NoError(t, err, "adapters record PENDING before a send")

	in.ResultReason = ""
	in.IdempotencyKey += "-empty"
	_, err = f.svc.RecordEvent(ctx, f.principal(model.CredentialLive), in)
	require.NoError(t, err)
	page, err = f.stores.Audit.ListAudit(ctx, f.org, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 3)
	for _, e := range page.Items {
		if e.ID != id && e.ResultReason != audit.ResultPending {
			assert.Equal(t, audit.ResultOK, e.ResultReason, "an empty result is OK")
			assert.Equal(t, model.ActorCredential, e.ActorType)
		}
	}
	assert.NotNil(t, f.svc.Recorder())
}

func TestRecordEventIdempotency(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	p := f.principal(model.CredentialMCP)
	in := validInput()
	in.IdempotencyKey = "retry-1"
	first, err := f.svc.RecordEvent(ctx, p, in)
	require.NoError(t, err)
	again, err := f.svc.RecordEvent(ctx, p, in)
	require.NoError(t, err)
	assert.Equal(t, first, again, "a retry returns the stored event")
	page, err := f.stores.Audit.ListAudit(ctx, f.org, model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 1, "a retry stores nothing")

	other := p
	other.CredentialID = "key_01JE5Z3W3Q8V7K2N4M6P8R0T2W"
	_, err = f.svc.RecordEvent(ctx, other, in)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict, "another credential never gets the stored result")

	in.Action = "mcp.other"
	_, err = f.svc.RecordEvent(ctx, p, in)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict)

	in.IdempotencyKey = "bad key"
	_, err = f.svc.RecordEvent(ctx, p, in)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestRecordEventValidation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tests := []struct {
		name  string
		mod   func(*audit.RecordInput)
		field string
	}{
		{"empty action", func(in *audit.RecordInput) { in.Action = "" }, "action"},
		{"upper action", func(in *audit.RecordInput) { in.Action = "MCP.call" }, "action"},
		{"long action", func(in *audit.RecordInput) { in.Action = strings.Repeat("a", 65) }, "action"},
		{"tool name", func(in *audit.RecordInput) { in.ToolName = "send tx" }, "tool_name"},
		{"args upper hex", func(in *audit.RecordInput) { in.ArgsSHA256 = strings.Repeat("AB", 32) }, "args_sha256"},
		{"args short", func(in *audit.RecordInput) { in.ArgsSHA256 = "abcd" }, "args_sha256"},
		{"unknown reason", func(in *audit.RecordInput) { in.ResultReason = "NOPE" }, "result_reason"},
		{"negative duration", func(in *audit.RecordInput) { in.Duration = -1 }, "duration"},
		{"huge duration", func(in *audit.RecordInput) { in.Duration = 25 * time.Hour }, "duration"},
		{"request id", func(in *audit.RecordInput) { in.RequestID = "a b" }, "request_id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := validInput()
			tt.mod(&in)
			_, err := f.svc.RecordEvent(t.Context(), f.principal(model.CredentialLive), in)
			var ve *model.ValidationError
			require.ErrorAs(t, err, &ve)
			assert.Equal(t, tt.field, ve.Field)
		})
	}
	_, err := f.svc.RecordEvent(t.Context(), model.Principal{}, validInput())
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestRecorder(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := audit.NewRecorder(f.ids, f.clock)
	ctx := t.Context()
	ev, err := r.RecordSystem(ctx, f.stores.Audit, f.org, audit.Entry{Action: "org.bootstrap"})
	require.NoError(t, err)
	assert.Equal(t, model.ActorSystem, ev.ActorType)
	assert.Equal(t, "system", ev.ActorID)

	uid := model.UserID("usr_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
	ev, err = r.RecordUser(ctx, f.stores.Audit, f.org, uid, audit.Entry{Action: "member.role_change"})
	require.NoError(t, err)
	assert.Equal(t, model.ActorUser, ev.ActorType)
	assert.Equal(t, string(uid), ev.ActorID)
	_, err = r.RecordUser(ctx, f.stores.Audit, f.org, "", audit.Entry{Action: "x"})
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	_, err = r.Record(ctx, f.stores.Audit, model.Principal{}, audit.Entry{Action: "x"})
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = r.Record(ctx, f.stores.Audit, f.principal(model.CredentialLive), audit.Entry{})
	require.ErrorIs(t, err, model.ErrInvalid)

	other := model.Principal{OrgID: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V", CredentialID: "key_x"}
	_, err = r.Record(ctx, f.stores.Audit, other, audit.Entry{Action: "x"})
	require.ErrorIs(t, err, model.ErrNotFound, "the organization must exist")

	bad := audit.NewRecorder(failingIDs{}, f.clock)
	_, err = bad.Record(ctx, f.stores.Audit, f.principal(model.CredentialLive), audit.Entry{Action: "x"})
	require.ErrorContains(t, err, "new id")
}

type failingIDs struct{}

func (failingIDs) NewUUID() (model.UUID, error) { return model.NilUUID, errors.New("no entropy") }

func TestNewServiceRequiresDeps(t *testing.T) {
	t.Parallel()
	_, err := audit.NewService(audit.Deps{})
	require.Error(t, err)
}

func TestRequestHash(t *testing.T) {
	t.Parallel()
	assert.NotEqual(t, audit.RequestHash("ab", "c"), audit.RequestHash("a", "bc"))
	h1, h2 := audit.RequestHash("a", "b"), audit.RequestHash("a", "b")
	assert.Equal(t, h1, h2)
}

type stubIdem struct {
	ports.IdempotencyStore
	rec      model.IdempotencyRecord
	reserved bool
	err      error
	released int
	relErr   error
}

func (s *stubIdem) Reserve(context.Context, model.OrgID, string, string, model.RequestHash, time.Time, time.Duration) (model.IdempotencyRecord, bool, error) {
	return s.rec, s.reserved, s.err
}

func (s *stubIdem) Release(context.Context, model.OrgID, model.IdempotencyRecord) error {
	s.released++
	return s.relErr
}

func TestIdempotentRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	ok := func(context.Context, ports.Stores) (string, []byte, error) { return "res", []byte("resp"), nil }
	boom := errors.New("boom")
	fail := func(context.Context, ports.Stores) (string, []byte, error) { return "", []byte("ignored"), boom }

	t.Run("no key", func(t *testing.T) {
		t.Parallel()
		i := audit.Idempotent{Store: f.stores.Idempotency, Tx: f.tx, Clock: f.clock}
		out, err := i.Run(ctx, f.org, "op", "", audit.RequestHash("x"), ok)
		require.NoError(t, err)
		assert.Equal(t, audit.Outcome{ResourceID: "res", Response: []byte("resp")}, out)
		_, err = i.Run(ctx, f.org, "op", "", audit.RequestHash("x"), fail)
		require.ErrorIs(t, err, boom)
	})
	t.Run("replay", func(t *testing.T) {
		t.Parallel()
		i := audit.Idempotent{Store: f.stores.Idempotency, Tx: f.tx, Clock: f.clock}
		out, err := i.Run(ctx, f.org, "op-replay", "k", audit.RequestHash("x"), ok)
		require.NoError(t, err)
		assert.False(t, out.Replayed)
		out, err = i.Run(ctx, f.org, "op-replay", "k", audit.RequestHash("x"), fail)
		require.NoError(t, err)
		assert.Equal(t, audit.Outcome{Replayed: true, ResourceID: "res", Response: []byte("resp")}, out)
	})
	t.Run("failure releases", func(t *testing.T) {
		t.Parallel()
		i := audit.Idempotent{Store: f.stores.Idempotency, Tx: f.tx, Clock: f.clock}
		_, err := i.Run(ctx, f.org, "op-fail", "k", audit.RequestHash("x"), fail)
		require.ErrorIs(t, err, boom)
		out, err := i.Run(ctx, f.org, "op-fail", "k", audit.RequestHash("x"), ok)
		require.NoError(t, err, "the key is free again after a failure")
		assert.False(t, out.Replayed)
	})
	t.Run("in progress", func(t *testing.T) {
		t.Parallel()
		stub := &stubIdem{rec: model.IdempotencyRecord{State: model.IdempotencyInProgress}}
		i := audit.Idempotent{Store: stub, Tx: f.tx, Clock: f.clock}
		_, err := i.Run(ctx, f.org, "op", "k", audit.RequestHash("x"), ok)
		var rej *model.RejectionError
		require.ErrorAs(t, err, &rej)
		assert.Equal(t, "1", rej.Metadata["retry_after"])
	})
	t.Run("reserve error", func(t *testing.T) {
		t.Parallel()
		stub := &stubIdem{err: model.ErrUnavailable}
		i := audit.Idempotent{Store: stub, Tx: f.tx, Clock: f.clock}
		_, err := i.Run(ctx, f.org, "op", "k", audit.RequestHash("x"), ok)
		require.ErrorIs(t, err, model.ErrUnavailable)
	})
	t.Run("complete fails and release fails", func(t *testing.T) {
		t.Parallel()
		// The stub reservation is unknown to the real store, so Complete
		// fails inside the transaction.
		stub := &stubIdem{reserved: true, rec: model.IdempotencyRecord{OrgID: f.org, Operation: "op", Key: "k"}, relErr: model.ErrUnavailable}
		i := audit.Idempotent{Store: stub, Tx: f.tx, Clock: f.clock}
		_, err := i.Run(ctx, f.org, "op", "k", audit.RequestHash("x"), ok)
		require.ErrorContains(t, err, "idempotency complete")
		require.ErrorContains(t, err, "idempotency release")
		assert.Equal(t, 1, stub.released)
	})
}
