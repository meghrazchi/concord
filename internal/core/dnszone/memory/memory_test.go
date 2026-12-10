package memory_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/dnszone/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
)

var n atomic.Int64

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunDNSZoneClientSuite(t, func(t *testing.T) (ports.DNSZoneClient, string) {
		t.Helper()
		p := memory.New()
		zone := fmt.Sprintf("zone%d.example", n.Add(1))
		p.AddZone(zone, "tok")
		c, err := p.Open(memory.Name, map[string]string{"api_token": "tok"})
		require.NoError(t, err)
		return c, zone
	})
}

func TestSRVContract(t *testing.T) {
	t.Parallel()
	porttest.RunDNSZoneClientSRVSuite(t, func(t *testing.T) (ports.DNSZoneClient, string) {
		t.Helper()
		p := memory.New()
		zone := fmt.Sprintf("srvzone%d.example", n.Add(1))
		p.AddZone(zone, "tok")
		c, err := p.Open(memory.Name, map[string]string{"api_token": "tok"})
		require.NoError(t, err)
		return c, zone
	})
}

func TestOpenAndFailures(t *testing.T) {
	t.Parallel()
	provider := memory.New()
	require.Len(t, provider.Providers(), 1)
	_, err := provider.Open("cloudflare", map[string]string{"api_token": "t"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = provider.Open(memory.Name, map[string]string{"api_token": "t", "secret": "x"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = provider.Open(memory.Name, map[string]string{})
	require.ErrorIs(t, err, model.ErrInvalid)

	provider.AddZone("Acme.COM.", "right", model.ZoneRecord{Name: "acme.com", Type: model.DNSTypeTXT, Value: "x"})
	assert.Len(t, provider.Records("acme.com"), 1)
	assert.Nil(t, provider.Records("other.example"))
	ctx := t.Context()
	code := func(err error) model.DNSProviderErrorCode {
		var pe *model.DNSProviderError
		require.ErrorAs(t, err, &pe)
		return pe.Code
	}
	wrong, err := provider.Open(memory.Name, map[string]string{"api_token": "wrong"})
	require.NoError(t, err)
	_, err = wrong.GetRecords(ctx, "acme.com")
	assert.Equal(t, model.DNSErrAuth, code(err))
	right, err := provider.Open(memory.Name, map[string]string{"api_token": "right"})
	require.NoError(t, err)
	_, err = right.GetRecords(ctx, "missing.example")
	assert.Equal(t, model.DNSErrZoneNotFound, code(err))

	provider.FailWrites(model.DNSErrRateLimited)
	_, err = right.GetRecords(ctx, "acme.com")
	require.NoError(t, err)
	err = right.AppendRecords(ctx, "acme.com", []model.ZoneRecord{{Name: "acme.com", Type: model.DNSTypeTXT, Value: "y"}})
	assert.Equal(t, model.DNSErrRateLimited, code(err))
	provider.FailWrites("")
	provider.Fail(model.DNSErrUnavailable)
	_, err = right.GetRecords(ctx, "acme.com")
	assert.Equal(t, model.DNSErrUnavailable, code(err))
	provider.Fail("")
	assert.Positive(t, provider.Calls())

	require.NoError(t, right.AppendRecords(ctx, "acme.com", []model.ZoneRecord{{Name: "b.acme.com", Type: model.DNSTypeCNAME, Value: "t.example"}}))
	err = right.AppendRecords(ctx, "acme.com", []model.ZoneRecord{{Name: "b.acme.com", Type: model.DNSTypeTXT, Value: "z"}})
	assert.Equal(t, model.DNSErrRejected, code(err), "a CNAME cannot share its name")

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = right.GetRecords(canceled, "acme.com")
	require.ErrorIs(t, err, context.Canceled)
}
