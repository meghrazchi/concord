package authn_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/authn"
)

func TestMailboxBearerRoundTrip(t *testing.T) {
	t.Parallel()
	for _, address := range []string{"ana@acme.com", "first_last@acme.com", "a+b@x.io"} {
		token := authn.MailboxBearer(address, "abcdefgh234567abcdefgh234567abcdef")
		gotAddress, gotSecret, ok := authn.ParseMailboxBearer(token)
		require.True(t, ok, address)
		assert.Equal(t, address, gotAddress)
		assert.Equal(t, "abcdefgh234567abcdefgh234567abcdef", gotSecret)
	}
}

func TestParseMailboxBearerRejects(t *testing.T) {
	t.Parallel()
	for _, token := range []string{
		"", "concord_smtp_abcdefghijkl_xyz", "concord_mbx_", "concord_mbx_secret", "concord_mbx__ana@acme.com", "concord_mbx_secret_",
	} {
		_, _, ok := authn.ParseMailboxBearer(token)
		assert.False(t, ok, token)
	}
}
