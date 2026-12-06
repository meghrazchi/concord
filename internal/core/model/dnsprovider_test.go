package model

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestDNSProviderErrorCodes(t *testing.T) {
	t.Parallel()
	for code, temporary := range map[DNSProviderErrorCode]bool{
		DNSErrAuth: false, DNSErrZoneNotFound: false, DNSErrRejected: false, DNSErrPartial: false,
		DNSErrRateLimited: true, DNSErrTimeout: true, DNSErrUnavailable: true, DNSErrIncomplete: true,
	} {
		assert.True(t, code.Valid(), code)
		assert.Equal(t, temporary, code.Temporary(), code)
	}
	assert.False(t, DNSProviderErrorCode("nope").Valid())
	assert.NoError(t, CheckDNSConnectionState(DNSConnectionState{Status: DNSConnectionFailing, LastErrorCode: DNSErrPartial, At: time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)}))
}

func TestZoneRecordSame(t *testing.T) {
	t.Parallel()
	txt := ZoneRecord{Name: "acme.com", Type: DNSTypeTXT, Value: "v=spf1 -all", TTL: 300}
	assert.True(t, txt.Same(ZoneRecord{Name: "ACME.com.", Type: DNSTypeTXT, Value: "v=spf1 -all", TTL: 60}), "TTL and name case are ignored")
	assert.False(t, txt.Same(ZoneRecord{Name: "acme.com", Type: DNSTypeTXT, Value: "V=SPF1 -all"}), "TXT text is exact")
	assert.False(t, txt.Same(ZoneRecord{Name: "acme.com", Type: DNSTypeCNAME, Value: "v=spf1 -all"}))
	assert.False(t, txt.Same(ZoneRecord{Name: "b.acme.com", Type: DNSTypeTXT, Value: "v=spf1 -all"}))
	cname := ZoneRecord{Name: "bounce.acme.com", Type: DNSTypeCNAME, Value: "Bounce.Platform.example."}
	assert.True(t, cname.Same(ZoneRecord{Name: "bounce.acme.com", Type: DNSTypeCNAME, Value: "bounce.platform.example"}))
	mx := ZoneRecord{Name: "acme.com", Type: DNSTypeMX, Value: "mx.example", Priority: 10}
	assert.True(t, mx.Same(ZoneRecord{Name: "acme.com", Type: DNSTypeMX, Value: "MX.example.", Priority: 10}))
	assert.False(t, mx.Same(ZoneRecord{Name: "acme.com", Type: DNSTypeMX, Value: "mx.example", Priority: 20}))
}
