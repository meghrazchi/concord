package contact_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

func newCodec(t *testing.T, secrets ...string) *contact.ConfirmCodec {
	t.Helper()
	keys := make([][]byte, len(secrets))
	for i, secret := range secrets {
		keys[i] = []byte(strings.Repeat(secret, 32))
	}
	keyring, err := unsubscribe.New(keys...)
	require.NoError(t, err)
	codec, err := contact.NewConfirmCodec(keyring)
	require.NoError(t, err)
	return codec
}

func sampleToken(t *testing.T) contact.ConfirmToken {
	t.Helper()
	ids := idgen.New(clock.NewManual(epoch))
	orgUUID, err := ids.NewUUID()
	require.NoError(t, err)
	contactUUID, err := ids.NewUUID()
	require.NoError(t, err)
	return contact.ConfirmToken{OrgID: model.NewOrgID(orgUUID), ContactID: model.NewContactID(contactUUID), Expires: epoch.Add(time.Hour)}
}

func TestConfirmTokenRoundTrip(t *testing.T) {
	t.Parallel()
	codec := newCodec(t, "a")
	want := sampleToken(t)
	text, err := codec.Encode(want)
	require.NoError(t, err)
	assert.NotContains(t, text, "@")
	got, err := codec.Decode(text, epoch)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestConfirmTokenRefusals(t *testing.T) {
	t.Parallel()
	codec := newCodec(t, "a")
	token := sampleToken(t)
	text, err := codec.Encode(token)
	require.NoError(t, err)

	flipped := []byte(text)
	flipped[10] ^= 1
	tests := []struct {
		name string
		text string
		now  time.Time
	}{
		{"empty", "", epoch},
		{"not base64", "%%%", epoch},
		{"truncated", text[:len(text)-4], epoch},
		{"padded", text + "=", epoch},
		{"flipped bit", string(flipped), epoch},
		{"oversized", strings.Repeat("a", contact.MaxConfirmTokenBytes+1), epoch},
		{"expired", text, token.Expires},
		{"another keyring", text, epoch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			target := codec
			if tt.name == "another keyring" {
				target = newCodec(t, "b")
			}
			_, err := target.Decode(tt.text, tt.now)
			require.ErrorIs(t, err, contact.ErrInvalidConfirmToken)
			require.ErrorIs(t, err, model.ErrNotFound)
		})
	}
}

func TestConfirmTokenSurvivesKeyRotation(t *testing.T) {
	t.Parallel()
	token := sampleToken(t)
	text, err := newCodec(t, "a").Encode(token)
	require.NoError(t, err)
	rotated := newCodec(t, "b", "a")
	_, err = rotated.Decode(text, epoch)
	require.NoError(t, err, "the old secret still opens tokens during a rotation")
	_, err = newCodec(t, "b").Decode(text, epoch)
	require.ErrorIs(t, err, contact.ErrInvalidConfirmToken, "a dropped secret no longer does")
}

func TestConfirmTokenEncodeRejectsMalformedIDs(t *testing.T) {
	t.Parallel()
	codec := newCodec(t, "a")
	token := sampleToken(t)
	_, err := codec.Encode(contact.ConfirmToken{OrgID: "org_bad", ContactID: token.ContactID, Expires: token.Expires})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = codec.Encode(contact.ConfirmToken{OrgID: token.OrgID, ContactID: "ctc_bad", Expires: token.Expires})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func FuzzConfirmTokenDecode(f *testing.F) {
	f.Add("")
	f.Add("AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	f.Fuzz(func(t *testing.T, text string) {
		_, err := newCodec(t, "a").Decode(text, epoch)
		if err != nil {
			require.ErrorIs(t, err, contact.ErrInvalidConfirmToken)
		}
	})
}
