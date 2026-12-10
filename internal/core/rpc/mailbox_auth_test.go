package rpc_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

type recordingAuthenticator struct {
	got       string
	principal model.Principal
}

func (r *recordingAuthenticator) Authenticate(_ context.Context, secret string) (model.Principal, error) {
	r.got = secret
	return r.principal, nil
}

type recordingVerifier struct {
	address, secret string
	principal       model.Principal
}

func (r *recordingVerifier) AuthenticateAppPassword(_ context.Context, address, secret string) (model.Principal, error) {
	r.address, r.secret = address, secret
	return r.principal, nil
}

func TestMailboxAuthenticatorRoutesTokens(t *testing.T) {
	t.Parallel()
	keys := &recordingAuthenticator{principal: model.Principal{OrgID: "org_keys"}}
	passwords := &recordingVerifier{principal: model.Principal{OrgID: "org_mailbox"}}
	auth := rpc.NewMailboxAuthenticator(keys, passwords)

	p, err := auth.Authenticate(t.Context(), authn.MailboxBearer("ana@acme.com", "abcdefgh234567abcdefgh234567abcdef"))
	require.NoError(t, err)
	assert.Equal(t, model.OrgID("org_mailbox"), p.OrgID)
	assert.Equal(t, "ana@acme.com", passwords.address)
	assert.Equal(t, "abcdefgh234567abcdefgh234567abcdef", passwords.secret)
	assert.Empty(t, keys.got, "a mailbox token never reaches the key authenticator")

	p, err = auth.Authenticate(t.Context(), "concord_live_abcdefghijkl_xyz")
	require.NoError(t, err)
	assert.Equal(t, model.OrgID("org_keys"), p.OrgID)
	assert.Equal(t, "concord_live_abcdefghijkl_xyz", keys.got)

	keys.got = ""
	_, err = auth.Authenticate(t.Context(), authn.MailboxBearerPrefix+"nosecondpart")
	require.ErrorIs(t, err, model.ErrUnauthenticated, "a malformed mailbox token is refused, not tried as a key")
	assert.Empty(t, keys.got)
}
