package model

import (
	"bytes"
	"crypto/rand"
	"errors"
	"sort"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUUIDv7(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 10, 0, 0, 123_000_000, time.UTC)
	u, err := NewUUIDv7(now, rand.Reader)
	require.NoError(t, err)
	assert.Equal(t, byte(0x70), u[6]&0xf0, "version 7")
	assert.Equal(t, byte(0x80), u[8]&0xc0, "RFC 9562 variant")
	assert.True(t, u.Time().Equal(now))

	parsed, err := ParseUUID(u.String())
	require.NoError(t, err)
	assert.Equal(t, u, parsed)
	parsed, err = ParseUUID(strings.ToUpper(u.String()))
	require.NoError(t, err)
	assert.Equal(t, u, parsed)

	_, err = NewUUIDv7(now, iotest.ErrReader(errors.New("no entropy")))
	require.ErrorContains(t, err, "no entropy")
}

func TestParseUUIDRejects(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"", "x", "0190000000007000800000000000000000", "01900000-0000-7000-8000-00000000000g", "01900000+0000-7000-8000-000000000000"} {
		_, err := ParseUUID(s)
		require.ErrorIs(t, err, ErrInvalid, s)
	}
}

func TestUUIDStringKnownValue(t *testing.T) {
	t.Parallel()
	u := UUID{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef}
	assert.Equal(t, "01234567-89ab-cdef-0123-456789abcdef", u.String())
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	t.Parallel()
	maxU := UUID{}
	for i := range maxU {
		maxU[i] = 0xff
	}
	for _, u := range []UUID{NilUUID, maxU, {0x01}, {15: 0x01}} {
		s := encode(u)
		assert.Len(t, s, encodedLen)
		got, err := decode(s)
		require.NoError(t, err)
		assert.Equal(t, u, got)
	}
	assert.Equal(t, "00000000000000000000000000", encode(NilUUID))
	assert.Equal(t, "7ZZZZZZZZZZZZZZZZZZZZZZZZZ", encode(maxU))
	for _, bad := range []string{"", "8ZZZZZZZZZZZZZZZZZZZZZZZZZ", "0000000000000000000000000I", "0000000000000000000000000u", "000"} {
		_, err := decode(bad)
		require.Error(t, err, bad)
	}
}

func TestIDsSortByTime(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ids := make([]string, 0, 50)
	for i := range 50 {
		u, err := NewUUIDv7(base.Add(time.Duration(i)*time.Millisecond), rand.Reader)
		require.NoError(t, err)
		ids = append(ids, string(NewMessageID(u)))
	}
	assert.True(t, sort.StringsAreSorted(ids), "lexical order equals creation order")
}

func TestTypedIDs(t *testing.T) {
	t.Parallel()
	u, err := NewUUIDv7(time.Unix(1_700_000_000, 0), bytes.NewReader(bytes.Repeat([]byte{0xab}, 10)))
	require.NoError(t, err)

	type tc struct {
		name   string
		id     string
		prefix string
		parse  func(string) (string, error)
		uuid   func(string) (UUID, error)
	}
	cases := []tc{
		{"org", string(NewOrgID(u)), "org_", func(s string) (string, error) { v, e := ParseOrgID(s); return string(v), e }, func(s string) (UUID, error) { return OrgID(s).UUID() }},
		{"key", string(NewCredentialID(u)), "key_", func(s string) (string, error) { v, e := ParseCredentialID(s); return string(v), e }, func(s string) (UUID, error) { return CredentialID(s).UUID() }},
		{"dom", string(NewDomainID(u)), "dom_", func(s string) (string, error) { v, e := ParseDomainID(s); return string(v), e }, func(s string) (UUID, error) { return DomainID(s).UUID() }},
		{"msg", string(NewMessageID(u)), "msg_", func(s string) (string, error) { v, e := ParseMessageID(s); return string(v), e }, func(s string) (UUID, error) { return MessageID(s).UUID() }},
		{"sup", string(NewSuppressionID(u)), "sup_", func(s string) (string, error) { v, e := ParseSuppressionID(s); return string(v), e }, func(s string) (UUID, error) { return SuppressionID(s).UUID() }},
		{"evt", string(NewEventID(u)), "evt_", func(s string) (string, error) { v, e := ParseEventID(s); return string(v), e }, func(s string) (UUID, error) { return EventID(s).UUID() }},
		{"aud", string(NewAuditEventID(u)), "aud_", func(s string) (string, error) { v, e := ParseAuditEventID(s); return string(v), e }, func(s string) (UUID, error) { return AuditEventID(s).UUID() }},
		{"whk", string(NewWebhookEndpointID(u)), "whk_", func(s string) (string, error) { v, e := ParseWebhookEndpointID(s); return string(v), e }, func(s string) (UUID, error) { return WebhookEndpointID(s).UUID() }},
		{"whd", string(NewWebhookDeliveryID(u)), "whd_", func(s string) (string, error) { v, e := ParseWebhookDeliveryID(s); return string(v), e }, func(s string) (UUID, error) { return WebhookDeliveryID(s).UUID() }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			assert.True(t, strings.HasPrefix(c.id, c.prefix))
			assert.Len(t, c.id, len(c.prefix)+encodedLen)
			got, err := c.parse(c.id)
			require.NoError(t, err)
			assert.Equal(t, c.id, got)
			back, err := c.uuid(c.id)
			require.NoError(t, err)
			assert.Equal(t, u, back)

			for _, bad := range []string{"", c.prefix, "xyz_" + c.id[4:], c.id + "0", strings.ToLower(c.id), c.id[:len(c.id)-1]} {
				v, err := c.parse(bad)
				require.ErrorIs(t, err, ErrInvalid, bad)
				assert.Empty(t, v)
				_, err = c.uuid(bad)
				require.ErrorIs(t, err, ErrInvalid, bad)
			}
		})
	}
}
