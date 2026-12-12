package libdnszone_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"github.com/libdns/digitalocean"
	"github.com/libdns/libdns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/dnszone/libdnszone"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
)

// fakeDigitalOcean behaves like libdns/digitalocean v0.0.0-20250606: records
// come back with IDs, a delete needs the ID (a record without one fails), and
// names are relative to the zone.
type fakeDigitalOcean struct {
	mu      sync.Mutex
	records map[string][]digitalocean.DNS // zone (FQDN) -> records
	nextID  int
	err     error
}

func newFakeDigitalOcean() *fakeDigitalOcean {
	return &fakeDigitalOcean{records: map[string][]digitalocean.DNS{}}
}

func (f *fakeDigitalOcean) GetRecords(_ context.Context, zone string) ([]libdns.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	out := make([]libdns.Record, 0, len(f.records[zone]))
	for _, r := range f.records[zone] {
		out = append(out, r)
	}
	return out, nil
}

func (f *fakeDigitalOcean) AppendRecords(_ context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	for _, r := range recs {
		f.nextID++
		f.records[zone] = append(f.records[zone], digitalocean.DNS{Record: r.RR(), ID: strconv.Itoa(f.nextID)})
	}
	return recs, nil
}

func (f *fakeDigitalOcean) DeleteRecords(_ context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range recs {
		entry, ok := r.(digitalocean.DNS)
		if !ok || entry.ID == "" {
			return nil, errors.New("strconv.Atoi: parsing \"\": invalid syntax")
		}
		kept := f.records[zone][:0]
		for _, have := range f.records[zone] {
			if have.ID != entry.ID {
				kept = append(kept, have)
			}
		}
		f.records[zone] = kept
	}
	return recs, nil
}

func openDigitalOcean(t *testing.T, fake *fakeDigitalOcean) ports.DNSZoneClient {
	t.Helper()
	factory := libdnszone.DigitalOcean()
	factory.New = func(map[string]string, *http.Client) (libdnszone.Provider, error) {
		return libdnszone.DigitalOceanOver(fake), nil
	}
	reg, err := libdnszone.New(libdnszone.Options{}, factory)
	require.NoError(t, err)
	c, err := reg.Open("digitalocean", map[string]string{"api_token": "do-token-0123456789"})
	require.NoError(t, err)
	return c
}

func TestContractOverFakeDigitalOcean(t *testing.T) {
	t.Parallel()
	porttest.RunDNSZoneClientSuiteWithLimits(t, func(t *testing.T) (ports.DNSZoneClient, string) {
		t.Helper()
		return openDigitalOcean(t, newFakeDigitalOcean()), fmt.Sprintf("dozone%d.example", seq.Add(1))
	}, porttest.DNSZoneLimits{MXUnwritable: true})
}

func TestDigitalOceanDeleteRemovesOnlyTheMatchingRecordIDs(t *testing.T) {
	t.Parallel()
	fake := newFakeDigitalOcean()
	c := openDigitalOcean(t, fake)
	ctx := t.Context()
	keep := model.ZoneRecord{Name: "acme.com", Type: model.DNSTypeTXT, Value: "keep-me", TTL: 300}
	drop := model.ZoneRecord{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 -all", TTL: 300}
	sameValueElsewhere := model.ZoneRecord{Name: "www.acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 -all", TTL: 300}
	require.NoError(t, c.AppendRecords(ctx, "acme.com", []model.ZoneRecord{keep, drop, sameValueElsewhere}))

	require.NoError(t, c.DeleteRecords(ctx, "acme.com", []model.ZoneRecord{drop}))

	recs, err := c.GetRecords(ctx, "acme.com")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"acme.com|keep-me", "www.acme.com|v=spf1 -all"}, nameAndValue(recs))
}

func TestDigitalOceanDeleteComparesTargetsWithoutCaseAndTrailingDot(t *testing.T) {
	t.Parallel()
	c := openDigitalOcean(t, newFakeDigitalOcean())
	ctx := t.Context()
	cname := model.ZoneRecord{Name: "bounce.acme.com", Type: model.DNSTypeCNAME, Value: "Bounce.Platform.Example", TTL: 300}
	require.NoError(t, c.AppendRecords(ctx, "acme.com", []model.ZoneRecord{cname}))

	cname.Value = "bounce.platform.example"
	require.NoError(t, c.DeleteRecords(ctx, "acme.com", []model.ZoneRecord{cname}))

	recs, err := c.GetRecords(ctx, "acme.com")
	require.NoError(t, err)
	assert.Empty(t, recs)
}

func TestDigitalOceanTXTDataIsComparedExactly(t *testing.T) {
	t.Parallel()
	c := openDigitalOcean(t, newFakeDigitalOcean())
	ctx := t.Context()
	require.NoError(t, c.AppendRecords(ctx, "acme.com", []model.ZoneRecord{
		{Name: "acme.com", Type: model.DNSTypeTXT, Value: "Token-ABC", TTL: 300},
	}))

	require.NoError(t, c.DeleteRecords(ctx, "acme.com", []model.ZoneRecord{
		{Name: "acme.com", Type: model.DNSTypeTXT, Value: "token-abc", TTL: 300},
	}))

	recs, err := c.GetRecords(ctx, "acme.com")
	require.NoError(t, err)
	assert.Len(t, recs, 1, "TXT values are case sensitive")
}

func TestDigitalOceanReadsRelativeCNAMETargetsAsAbsolute(t *testing.T) {
	t.Parallel()
	fake := newFakeDigitalOcean()
	fake.records["acme.com."] = []digitalocean.DNS{
		{Record: libdns.RR{Name: "www", Type: "CNAME", Data: "@", TTL: 1800e9}, ID: "1"},
		{Record: libdns.RR{Name: "blog", Type: "CNAME", Data: "hosting", TTL: 1800e9}, ID: "2"},
		{Record: libdns.RR{Name: "shop", Type: "CNAME", Data: "shops.example.net.", TTL: 1800e9}, ID: "3"},
	}
	c := openDigitalOcean(t, fake)

	recs, err := c.GetRecords(t.Context(), "acme.com")
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{
		"www.acme.com|acme.com", "blog.acme.com|hosting.acme.com", "shop.acme.com|shops.example.net",
	}, nameAndValue(recs))
}

func TestDigitalOceanFailuresAreClassified(t *testing.T) {
	t.Parallel()
	fake := newFakeDigitalOcean()
	c := openDigitalOcean(t, fake)
	ctx := t.Context()
	record := model.ZoneRecord{Name: "acme.com", Type: model.DNSTypeTXT, Value: "x", TTL: 300}
	fake.err = errors.New("provider text with do-token-0123456789")

	_, err := c.GetRecords(ctx, "acme.com")
	assert.Equal(t, model.DNSErrUnavailable, providerCode(t, err))
	assert.NotContains(t, err.Error(), "do-token")
	assert.Equal(t, model.DNSErrUnavailable, providerCode(t, c.AppendRecords(ctx, "acme.com", []model.ZoneRecord{record})))
	assert.Equal(t, model.DNSErrUnavailable, providerCode(t, c.DeleteRecords(ctx, "acme.com", []model.ZoneRecord{record})))
}

func TestDigitalOceanRefusesToWriteMXAndSRV(t *testing.T) {
	t.Parallel()
	c := openDigitalOcean(t, newFakeDigitalOcean())
	for _, record := range []model.ZoneRecord{
		{Name: "acme.com", Type: model.DNSTypeMX, Value: "mx.platform.example", Priority: 10, TTL: 300},
		{Name: "_imaps._tcp.acme.com", Type: model.DNSTypeSRV, Value: "1 993 imap.platform.example", TTL: 300},
	} {
		require.ErrorIs(t, c.AppendRecords(t.Context(), "acme.com", []model.ZoneRecord{record}), model.ErrInvalid, string(record.Type))
		require.ErrorIs(t, c.DeleteRecords(t.Context(), "acme.com", []model.ZoneRecord{record}), model.ErrInvalid, string(record.Type))
	}
}

func nameAndValue(recs []model.ZoneRecord) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = r.Name + "|" + r.Value
	}
	return out
}
