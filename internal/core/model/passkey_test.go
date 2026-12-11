package model_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func validPasskey() model.Passkey {
	return model.Passkey{
		ID: model.NewPasskeyID(model.UUID{1}), UserID: model.NewUserID(model.UUID{2}), CredentialID: []byte("cred"),
		PublicKey: []byte("key"), Name: "Laptop", AAGUID: make([]byte, 16), CreatedAt: time.Unix(1, 0),
	}
}

func TestPasskeyValidate(t *testing.T) {
	t.Parallel()
	require.NoError(t, validPasskey().Validate())
	noAAGUID := validPasskey()
	noAAGUID.AAGUID = nil
	require.NoError(t, noAAGUID.Validate(), "the AAGUID may be empty")

	for name, change := range map[string]func(*model.Passkey){
		"no id":           func(p *model.Passkey) { p.ID = "" },
		"no user":         func(p *model.Passkey) { p.UserID = "" },
		"no credential":   func(p *model.Passkey) { p.CredentialID = nil },
		"no key":          func(p *model.Passkey) { p.PublicKey = nil },
		"no name":         func(p *model.Passkey) { p.Name = "" },
		"name too long":   func(p *model.Passkey) { p.Name = strings.Repeat("n", model.MaxPasskeyNameLen+1) },
		"short aaguid":    func(p *model.Passkey) { p.AAGUID = []byte{1} },
		"no created time": func(p *model.Passkey) { p.CreatedAt = time.Time{} },
	} {
		p := validPasskey()
		change(&p)
		require.ErrorIs(t, p.Validate(), model.ErrInvalid, name)
	}
	long := validPasskey()
	long.Name = strings.Repeat("n", model.MaxPasskeyNameLen)
	require.NoError(t, long.Validate(), "the longest name")
}

func TestPasskeyChallengeValidate(t *testing.T) {
	t.Parallel()
	valid := model.PasskeyChallenge{
		TokenHash: make([]byte, model.TokenHashLen), Purpose: model.PasskeyMFA, SessionData: []byte("{}"),
		CreatedAt: time.Unix(1, 0), ExpiresAt: time.Unix(2, 0),
	}
	require.NoError(t, valid.Validate())
	for name, change := range map[string]func(*model.PasskeyChallenge){
		"unknown purpose": func(c *model.PasskeyChallenge) { c.Purpose = "other" },
		"short hash":      func(c *model.PasskeyChallenge) { c.TokenHash = []byte{1} },
		"no data":         func(c *model.PasskeyChallenge) { c.SessionData = nil },
		"no created time": func(c *model.PasskeyChallenge) { c.CreatedAt = time.Time{} },
		"no expiry":       func(c *model.PasskeyChallenge) { c.ExpiresAt = time.Time{} },
	} {
		c := valid
		change(&c)
		require.ErrorIs(t, c.Validate(), model.ErrInvalid, name)
	}
	for _, p := range []model.PasskeyPurpose{model.PasskeyRegister, model.PasskeyLogin, model.PasskeyMFA} {
		assert.True(t, p.Valid(), string(p))
	}
	assert.False(t, model.PasskeyPurpose("").Valid())
}

func TestPasskeyHelpers(t *testing.T) {
	t.Parallel()
	p := validPasskey()
	assert.True(t, p.Usable())
	assert.True(t, p.HasCredentialID([]byte("cred")))
	assert.False(t, p.HasCredentialID([]byte("other")))
	p.CloneSuspectedAt = time.Unix(5, 0)
	assert.False(t, p.Usable(), "a flagged passkey does not authenticate")

	copied := validPasskey()
	copied.Transports = []string{"usb"}
	clone := copied.Clone()
	clone.CredentialID[0], clone.PublicKey[0], clone.AAGUID[0], clone.Transports[0] = 'X', 'X', 9, "x"
	assert.Equal(t, []byte("cred"), copied.CredentialID, "Clone copies the slices")
	assert.Equal(t, []byte("key"), copied.PublicKey)
	assert.Equal(t, byte(0), copied.AAGUID[0])
	assert.Equal(t, "usb", copied.Transports[0])
}

func TestPasskeyIDRoundTrip(t *testing.T) {
	t.Parallel()
	id := model.NewPasskeyID(model.UUID{7})
	assert.True(t, strings.HasPrefix(string(id), "pky_"))
	parsed, err := model.ParsePasskeyID(string(id))
	require.NoError(t, err)
	assert.Equal(t, id, parsed)
	u, err := id.UUID()
	require.NoError(t, err)
	assert.Equal(t, model.UUID{7}, u)
	_, err = model.ParsePasskeyID("ses_" + string(id)[4:])
	require.ErrorIs(t, err, model.ErrInvalid, "another kind of ID")
}

func TestUserMFAEnabled(t *testing.T) {
	t.Parallel()
	assert.False(t, model.User{}.MFAEnabled())
	assert.True(t, model.User{PasskeyEnabled: true}.MFAEnabled(), "a passkey counts where TOTP does")
	totp := model.User{TOTPEnabledAt: time.Unix(1, 0), TOTPSealed: []byte("s")}
	assert.True(t, totp.MFAEnabled())
}
