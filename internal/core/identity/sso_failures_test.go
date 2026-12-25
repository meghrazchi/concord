package identity

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func (f *faults) PutSSOConfig(ctx context.Context, config model.SSOConfig) error {
	if err := f.err("PutSSOConfig"); err != nil {
		return err
	}
	return f.IdentityStore.PutSSOConfig(ctx, config)
}

func (f *faults) GetSSOConfig(ctx context.Context, org model.OrgID) (model.SSOConfig, error) {
	if err := f.err("GetSSOConfig"); err != nil {
		return model.SSOConfig{}, err
	}
	return f.IdentityStore.GetSSOConfig(ctx, org)
}

func (f *faults) DeleteSSOConfig(ctx context.Context, org model.OrgID) error {
	if err := f.err("DeleteSSOConfig"); err != nil {
		return err
	}
	return f.IdentityStore.DeleteSSOConfig(ctx, org)
}

func (f *faults) ListSSOConfigsByEmailDomain(ctx context.Context, domain string) ([]model.SSOConfig, error) {
	if err := f.err("ListSSOConfigsByEmailDomain"); err != nil {
		return nil, err
	}
	return f.IdentityStore.ListSSOConfigsByEmailDomain(ctx, domain)
}

func (f *faults) CreateSSOLogin(ctx context.Context, login model.SSOLogin) error {
	if err := f.err("CreateSSOLogin"); err != nil {
		return err
	}
	return f.IdentityStore.CreateSSOLogin(ctx, login)
}

func (f *faults) ConsumeSSOLogin(ctx context.Context, hash []byte, now time.Time) (model.SSOLogin, error) {
	if err := f.err("ConsumeSSOLogin"); err != nil {
		return model.SSOLogin{}, err
	}
	return f.IdentityStore.ConsumeSSOLogin(ctx, hash, now)
}

// failing breaks one store method of the world.
func failing(method string) func(*testing.T, *ssoWorld) {
	return func(_ *testing.T, world *ssoWorld) { world.store.set(method, errBoom) }
}

// rebuilt replaces one dependency of the world's service.
func rebuilt(change func(*Deps)) func(*testing.T, *ssoWorld) {
	return func(t *testing.T, world *ssoWorld) {
		t.Helper()
		idp := world.svc.d.OIDC
		world.svc = world.with(t, func(d *Deps) {
			d.Access, d.OIDC = world.rules, idp
			change(d)
		})
	}
}

// randomness replaces the built service's randomness source (New itself
// draws from it, so it cannot go through rebuilt).
func randomness(source io.Reader) func(*testing.T, *ssoWorld) {
	return func(_ *testing.T, world *ssoWorld) { world.svc.d.Rand = source }
}

func TestSSOManagementFailures(t *testing.T) {
	t.Parallel()
	put := func(t *testing.T, world *ssoWorld, secret string) error {
		t.Helper()
		in := ssoInput
		in.ClientSecret = secret
		_, err := world.svc.PutSSOConfig(t.Context(), world.c, world.owner, world.org, in)
		return err
	}
	read := func(t *testing.T, world *ssoWorld) error {
		t.Helper()
		_, err := world.svc.SSOConfig(t.Context(), world.owner, world.org)
		return err
	}
	replace := func(t *testing.T, world *ssoWorld) error {
		t.Helper()
		return put(t, world, "s3cret")
	}
	keep := func(t *testing.T, world *ssoWorld) error {
		t.Helper()
		return put(t, world, "")
	}
	remove := func(t *testing.T, world *ssoWorld) error {
		t.Helper()
		return world.svc.DeleteSSOConfig(t.Context(), world.c, world.owner, world.org)
	}
	tests := []struct {
		name     string
		sabotage func(*testing.T, *ssoWorld)
		act      func(*testing.T, *ssoWorld) error
		want     error
	}{
		{name: "read", sabotage: failing("GetSSOConfig"), act: read, want: errBoom},
		{name: "replace: domain lookup", sabotage: rebuilt(func(d *Deps) { d.Tx = failTx{} }), act: replace, want: errBoom},
		{name: "replace: sealing", sabotage: rebuilt(func(d *Deps) { d.Keys = failKeys{} }), act: replace, want: errBoom},
		{name: "replace: store", sabotage: failing("PutSSOConfig"), act: replace, want: errBoom},
		{name: "replace: audit", sabotage: failing("AppendIdentityEvent"), act: replace, want: errBoom},
		{name: "keep secret: stored lookup", sabotage: failing("GetSSOConfig"), act: keep, want: errBoom},
		{name: "delete", sabotage: failing("DeleteSSOConfig"), act: remove, want: errBoom},
		{name: "delete: nothing stored", sabotage: func(t *testing.T, world *ssoWorld) {
			t.Helper()
			require.NoError(t, remove(t, world))
		}, act: remove, want: model.ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			world := newSSOWorld(t)
			world.configure(t, ssoInput)
			tt.sabotage(t, world)
			require.ErrorIs(t, tt.act(t, world), tt.want)
		})
	}
}

func TestSSOManagementRefusals(t *testing.T) {
	t.Parallel()
	world := newSSOWorld(t)
	ctx := t.Context()

	require.ErrorIs(t, world.svc.DeleteSSOConfig(ctx, world.c, "not-a-session", world.org), model.ErrUnauthenticated)
	for name, change := range map[string]func(*SSOInput){
		"long secret": func(in *SSOInput) { in.ClientSecret = string(make([]byte, maxClientSecretLen+1)) },
		"bare domain": func(in *SSOInput) { in.EmailDomain = "corp" },
	} {
		bad := ssoInput
		change(&bad)
		_, err := world.svc.PutSSOConfig(ctx, world.c, world.owner, world.org, bad)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}

	world.svc = world.with(t, func(d *Deps) { d.Access = world.rules })
	_, err := world.svc.SSOConfig(ctx, world.owner, world.org)
	requireReason(t, err, reason.NotFound)
	_, err = world.svc.BeginSSOLogin(ctx, world.c, "dev@corp.example")
	requireReason(t, err, reason.NotFound)
	_, err = world.svc.CompleteSSOLogin(ctx, world.c, "state", "state", "code")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestSSOBeginFailures(t *testing.T) {
	t.Parallel()
	// Each sign-in start draws a state, a nonce and a verifier.
	randomFor := func(tokens int) func(*testing.T, *ssoWorld) {
		return randomness(&limitedRand{n: tokens * 32})
	}
	tests := []struct {
		name     string
		sabotage func(*testing.T, *ssoWorld)
		want     error
	}{
		{name: "limiter", sabotage: rebuilt(func(d *Deps) { d.Limiter = failLimiter{} }), want: model.ErrUnavailable},
		{name: "provider lookup", sabotage: failing("ListSSOConfigsByEmailDomain"), want: errBoom},
		{name: "domain lookup", sabotage: rebuilt(func(d *Deps) { d.Tx = failTx{} }), want: errBoom},
		{name: "client secret", sabotage: rebuilt(func(d *Deps) { d.Keys = failKeys{} }), want: errBoom},
		{name: "no state", sabotage: randomFor(0), want: errBoom},
		{name: "no nonce", sabotage: randomFor(1), want: errBoom},
		{name: "no verifier", sabotage: randomFor(2), want: errBoom},
		{name: "provider down", sabotage: func(_ *testing.T, world *ssoWorld) { world.idp.err = errBoom }, want: errBoom},
		{name: "store", sabotage: failing("CreateSSOLogin"), want: errBoom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			world := newSSOWorld(t)
			world.configure(t, ssoInput)
			tt.sabotage(t, world)
			_, err := world.svc.BeginSSOLogin(t.Context(), world.c, "dev@corp.example")
			require.ErrorIs(t, err, tt.want)
		})
	}
	_, err := newSSOWorld(t).svc.BeginSSOLogin(t.Context(), Client{}, "not-an-address")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestSSOCompleteFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		sabotage func(*testing.T, *ssoWorld)
		want     error
	}{
		{name: "limiter", sabotage: rebuilt(func(d *Deps) { d.Limiter = failLimiter{} }), want: model.ErrUnavailable},
		{name: "pending sign-in", sabotage: failing("ConsumeSSOLogin"), want: errBoom},
		{name: "provider lookup", sabotage: failing("GetSSOConfig"), want: errBoom},
		{name: "provider removed", sabotage: func(t *testing.T, world *ssoWorld) {
			t.Helper()
			require.NoError(t, world.svc.DeleteSSOConfig(t.Context(), world.c, world.owner, world.org))
		}, want: model.ErrUnauthenticated},
		{name: "client secret", sabotage: rebuilt(func(d *Deps) { d.Keys = failKeys{} }), want: errBoom},
		{name: "code refused", sabotage: func(_ *testing.T, world *ssoWorld) { world.idp.err = errBoom }, want: errBoom},
		{name: "domain lookup", sabotage: rebuilt(func(d *Deps) { d.Tx = failTx{} }), want: errBoom},
		{name: "account lookup", sabotage: failing("GetUserByEmail"), want: errBoom},
		{name: "account creation", sabotage: failing("CreateUser"), want: errBoom},
		{name: "account ID", sabotage: rebuilt(func(d *Deps) { d.IDs = failIDs{} }), want: errBoom},
		{name: "membership lookup", sabotage: failing("GetMembership"), want: errBoom},
		{name: "joining", sabotage: failing("AddMembership"), want: errBoom},
		{name: "session", sabotage: failing("CreateSession"), want: errBoom},
		{name: "session token", sabotage: randomness(emptyRand{}), want: io.ErrUnexpectedEOF},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			world := newSSOWorld(t)
			world.configure(t, ssoInput)
			redirect, err := world.svc.BeginSSOLogin(t.Context(), world.c, "dev@corp.example")
			require.NoError(t, err)
			tt.sabotage(t, world)
			_, err = world.svc.CompleteSSOLogin(t.Context(), world.c, redirect.State, redirect.State, "code")
			require.ErrorIs(t, err, tt.want)
		})
	}
}

func TestSSOTakeOverFailures(t *testing.T) {
	t.Parallel()
	for name, sabotage := range map[string]func(*testing.T, *ssoWorld){
		"replacement hash": randomness(&limitedRand{n: 0}),
		"password":         failing("ChangePassword"),
		"verification":     failing("MarkEmailVerified"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			world := newSSOWorld(t)
			world.configure(t, ssoInput)
			require.NoError(t, world.svc.SignUp(t.Context(), world.c, "dev@corp.example", testPassword))
			redirect, err := world.svc.BeginSSOLogin(t.Context(), world.c, "dev@corp.example")
			require.NoError(t, err)
			sabotage(t, world)
			_, err = world.svc.CompleteSSOLogin(t.Context(), world.c, redirect.State, redirect.State, "code")
			require.ErrorIs(t, err, errBoom)
		})
	}
}

// A state the browser agrees on but Concord never issued is refused.
func TestSSOForgedStateIsRefused(t *testing.T) {
	t.Parallel()
	world := newSSOWorld(t)
	world.configure(t, ssoInput)
	_, err := world.svc.CompleteSSOLogin(t.Context(), world.c, "forged", "forged", "code")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}
