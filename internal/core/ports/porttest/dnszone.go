package porttest

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// ZoneFactory returns a client and the name of a fresh zone it can write.
// The zone may hold provider records (SOA, NS) but none of the names the
// suite uses.
type ZoneFactory func(t *testing.T) (ports.DNSZoneClient, string)

func findRecords(recs []model.ZoneRecord, name string, typ model.DNSRecordType) []model.ZoneRecord {
	var out []model.ZoneRecord
	for _, r := range recs {
		if r.Name == name && r.Type == typ {
			out = append(out, r)
		}
	}
	return out
}

func values(recs []model.ZoneRecord) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = r.Value
	}
	slices.Sort(out)
	return out
}

// RunDNSZoneClientSuite runs the ports.DNSZoneClient contract: per-record
// appends and exact-match deletes that never touch other records, FQDN
// names, long TXT values, and input validation.
func RunDNSZoneClientSuite(t *testing.T, newZone ZoneFactory) {
	t.Helper()
	longTXT := "v=DKIM1; k=rsa; p=" + strings.Repeat("MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8A", 12)

	t.Run("AppendKeepsExistingRecords", func(t *testing.T) {
		t.Parallel()
		client, zone := newZone(t)
		ctx := t.Context()
		require.NoError(t, client.AppendRecords(ctx, zone, []model.ZoneRecord{
			{Name: zone, Type: model.DNSTypeTXT, Value: "google-site-verification=abc", TTL: 300},
		}))
		require.NoError(t, client.AppendRecords(ctx, zone, []model.ZoneRecord{
			{Name: zone, Type: model.DNSTypeTXT, Value: "v=spf1 include:spf.example ~all", TTL: 300},
			{Name: "s1._domainkey." + zone, Type: model.DNSTypeTXT, Value: longTXT, TTL: 300},
			{Name: "bounce." + zone, Type: model.DNSTypeCNAME, Value: "bounce.platform.example", TTL: 300},
			{Name: zone, Type: model.DNSTypeMX, Value: "mx1.platform.example", Priority: 10, TTL: 300},
		}))
		recs, err := client.GetRecords(ctx, zone)
		require.NoError(t, err)
		assert.Equal(t, []string{"google-site-verification=abc", "v=spf1 include:spf.example ~all"},
			values(findRecords(recs, zone, model.DNSTypeTXT)))
		assert.Equal(t, []string{longTXT}, values(findRecords(recs, "s1._domainkey."+zone, model.DNSTypeTXT)), "long TXT values round-trip")
		cname := findRecords(recs, "bounce."+zone, model.DNSTypeCNAME)
		require.Len(t, cname, 1)
		assert.Equal(t, "bounce.platform.example", cname[0].Value, "CNAME targets have no trailing dot")
		mx := findRecords(recs, zone, model.DNSTypeMX)
		require.Len(t, mx, 1)
		assert.Equal(t, "mx1.platform.example", mx[0].Value)
		assert.Equal(t, uint16(10), mx[0].Priority)
	})

	t.Run("DeleteIsExactMatch", func(t *testing.T) {
		t.Parallel()
		c, zone := newZone(t)
		ctx := t.Context()
		keep := model.ZoneRecord{Name: zone, Type: model.DNSTypeTXT, Value: "keep-me", TTL: 300}
		drop := model.ZoneRecord{Name: zone, Type: model.DNSTypeTXT, Value: "v=spf1 -all", TTL: 300}
		require.NoError(t, c.AppendRecords(ctx, zone, []model.ZoneRecord{keep, drop}))
		require.NoError(t, c.DeleteRecords(ctx, zone, []model.ZoneRecord{drop}))
		require.NoError(t, c.DeleteRecords(ctx, zone, []model.ZoneRecord{
			{Name: zone, Type: model.DNSTypeTXT, Value: "never-existed", TTL: 300},
		}), "deleting a missing record is not an error")
		require.NoError(t, c.DeleteRecords(ctx, zone, nil))
		recs, err := c.GetRecords(ctx, zone)
		require.NoError(t, err)
		assert.Equal(t, []string{"keep-me"}, values(findRecords(recs, zone, model.DNSTypeTXT)))
	})

	t.Run("RejectsRecordsOutsideTheZoneAndUnsupportedTypes", func(t *testing.T) {
		t.Parallel()
		c, zone := newZone(t)
		ctx := t.Context()
		outside := []model.ZoneRecord{{Name: "evil-" + zone, Type: model.DNSTypeTXT, Value: "x", TTL: 300}}
		require.ErrorIs(t, c.AppendRecords(ctx, zone, outside), model.ErrInvalid)
		require.ErrorIs(t, c.DeleteRecords(ctx, zone, outside), model.ErrInvalid)
		a := []model.ZoneRecord{{Name: "www." + zone, Type: "A", Value: "192.0.2.1", TTL: 300}}
		require.ErrorIs(t, c.AppendRecords(ctx, zone, a), model.ErrInvalid)
		recs, err := c.GetRecords(ctx, zone)
		require.NoError(t, err)
		assert.Empty(t, findRecords(recs, "evil-"+zone, model.DNSTypeTXT))
	})
}
