package feedback_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/feedback"
	"github.com/meghrazchi/concord/internal/core/model"
)

const (
	domA model.DomainID = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V"
	domB model.DomainID = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2W"
)

func TestTokens(t *testing.T) {
	t.Parallel()
	tokens, err := feedback.NewTokens(secret)
	require.NoError(t, err)
	token := tokens.Token(domA)
	assert.Len(t, token, feedback.TokenLength)
	assert.Equal(t, strings.ToLower(token), token)
	assert.Equal(t, token, tokens.Token(domA), "deterministic")
	assert.NotEqual(t, token, tokens.Token(domB))
	assert.True(t, tokens.Verify(domA, token))
	assert.True(t, tokens.Verify(domA, strings.ToUpper(token)), "case folded by a mail system")
	assert.False(t, tokens.Verify(domB, token), "another domain's token")

	forged := []byte(token)
	forged[0] ^= 1
	for name, tok := range map[string]string{
		"flipped":   string(forged),
		"short":     token[:23],
		"long":      token + "a",
		"not b32":   strings.Repeat("1", feedback.TokenLength),
		"empty":     "",
		"padding":   token[:22] + "==",
		"all zeros": strings.Repeat("a", feedback.TokenLength),
	} {
		assert.False(t, tokens.Verify(domA, tok), name)
	}

	other, err := feedback.NewTokens([]byte(strings.Repeat("x", feedback.MinSecretBytes)))
	require.NoError(t, err)
	assert.False(t, other.Verify(domA, token), "a token under another secret")
}

func TestTokensRotation(t *testing.T) {
	t.Parallel()
	old, err := feedback.NewTokens(secret)
	require.NoError(t, err)
	next := []byte("rotated-secret-0123456789abcdef-0123")
	rotated, err := feedback.ParseSecrets(" " + string(next) + " ,, " + string(secret))
	require.NoError(t, err)
	assert.NotEqual(t, old.Token(domA), rotated.Token(domA), "the first secret derives")
	assert.True(t, rotated.Verify(domA, old.Token(domA)), "the old address still verifies")
	assert.True(t, rotated.Verify(domA, rotated.Token(domA)))
	done, err := feedback.NewTokens(next)
	require.NoError(t, err)
	assert.False(t, done.Verify(domA, old.Token(domA)), "removed with the old secret")
}

func TestNewTokensValidates(t *testing.T) {
	t.Parallel()
	_, err := feedback.NewTokens()
	require.ErrorIs(t, err, feedback.ErrNoSecrets)
	_, err = feedback.ParseSecrets(" , ")
	require.ErrorIs(t, err, feedback.ErrNoSecrets)
	_, err = feedback.NewTokens(secret, []byte("short"))
	require.Error(t, err)

	// The codec copies the secret.
	s := append([]byte(nil), secret...)
	tk, err := feedback.NewTokens(s)
	require.NoError(t, err)
	before := tk.Token(domA)
	s[0] ^= 1
	assert.Equal(t, before, tk.Token(domA))
}

func TestAddress(t *testing.T) {
	t.Parallel()
	tk, err := feedback.NewTokens(secret)
	require.NoError(t, err)
	tok := tk.Token(domA)
	assert.Equal(t, "dmarc+"+tok+"@dmarc.concord.example", tk.Address("dmarc@dmarc.concord.example", domA))
	assert.Equal(t, "tlsrpt+"+tok+"@concord.example", tk.Address("tlsrpt+old@concord.example", domA))
	assert.Equal(t, "nohost", tk.Address("nohost", domA))

	r, err := feedback.ParseRecipient(tk.Address("dmarc@x.example", domA))
	require.NoError(t, err)
	assert.Equal(t, feedback.Recipient{Kind: model.ReportDMARC, Token: tok}, r)
	r, err = feedback.ParseRecipient(strings.ToUpper(tk.Address("tlsrpt@x.example", domA)))
	require.NoError(t, err)
	assert.Equal(t, feedback.Recipient{Kind: model.ReportTLSRPT, Token: tok}, r)
}

func TestParseRecipientRejects(t *testing.T) {
	t.Parallel()
	tok := strings.Repeat("a", feedback.TokenLength)
	for name, addr := range map[string]string{
		"empty":        "",
		"too long":     "dmarc+" + tok + "@" + strings.Repeat("h", 250),
		"no at":        "dmarc+" + tok,
		"no host":      "dmarc+" + tok + "@",
		"two ats":      "dmarc+" + tok + "@a@b",
		"space":        "dmarc+" + tok + " @x",
		"crlf":         "dmarc+" + tok + "@x\r\n",
		"nul":          "dmarc+" + tok + "@x\x00",
		"angle":        "<dmarc+" + tok + "@x>",
		"quote":        `"dmarc+` + tok + `"@x`,
		"wrong prefix": "abuse+" + tok + "@x",
		"short token":  "dmarc+" + tok[1:] + "@x",
		"long token":   "tlsrpt+" + tok + "a@x",
	} {
		_, err := feedback.ParseRecipient(addr)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
}
