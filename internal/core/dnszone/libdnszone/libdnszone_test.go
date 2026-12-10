package libdnszone_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/libdns/libdns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/dnszone/libdnszone"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
)

var seq atomic.Int64

func fakeFactory(p *fakeProvider) libdnszone.Factory {
	return libdnszone.Factory{
		Info: ports.DNSProviderInfo{Name: "fake", Title: "Fake", Fields: []ports.DNSCredentialField{
			{Name: "api_token", Required: true}, {Name: "zone_token"},
		}},
		New: func(map[string]string, *http.Client) (libdnszone.Provider, error) { return p, nil },
	}
}

func openFake(t *testing.T, p *fakeProvider) ports.DNSZoneClient {
	t.Helper()
	return openProvider(t, p)
}

func openProvider(t *testing.T, p libdnszone.Provider) ports.DNSZoneClient {
	t.Helper()
	f := fakeFactory(nil)
	f.New = func(map[string]string, *http.Client) (libdnszone.Provider, error) { return p, nil }
	reg, err := libdnszone.New(libdnszone.Options{}, f)
	require.NoError(t, err)
	c, err := reg.Open("fake", map[string]string{"api_token": "secret-token"})
	require.NoError(t, err)
	return c
}

func TestContractOverFakeLibdnsProvider(t *testing.T) {
	t.Parallel()
	porttest.RunDNSZoneClientSuite(t, func(t *testing.T) (ports.DNSZoneClient, string) {
		t.Helper()
		return openFake(t, newFakeProvider()), fmt.Sprintf("zone%d.example", seq.Add(1))
	})
}

func TestSRVContractOverFakeLibdnsProvider(t *testing.T) {
	t.Parallel()
	porttest.RunDNSZoneClientSRVSuite(t, func(t *testing.T) (ports.DNSZoneClient, string) {
		t.Helper()
		return openFake(t, newFakeProvider()), fmt.Sprintf("srvzone%d.example", seq.Add(1))
	})
}

func TestContractOverFakeCloudflareAPI(t *testing.T) {
	t.Parallel()
	porttest.RunDNSZoneClientSuite(t, func(t *testing.T) (ports.DNSZoneClient, string) {
		t.Helper()
		zone := fmt.Sprintf("zone%d.example", seq.Add(1))
		rt := serveCloudflare(t, &fakeCloudflare{token: "cf-token", zone: zone})
		reg, err := libdnszone.New(libdnszone.Options{Transport: rt}, libdnszone.Cloudflare())
		require.NoError(t, err)
		c, err := reg.Open("cloudflare", map[string]string{"api_token": "cf-token"})
		require.NoError(t, err)
		return c, zone
	})
}

func providerCode(t *testing.T, err error) model.DNSProviderErrorCode {
	t.Helper()
	var pe *model.DNSProviderError
	require.ErrorAs(t, err, &pe)
	return pe.Code
}

func TestCloudflareFailuresAreClassifiedWithoutProviderText(t *testing.T) {
	t.Parallel()
	const secret = "cf-secret-token-0123456789"
	cases := []struct {
		name   string
		token  string
		status int
		zone   string
		want   model.DNSProviderErrorCode
	}{
		{"wrong token", secret + "-wrong", 0, "acme.com", model.DNSErrAuth},
		{"unknown zone", secret, 0, "other.example", model.DNSErrZoneNotFound},
		{"rate limited", secret, http.StatusTooManyRequests, "acme.com", model.DNSErrRateLimited},
		{"server error", secret, http.StatusBadGateway, "acme.com", model.DNSErrUnavailable},
		{"bad request", secret, http.StatusBadRequest, "acme.com", model.DNSErrRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := serveCloudflare(t, &fakeCloudflare{token: secret, zone: "acme.com", status: tc.status})
			reg, err := libdnszone.New(libdnszone.Options{Transport: rt}, libdnszone.Cloudflare())
			require.NoError(t, err)
			c, err := reg.Open("cloudflare", map[string]string{"api_token": tc.token})
			require.NoError(t, err)
			_, err = c.GetRecords(t.Context(), tc.zone)
			assert.Equal(t, tc.want, providerCode(t, err))
			assert.NotContains(t, err.Error(), secret, "provider text never escapes")
			assert.NotContains(t, err.Error(), "Invalid access token")
		})
	}
}

func TestAdapterErrors(t *testing.T) {
	t.Parallel()
	provider := newFakeProvider()
	client := openFake(t, provider)
	ctx := t.Context()

	provider.err = errors.New("provider says: token secret-token is bad")
	_, err := client.GetRecords(ctx, "acme.com")
	assert.Equal(t, model.DNSErrUnavailable, providerCode(t, err), "no HTTP status: unavailable")
	assert.NotContains(t, err.Error(), "secret-token")
	err = client.AppendRecords(ctx, "acme.com", []model.ZoneRecord{{Name: "acme.com", Type: model.DNSTypeTXT, Value: "x"}})
	assert.Equal(t, model.DNSErrUnavailable, providerCode(t, err))
	err = client.DeleteRecords(ctx, "acme.com", []model.ZoneRecord{{Name: "acme.com", Type: model.DNSTypeTXT, Value: "x"}})
	assert.Equal(t, model.DNSErrUnavailable, providerCode(t, err))

	provider.err = context.DeadlineExceeded
	_, err = client.GetRecords(ctx, "acme.com")
	assert.Equal(t, model.DNSErrTimeout, providerCode(t, err))

	provider.err = nil
	provider.pan = true
	_, err = client.GetRecords(ctx, "acme.com")
	assert.Equal(t, model.DNSErrUnavailable, providerCode(t, err), "a provider panic is contained")
	provider.pan = false

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	provider.err = context.Canceled
	_, err = client.GetRecords(canceled, "acme.com")
	require.ErrorIs(t, err, context.Canceled)
	provider.err = nil

	require.NoError(t, client.AppendRecords(ctx, "acme.com", nil))
	require.NoError(t, client.DeleteRecords(ctx, "acme.com", nil))
}

func TestRecordConversion(t *testing.T) {
	t.Parallel()
	p := newFakeProvider()
	p.recs["acme.com."] = []libdns.RR{
		{Name: "@", Type: "A", Data: "192.0.2.1", TTL: 300_000_000_000},
		{Name: "WWW", Type: "CNAME", Data: "Target.Example."},
		{Name: "@", Type: "MX", Data: "10 MX.example."},
		{Name: "bad", Type: "MX", Data: "not-an-mx"},
	}
	recs, err := openFake(t, p).GetRecords(t.Context(), "Acme.com.")
	require.NoError(t, err)
	assert.Equal(t, []model.ZoneRecord{
		{Name: "acme.com", Type: "A", Value: "192.0.2.1", TTL: 300},
		{Name: "www.acme.com", Type: model.DNSTypeCNAME, Value: "target.example"},
		{Name: "acme.com", Type: model.DNSTypeMX, Value: "mx.example", Priority: 10},
		{Name: "bad.acme.com", Type: model.DNSTypeMX, Value: "not-an-mx"},
	}, recs)
}

func TestRegistry(t *testing.T) {
	t.Parallel()
	_, err := libdnszone.New(libdnszone.Options{}, libdnszone.Cloudflare(), libdnszone.Cloudflare())
	require.ErrorContains(t, err, "twice")
	_, err = libdnszone.New(libdnszone.Options{}, libdnszone.Factory{Info: ports.DNSProviderInfo{Name: "Bad Name"}})
	require.Error(t, err)

	reg, err := libdnszone.New(libdnszone.Options{}, libdnszone.Hetzner(), libdnszone.Cloudflare())
	require.NoError(t, err)
	infos := reg.Providers()
	require.Len(t, infos, 2)
	assert.Equal(t, "cloudflare", infos[0].Name)
	assert.Equal(t, "hetzner", infos[1].Name)
	infos[0].Fields[0].Name = "mutated"
	assert.Equal(t, "api_token", reg.Providers()[0].Fields[0].Name, "Providers returns copies")

	_, err = reg.Open("route53", map[string]string{"api_token": "x"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = reg.Open("hetzner", map[string]string{})
	require.ErrorIs(t, err, model.ErrInvalid, "an empty token never reaches the module's environment fallback")
	c, err := reg.Open("hetzner", map[string]string{"api_token": "h-token"})
	require.NoError(t, err)
	require.NotNil(t, c)

	failing := fakeFactory(newFakeProvider())
	failing.New = func(map[string]string, *http.Client) (libdnszone.Provider, error) {
		return nil, errors.New("driver says secret-token")
	}
	reg, err = libdnszone.New(libdnszone.Options{}, failing)
	require.NoError(t, err)
	_, err = reg.Open("fake", map[string]string{"api_token": "secret-token"})
	require.ErrorIs(t, err, model.ErrInvalid)
	assert.NotContains(t, err.Error(), "secret-token")
}

func TestCheckCredentials(t *testing.T) {
	t.Parallel()
	fields := []ports.DNSCredentialField{{Name: "api_token", Required: true}, {Name: "zone_token"}}
	cases := []struct {
		name  string
		creds map[string]string
		ok    bool
	}{
		{"valid", map[string]string{"api_token": "abc-123_XYZ"}, true},
		{"optional set", map[string]string{"api_token": "a", "zone_token": "b"}, true},
		{"optional empty", map[string]string{"api_token": "a", "zone_token": ""}, true},
		{"missing", map[string]string{}, false},
		{"empty required", map[string]string{"api_token": ""}, false},
		{"unknown field", map[string]string{"api_token": "a", "AKIASECRETVALUE": "b"}, false},
		{"space", map[string]string{"api_token": "a b"}, false},
		{"newline", map[string]string{"api_token": "a\nb"}, false},
		{"non-ascii", map[string]string{"api_token": "tökén"}, false},
		{"too long", map[string]string{"api_token": strings.Repeat("a", libdnszone.MaxCredentialValueLen+1)}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := libdnszone.CheckCredentials(fields, tc.creds)
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, model.ErrInvalid)
			for k, v := range tc.creds {
				if v != "" && len(v) > 1 {
					assert.NotContains(t, err.Error(), v, "values are never echoed")
				}
				if k == "AKIASECRETVALUE" {
					assert.NotContains(t, err.Error(), k, "unknown field names are never echoed")
				}
			}
		})
	}
}

func TestByStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		read   bool
		want   model.DNSProviderErrorCode
	}{
		{401, false, model.DNSErrAuth},
		{403, true, model.DNSErrAuth},
		{404, false, model.DNSErrZoneNotFound},
		{429, false, model.DNSErrRateLimited},
		{0, true, model.DNSErrUnavailable},
		{503, false, model.DNSErrUnavailable},
		{422, false, model.DNSErrRejected},
		{200, true, model.DNSErrZoneNotFound},
		{200, false, model.DNSErrRejected},
	} {
		assert.Equal(t, tc.want, libdnszone.ByStatus(tc.status, tc.read), "%d read=%v", tc.status, tc.read)
	}
}

func TestHetznerClassification(t *testing.T) {
	t.Parallel()
	factory := libdnszone.Hetzner()
	for code, want := range map[hcloud.ErrorCode]model.DNSProviderErrorCode{
		hcloud.ErrorCodeUnauthorized: model.DNSErrAuth, hcloud.ErrorCodeForbidden: model.DNSErrAuth,
		hcloud.ErrorCodeNotFound: model.DNSErrZoneNotFound, hcloud.ErrorCodeRateLimitExceeded: model.DNSErrRateLimited,
		hcloud.ErrorCodeTimeout: model.DNSErrTimeout, hcloud.ErrorCodeServerError: model.DNSErrUnavailable,
		hcloud.ErrorCodeInvalidInput: model.DNSErrRejected,
	} {
		got, ok := factory.Classify(fmt.Errorf("wrapped: %w", hcloud.Error{Code: code, Message: "m"}))
		assert.True(t, ok)
		assert.Equal(t, want, got, string(code))
	}
	got, ok := factory.Classify(errors.New("zone 'acme.com.' not found at Hetzner"))
	assert.True(t, ok)
	assert.Equal(t, model.DNSErrZoneNotFound, got)
	_, ok = factory.Classify(errors.New("dial tcp: refused"))
	assert.False(t, ok)
}

type failingTransport struct{ err error }

func (f failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestTransportFailures(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err  error
		want model.DNSProviderErrorCode
	}{
		"refused": {errors.New("connection refused"), model.DNSErrUnavailable},
		"timeout": {timeoutError{}, model.DNSErrTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reg, err := libdnszone.New(libdnszone.Options{Transport: failingTransport{tc.err}}, libdnszone.Cloudflare())
			require.NoError(t, err)
			c, err := reg.Open("cloudflare", map[string]string{"api_token": "t"})
			require.NoError(t, err)
			_, err = c.GetRecords(t.Context(), "acme.com")
			assert.Equal(t, tc.want, providerCode(t, err))
		})
	}
}

func TestTXTCodecIsApplied(t *testing.T) {
	t.Parallel()
	p := newFakeProvider()
	f := fakeFactory(p)
	f.EncodeTXT, f.DecodeTXT = libdnszone.QuoteTXT, libdnszone.UnquoteTXT
	reg, err := libdnszone.New(libdnszone.Options{}, f)
	require.NoError(t, err)
	c, err := reg.Open("fake", map[string]string{"api_token": "t"})
	require.NoError(t, err)
	long := strings.Repeat("p", 300)
	require.NoError(t, c.AppendRecords(t.Context(), "acme.com", []model.ZoneRecord{{Name: "acme.com", Type: model.DNSTypeTXT, Value: long}}))
	assert.Equal(t, `"`+strings.Repeat("p", 255)+`" "`+strings.Repeat("p", 45)+`"`, p.recs["acme.com."][0].Data, "stored as character-strings")
	recs, err := c.GetRecords(t.Context(), "acme.com")
	require.NoError(t, err)
	assert.Equal(t, long, recs[0].Value)
}

func TestHetznerRefusesAnEmptyToken(t *testing.T) {
	t.Parallel()
	_, err := libdnszone.Hetzner().New(map[string]string{}, nil)
	require.Error(t, err)
}

// TestDeletesAreVerified covers providers that report a delete they did not
// make: the driver reads the zone again and reports change_incomplete.
func TestDeletesAreVerified(t *testing.T) {
	t.Parallel()
	spf := model.ZoneRecord{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 mx -all", TTL: 300}

	t.Run("silent libdns provider", func(t *testing.T) {
		t.Parallel()
		provider := newFakeProvider()
		client := openFake(t, provider)
		require.NoError(t, client.AppendRecords(t.Context(), "acme.com", []model.ZoneRecord{spf}))
		provider.ignoreDeletes = true
		err := client.DeleteRecords(t.Context(), "acme.com", []model.ZoneRecord{spf})
		assert.Equal(t, model.DNSErrIncomplete, providerCode(t, err))

		provider.ignoreDeletes = false
		require.NoError(t, client.DeleteRecords(t.Context(), "acme.com", []model.ZoneRecord{spf}))
		require.NoError(t, client.DeleteRecords(t.Context(), "acme.com", []model.ZoneRecord{spf}), "a missing record is not an error")

		require.NoError(t, client.AppendRecords(t.Context(), "acme.com", []model.ZoneRecord{spf}))
		client = openProvider(t, &unreadableAfterDelete{fakeProvider: provider})
		err = client.DeleteRecords(t.Context(), "acme.com", []model.ZoneRecord{spf})
		assert.Equal(t, model.DNSErrUnavailable, providerCode(t, err), "an unreadable zone cannot confirm the delete")
	})

	t.Run("cloudflare v0.2.2 ignores a failed TXT lookup", func(t *testing.T) {
		t.Parallel()
		cf := &fakeCloudflare{token: "cf-token", zone: "acme.com"}
		reg, err := libdnszone.New(libdnszone.Options{Transport: serveCloudflare(t, cf)}, libdnszone.Cloudflare())
		require.NoError(t, err)
		c, err := reg.Open("cloudflare", map[string]string{"api_token": "cf-token"})
		require.NoError(t, err)
		require.NoError(t, c.AppendRecords(t.Context(), "acme.com", []model.ZoneRecord{spf}))

		cf.mu.Lock()
		cf.lookupStatus = http.StatusBadGateway
		cf.mu.Unlock()
		err = c.DeleteRecords(t.Context(), "acme.com", []model.ZoneRecord{spf})
		assert.Equal(t, model.DNSErrIncomplete, providerCode(t, err), "the provider said yes, the zone says no")
		recs, err := c.GetRecords(t.Context(), "acme.com")
		require.NoError(t, err)
		assert.Len(t, recs, 1, "the record is still there")
	})
}
