package model_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestFormatAndParseSRVValue(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "1 993 imap.example.com", model.FormatSRVValue(1, 993, "IMAP.Example.com."))
	assert.Equal(t, "0 0 .", model.FormatSRVValue(0, 0, "."), "the null target stays a dot")
	assert.Equal(t, "0 0 .", model.FormatSRVValue(0, 0, ""), "an empty target is the null target")

	weight, port, target, err := model.ParseSRVValue("  1   993 IMAP.Example.com. ")
	require.NoError(t, err)
	assert.Equal(t, uint16(1), weight)
	assert.Equal(t, uint16(993), port)
	assert.Equal(t, "imap.example.com", target)

	_, _, target, err = model.ParseSRVValue("0 0 .")
	require.NoError(t, err)
	assert.Equal(t, model.SRVNullTarget, target)
}

func TestParseSRVValueRejectsMalformedValues(t *testing.T) {
	t.Parallel()
	for _, value := range []string{
		"", "993 host", "1 993 host extra", "x 993 host", "1 x host", "-1 993 host", "65536 993 host", "1 65536 host", "1 993 .host", "1 993 a..b",
	} {
		_, _, _, err := model.ParseSRVValue(value)
		require.ErrorIs(t, err, model.ErrInvalid, value)
	}
}

func TestSameSRV(t *testing.T) {
	t.Parallel()
	assert.True(t, model.SameSRV("1 993 imap.example.com", "1 993 IMAP.example.com."), "case and trailing dot")
	assert.True(t, model.SameSRV("0 0 .", "0 0 ."))
	assert.False(t, model.SameSRV("1 993 imap.example.com", "2 993 imap.example.com"), "weight")
	assert.False(t, model.SameSRV("1 993 imap.example.com", "1 143 imap.example.com"), "port")
	assert.False(t, model.SameSRV("1 993 imap.example.com", "1 993 pop.example.com"), "target")
	assert.False(t, model.SameSRV("1 993 imap.example.com", "0 0 ."), "service offered or not")
	assert.True(t, model.SameSRV("junk", "junk"), "unparseable values are equal only when identical")
	assert.False(t, model.SameSRV("junk", "1 993 imap.example.com"))
}

func TestZoneRecordSameForSRV(t *testing.T) {
	t.Parallel()
	record := model.ZoneRecord{Name: "_imaps._tcp.acme.com", Type: model.DNSTypeSRV, Value: "1 993 imap.example.com", Priority: 0}
	other := record
	other.Name, other.Value, other.TTL = "_IMAPS._tcp.acme.com.", "1 993 IMAP.example.com.", 300
	assert.True(t, record.Same(other), "name, target and TTL do not matter")
	other.Priority = 10
	assert.False(t, record.Same(other), "priority")
}

func FuzzNormalizeSRVTarget(f *testing.F) {
	for _, seed := range []string{"imap.example.com", "IMAP.Example.com.", ".", "", "..", "a..", "x.y"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, target string) {
		normalized := model.NormalizeSRVTarget(target)
		assert.Equal(t, normalized, model.NormalizeSRVTarget(normalized), "normalizing twice changes nothing")
		assert.NotEmpty(t, normalized)
	})
}

func FuzzParseSRVValue(f *testing.F) {
	for _, seed := range []string{"1 993 imap.example.com", "0 0 .", "", "1 2", "65535 65535 a.b.", "x y z", "1\t2\t3"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		weight, port, target, err := model.ParseSRVValue(value)
		if err != nil {
			return
		}
		// A value that parses formats to a value that parses to the same
		// parts.
		weight2, port2, target2, err := model.ParseSRVValue(model.FormatSRVValue(weight, port, target))
		require.NoError(t, err)
		assert.Equal(t, [3]any{weight, port, target}, [3]any{weight2, port2, target2})
		assert.NotEmpty(t, target)
	})
}
