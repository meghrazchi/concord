package tools_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

type env struct {
	fake *toolstest.Core
	core tools.Core
	reg  *tools.Registry
	inv  *tools.Invoker
	key  string
	auth *tools.Authenticator
}

// newEnv starts a seeded fake core; configure (optional) runs before the
// server starts, so tests never write the fake while it serves.
func newEnv(t *testing.T, configure func(*toolstest.Core), scopes ...string) *env {
	t.Helper()
	fake := toolstest.NewCore()
	fake.Seed()
	if configure != nil {
		configure(fake)
	}
	srv := fake.Serve(t)
	core := tools.NewCore(http.DefaultClient, srv.URL+"/")
	reg, err := tools.NewDefaultRegistry(core)
	require.NoError(t, err)
	if len(scopes) == 0 {
		scopes = toolstest.AllToolScopes
	}
	return &env{
		fake: fake, core: core, reg: reg,
		inv:  tools.NewInvoker(reg, core.Audit, tools.InvokerOptions{}),
		key:  fake.AddKey(t, authn.KindMCP, scopes...),
		auth: tools.NewAuthenticator(core.Credentials, nil),
	}
}

func (e *env) call(t *testing.T) tools.Call {
	t.Helper()
	p, err := e.auth.Authenticate(t.Context(), e.key)
	require.NoError(t, err)
	return tools.Call{Bearer: e.key, Principal: p, RequestID: "req_test"}
}

func (e *env) invoke(t *testing.T, tool, input string) tools.Result {
	t.Helper()
	return e.inv.Invoke(t.Context(), tools.Invocation{
		Tool: tool, Input: []byte(input), Call: e.call(t), Action: tools.ActionREST,
	})
}
