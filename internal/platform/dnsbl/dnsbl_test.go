package dnsbl_test

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/dnsbl"
)

// fakeResolver answers from a map; unknown names are NXDOMAIN.
type fakeResolver struct {
	mu      sync.Mutex
	answers map[string][]string
	errs    map[string]error
	queries []string
	block   bool
}

func (f *fakeResolver) LookupHost(ctx context.Context, host string) ([]string, error) {
	f.mu.Lock()
	f.queries = append(f.queries, host)
	answer, ok := f.answers[host]
	err := f.errs[host]
	block := f.block
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return answer, nil
}

const secretKey = "testdqskey"

func TestQuery(t *testing.T) {
	t.Parallel()
	cases := []struct{ ip, want string }{
		{"192.0.2.10", "10.2.0.192.zen.spamhaus.org"},
		{"::ffff:192.0.2.10", "10.2.0.192.zen.spamhaus.org"},
		{"2001:db8::1", "1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.8.b.d.0.1.0.0.2.zen.spamhaus.org"},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, dnsbl.Query(netip.MustParseAddr(tc.ip), "zen.spamhaus.org"), tc.ip)
	}
}

func TestParseZones(t *testing.T) {
	t.Parallel()
	zones, err := dnsbl.ParseZones(dnsbl.DefaultZones, "")
	require.NoError(t, err)
	require.Len(t, zones, 3)
	assert.Equal(t, dnsbl.Zone{Name: "zen.spamhaus.org", Label: "zen.spamhaus.org", Spamhaus: true}, zones[0])
	assert.Equal(t, "b.barracudacentral.org", zones[1].Name)
	assert.Equal(t, "bl.spamcop.net", zones[2].Name)

	zones, err = dnsbl.ParseZones(" Spamhaus , spamhaus, dnsbl.example.org. ,", secretKey)
	require.NoError(t, err)
	require.Len(t, zones, 2)
	assert.Equal(t, secretKey+".zen.dq.spamhaus.net", zones[0].Name)
	assert.Equal(t, "zen.dq.spamhaus.net", zones[0].Label)
	assert.True(t, zones[0].Spamhaus)
	assert.Equal(t, dnsbl.Zone{Name: "dnsbl.example.org", Label: "dnsbl.example.org"}, zones[1])

	zones, err = dnsbl.ParseZones("sbl.spamhaus.org", "")
	require.NoError(t, err)
	assert.True(t, zones[0].Spamhaus)

	bad := []struct{ spec, key, want string }{
		{"", "", "no zones"},
		{" , ", "", "no zones"},
		{"localhost", "", `"localhost" is not a zone name`},
		{"bad_zone.example", "", "is not a zone name"},
		{"-a.example", "", "is not a zone name"},
		{strings.Repeat("a.", 120) + "org", "", "is not a zone name"},
		{"spamhaus", "bad.key", "single DNS label"},
		{strings.Repeat("x", 64) + ".example", "", "is not a zone name"},
	}
	for _, tc := range bad {
		_, err := dnsbl.ParseZones(tc.spec, tc.key)
		require.Error(t, err, tc.spec)
		assert.Contains(t, err.Error(), tc.want, tc.spec)
		if tc.key != "" {
			assert.NotContains(t, err.Error(), tc.key, tc.spec)
		}
	}
	many := make([]string, 0, 40)
	for i := range 40 {
		many = append(many, "z"+strings.Repeat("a", i+1)+".example")
	}
	_, err = dnsbl.ParseZones(strings.Join(many, ","), "")
	require.ErrorContains(t, err, "at most")
}

func TestNewChecker(t *testing.T) {
	t.Parallel()
	_, err := dnsbl.NewChecker(nil, []dnsbl.Zone{{Name: "a.b", Label: "a.b"}})
	require.Error(t, err)
	_, err = dnsbl.NewChecker(&fakeResolver{}, nil)
	require.Error(t, err)
	c, err := dnsbl.NewChecker(&fakeResolver{}, []dnsbl.Zone{{Name: "x." + "a.b", Label: "a.b"}},
		dnsbl.WithTimeout(0), dnsbl.WithConcurrency(0), dnsbl.WithTimeout(time.Second), dnsbl.WithConcurrency(2))
	require.NoError(t, err)
	assert.Equal(t, []string{"a.b"}, c.Zones())
}

func TestClassification(t *testing.T) {
	t.Parallel()
	ip := netip.MustParseAddr("192.0.2.10")
	ip6 := netip.MustParseAddr("2001:db8::25")
	spam := dnsbl.Zone{Name: secretKey + ".zen.dq.spamhaus.net", Label: "zen.dq.spamhaus.net", Spamhaus: true}
	other := dnsbl.Zone{Name: "bl.spamcop.net", Label: "bl.spamcop.net"}
	queryFor := func(z dnsbl.Zone, a netip.Addr) string { return dnsbl.Query(a, z.Name) }
	cases := []struct {
		name    string
		zone    dnsbl.Zone
		ip      netip.Addr
		answer  []string
		err     error
		status  dnsbl.Status
		detail  string
		ncodes  int
		noQuery bool
	}{
		{name: "nxdomain clean", zone: spam, ip: ip, status: dnsbl.StatusClean},
		{name: "ipv6 nxdomain clean", zone: other, ip: ip6, status: dnsbl.StatusClean},
		{name: "spamhaus sbl", zone: spam, ip: ip, answer: []string{"127.0.0.2"}, status: dnsbl.StatusListed, detail: "127.0.0.2", ncodes: 1},
		{name: "spamhaus pbl+xbl", zone: spam, ip: ip, answer: []string{"127.0.0.11", "127.0.0.4"}, status: dnsbl.StatusListed, detail: "127.0.0.11, 127.0.0.4", ncodes: 2},
		{name: "ipv6 listed", zone: other, ip: ip6, answer: []string{"127.0.0.2"}, status: dnsbl.StatusListed},
		{name: "spamcop any 127", zone: other, ip: ip, answer: []string{"127.0.0.200"}, status: dnsbl.StatusListed},
		{name: "typo refusal", zone: spam, ip: ip, answer: []string{"127.255.255.252"}, status: dnsbl.StatusError, detail: "malformed query"},
		{name: "public resolver refusal", zone: spam, ip: ip, answer: []string{"127.255.255.254"}, status: dnsbl.StatusError, detail: "public or cloud resolvers"},
		{name: "rate limit refusal", zone: spam, ip: ip, answer: []string{"127.255.255.255"}, status: dnsbl.StatusError, detail: "excessive queries"},
		{name: "other refusal", zone: other, ip: ip, answer: []string{"127.255.255.1"}, status: dnsbl.StatusError, detail: "127.255.255.1"},
		{name: "listed wins over refusal", zone: spam, ip: ip, answer: []string{"127.255.255.254", "127.0.0.3"}, status: dnsbl.StatusListed, detail: "non-listing codes", ncodes: 2},
		{name: "localhost answer", zone: other, ip: ip, answer: []string{"127.0.0.1"}, status: dnsbl.StatusError, detail: "outside"},
		{name: "spamhaus unknown 127 code", zone: spam, ip: ip, answer: []string{"127.0.0.99"}, status: dnsbl.StatusError, detail: "outside"},
		{name: "hijack", zone: other, ip: ip, answer: []string{"198.51.100.7"}, status: dnsbl.StatusError, detail: "rewrites NXDOMAIN"},
		{name: "ipv6 answer", zone: other, ip: ip, answer: []string{"::1"}, status: dnsbl.StatusError, detail: "outside"},
		{name: "garbage answer", zone: other, ip: ip, answer: []string{"not-an-ip"}, status: dnsbl.StatusError, detail: "outside", ncodes: 0},
		{name: "empty answer", zone: other, ip: ip, answer: []string{}, status: dnsbl.StatusError, detail: "empty answer"},
		{name: "servfail", zone: spam, ip: ip, err: &net.DNSError{Err: "server misbehaving " + secretKey, Name: queryFor(spam, ip), IsTemporary: true}, status: dnsbl.StatusError, detail: "temporary DNS failure"},
		{name: "dns timeout", zone: spam, ip: ip, err: &net.DNSError{Err: "i/o timeout", Name: queryFor(spam, ip), IsTimeout: true}, status: dnsbl.StatusError, detail: "timeout"},
		{name: "other error", zone: spam, ip: ip, err: errors.New("boom " + secretKey), status: dnsbl.StatusError, detail: "DNS error"},
		{name: "canceled", zone: spam, ip: ip, err: context.Canceled, status: dnsbl.StatusError, detail: "canceled"},
		{name: "invalid ip", zone: spam, ip: netip.Addr{}, status: dnsbl.StatusError, detail: "invalid IP", noQuery: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resolver := &fakeResolver{answers: map[string][]string{}, errs: map[string]error{}}
			if tc.ip.IsValid() {
				if tc.answer != nil {
					resolver.answers[queryFor(tc.zone, tc.ip)] = tc.answer
				}
				if tc.err != nil {
					resolver.errs[queryFor(tc.zone, tc.ip)] = tc.err
				}
			}
			c, err := dnsbl.NewChecker(resolver, []dnsbl.Zone{tc.zone})
			require.NoError(t, err)
			res := c.Check(t.Context(), tc.ip)
			require.Len(t, res, 1)
			r := res[0]
			assert.Equal(t, tc.status, r.Status)
			assert.Equal(t, tc.zone.Label, r.Zone)
			assert.Contains(t, r.Detail, tc.detail)
			if tc.ncodes > 0 {
				assert.Len(t, r.Codes, tc.ncodes)
			}
			assert.NotContains(t, r.Detail, secretKey)
			assert.NotContains(t, r.Zone, secretKey)
			if tc.noQuery {
				assert.Empty(t, resolver.queries)
			}
		})
	}
}

func TestTimeout(t *testing.T) {
	t.Parallel()
	f := &fakeResolver{block: true}
	c, err := dnsbl.NewChecker(f, []dnsbl.Zone{{Name: "bl.spamcop.net", Label: "bl.spamcop.net"}},
		dnsbl.WithTimeout(10*time.Millisecond))
	require.NoError(t, err)
	r := c.Check(t.Context(), netip.MustParseAddr("192.0.2.1"))
	require.Len(t, r, 1)
	assert.Equal(t, dnsbl.StatusError, r[0].Status)
	assert.Equal(t, "lookup failed: timeout", r[0].Detail)
}

// countingResolver tracks the lookups in flight.
type countingResolver struct {
	inFlight, peak atomic.Int64
}

func (c *countingResolver) LookupHost(context.Context, string) ([]string, error) {
	n := c.inFlight.Add(1)
	for {
		p := c.peak.Load()
		if n <= p || c.peak.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(time.Millisecond)
	c.inFlight.Add(-1)
	return nil, &net.DNSError{IsNotFound: true}
}

func TestCheckAllOrderAndConcurrency(t *testing.T) {
	t.Parallel()
	zones, err := dnsbl.ParseZones(dnsbl.DefaultZones, "")
	require.NoError(t, err)
	resolver := &countingResolver{}
	checker, err := dnsbl.NewChecker(resolver, zones, dnsbl.WithConcurrency(3))
	require.NoError(t, err)
	ips := make([]netip.Addr, 0, 10)
	for i := range 10 {
		ips = append(ips, netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)}))
	}
	res := checker.CheckAll(t.Context(), ips)
	require.Len(t, res, 30)
	for i, r := range res {
		assert.Equal(t, ips[i/3], r.IP)
		assert.Equal(t, zones[i%3].Label, r.Zone)
		assert.Equal(t, dnsbl.StatusClean, r.Status)
	}
	assert.LessOrEqual(t, resolver.peak.Load(), int64(3))
	assert.Empty(t, checker.CheckAll(t.Context(), nil))
}
