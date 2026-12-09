package webhook

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func TestNewRequiresDependencies(t *testing.T) {
	t.Parallel()
	_, err := New(Deps{})
	require.Error(t, err)
}

func TestCreateListDelete(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	registered, err := env.svc.Create(t.Context(), env.adminA, CreateInput{
		URL:            "  https://Hooks.Acme.Example:8443/concord?x=1  ",
		Events:         []string{"email.delivered", " email.bounced", "email.delivered"},
		IdempotencyKey: idemKey(),
	})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(registered.Secret, SecretPrefix))
	assert.Len(t, registered.Secret, len(SecretPrefix)+43)
	assert.Equal(t, "https://Hooks.Acme.Example:8443/concord?x=1", registered.Endpoint.URL)
	assert.Equal(t, []model.WebhookEventType{model.WebhookEmailDelivered, model.WebhookEmailBounced}, registered.Endpoint.Events)
	assert.True(t, registered.Endpoint.Active)
	assert.NotContains(t, string(registered.Endpoint.SecretSealed), registered.Secret, "the secret is stored sealed")
	opened, err := env.keys.Decrypt(t.Context(), registered.Endpoint.SecretSealed, SecretAAD(env.orgA, registered.Endpoint.ID))
	require.NoError(t, err)
	assert.Equal(t, registered.Secret, string(opened))
	_, err = env.keys.Decrypt(t.Context(), registered.Endpoint.SecretSealed, SecretAAD(env.orgB, registered.Endpoint.ID))
	require.Error(t, err, "the secret is bound to its organization")

	page, err := env.svc.List(t.Context(), env.adminA, model.PageRequest{Size: 10})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, registered.Endpoint.ID, page.Items[0].ID)
	other, err := env.svc.List(t.Context(), env.adminB, model.PageRequest{Size: 10})
	require.NoError(t, err)
	assert.Empty(t, other.Items, "tenants never see each other's endpoints")

	require.ErrorIs(t, env.svc.Delete(t.Context(), env.adminB, string(registered.Endpoint.ID), ""), model.ErrNotFound)
	require.ErrorIs(t, env.svc.Delete(t.Context(), env.adminA, string(registered.Endpoint.ID), "bad key with spaces"), model.ErrInvalid)
	require.ErrorIs(t, env.svc.Delete(t.Context(), env.adminA, "nope", ""), model.ErrInvalid)
	require.NoError(t, env.svc.Delete(t.Context(), env.adminA, string(registered.Endpoint.ID), idemKey()))
	require.ErrorIs(t, env.svc.Delete(t.Context(), env.adminA, string(registered.Endpoint.ID), ""), model.ErrNotFound)
	page, err = env.svc.List(t.Context(), env.adminA, model.PageRequest{Size: 10})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	assert.ElementsMatch(t, []string{ActionCreate, ActionDelete}, env.auditActions(env.orgA))
}

func TestCreateIsIdempotent(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	in := CreateInput{URL: "https://" + hookHost + "/a", Events: []string{"email.sent"}, IdempotencyKey: idemKey()}
	first, err := env.svc.Create(t.Context(), env.adminA, in)
	require.NoError(t, err)
	again, err := env.svc.Create(t.Context(), env.adminA, in)
	require.NoError(t, err)
	assert.Equal(t, first.Endpoint.ID, again.Endpoint.ID)
	assert.Equal(t, first.Secret, again.Secret, "a retry shows the same secret")

	in.URL += "/other"
	_, err = env.svc.Create(t.Context(), env.adminA, in)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict)
	n, err := env.stores.Webhooks.CountWebhookEndpoints(t.Context(), env.orgA)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

func TestCreateRefusals(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.resolver.SetIP("internal.acme.example", netip.MustParseAddr("10.1.2.3"))
	env.resolver.SetIP("loop.acme.example", netip.MustParseAddr("127.0.0.1"))
	env.resolver.SetIP("mixed.acme.example", publicIP, netip.MustParseAddr("fd00::1"))
	env.resolver.SetIP("meta.acme.example", netip.MustParseAddr("169.254.169.254"))
	env.resolver.SetIP("mapped.acme.example", netip.MustParseAddr("::ffff:127.0.0.1"))
	env.resolver.SetError("broken.acme.example", model.ErrUnavailable)
	env.resolver.SetError("bad.acme.example", model.ErrInvalid)
	good := []string{"email.delivered"}
	for name, tc := range map[string]struct {
		p      model.Principal
		url    string
		events []string
		want   error
	}{
		"unauthenticated":   {model.Principal{}, "https://" + hookHost, good, model.ErrUnauthenticated},
		"no scope":          {model.Principal{OrgID: env.orgA, Scopes: []model.Scope{model.ScopeWebhookRead}}, "https://" + hookHost, good, model.ErrPermissionDenied},
		"http":              {env.adminA, "http://" + hookHost, good, model.ErrInvalid},
		"ftp":               {env.adminA, "ftp://" + hookHost, good, model.ErrInvalid},
		"empty":             {env.adminA, "", good, model.ErrInvalid},
		"relative":          {env.adminA, "/hook", good, model.ErrInvalid},
		"opaque":            {env.adminA, "https:hooks.acme.example", good, model.ErrInvalid},
		"too long":          {env.adminA, "https://" + hookHost + "/" + strings.Repeat("a", MaxURLLen), good, model.ErrInvalid},
		"space":             {env.adminA, "https://" + hookHost + "/a b", good, model.ErrInvalid},
		"userinfo":          {env.adminA, "https://u:p@" + hookHost, good, model.ErrInvalid},
		"fragment":          {env.adminA, "https://" + hookHost + "/#x", good, model.ErrInvalid},
		"no host":           {env.adminA, "https:///path", good, model.ErrInvalid},
		"bad port":          {env.adminA, "https://" + hookHost + ":0/", good, model.ErrInvalid},
		"huge port":         {env.adminA, "https://" + hookHost + ":70000/", good, model.ErrInvalid},
		"bad host":          {env.adminA, "https://bad_host!/", good, model.ErrInvalid},
		"localhost":         {env.adminA, "https://localhost/", good, model.ErrInvalid},
		"loopback v4":       {env.adminA, "https://127.0.0.1/", good, model.ErrInvalid},
		"loopback v6":       {env.adminA, "https://[::1]/", good, model.ErrInvalid},
		"private literal":   {env.adminA, "https://192.168.1.1/", good, model.ErrInvalid},
		"metadata literal":  {env.adminA, "https://169.254.169.254/", good, model.ErrInvalid},
		"private resolved":  {env.adminA, "https://internal.acme.example/", good, model.ErrInvalid},
		"loopback resolved": {env.adminA, "https://loop.acme.example/", good, model.ErrInvalid},
		"one private addr":  {env.adminA, "https://mixed.acme.example/", good, model.ErrInvalid},
		"metadata resolved": {env.adminA, "https://meta.acme.example/", good, model.ErrInvalid},
		"v4-mapped v6":      {env.adminA, "https://mapped.acme.example/", good, model.ErrInvalid},
		"nxdomain":          {env.adminA, "https://nowhere.acme.example/", good, model.ErrInvalid},
		"resolver invalid":  {env.adminA, "https://bad.acme.example/", good, model.ErrInvalid},
		"resolver down":     {env.adminA, "https://broken.acme.example/", good, model.ErrUnavailable},
		"no events":         {env.adminA, "https://" + hookHost, nil, model.ErrInvalid},
		"unknown event":     {env.adminA, "https://" + hookHost, []string{"email.rejected"}, model.ErrInvalid},
	} {
		_, err := env.svc.Create(t.Context(), tc.p, CreateInput{URL: tc.url, Events: tc.events, IdempotencyKey: idemKey()})
		require.ErrorIs(t, err, tc.want, name)
	}
	n, err := env.stores.Webhooks.CountWebhookEndpoints(t.Context(), env.orgA)
	require.NoError(t, err)
	assert.Zero(t, n, "nothing refused is stored")
}

func TestCreateInsecurePolicyForDevelopment(t *testing.T) {
	t.Parallel()
	f := newFixture(t, func(d *Deps) { d.Policy = URLPolicy{AllowInsecure: true} })
	for _, u := range []string{"http://localhost:8080/hook", "http://127.0.0.1:9000/", "https://10.0.0.5/", "http://[::1]:8080/"} {
		_, err := f.svc.Create(t.Context(), f.adminA, CreateInput{URL: u, Events: []string{"email.sent"}, IdempotencyKey: idemKey()})
		require.NoError(t, err, u)
	}
	for _, u := range []string{"https://169.254.169.254/", "https://0.0.0.0/", "ftp://localhost/"} {
		_, err := f.svc.Create(t.Context(), f.adminA, CreateInput{URL: u, Events: []string{"email.sent"}, IdempotencyKey: idemKey()})
		require.ErrorIs(t, err, model.ErrInvalid, "metadata and unspecified stay blocked: "+u)
	}
	assert.True(t, URLPolicy{AllowInsecure: true}.Addresses().AllowPrivate)
	assert.False(t, URLPolicy{}.Addresses().AllowPrivate)
}

func TestCreateLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for range ports.MaxWebhookEndpoints {
		f.endpoint(f.adminA)
	}
	_, err := f.svc.Create(t.Context(), f.adminA, CreateInput{URL: "https://" + hookHost, Events: []string{"email.sent"}, IdempotencyKey: idemKey()})
	require.ErrorIs(t, err, model.ErrInvalid)
	f.endpoint(f.adminB) // the limit is per organization
}

func TestCreateSecretGenerationFailure(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.svc.random = iotest.ErrReader(errors.New("no entropy"))
	_, err := f.svc.Create(t.Context(), f.adminA, CreateInput{URL: "https://" + hookHost, Events: []string{"email.sent"}, IdempotencyKey: idemKey()})
	require.Error(t, err)
	assert.Empty(t, f.auditActions(f.orgA))
}

func TestListScopes(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	writeOnly := model.Principal{OrgID: env.orgA, Scopes: []model.Scope{model.ScopeWebhookWrite}}
	_, err := env.svc.List(t.Context(), writeOnly, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.ListDeliveries(t.Context(), writeOnly, "whk_x", model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	readOnly := model.Principal{OrgID: env.orgA, Scopes: []model.Scope{model.ScopeWebhookRead}}
	require.ErrorIs(t, env.svc.Delete(t.Context(), readOnly, "whk_x", ""), model.ErrPermissionDenied)
	_, err = env.svc.Replay(t.Context(), readOnly, "whd_x", idemKey())
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.ListDeliveries(t.Context(), env.adminA, "nope", model.PageRequest{})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.List(t.Context(), env.adminA, model.PageRequest{Cursor: "%%%"})
	require.Error(t, err)
}

func TestReplay(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	registered := env.endpoint(env.adminA)
	fan := NewFanout(env.ids, env.clock)
	ev := model.OrgEvent{ID: model.NewEventID(env.newID()), Type: model.WebhookEmailDelivered, OccurredAt: epoch}
	require.NoError(t, fan.Publish(t.Context(), env.stores, env.orgA, []model.OrgEvent{ev}))
	orig := env.deliveries(env.orgA, registered.Endpoint.ID)
	require.Len(t, orig, 1)

	env.clock.Advance(time.Hour)
	key := idemKey()
	replayed, err := env.svc.Replay(t.Context(), env.adminA, string(orig[0].ID), key)
	require.NoError(t, err)
	assert.NotEqual(t, orig[0].ID, replayed.ID)
	assert.Equal(t, orig[0].EventID, replayed.EventID, "a replay keeps the event ID so receivers can de-duplicate")
	assert.Equal(t, orig[0].Payload, replayed.Payload)
	assert.Equal(t, model.WebhookPending, replayed.Status)
	assert.Equal(t, env.clock.Now(), replayed.NextRetryAt)
	assert.Equal(t, int64(1), env.notified.Load())

	again, err := env.svc.Replay(t.Context(), env.adminA, string(orig[0].ID), key)
	require.NoError(t, err)
	assert.Equal(t, replayed.ID, again.ID)
	assert.Equal(t, int64(1), env.notified.Load(), "an idempotent retry queues nothing")

	page, err := env.svc.ListDeliveries(t.Context(), env.adminA, string(registered.Endpoint.ID), model.PageRequest{Size: 10})
	require.NoError(t, err)
	assert.Len(t, page.Items, 2)
	assert.Contains(t, env.auditActions(env.orgA), ActionReplay)

	_, err = env.svc.Replay(t.Context(), env.adminB, string(orig[0].ID), idemKey())
	require.ErrorIs(t, err, model.ErrNotFound, "another tenant's delivery does not exist")
	_, err = env.svc.Replay(t.Context(), env.adminA, "nope", idemKey())
	require.ErrorIs(t, err, model.ErrInvalid)

	// Replaying to a disabled endpoint enables it again.
	for range 2 {
		_, err = env.stores.Webhooks.RecordWebhookEndpointHealth(t.Context(), env.orgA, registered.Endpoint.ID, false, env.clock.Advance(73*time.Hour), 72*time.Hour, DisabledReason)
		require.NoError(t, err)
	}
	_, err = env.svc.Replay(t.Context(), env.adminA, string(orig[0].ID), idemKey())
	require.NoError(t, err)
	e, err := env.stores.Webhooks.GetWebhookEndpoint(t.Context(), env.orgA, registered.Endpoint.ID)
	require.NoError(t, err)
	assert.True(t, e.Active)
	assert.Contains(t, env.auditActions(env.orgA), ActionEnable)
}
