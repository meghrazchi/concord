package mailq_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/mailq"
)

const org = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A"

func TestLanes(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []mailq.Lane{mailq.LaneTx, mailq.LaneMkt}, mailq.Lanes)
	assert.Equal(t, "tx", mailq.LaneTx.Short())
	assert.Equal(t, "mkt", mailq.LaneMkt.Short())
	assert.Equal(t, mailq.StreamTx, mailq.LaneTx.Stream())
	assert.Equal(t, mailq.StreamMkt, mailq.LaneMkt.Stream())
	assert.Equal(t, "tx.instant.*", mailq.LaneTx.Wildcard())
	assert.Equal(t, "mkt.batch.*.*", mailq.LaneMkt.Wildcard())
	assert.False(t, mailq.Lane("ops").Valid())
}

func TestValidToken(t *testing.T) {
	t.Parallel()
	for s, want := range map[string]bool{
		org: true, "": false, "a.b": false, "a*": false, "a>": false, "a b": false, "a\tb": false,
		"\x7f": false, "é": false, strings.Repeat("a", 128): true, strings.Repeat("a", 129): false,
	} {
		assert.Equal(t, want, mailq.ValidToken(s), "%q", s)
	}
}

func TestSubjects(t *testing.T) {
	t.Parallel()
	tx, err := mailq.Subject(mailq.LaneTx, org)
	require.NoError(t, err)
	assert.Equal(t, "tx.instant."+org, tx)
	mkt, err := mailq.Subject(mailq.LaneMkt, org)
	require.NoError(t, err)
	assert.Equal(t, "mkt.batch."+org+".none", mkt)

	for _, l := range mailq.Lanes {
		s, err := mailq.Subject(l, org)
		require.NoError(t, err)
		got, ok := mailq.OrgFromSubject(l, s)
		require.True(t, ok)
		assert.Equal(t, org, got)
	}
	_, err = mailq.Subject("ops", org)
	require.ErrorIs(t, err, mailq.ErrInvalid)
	_, err = mailq.Subject(mailq.LaneTx, "a.b")
	require.ErrorIs(t, err, mailq.ErrInvalid)

	assert.Equal(t, "tx.instant."+org, mailq.OrgFilter(mailq.LaneTx, org))
	assert.Equal(t, "mkt.batch."+org+".*", mailq.OrgFilter(mailq.LaneMkt, org))
	assert.Equal(t, "dlq.mkt."+org, mailq.DLQSubject(mailq.LaneMkt, org))

	for _, bad := range []struct {
		l mailq.Lane
		s string
	}{
		{mailq.LaneTx, "tx.instant"},
		{mailq.LaneTx, "mkt.batch.o.c"},
		{mailq.LaneMkt, "tx.instant.o"},
		{mailq.LaneMkt, "mkt.batch.o"},
		{mailq.LaneTx, "tx.other.o"},
		{mailq.LaneTx, "tx.instant.\x01"},
	} {
		_, ok := mailq.OrgFromSubject(bad.l, bad.s)
		assert.False(t, ok, bad.s)
	}
}

func TestEnvelope(t *testing.T) {
	t.Parallel()
	in := mailq.Envelope{OrgID: org, MessageID: "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2A", Lane: mailq.LaneMkt}
	b, err := in.Marshal()
	require.NoError(t, err)
	assert.JSONEq(t, `{"org_id":"`+org+`","message_id":"msg_01JE5Z3W3Q8V7K2N4M6P8R0T2A","stream":"marketing"}`, string(b))
	out, err := mailq.Unmarshal(b)
	require.NoError(t, err)
	assert.Equal(t, in, out)

	_, err = mailq.Envelope{OrgID: org, MessageID: "m", Lane: "ops"}.Marshal()
	require.ErrorIs(t, err, mailq.ErrInvalid)

	for name, body := range map[string]string{
		"not json":      "nope",
		"unknown field": `{"org_id":"o","message_id":"m","stream":"marketing","x":1}`,
		"trailing":      `{"org_id":"o","message_id":"m","stream":"marketing"}{}`,
		"bad lane":      `{"org_id":"o","message_id":"m","stream":"ops"}`,
		"empty id":      `{"org_id":"o","message_id":"","stream":"marketing"}`,
		"too large":     `{"org_id":"` + strings.Repeat("o", 2000) + `"}`,
	} {
		_, err := mailq.Unmarshal([]byte(body))
		require.ErrorIs(t, err, mailq.ErrInvalid, name)
	}
}

func FuzzUnmarshal(f *testing.F) {
	f.Add([]byte(`{"org_id":"o","message_id":"m","stream":"transactional"}`))
	f.Add([]byte(`{"org_id":"o.x","message_id":"m","stream":"marketing"}`))
	f.Add([]byte(`[]`))
	f.Fuzz(func(t *testing.T, b []byte) {
		envelope, err := mailq.Unmarshal(b)
		if err != nil {
			require.ErrorIs(t, err, mailq.ErrInvalid)
			return
		}
		// Every accepted envelope forms valid subjects and round-trips.
		require.NoError(t, envelope.Validate())
		_, err = mailq.Subject(envelope.Lane, envelope.OrgID)
		require.NoError(t, err)
		again, err := envelope.Marshal()
		require.NoError(t, err)
		back, err := mailq.Unmarshal(again)
		require.NoError(t, err)
		require.Equal(t, envelope, back)
	})
}
