package rpc_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/rpc"
)

func newIdentServeMux() *http.ServeMux { return http.NewServeMux() }

// newIdentMux serves a CredentialService whose use cases are never reached.
func newIdentMux(t *testing.T, auth rpc.Authenticator) *httptest.Server {
	t.Helper()
	mux := newIdentServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{Authenticator: auth, Credentials: rpc.NewCredentialHandler(nil, nil)}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}
