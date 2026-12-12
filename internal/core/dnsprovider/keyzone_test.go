package dnsprovider

import (
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/dnszone/memory"
	"github.com/meghrazchi/concord/internal/core/model"
)

const (
	platformZone = "concord.example"
	dkZone       = "_dk.concord.example"
	acmeScope    = "acme-com._dk.concord.example"
)

func keyRecord(name, key string) model.DNSRecord {
	return model.DNSRecord{
		Purpose: model.DNSDKIM, Type: model.DNSTypeTXT, Name: name,
		Value: "v=DKIM1; k=rsa; p=" + key, TTL: 3600,
	}
}

func txtOf(name, key string) model.ZoneRecord {
	return model.ZoneRecord{Name: name, Type: model.DNSTypeTXT, Value: "v=DKIM1; k=rsa; p=" + key, TTL: 3600}
}

func openKeyZone(t *testing.T, records ...model.ZoneRecord) (*KeyZone, *memory.Provider, *syncBuffer) {
	t.Helper()
	provider := memory.New()
	provider.AddZone(platformZone, secretToken, records...)
	logs := &syncBuffer{}
	zone, err := NewKeyZone(KeyZoneConfig{
		Providers: provider, Provider: memory.Name, Credentials: map[string]string{"api_token": secretToken},
		Zone: platformZone, DKZone: dkZone, Logger: slog.New(slog.NewTextHandler(logs, nil)),
	})
	require.NoError(t, err)
	return zone, provider, logs
}

func TestKeyZoneSyncPublishesAndWithdraws(t *testing.T) {
	t.Parallel()
	other := txtOf("c1.other-com._dk.concord.example", "OTHER")
	spf := model.ZoneRecord{Name: "concord.example", Type: model.DNSTypeTXT, Value: "v=spf1 -all", TTL: 3600}
	zone, provider, _ := openKeyZone(t, other, spf)
	ctx := t.Context()

	first := make([]model.DNSRecord, 0, 4)
	first = append(first, keyRecord("c1."+acmeScope, "ONE"), keyRecord("c1e."+acmeScope, "ONE-ED"))
	require.NoError(t, zone.SyncDelegatedKeys(ctx, acmeScope, first))
	assert.ElementsMatch(t, []model.ZoneRecord{
		other, spf, txtOf("c1."+acmeScope, "ONE"), txtOf("c1e."+acmeScope, "ONE-ED"),
	}, provider.Records(platformZone))

	calls := provider.Calls()
	require.NoError(t, zone.SyncDelegatedKeys(ctx, acmeScope, first))
	assert.Equal(t, calls+1, provider.Calls(), "an unchanged scope costs one read and no write")

	// Rotation: the new key appears first (both are published), then the old one goes.
	both := append(slices.Clone(first), keyRecord("c2."+acmeScope, "TWO"), keyRecord("c2e."+acmeScope, "TWO-ED"))
	require.NoError(t, zone.SyncDelegatedKeys(ctx, acmeScope, both))
	assert.Len(t, provider.Records(platformZone), 6)
	require.NoError(t, zone.SyncDelegatedKeys(ctx, acmeScope, both[2:]))
	assert.ElementsMatch(t, []model.ZoneRecord{
		other, spf, txtOf("c2."+acmeScope, "TWO"), txtOf("c2e."+acmeScope, "TWO-ED"),
	}, provider.Records(platformZone))

	// A changed key at the same name is replaced.
	require.NoError(t, zone.SyncDelegatedKeys(ctx, acmeScope, []model.DNSRecord{keyRecord("c2."+acmeScope, "NEW")}))
	assert.ElementsMatch(t, []model.ZoneRecord{other, spf, txtOf("c2."+acmeScope, "NEW")}, provider.Records(platformZone))

	// Withdrawing everything of one tenant leaves the rest of the zone alone.
	require.NoError(t, zone.SyncDelegatedKeys(ctx, acmeScope, nil))
	assert.ElementsMatch(t, []model.ZoneRecord{other, spf}, provider.Records(platformZone))
}

func TestKeyZoneRefusesWhatItMustNotTouch(t *testing.T) {
	t.Parallel()
	zone, provider, _ := openKeyZone(t)
	ctx := t.Context()
	for name, call := range map[string]struct {
		scope string
		want  []model.DNSRecord
	}{
		"the whole _dk zone":           {dkZone, nil},
		"the platform zone":            {platformZone, nil},
		"a name outside the _dk zone":  {"acme-com.concord.example", nil},
		"two labels below":             {"x." + acmeScope, nil},
		"another zone":                 {"acme-com._dk.other.example", nil},
		"a record of another scope":    {acmeScope, []model.DNSRecord{keyRecord("c1.other-com._dk.concord.example", "K")}},
		"a record two labels deep":     {acmeScope, []model.DNSRecord{keyRecord("a.b."+acmeScope, "K")}},
		"the scope itself as a record": {acmeScope, []model.DNSRecord{keyRecord(acmeScope, "K")}},
		"a CNAME":                      {acmeScope, []model.DNSRecord{{Type: model.DNSTypeCNAME, Name: "c1." + acmeScope, Value: "x.example"}}},
	} {
		require.ErrorIs(t, zone.SyncDelegatedKeys(ctx, call.scope, call.want), model.ErrInvalid, name)
	}
	assert.Zero(t, provider.Calls(), "refused before the provider is called")

	_, err := NewKeyZone(KeyZoneConfig{
		Providers: memory.New(), Provider: memory.Name, Zone: platformZone, DKZone: "_dk.elsewhere.example",
		Credentials: map[string]string{"api_token": "x"},
	})
	require.ErrorIs(t, err, model.ErrInvalid, "the _dk zone must be inside the provider zone")
	_, err = NewKeyZone(KeyZoneConfig{Providers: memory.New(), Provider: "nope", Zone: platformZone, DKZone: dkZone})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = NewKeyZone(KeyZoneConfig{})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestKeyZoneFailuresAreCodesWithoutNamesOrSecrets(t *testing.T) {
	t.Parallel()
	zone, provider, logs := openKeyZone(t, txtOf("c1."+acmeScope, "OLD"))
	ctx := t.Context()
	want := []model.DNSRecord{keyRecord("c1."+acmeScope, "NEW")}

	provider.Fail(model.DNSErrAuth)
	err := zone.SyncDelegatedKeys(ctx, acmeScope, want)
	var providerErr *model.DNSProviderError
	require.ErrorAs(t, err, &providerErr)
	assert.Equal(t, model.DNSErrAuth, providerErr.Code)
	provider.Fail("")

	// A write that fails is undone: the zone is as it was.
	provider.FailWrites(model.DNSErrUnavailable)
	err = zone.SyncDelegatedKeys(ctx, acmeScope, want)
	require.ErrorAs(t, err, &providerErr)
	assert.ElementsMatch(t, []model.ZoneRecord{txtOf("c1."+acmeScope, "OLD")}, provider.Records(platformZone))
	provider.FailWrites("")
	require.NoError(t, zone.SyncDelegatedKeys(ctx, acmeScope, want), "the next sync repairs it")

	for _, text := range []string{err.Error(), logs.String()} {
		assert.NotContains(t, text, secretToken)
		assert.NotContains(t, text, "acme-com", "the platform zone's names carry tenants' domain names")
		assert.False(t, strings.Contains(text, "OLD") || strings.Contains(text, "NEW"), "no key material")
	}
}
