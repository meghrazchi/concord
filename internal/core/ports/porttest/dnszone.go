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

// DNSZoneLimits lists what a driver declares it cannot write (its factory's
// UnwritableTypes and MaxTXTValueLength). The suite then checks that the
// driver refuses those records with model.ErrInvalid instead of writing them.
type DNSZoneLimits struct {
	// MXUnwritable is true for a driver that refuses to write MX records.
	MXUnwritable bool
	// MaxTXTValueLength is the longest TXT value the driver writes; zero
	// means the driver writes the long values of a DKIM key.
	MaxTXTValueLength int
}

// RunDNSZoneClientSuite runs the ports.DNSZoneClient contract: per-record
// appends and exact-match deletes that never touch other records, FQDN
// names, long TXT values, and input validation.
func RunDNSZoneClientSuite(t *testing.T, newZone ZoneFactory) {
	t.Helper()
	RunDNSZoneClientSuiteWithLimits(t, newZone, DNSZoneLimits{})
}

// RunDNSZoneClientSuiteWithLimits is RunDNSZoneClientSuite for a driver with
// declared limits: what it cannot write must be refused, everything else
// must pass the full contract.
func RunDNSZoneClientSuiteWithLimits(t *testing.T, newZone ZoneFactory, limits DNSZoneLimits) {
	t.Helper()
	longTXT := "v=DKIM1; k=rsa; p=" + strings.Repeat("MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8A", 12)
	if limits.MaxTXTValueLength > 0 {
		longTXT = longTXT[:limits.MaxTXTValueLength]
	}

	t.Run("AppendKeepsExistingRecords", func(t *testing.T) {
		t.Parallel()
		client, zone := newZone(t)
		ctx := t.Context()
		require.NoError(t, client.AppendRecords(ctx, zone, []model.ZoneRecord{
			{Name: zone, Type: model.DNSTypeTXT, Value: "google-site-verification=abc", TTL: 300},
		}))
		batch := []model.ZoneRecord{
			{Name: zone, Type: model.DNSTypeTXT, Value: "v=spf1 include:spf.example ~all", TTL: 300},
			{Name: "s1._domainkey." + zone, Type: model.DNSTypeTXT, Value: longTXT, TTL: 300},
			{Name: "bounce." + zone, Type: model.DNSTypeCNAME, Value: "bounce.platform.example", TTL: 300},
		}
		mx := model.ZoneRecord{Name: zone, Type: model.DNSTypeMX, Value: "mx1.platform.example", Priority: 10, TTL: 300}
		if limits.MXUnwritable {
			require.ErrorIs(t, client.AppendRecords(ctx, zone, []model.ZoneRecord{mx}), model.ErrInvalid)
		} else {
			batch = append(batch, mx)
		}
		require.NoError(t, client.AppendRecords(ctx, zone, batch))
		recs, err := client.GetRecords(ctx, zone)
		require.NoError(t, err)
		assert.Equal(t, []string{"google-site-verification=abc", "v=spf1 include:spf.example ~all"},
			values(findRecords(recs, zone, model.DNSTypeTXT)))
		assert.Equal(t, []string{longTXT}, values(findRecords(recs, "s1._domainkey."+zone, model.DNSTypeTXT)), "long TXT values round-trip")
		cname := findRecords(recs, "bounce."+zone, model.DNSTypeCNAME)
		require.Len(t, cname, 1)
		assert.Equal(t, "bounce.platform.example", cname[0].Value, "CNAME targets have no trailing dot")
		mxRecords := findRecords(recs, zone, model.DNSTypeMX)
		if limits.MXUnwritable {
			assert.Empty(t, mxRecords, "a refused record is not written")
			return
		}
		require.Len(t, mxRecords, 1)
		assert.Equal(t, "mx1.platform.example", mxRecords[0].Value)
		assert.Equal(t, uint16(10), mxRecords[0].Priority)
	})

	if limits.MaxTXTValueLength > 0 {
		t.Run("RefusesTXTValuesBeyondTheLimit", func(t *testing.T) {
			t.Parallel()
			client, zone := newZone(t)
			tooLong := model.ZoneRecord{Name: zone, Type: model.DNSTypeTXT, Value: longTXT + "x", TTL: 300}
			require.ErrorIs(t, client.AppendRecords(t.Context(), zone, []model.ZoneRecord{tooLong}), model.ErrInvalid)
			recs, err := client.GetRecords(t.Context(), zone)
			require.NoError(t, err)
			assert.Empty(t, findRecords(recs, zone, model.DNSTypeTXT), "nothing is written")
		})
	}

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

// RunDNSZoneClientSRVSuite runs the SRV part of the ports.DNSZoneClient
// contract for drivers that write SRV records: values and priorities
// round-trip (at the zone apex and below a sub-domain, with the null
// target), a delete removes only the record it names (targets compared
// without case or trailing dot), and a malformed value is model.ErrInvalid.
func RunDNSZoneClientSRVSuite(t *testing.T, newZone ZoneFactory) {
	t.Helper()

	t.Run("SRVRoundTripsAndDeletesExactly", func(t *testing.T) {
		t.Parallel()
		client, zone := newZone(t)
		ctx := t.Context()
		imaps := "_imaps._tcp." + zone
		below := "_imaps._tcp.mail." + zone
		keep := model.ZoneRecord{Name: imaps, Type: model.DNSTypeSRV, Value: "1 993 imap2.platform.example", Priority: 10, TTL: 300}
		drop := model.ZoneRecord{Name: imaps, Type: model.DNSTypeSRV, Value: "1 993 imap.platform.example", Priority: 0, TTL: 300}
		require.NoError(t, client.AppendRecords(ctx, zone, []model.ZoneRecord{
			keep, drop,
			{Name: below, Type: model.DNSTypeSRV, Value: "1 993 imap.platform.example", TTL: 300},
			{Name: "_imap._tcp." + zone, Type: model.DNSTypeSRV, Value: "0 0 .", TTL: 300},
		}))

		recs, err := client.GetRecords(ctx, zone)
		require.NoError(t, err)
		at := findRecords(recs, imaps, model.DNSTypeSRV)
		require.Len(t, at, 2)
		assert.ElementsMatch(t, []string{keep.Value, drop.Value}, values(at))
		for _, rec := range at {
			assert.Equal(t, map[string]uint16{keep.Value: 10, drop.Value: 0}[rec.Value], rec.Priority, rec.Value)
		}
		assert.Equal(t, []string{"1 993 imap.platform.example"}, values(findRecords(recs, below, model.DNSTypeSRV)))
		assert.Equal(t, []string{"0 0 ."}, values(findRecords(recs, "_imap._tcp."+zone, model.DNSTypeSRV)), "the null target stays a dot")

		wrongPriority := drop
		wrongPriority.Priority = 5
		require.NoError(t, client.DeleteRecords(ctx, zone, []model.ZoneRecord{wrongPriority}))
		recs, err = client.GetRecords(ctx, zone)
		require.NoError(t, err)
		assert.Len(t, findRecords(recs, imaps, model.DNSTypeSRV), 2, "another priority is another record")

		shouting := drop
		shouting.Value = "1 993 IMAP.Platform.Example."
		require.NoError(t, client.DeleteRecords(ctx, zone, []model.ZoneRecord{shouting}))
		recs, err = client.GetRecords(ctx, zone)
		require.NoError(t, err)
		assert.Equal(t, []string{keep.Value}, values(findRecords(recs, imaps, model.DNSTypeSRV)), "only the named record is deleted")
		assert.Len(t, findRecords(recs, below, model.DNSTypeSRV), 1)
	})

	t.Run("SRVRejectsMalformedValues", func(t *testing.T) {
		t.Parallel()
		client, zone := newZone(t)
		for _, value := range []string{"", "993 imap.platform.example", "1 99999 imap.platform.example", "x 993 imap.platform.example", "1 993 a b"} {
			err := client.AppendRecords(t.Context(), zone, []model.ZoneRecord{
				{Name: "_imaps._tcp." + zone, Type: model.DNSTypeSRV, Value: value, TTL: 300},
			})
			require.ErrorIs(t, err, model.ErrInvalid, value)
		}
	})
}
