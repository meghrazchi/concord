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
	f := newFixture(t)
	c, err := f.svc.Create(t.Context(), f.adminA, CreateInput{
		URL:            "  https://Hooks.Acme.Example:8443/concord?x=1  ",
		Events:         []string{"email.delivered", " email.bounced", "email.delivered"},
		IdempotencyKey: idemKey(),
	})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(c.Secret, SecretPrefix))
	assert.Len(t, c.Secret, len(SecretPrefix)+43)
	assert.Equal(t, "https://Hooks.Acme.Example:8443/concord?x=1", c.Endpoint.URL)
	assert.Equal(t, []model.WebhookEventType{model.WebhookEmailDelivered, model.WebhookEmailBounced}, c.Endpoint.Events)
	assert.True(t, c.Endpoint.Active)
	assert.NotContains(t, string(c.Endpoint.SecretSealed), c.Secret, "the secret is stored sealed")
	opened, err := f.keys.Decrypt(t.Context(), c.Endpoint.SecretSealed, SecretAAD(f.orgA, c.Endpoint.ID))
	require.NoError(t, err)
	assert.Equal(t, c.Secret, string(opened))
	_, err = f.keys.Decrypt(t.Context(), c.Endpoint.SecretSealed, SecretAAD(f.orgB, c.Endpoint.ID))
	require.Error(t, err, "the secret is bound to its organization")

	page, err := f.svc.List(t.Context(), f.adminA, model.PageRequest{Size: 10})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, c.Endpoint.ID, page.Items[0].ID)
	other, err := f.svc.List(t.Context(), f.adminB, model.PageRequest{Size: 10})
	require.NoError(t, err)
	assert.Empty(t, other.Items, "tenants never see each other's endpoints")

	require.ErrorIs(t, f.svc.Delete(t.Context(), f.adminB, string(c.Endpoint.ID), ""), model.ErrNotFound)
	require.ErrorIs(t, f.svc.Delete(t.Context(), f.adminA, string(c.Endpoint.ID), "bad key with spaces"), model.ErrInvalid)
	require.ErrorIs(t, f.svc.Delete(t.Context(), f.adminA, "nope", ""), model.ErrInvalid)
	require.NoError(t, f.svc.Delete(t.Context(), f.adminA, string(c.Endpoint.ID), idemKey()))
	require.ErrorIs(t, f.svc.Delete(t.Context(), f.adminA, string(c.Endpoint.ID), ""), model.ErrNotFound)
	page, err = f.svc.List(t.Context(), f.adminA, model.PageRequest{Size: 10})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	assert.ElementsMatch(t, []string{ActionCreate, ActionDelete}, f.auditActions(f.orgA))
}

func TestCreateIsIdempotent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	in := CreateInput{URL: "https://" + hookHost + "/a", Events: []string{"email.sent"}, IdempotencyKey: idemKey()}
	first, err := f.svc.Create(t.Context(), f.adminA, in)
	require.NoError(t, err)
	again, err := f.svc.Create(t.Context(), f.adminA, in)
	require.NoError(t, err)
	assert.Equal(t, first.Endpoint.ID, again.Endpoint.ID)
	assert.Equal(t, first.Secret, again.Secret, "a retry shows the same secret")

	in.URL += "/other"
	_, err = f.svc.Create(t.Context(), f.adminA, in)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict)
	n, err := f.stores.Webhooks.CountWebhookEndpoints(t.Context(), f.orgA)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

func TestCreateRefusals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.resolver.SetIP("internal.acme.example", netip.MustParseAddr("10.1.2.3"))
	f.resolver.SetIP("loop.acme.example", netip.MustParseAddr("127.0.0.1"))
	f.resolver.SetIP("mixed.acme.example", publicIP, netip.MustParseAddr("fd00::1"))
	f.resolver.SetIP("meta.acme.example", netip.MustParseAddr("169.254.169.254"))
	f.resolver.SetIP("mapped.acme.example", netip.MustParseAddr("::ffff:127.0.0.1"))
	f.resolver.SetError("broken.acme.example", model.ErrUnavailable)
	f.resolver.SetError("bad.acme.example", model.ErrInvalid)
	good := []string{"email.delivered"}
	for name, tc := range map[string]struct {
		p      model.Principal
		url    string
		events []string
		want   error
	}{
		"unauthenticated":   {model.Principal{}, "https://" + hookHost, good, model.ErrUnauthenticated},
		"no scope":          {model.Principal{OrgID: f.orgA, Scopes: []model.Scope{model.ScopeWebhookRead}}, "https://" + hookHost, good, model.ErrPermissionDenied},
		"http":              {f.adminA, "http://" + hookHost, good, model.ErrInvalid},
		"ftp":               {f.adminA, "ftp://" + hookHost, good, model.ErrInvalid},
		"empty":             {f.adminA, "", good, model.ErrInvalid},
		"relative":          {f.adminA, "/hook", good, model.ErrInvalid},
		"opaque":            {f.adminA, "https:hooks.acme.example", good, model.ErrInvalid},
		"too long":          {f.adminA, "https://" + hookHost + "/" + strings.Repeat("a", MaxURLLen), good, model.ErrInvalid},
		"space":             {f.adminA, "https://" + hookHost + "/a b", good, model.ErrInvalid},
		"userinfo":          {f.adminA, "https://u:p@" + hookHost, good, model.ErrInvalid},
		"fragment":          {f.adminA, "https://" + hookHost + "/#x", good, model.ErrInvalid},
		"no host":           {f.adminA, "https:///path", good, model.ErrInvalid},
		"bad port":          {f.adminA, "https://" + hookHost + ":0/", good, model.ErrInvalid},
		"huge port":         {f.adminA, "https://" + hookHost + ":70000/", good, model.ErrInvalid},
		"bad host":          {f.adminA, "https://bad_host!/", good, model.ErrInvalid},
		"localhost":         {f.adminA, "https://localhost/", good, model.ErrInvalid},
		"loopback v4":       {f.adminA, "https://127.0.0.1/", good, model.ErrInvalid},
		"loopback v6":       {f.adminA, "https://[::1]/", good, model.ErrInvalid},
		"private literal":   {f.adminA, "https://192.168.1.1/", good, model.ErrInvalid},
		"metadata literal":  {f.adminA, "https://169.254.169.254/", good, model.ErrInvalid},
		"private resolved":  {f.adminA, "https://internal.acme.example/", good, model.ErrInvalid},
		"loopback resolved": {f.adminA, "https://loop.acme.example/", good, model.ErrInvalid},
		"one private addr":  {f.adminA, "https://mixed.acme.example/", good, model.ErrInvalid},
		"metadata resolved": {f.adminA, "https://meta.acme.example/", good, model.ErrInvalid},
		"v4-mapped v6":      {f.adminA, "https://mapped.acme.example/", good, model.ErrInvalid},
		"nxdomain":          {f.adminA, "https://nowhere.acme.example/", good, model.ErrInvalid},
		"resolver invalid":  {f.adminA, "https://bad.acme.example/", good, model.ErrInvalid},
		"resolver down":     {f.adminA, "https://broken.acme.example/", good, model.ErrUnavailable},
		"no events":         {f.adminA, "https://" + hookHost, nil, model.ErrInvalid},
		"unknown event":     {f.adminA, "https://" + hookHost, []string{"email.rejected"}, model.ErrInvalid},
	} {
		_, err := f.svc.Create(t.Context(), tc.p, CreateInput{URL: tc.url, Events: tc.events, IdempotencyKey: idemKey()})
		require.ErrorIs(t, err, tc.want, name)
	}
	n, err := f.stores.Webhooks.CountWebhookEndpoints(t.Context(), f.orgA)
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
	f := newFixture(t)
	writeOnly := model.Principal{OrgID: f.orgA, Scopes: []model.Scope{model.ScopeWebhookWrite}}
	_, err := f.svc.List(t.Context(), writeOnly, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = f.svc.ListDeliveries(t.Context(), writeOnly, "whk_x", model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	readOnly := model.Principal{OrgID: f.orgA, Scopes: []model.Scope{model.ScopeWebhookRead}}
	require.ErrorIs(t, f.svc.Delete(t.Context(), readOnly, "whk_x", ""), model.ErrPermissionDenied)
	_, err = f.svc.Replay(t.Context(), readOnly, "whd_x", idemKey())
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = f.svc.ListDeliveries(t.Context(), f.adminA, "nope", model.PageRequest{})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = f.svc.List(t.Context(), f.adminA, model.PageRequest{Cursor: "%%%"})
	require.Error(t, err)
}

func TestReplay(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c := f.endpoint(f.adminA)
	fan := NewFanout(f.ids, f.clock)
	ev := model.OrgEvent{ID: model.NewEventID(f.newID()), Type: model.WebhookEmailDelivered, OccurredAt: epoch}
	require.NoError(t, fan.Publish(t.Context(), f.stores, f.orgA, []model.OrgEvent{ev}))
	orig := f.deliveries(f.orgA, c.Endpoint.ID)
	require.Len(t, orig, 1)

	f.clock.Advance(time.Hour)
	key := idemKey()
	d, err := f.svc.Replay(t.Context(), f.adminA, string(orig[0].ID), key)
	require.NoError(t, err)
	assert.NotEqual(t, orig[0].ID, d.ID)
	assert.Equal(t, orig[0].EventID, d.EventID, "a replay keeps the event ID so receivers can de-duplicate")
	assert.Equal(t, orig[0].Payload, d.Payload)
	assert.Equal(t, model.WebhookPending, d.Status)
	assert.Equal(t, f.clock.Now(), d.NextRetryAt)
	assert.Equal(t, int64(1), f.notified.Load())

	again, err := f.svc.Replay(t.Context(), f.adminA, string(orig[0].ID), key)
	require.NoError(t, err)
	assert.Equal(t, d.ID, again.ID)
	assert.Equal(t, int64(1), f.notified.Load(), "an idempotent retry queues nothing")

	page, err := f.svc.ListDeliveries(t.Context(), f.adminA, string(c.Endpoint.ID), model.PageRequest{Size: 10})
	require.NoError(t, err)
	assert.Len(t, page.Items, 2)
	assert.Contains(t, f.auditActions(f.orgA), ActionReplay)

	_, err = f.svc.Replay(t.Context(), f.adminB, string(orig[0].ID), idemKey())
	require.ErrorIs(t, err, model.ErrNotFound, "another tenant's delivery does not exist")
	_, err = f.svc.Replay(t.Context(), f.adminA, "nope", idemKey())
	require.ErrorIs(t, err, model.ErrInvalid)

	// Replaying to a disabled endpoint enables it again.
	for range 2 {
		_, err = f.stores.Webhooks.RecordWebhookEndpointHealth(t.Context(), f.orgA, c.Endpoint.ID, false, f.clock.Advance(73*time.Hour), 72*time.Hour, DisabledReason)
		require.NoError(t, err)
	}
	_, err = f.svc.Replay(t.Context(), f.adminA, string(orig[0].ID), idemKey())
	require.NoError(t, err)
	e, err := f.stores.Webhooks.GetWebhookEndpoint(t.Context(), f.orgA, c.Endpoint.ID)
	require.NoError(t, err)
	assert.True(t, e.Active)
	assert.Contains(t, f.auditActions(f.orgA), ActionEnable)
}
