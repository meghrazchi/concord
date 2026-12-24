package dnsprovider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/dnszone/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestNewRequiresDependencies(t *testing.T) {
	t.Parallel()
	_, err := New(Deps{})
	require.Error(t, err)
	f := newFixture(t, func(d *Deps) { d.Logger, d.Timeout = nil, 0 })
	assert.Equal(t, DefaultTimeout, f.svc.d.Timeout)
	assert.NotNil(t, f.svc.d.Logger)
}

func TestProviders(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	got, err := f.svc.Providers(f.adminA)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, memory.Name, got[0].Name)
	_, err = f.svc.Providers(model.Principal{OrgID: f.orgA})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
}

func TestConnectGetListDelete(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	c := env.connect(env.adminA, env.domA, secretToken)
	assert.Equal(t, "acme.com", c.Zone)
	assert.Equal(t, memory.Name, c.Provider)
	assert.Equal(t, model.DNSConnectionActive, c.Status)
	assert.NotContains(t, string(c.CredentialsSealed), secretToken, "credentials are sealed")

	got, err := env.svc.Get(t.Context(), env.adminA, string(env.domA.ID))
	require.NoError(t, err)
	assert.Equal(t, c.ID, got.ID)

	page, err := env.svc.List(t.Context(), env.adminA, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)

	_, err = env.svc.Connect(t.Context(), env.adminA, ConnectInput{
		DomainID: string(env.domA.ID), Provider: memory.Name, Credentials: map[string]string{"api_token": secretToken},
	})
	require.ErrorIs(t, err, model.ErrConflict, "one connection per domain")

	require.NoError(t, env.svc.Delete(t.Context(), env.adminA, string(env.domA.ID), "del-1"))
	_, err = env.svc.Get(t.Context(), env.adminA, string(env.domA.ID))
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, env.svc.Delete(t.Context(), env.adminA, string(env.domA.ID), ""), model.ErrNotFound)

	events, err := env.stores.Audit.ListAudit(t.Context(), env.orgA, model.AuditFilter{}, model.PageRequest{})
	require.NoError(t, err)
	actions := make([]string, 0, len(events.Items))
	for _, e := range events.Items {
		actions = append(actions, e.Action)
	}
	assert.Contains(t, actions, ActionConnect)
	assert.Contains(t, actions, ActionDelete)
}

func TestConnectZone(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	sub := env.createDomain(env.adminA, "mail.acme.com")
	connection, err := env.svc.Connect(t.Context(), env.adminA, ConnectInput{
		DomainID: string(sub.ID), Provider: memory.Name, Credentials: map[string]string{"api_token": secretToken},
	})
	require.NoError(t, err)
	assert.Equal(t, "acme.com", connection.Zone, "the default zone is the registrable domain")

	env.zones.AddZone("mail.acme.com", secretToken)
	other := env.createDomain(env.adminA, "news.acme.com")
	_, err = env.svc.Connect(t.Context(), env.adminA, ConnectInput{
		DomainID: string(other.ID), Provider: memory.Name, Zone: "mail.acme.com", Credentials: map[string]string{"api_token": secretToken},
	})
	require.ErrorIs(t, err, model.ErrInvalid, "the zone must contain the domain")
	_, err = env.svc.Connect(t.Context(), env.adminA, ConnectInput{
		DomainID: string(other.ID), Provider: memory.Name, Zone: "com", Credentials: map[string]string{"api_token": secretToken},
	})
	require.ErrorIs(t, err, model.ErrInvalid, "a public suffix is never a zone")
	connection, err = env.svc.Connect(t.Context(), env.adminA, ConnectInput{
		DomainID: string(other.ID), Provider: memory.Name, Zone: " ACME.com. ", Credentials: map[string]string{"api_token": secretToken},
	})
	require.NoError(t, err)
	assert.Equal(t, "acme.com", connection.Zone)

	assert.Equal(t, "localhost", must(zoneFor("localhost", "")), "names without a public suffix are their own zone")
}

func must(s string, err error) string {
	if err != nil {
		panic(err)
	}
	return s
}

func TestConnectRefusals(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	good := map[string]string{"api_token": secretToken}
	cases := []struct {
		name string
		p    model.Principal
		in   ConnectInput
		want error
	}{
		{"no principal", model.Principal{}, ConnectInput{DomainID: string(env.domA.ID)}, model.ErrUnauthenticated},
		{"read scope only", model.Principal{OrgID: env.orgA, Scopes: []model.Scope{model.ScopeDNSRead}}, ConnectInput{DomainID: string(env.domA.ID)}, model.ErrPermissionDenied},
		{"bad domain id", env.adminA, ConnectInput{DomainID: "nope", Provider: memory.Name, Credentials: good}, model.ErrInvalid},
		{"other tenant's domain", env.adminB, ConnectInput{DomainID: string(env.domA.ID), Provider: memory.Name, Credentials: good}, model.ErrNotFound},
		{"bound to another domain", model.Principal{OrgID: env.orgA, DomainID: env.domB.ID, Scopes: model.AllScopes()}, ConnectInput{DomainID: string(env.domA.ID), Provider: memory.Name, Credentials: good}, model.ErrNotFound},
		{"bad key", env.adminA, ConnectInput{DomainID: string(env.domA.ID), Provider: memory.Name, Credentials: good, IdempotencyKey: "\x00"}, model.ErrInvalid},
		{"bad provider name", env.adminA, ConnectInput{DomainID: string(env.domA.ID), Provider: "Cloud Flare", Credentials: good}, model.ErrInvalid},
		{"unknown provider", env.adminA, ConnectInput{DomainID: string(env.domA.ID), Provider: "route53", Credentials: good}, model.ErrInvalid},
		{"missing token", env.adminA, ConnectInput{DomainID: string(env.domA.ID), Provider: memory.Name}, model.ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := env.svc.Connect(t.Context(), tc.p, tc.in)
			require.ErrorIs(t, err, tc.want)
		})
	}
	page, err := env.svc.List(t.Context(), env.adminA, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items, "nothing was stored")
}

func rejection(t *testing.T, err error) *model.RejectionError {
	t.Helper()
	var rej *model.RejectionError
	require.ErrorAs(t, err, &rej)
	return rej
}

func TestConnectChecksCredentialsWithTheProvider(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	_, err := env.svc.Connect(t.Context(), env.adminA, ConnectInput{
		DomainID: string(env.domA.ID), Provider: memory.Name, Credentials: map[string]string{"api_token": "wrong-" + secretToken},
	})
	rej := rejection(t, err)
	assert.Equal(t, reason.InvalidArgument, rej.Reason)
	assert.Equal(t, string(model.DNSErrAuth), rej.Metadata[MetadataErrorCode])

	env.zones.Fail(model.DNSErrRateLimited)
	_, err = env.svc.Connect(t.Context(), env.adminA, ConnectInput{
		DomainID: string(env.domA.ID), Provider: memory.Name, Credentials: map[string]string{"api_token": secretToken},
	})
	rej = rejection(t, err)
	assert.Equal(t, reason.RateLimited, rej.Reason)
	assert.Equal(t, "60", rej.Metadata["retry_after"])
	env.zones.Fail("")

	other := env.createDomain(env.adminA, "acme.org")
	_, err = env.svc.Connect(t.Context(), env.adminA, ConnectInput{
		DomainID: string(other.ID), Provider: memory.Name, Credentials: map[string]string{"api_token": secretToken},
	})
	assert.Equal(t, string(model.DNSErrZoneNotFound), rejection(t, err).Metadata[MetadataErrorCode])

	page, err := env.svc.List(t.Context(), env.adminA, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
}

func TestConnectIsIdempotent(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	in := ConnectInput{
		DomainID: string(env.domA.ID), Provider: memory.Name, Credentials: map[string]string{"api_token": secretToken},
		IdempotencyKey: "connect-1",
	}
	first, err := env.svc.Connect(t.Context(), env.adminA, in)
	require.NoError(t, err)
	again, err := env.svc.Connect(t.Context(), env.adminA, in)
	require.NoError(t, err)
	assert.Equal(t, first.ID, again.ID)

	in.Credentials = map[string]string{"api_token": secretToken + "x"}
	env.zones.AddZone("acme.com", secretToken+"x")
	_, err = env.svc.Connect(t.Context(), env.adminA, in)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict, "other credentials are another request")

	// A replay after the connection was replaced does not return the new one.
	require.NoError(t, env.svc.Delete(t.Context(), env.adminA, string(env.domA.ID), ""))
	env.zones.AddZone("acme.com", secretToken)
	env.connect(env.adminA, env.domA, secretToken)
	in.Credentials = map[string]string{"api_token": secretToken}
	_, err = env.svc.Connect(t.Context(), env.adminA, in)
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestGetListScopesAndIsolation(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.connect(env.adminA, env.domA, secretToken)
	env.connect(env.adminB, env.domB, secretToken+"-b")

	_, err := env.svc.Get(t.Context(), env.adminB, string(env.domA.ID))
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, env.svc.Delete(t.Context(), env.adminB, string(env.domA.ID), ""), model.ErrNotFound)
	_, err = env.svc.Apply(t.Context(), env.adminB, ApplyInput{DomainID: string(env.domA.ID)})
	require.ErrorIs(t, err, model.ErrNotFound)
	pageB, err := env.svc.List(t.Context(), env.adminB, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, pageB.Items, 1)
	assert.Equal(t, env.domB.ID, pageB.Items[0].DomainID)

	_, err = env.svc.Get(t.Context(), model.Principal{OrgID: env.orgA}, string(env.domA.ID))
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.Get(t.Context(), env.adminA, "bad")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.List(t.Context(), model.Principal{}, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	require.ErrorIs(t, env.svc.Delete(t.Context(), model.Principal{OrgID: env.orgA, Scopes: []model.Scope{model.ScopeDNSRead}}, string(env.domA.ID), ""), model.ErrPermissionDenied)
	require.ErrorIs(t, env.svc.Delete(t.Context(), env.adminA, "bad", ""), model.ErrInvalid)
	require.ErrorIs(t, env.svc.Delete(t.Context(), env.adminA, string(env.domA.ID), "\x00"), model.ErrInvalid)

	bound := model.Principal{OrgID: env.orgA, DomainID: env.domA.ID, Scopes: model.AllScopes()}
	page, err := env.svc.List(t.Context(), bound, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	_, err = env.svc.List(t.Context(), bound, model.PageRequest{Cursor: "x"})
	require.ErrorIs(t, err, model.ErrInvalid)
	other := env.createDomain(env.adminA, "acme.net")
	page, err = env.svc.List(t.Context(), model.Principal{OrgID: env.orgA, DomainID: other.ID, Scopes: model.AllScopes()}, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
}

func TestApplyDryRunWritesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.zones.AddZone("acme.com", secretToken, model.ZoneRecord{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 mx -all", TTL: 300})
	f.connect(f.adminA, f.domA, secretToken)
	before := f.zones.Records("acme.com")
	res, err := f.svc.Apply(t.Context(), f.adminA, ApplyInput{DomainID: string(f.domA.ID), DryRun: true})
	require.NoError(t, err)
	assert.True(t, res.DryRun)
	assert.Equal(t, before, f.zones.Records("acme.com"))
	assert.Empty(t, res.Checks)
	assert.True(t, res.Connection.LastAppliedAt.IsZero())
	var spf model.DNSApplyChange
	for _, c := range res.Changes {
		if c.Record.Purpose == model.DNSSPF {
			spf = c
		}
	}
	assert.Equal(t, model.DNSApplyUpdate, spf.Action)
	assert.Equal(t, "v=spf1 mx include:spf.concord.example -all", spf.Record.Value)
}

func TestApplyPublishesAndIsIdempotent(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	keep := []model.ZoneRecord{
		{Name: "acme.com", Type: model.DNSTypeTXT, Value: "google-site-verification=keep", TTL: 300},
		{Name: "acme.com", Type: model.DNSTypeMX, Value: "mx.google.example", Priority: 10, TTL: 300},
		{Name: "www.acme.com", Type: model.DNSTypeCNAME, Value: "acme.example", TTL: 300},
	}
	env.zones.AddZone("acme.com", secretToken, slices.Concat(keep, []model.ZoneRecord{{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 mx -all", TTL: 300}})...)
	env.connect(env.adminA, env.domA, secretToken)
	env.clock.Advance(time.Minute)

	res, err := env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID), IdempotencyKey: "apply-1"})
	require.NoError(t, err)
	assert.False(t, res.DryRun)
	assert.Equal(t, env.clock.Now(), res.Connection.LastAppliedAt)
	assert.NotEmpty(t, res.Checks, "a real apply verifies")

	zone := env.zones.Records("acme.com")
	for _, k := range keep {
		assert.Contains(t, zone, k, "records outside the plan are kept")
	}
	var spf []string
	for _, r := range zone {
		if r.Name == "acme.com" && r.Type == model.DNSTypeTXT && strings.HasPrefix(r.Value, "v=spf1") {
			spf = append(spf, r.Value)
		}
		assert.NotEqual(t, "_mta-sts.acme.com", r.Name, "optional records are not published")
	}
	assert.Equal(t, []string{"v=spf1 mx include:spf.concord.example -all"}, spf)

	again, err := env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)})
	require.NoError(t, err)
	for _, c := range again.Changes {
		assert.Contains(t, []model.DNSApplyAction{model.DNSApplyUnchanged, model.DNSApplySkip}, c.Action, c.Record.Name)
	}
	assert.Equal(t, zone, env.zones.Records("acme.com"))
}

func TestApplyConflictsAreNotForced(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	two := []model.ZoneRecord{
		{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 -all", TTL: 300},
		{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 mx -all", TTL: 300},
	}
	env.zones.AddZone("acme.com", secretToken, two...)
	env.connect(env.adminA, env.domA, secretToken)
	res, err := env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)})
	require.NoError(t, err)
	for _, c := range res.Changes {
		if c.Record.Purpose == model.DNSSPF {
			assert.Equal(t, model.DNSApplyConflict, c.Action)
		}
	}
	zone := env.zones.Records("acme.com")
	for _, r := range two {
		assert.Contains(t, zone, r)
	}
}

func TestApplyFailuresAreRecordedByCode(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.connect(env.adminA, env.domA, secretToken)

	env.zones.Fail(model.DNSErrUnavailable)
	_, err := env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID), DryRun: true})
	assert.Equal(t, reason.Unavailable, rejection(t, err).Reason)
	connection, err := env.svc.Get(t.Context(), env.adminA, string(env.domA.ID))
	require.NoError(t, err)
	assert.Equal(t, model.DNSConnectionFailing, connection.Status)
	assert.Equal(t, model.DNSErrUnavailable, connection.LastErrorCode)

	env.zones.Fail("")
	res, err := env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID), DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, model.DNSConnectionActive, res.Connection.Status, "a successful dry run heals the status")

	env.zones.FailWrites(model.DNSErrRejected)
	_, err = env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)})
	assert.Equal(t, string(model.DNSErrRejected), rejection(t, err).Metadata[MetadataErrorCode])
	connection, err = env.svc.Get(t.Context(), env.adminA, string(env.domA.ID))
	require.NoError(t, err)
	assert.Equal(t, model.DNSErrRejected, connection.LastErrorCode)
	assert.True(t, connection.LastAppliedAt.IsZero())
}

func TestApplyRestoresDeletedRecordsWhenAppendFails(t *testing.T) {
	t.Parallel()
	wrapped := &failingAppends{code: model.DNSErrUnavailable, fails: 1}
	env := newFixture(t, func(d *Deps) { wrapped.DNSProviders = d.Providers; d.Providers = wrapped })
	orig := model.ZoneRecord{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 include:_spf.acme.example -all", TTL: 300}
	env.resolver.SetTXT("_spf.acme.example", "v=spf1 ip4:198.51.100.0/24 -all")
	env.zones.AddZone("acme.com", secretToken, orig)
	env.connect(env.adminA, env.domA, secretToken)
	_, err := env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)})
	require.Error(t, err)
	assert.Equal(t, []model.ZoneRecord{orig}, env.zones.Records("acme.com"), "the customer's SPF record is put back")

	wrapped.fails = 2
	_, err = env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)})
	assert.Equal(t, string(model.DNSErrPartial), rejection(t, err).Metadata[MetadataErrorCode])
	assert.Contains(t, env.logs.String(), "undoing a partial change failed")
	assert.Empty(t, env.zones.Records("acme.com"), "the failed restore is reported, not hidden")
}

func TestApplyRefusals(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	_, err := env.svc.Apply(t.Context(), model.Principal{OrgID: env.orgA, Scopes: []model.Scope{model.ScopeDNSRead}}, ApplyInput{DomainID: string(env.domA.ID)})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: "x"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID), IdempotencyKey: "\x00"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)})
	require.ErrorIs(t, err, model.ErrNotFound, "no connection")

	env.connect(env.adminA, env.domA, secretToken)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = env.svc.Apply(ctx, env.adminA, ApplyInput{DomainID: string(env.domA.ID)})
	require.ErrorIs(t, err, context.Canceled)
	c, err := env.svc.Get(t.Context(), env.adminA, string(env.domA.ID))
	require.NoError(t, err)
	assert.Equal(t, model.DNSConnectionActive, c.Status, "the caller's cancellation is not a provider failure")
}

// disabledProviders refuses every provider, as after a configuration change.
type disabledProviders struct{ ports.DNSProviders }

func (disabledProviders) Open(string, map[string]string) (ports.DNSZoneClient, error) {
	return nil, model.Invalid("provider", "is not a supported DNS provider")
}

func TestApplyWithStoredCredentialsThatNoLongerOpen(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.connect(env.adminA, env.domA, secretToken)
	disabled, err := New(Deps{
		Connections: env.stores.DNSConnections, Domains: env.domains, Providers: disabledProviders{env.zones}, Tx: env.svc.d.Tx,
		Idempotency: env.stores.Idempotency, Keys: env.keys, IDs: env.ids, Clock: env.clock, Audit: env.svc.d.Audit,
	})
	require.NoError(t, err)
	_, err = disabled.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)})
	assert.Equal(t, reason.InvalidArgument, rejection(t, err).Reason)

	// Sealed credentials moved to another connection do not open.
	c, err := env.svc.Get(t.Context(), env.adminA, string(env.domA.ID))
	require.NoError(t, err)
	c.ID = model.NewDNSConnectionID(must2(env.ids.NewUUID()))
	_, err = env.svc.open(t.Context(), c)
	require.ErrorIs(t, err, model.ErrInvalid)

	sealed, err := env.keys.Encrypt(t.Context(), []byte("not json"), model.DNSCredentialsAAD(c.OrgID, c.ID, c.Provider))
	require.NoError(t, err)
	c.CredentialsSealed = sealed
	_, err = env.svc.open(t.Context(), c)
	require.Error(t, err)
}

func must2(u model.UUID, err error) model.UUID {
	if err != nil {
		panic(err)
	}
	return u
}

func TestProviderFailureMapping(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	for _, code := range []model.DNSProviderErrorCode{
		model.DNSErrAuth, model.DNSErrZoneNotFound, model.DNSErrRejected, model.DNSErrRateLimited, model.DNSErrTimeout, model.DNSErrUnavailable,
		model.DNSErrIncomplete, model.DNSErrPartial,
	} {
		require.True(t, code.Valid(), code)
		require.Contains(t, providerMessages, code, "every code has a caller message")
		err := env.svc.providerFailure(t.Context(), env.orgA, env.domA.ID, "test", fmt.Errorf("wrapped: %w", &model.DNSProviderError{Code: code}))
		rej := rejection(t, err)
		assert.Equal(t, string(code), rej.Metadata[MetadataErrorCode])
		assert.Equal(t, code.Temporary(), rej.Reason.Info().Retryable, code)
	}
	assert.Equal(t, providerMessages[model.DNSErrUnavailable].msg, providerRejection("weird").Message)
	err := env.svc.providerFailure(t.Context(), env.orgA, env.domA.ID, "test", errors.New("raw provider text "+secretToken))
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.NotContains(t, err.Error(), secretToken)
	err = env.svc.providerFailure(t.Context(), env.orgA, env.domA.ID, "test", model.Invalid("records", "outside the zone"))
	require.ErrorIs(t, err, model.ErrInvalid)
}

// TestCredentialsNeverLeak runs every use case, including failures, and
// checks that the token never reaches logs, errors or results.
func TestCredentialsNeverLeak(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	var seen []string
	note := func(v any, err error) {
		seen = append(seen, fmt.Sprintf("%+v", v))
		if err != nil {
			seen = append(seen, err.Error(), fmt.Sprintf("%+v", err))
		}
	}
	creds := map[string]string{"api_token": secretToken}
	note(env.svc.Connect(t.Context(), env.adminA, ConnectInput{DomainID: string(env.domA.ID), Provider: memory.Name, Credentials: map[string]string{"api_token": secretToken + "-wrong"}}))
	note(env.svc.Connect(t.Context(), env.adminA, ConnectInput{DomainID: string(env.domA.ID), Provider: memory.Name, Credentials: map[string]string{"api_token": secretToken, "extra_" + secretToken: secretToken}}))
	note(env.svc.Connect(t.Context(), env.adminA, ConnectInput{DomainID: string(env.domA.ID), Provider: "nope", Credentials: creds}))
	note(env.svc.Connect(t.Context(), env.adminA, ConnectInput{DomainID: string(env.domA.ID), Provider: memory.Name, Credentials: creds}))
	note(env.svc.Get(t.Context(), env.adminA, string(env.domA.ID)))
	note(env.svc.List(t.Context(), env.adminA, model.PageRequest{}))
	note(env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID), DryRun: true}))
	note(env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)}))
	env.zones.Fail(model.DNSErrAuth)
	note(env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)}))
	env.zones.Fail("")
	env.zones.FailWrites(model.DNSErrRejected)
	env.zones.AddZone("acme.com", secretToken)
	note(env.svc.Apply(t.Context(), env.adminA, ApplyInput{DomainID: string(env.domA.ID)}))

	events, err := env.stores.Audit.ListAudit(t.Context(), env.orgA, model.AuditFilter{}, model.PageRequest{})
	note(events, err)
	seen = append(seen, env.logs.String())
	require.NotEmpty(t, env.logs.String(), "failures were logged")
	for _, s := range seen {
		assert.NotContains(t, s, secretToken)
	}
}
