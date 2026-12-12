package libdnszone_test

import (
	"testing"

	"github.com/libdns/libdns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/dnszone/libdnszone"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func openCloudflare(t *testing.T, fake *fakeCloudflare) ports.DNSZoneClient {
	t.Helper()
	reg, err := libdnszone.New(libdnszone.Options{Transport: serveCloudflare(t, fake)}, libdnszone.Cloudflare())
	require.NoError(t, err)
	client, err := reg.Open("cloudflare", map[string]string{"api_token": fake.token})
	require.NoError(t, err)
	return client
}

// Cloudflare cannot match an SRV record by content, so a delete would
// remove every SRV record at the name: the driver refuses to write SRV and
// says so with model.ErrInvalid, and the zone is left as it was.
func TestCloudflareRefusesToWriteSRVRecords(t *testing.T) {
	t.Parallel()
	fake := &fakeCloudflare{token: "cf-token", zone: "acme.com", recs: []map[string]any{{
		"id": "srv1", "type": "SRV", "name": "_imaps._tcp.acme.com", "ttl": 300,
		"data": map[string]any{"priority": 10, "weight": 1, "port": 993, "target": "customer.example.net"},
	}}}
	client := openCloudflare(t, fake)
	ours := []model.ZoneRecord{{Name: "_imaps._tcp.acme.com", Type: model.DNSTypeSRV, Value: "1 993 imap.concord.example", TTL: 300}}

	err := client.AppendRecords(t.Context(), "acme.com", ours)
	require.ErrorIs(t, err, model.ErrInvalid)
	require.ErrorContains(t, err, "SRV records cannot be written through this provider")
	require.ErrorIs(t, client.DeleteRecords(t.Context(), "acme.com", ours), model.ErrInvalid)

	assert.Len(t, fake.recs, 1, "the customer's own SRV record is untouched")
	recs, err := client.GetRecords(t.Context(), "acme.com")
	require.NoError(t, err)
	assert.Equal(t, []model.ZoneRecord{
		{Name: "_imaps._tcp.acme.com", Type: model.DNSTypeSRV, Value: "1 993 customer.example.net", Priority: 10, TTL: 300},
	}, recs, "SRV records are still read, for drift checks")
}

func TestCloudflareStillWritesTheOtherTypes(t *testing.T) {
	t.Parallel()
	fake := &fakeCloudflare{token: "cf-token", zone: "acme.com"}
	client := openCloudflare(t, fake)
	require.NoError(t, client.AppendRecords(t.Context(), "acme.com", []model.ZoneRecord{
		{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 -all", TTL: 300},
	}))
	assert.Len(t, fake.recs, 1)
}

func TestHetznerWritesSRVRecords(t *testing.T) {
	t.Parallel()
	assert.Empty(t, libdnszone.Hetzner().UnwritableTypes, "the Hetzner module deletes one record of a set by value")
}

func TestSRVNamesAndValuesAreConvertedForLibdns(t *testing.T) {
	t.Parallel()
	provider := newFakeProvider()
	client := openFake(t, provider)
	require.NoError(t, client.AppendRecords(t.Context(), "acme.com", []model.ZoneRecord{
		{Name: "_imaps._tcp.acme.com", Type: model.DNSTypeSRV, Value: "1 993 IMAP.Example.com", Priority: 0, TTL: 300},
		{Name: "_imaps._tcp.mail.acme.com", Type: model.DNSTypeSRV, Value: "2 993 imap.example.com.", Priority: 5, TTL: 300},
		{Name: "_imap._tcp.acme.com", Type: model.DNSTypeSRV, Value: "0 0 .", TTL: 300},
	}))
	assert.ElementsMatch(t, []libdns.RR{
		{Name: "_imaps._tcp", Type: "SRV", Data: "0 1 993 imap.example.com.", TTL: 300_000_000_000},
		{Name: "_imaps._tcp.mail", Type: "SRV", Data: "5 2 993 imap.example.com.", TTL: 300_000_000_000},
		{Name: "_imap._tcp", Type: "SRV", Data: "0 0 0 .", TTL: 300_000_000_000},
	}, provider.recs["acme.com."], "service and transport lose their underscore only inside libdns, the zone data is what a provider stores")
}

func TestSRVRecordsOfOtherShapesAreRefused(t *testing.T) {
	t.Parallel()
	client := openFake(t, newFakeProvider())
	for name, record := range map[string]model.ZoneRecord{
		"no service labels": {Name: "imap.acme.com", Type: model.DNSTypeSRV, Value: "1 993 host.example"},
		"one label":         {Name: "_imaps.acme.com", Type: model.DNSTypeSRV, Value: "1 993 host.example"},
		"zone apex":         {Name: "acme.com", Type: model.DNSTypeSRV, Value: "1 993 host.example"},
		"bad value":         {Name: "_imaps._tcp.acme.com", Type: model.DNSTypeSRV, Value: "993 host.example"},
	} {
		require.ErrorIs(t, client.AppendRecords(t.Context(), "acme.com", []model.ZoneRecord{record}), model.ErrInvalid, name)
	}
}
