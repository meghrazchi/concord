package authoritative

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/netguard"
)

const txtAt = `acme.test. 300 IN TXT "v=spf1 include:_spf.concord.example ~all"`

// threeServers starts three nameservers for acme.test; each is configured by
// its function (nil keeps the default zone).
func threeServers(t *testing.T, env *testEnv, configure [3]func(*fakeNS), lines ...string) [3]*fakeNS {
	t.Helper()
	if len(lines) == 0 {
		lines = []string{txtAt}
	}
	var servers [3]*fakeNS
	for i := range servers {
		servers[i] = startNS(t, fmt.Sprintf("ns%d.dns.test", i+1), configure[i], lines...)
	}
	env.recursive.addZone("acme.test.", servers[:]...)
	return servers
}

func TestLookupTXTNameserversAgree(t *testing.T) {
	t.Parallel()
	env := newEnv(t, nil)
	servers := threeServers(t, env, [3]func(*fakeNS){})

	got, err := env.resolver.LookupTXT(t.Context(), "ACME.test")
	require.NoError(t, err)
	assert.Equal(t, []string{"v=spf1 include:_spf.concord.example ~all"}, got)

	for _, s := range servers {
		assert.Equal(t, 1, s.hits(), "every nameserver is asked once")
		req := s.lastRequest.Load()
		require.NotNil(t, req)
		assert.False(t, req.RecursionDesired, "queries are not recursive (RD=0)")
		opt := req.IsEdns0()
		require.NotNil(t, opt, "queries carry EDNS0")
		assert.Equal(t, uint16(ednsBufferSize), opt.UDPSize())
		assert.Equal(t, "acme.test.", req.Question[0].Name)
	}
	assert.EqualValues(t, 3, env.count(t, "concord_dns_authoritative_queries_total", "outcome", "answered"))
	assert.Zero(t, env.count(t, "concord_dns_authoritative_inconsistent_total", "", ""))
}

func TestNameserversDisagree(t *testing.T) {
	t.Parallel()
	stale := func(f *fakeNS) {
		f.zone["acme.test."] = []dns.RR{mustRR(t, `acme.test. 300 IN TXT "v=spf1 include:old.example ~all"`)}
	}

	t.Run("one stale server is named", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){nil, nil, stale})
		_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		var inconsistent *model.InconsistentError
		require.ErrorAs(t, err, &inconsistent)
		assert.Equal(t, []string{"ns3.dns.test"}, inconsistent.Servers)
		require.ErrorIs(t, err, model.ErrInconsistent)
		require.ErrorIs(t, err, model.ErrUnavailable)
		require.NotErrorIs(t, err, model.ErrNotFound)
		assert.EqualValues(t, 1, env.count(t, "concord_dns_authoritative_inconsistent_total", "", ""))
	})

	t.Run("the minority is the one that differs, whichever it is", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){stale, nil, nil})
		_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		var inconsistent *model.InconsistentError
		require.ErrorAs(t, err, &inconsistent)
		assert.Equal(t, []string{"ns1.dns.test"}, inconsistent.Servers)
	})

	t.Run("a record present on one server and absent on another differs", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){nil, nil, func(f *fakeNS) { f.zone = map[string][]dns.RR{} }})
		_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.ErrorIs(t, err, model.ErrInconsistent)
	})

	t.Run("TTLs and record order do not count as a difference", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){nil, func(f *fakeNS) {
			f.zone["acme.test."] = []dns.RR{
				mustRR(t, `acme.test. 5 IN TXT "b"`), mustRR(t, `acme.test. 5 IN TXT "a"`),
			}
		}, func(f *fakeNS) {
			f.zone["acme.test."] = []dns.RR{
				mustRR(t, `acme.test. 900 IN TXT "a"`), mustRR(t, `acme.test. 900 IN TXT "b"`),
			}
		}})
		// ns1 serves the default record: it differs from the other two.
		_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		var inconsistent *model.InconsistentError
		require.ErrorAs(t, err, &inconsistent)
		assert.Equal(t, []string{"ns1.dns.test"}, inconsistent.Servers)
	})
}

func TestTruncationFallsBackToTCP(t *testing.T) {
	t.Parallel()
	env := newEnv(t, nil)
	servers := threeServers(t, env, [3]func(*fakeNS){
		func(f *fakeNS) { f.truncateUDP = true },
		func(f *fakeNS) { f.truncateUDP = true },
		func(f *fakeNS) { f.truncateUDP = true },
	})
	got, err := env.resolver.LookupTXT(t.Context(), "acme.test")
	require.NoError(t, err)
	assert.Equal(t, []string{"v=spf1 include:_spf.concord.example ~all"}, got)
	for _, s := range servers {
		assert.EqualValues(t, 1, s.udpHits.Load())
		assert.EqualValues(t, 1, s.tcpHits.Load())
	}
}

func TestTimeouts(t *testing.T) {
	t.Parallel()
	drop := func(f *fakeNS) { f.drop = true }

	t.Run("some servers time out: the others answer, recorded as partial", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){drop, nil, drop})
		got, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.NoError(t, err)
		assert.Equal(t, []string{"v=spf1 include:_spf.concord.example ~all"}, got)
		assert.EqualValues(t, 1, env.count(t, "concord_dns_authoritative_partial_total", "", ""))
		assert.EqualValues(t, 2, env.count(t, "concord_dns_authoritative_queries_total", "outcome", "timeout"))
	})

	t.Run("all servers time out: temporary error, never missing", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){drop, drop, drop})
		_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.ErrorIs(t, err, model.ErrUnavailable)
		require.NotErrorIs(t, err, model.ErrNotFound)
		assert.EqualValues(t, 1, env.count(t, "concord_dns_authoritative_all_failed_total", "", ""))
	})

	t.Run("the caller's deadline ends the lookup", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){drop, drop, drop})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := env.resolver.LookupTXT(ctx, "acme.test")
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestServerFailuresAreNotAnswers(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*fakeNS){
		"SERVFAIL":                     func(f *fakeNS) { f.rcode = dns.RcodeServerFailure },
		"REFUSED":                      func(f *fakeNS) { f.rcode = dns.RcodeRefused },
		"not authoritative (referral)": func(f *fakeNS) { f.notAuthority = true },
		"too many records":             func(f *fakeNS) { f.manyRecords = true },
	}
	for name, fault := range cases {
		t.Run(name+" on one server is partial", func(t *testing.T) {
			t.Parallel()
			env := newEnv(t, nil)
			threeServers(t, env, [3]func(*fakeNS){nil, fault, nil})
			got, err := env.resolver.LookupTXT(t.Context(), "acme.test")
			require.NoError(t, err)
			assert.Equal(t, []string{"v=spf1 include:_spf.concord.example ~all"}, got)
			assert.EqualValues(t, 1, env.count(t, "concord_dns_authoritative_partial_total", "", ""))
		})
		t.Run(name+" on every server is a temporary error", func(t *testing.T) {
			t.Parallel()
			env := newEnv(t, nil)
			threeServers(t, env, [3]func(*fakeNS){fault, fault, fault})
			_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
			require.ErrorIs(t, err, model.ErrUnavailable)
			require.NotErrorIs(t, err, model.ErrNotFound)
		})
	}
}

func TestSpoofedResponses(t *testing.T) {
	t.Parallel()
	t.Run("a wrong message ID is not an answer", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){
			func(f *fakeNS) { f.wrongID = true }, func(f *fakeNS) { f.wrongID = true }, func(f *fakeNS) { f.wrongID = true },
		})
		_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.ErrorIs(t, err, model.ErrUnavailable)
		require.NotErrorIs(t, err, model.ErrNotFound)
		assert.EqualValues(t, 3, env.count(t, "concord_dns_authoritative_queries_total", "outcome", "timeout")+
			env.count(t, "concord_dns_authoritative_queries_total", "outcome", "bad_response"))
	})
	t.Run("a mismatched question echo is not an answer", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){
			func(f *fakeNS) { f.wrongQuestion = true }, func(f *fakeNS) { f.wrongQuestion = true }, func(f *fakeNS) { f.wrongQuestion = true },
		})
		_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.ErrorIs(t, err, model.ErrUnavailable)
		require.NotErrorIs(t, err, model.ErrNotFound)
	})
	t.Run("a stray datagram before the real answer is skipped", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){
			func(f *fakeNS) { f.strayFirst = true }, nil, nil,
		})
		got, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.NoError(t, err)
		assert.Equal(t, []string{"v=spf1 include:_spf.concord.example ~all"}, got)
		assert.Zero(t, env.count(t, "concord_dns_authoritative_partial_total", "", ""), "the real answer arrived: not partial")
	})
}

func TestAbsentRecords(t *testing.T) {
	t.Parallel()
	t.Run("NXDOMAIN everywhere is not found", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){})
		_, err := env.resolver.LookupTXT(t.Context(), "nothing.acme.test")
		require.ErrorIs(t, err, model.ErrNotFound)
	})
	t.Run("NODATA everywhere is not found", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){})
		_, err := env.resolver.LookupMX(t.Context(), "acme.test")
		require.ErrorIs(t, err, model.ErrNotFound)
	})
	t.Run("NXDOMAIN on one server and NODATA on another agree: absent", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){nil, func(f *fakeNS) {
			f.zone["empty.acme.test."] = []dns.RR{mustRR(t, `empty.acme.test. 60 IN A 192.0.2.1`)}
		}, nil})
		_, err := env.resolver.LookupTXT(t.Context(), "empty.acme.test")
		require.ErrorIs(t, err, model.ErrNotFound)
	})
}

func TestCNAMEChains(t *testing.T) {
	t.Parallel()

	t.Run("a CNAME into another zone is followed through that zone's nameservers", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		customer := []*fakeNS{
			startNS(t, "ns1.customer.test", nil, `c1._domainkey.acme.test. 300 IN CNAME c1.acme-test._dk.concord.test.`),
			startNS(t, "ns2.customer.test", nil, `c1._domainkey.acme.test. 300 IN CNAME c1.acme-test._dk.concord.test.`),
		}
		platform := []*fakeNS{
			startNS(t, "ns1.platform.test", nil, `c1.acme-test._dk.concord.test. 300 IN TXT "v=DKIM1; k=rsa; p=KEY"`),
			startNS(t, "ns2.platform.test", nil, `c1.acme-test._dk.concord.test. 300 IN TXT "v=DKIM1; k=rsa; p=KEY"`),
		}
		env.recursive.addZone("acme.test.", customer...)
		env.recursive.addZone("_dk.concord.test.", platform...)

		got, err := env.resolver.LookupTXT(t.Context(), "c1._domainkey.acme.test")
		require.NoError(t, err)
		assert.Equal(t, []string{"v=DKIM1; k=rsa; p=KEY"}, got)
		for _, s := range platform {
			assert.Equal(t, 1, s.hits(), "the target's own zone is asked")
		}

		first, err := env.resolver.LookupCNAME(t.Context(), "c1._domainkey.acme.test")
		require.NoError(t, err)
		assert.Equal(t, "c1.acme-test._dk.concord.test", first, "LookupCNAME returns the first hop")
	})

	t.Run("a stale platform nameserver is detected after the CNAME", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		customer := startNS(t, "ns1.customer.test", nil, `c1._domainkey.acme.test. 300 IN CNAME c1.acme-test._dk.concord.test.`)
		fresh := startNS(t, "ns1.platform.test", nil, `c1.acme-test._dk.concord.test. 300 IN TXT "p=NEW"`)
		stale := startNS(t, "ns2.platform.test", nil, `c1.acme-test._dk.concord.test. 300 IN TXT "p=OLD"`)
		env.recursive.addZone("acme.test.", customer)
		env.recursive.addZone("_dk.concord.test.", fresh, stale)
		_, err := env.resolver.LookupTXT(t.Context(), "c1._domainkey.acme.test")
		var inconsistent *model.InconsistentError
		require.ErrorAs(t, err, &inconsistent)
		assert.Len(t, inconsistent.Servers, 1)
	})

	t.Run("a CNAME loop across servers stops", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		ns := startNS(t, "ns1.dns.test", func(f *fakeNS) { f.noChase = true },
			`a.acme.test. 300 IN CNAME b.acme.test.`, `b.acme.test. 300 IN CNAME a.acme.test.`)
		env.recursive.addZone("acme.test.", ns)
		_, err := env.resolver.LookupTXT(t.Context(), "a.acme.test")
		require.ErrorIs(t, err, errCNAMELoop)
		require.ErrorIs(t, err, model.ErrUnavailable)
		assert.EqualValues(t, 1, env.count(t, "concord_dns_authoritative_limit_total", "limit", "cname_loop"))
	})

	t.Run("a loop inside one answer stops", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		ns := startNS(t, "ns1.dns.test", nil, `a.acme.test. 300 IN CNAME b.acme.test.`, `b.acme.test. 300 IN CNAME a.acme.test.`)
		env.recursive.addZone("acme.test.", ns)
		_, err := env.resolver.LookupTXT(t.Context(), "a.acme.test")
		require.ErrorIs(t, err, errCNAMELoop)
	})

	t.Run("a chain over the bound stops", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, func(c *Config) { c.MaxCNAMEChain = 3 })
		lines := make([]string, 0, 11)
		for i := range 10 {
			lines = append(lines, fmt.Sprintf("h%d.acme.test. 300 IN CNAME h%d.acme.test.", i, i+1))
		}
		lines = append(lines, `h10.acme.test. 300 IN TXT "end"`)
		ns := startNS(t, "ns1.dns.test", func(f *fakeNS) { f.noChase = true }, lines...)
		env.recursive.addZone("acme.test.", ns)
		_, err := env.resolver.LookupTXT(t.Context(), "h0.acme.test")
		require.ErrorIs(t, err, errCNAMEChain)
		assert.EqualValues(t, 1, env.count(t, "concord_dns_authoritative_limit_total", "limit", "cname_chain"))
		assert.LessOrEqual(t, ns.hits(), 4)
	})

	t.Run("a chain within the bound resolves", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, func(c *Config) { c.MaxCNAMEChain = 3 })
		ns := startNS(t, "ns1.dns.test", func(f *fakeNS) { f.noChase = true },
			`h0.acme.test. 300 IN CNAME h1.acme.test.`, `h1.acme.test. 300 IN CNAME h2.acme.test.`, `h2.acme.test. 300 IN TXT "end"`)
		env.recursive.addZone("acme.test.", ns)
		got, err := env.resolver.LookupTXT(t.Context(), "h0.acme.test")
		require.NoError(t, err)
		assert.Equal(t, []string{"end"}, got)
	})

	t.Run("a dangling CNAME is not found", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		ns := startNS(t, "ns1.dns.test", nil, `a.acme.test. 300 IN CNAME gone.acme.test.`)
		env.recursive.addZone("acme.test.", ns)
		_, err := env.resolver.LookupTXT(t.Context(), "a.acme.test")
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("a name without a CNAME has none", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){})
		_, err := env.resolver.LookupCNAME(t.Context(), "acme.test")
		require.ErrorIs(t, err, model.ErrNotFound)
	})
}

func TestRefusedNameserverAddresses(t *testing.T) {
	t.Parallel()
	for _, address := range []string{"10.0.0.53", "127.0.0.1", "169.254.169.254", "192.168.1.1", "100.64.0.1", "::1", "fd00::1", "fe80::1"} {
		t.Run(address, func(t *testing.T) {
			t.Parallel()
			env := newEnv(t, func(c *Config) { c.Policy = netguard.Policy{} })
			ns := startNS(t, "ns1.dns.test", nil, txtAt)
			env.recursive.addZone("acme.test.", ns)
			env.recursive.ips["ns1.dns.test"] = []netip.Addr{netip.MustParseAddr(address)}
			_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
			require.ErrorIs(t, err, errNoNameserver)
			require.ErrorIs(t, err, model.ErrUnavailable)
			assert.Zero(t, ns.hits(), "no query reaches a refused address")
			assert.EqualValues(t, 1, env.count(t, "concord_dns_authoritative_queries_total", "outcome", "blocked"))
		})
	}

	t.Run("an allowed address of the same host is used", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		ns := startNS(t, "ns1.dns.test", nil, txtAt)
		env.recursive.addZone("acme.test.", ns)
		env.recursive.ips["ns1.dns.test"] = []netip.Addr{netip.MustParseAddr("169.254.169.254"), netip.MustParseAddr("127.0.0.1")}
		got, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.NoError(t, err)
		assert.Len(t, got, 1)
	})

	t.Run("a refused server does not stop the others", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		servers := threeServers(t, env, [3]func(*fakeNS){})
		env.recursive.ips["ns2.dns.test"] = []netip.Addr{netip.MustParseAddr("169.254.169.254")}
		got, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.NoError(t, err)
		assert.Len(t, got, 1)
		assert.Zero(t, servers[1].hits())
		assert.EqualValues(t, 1, env.count(t, "concord_dns_authoritative_partial_total", "", ""))
	})
}

func TestBounds(t *testing.T) {
	t.Parallel()

	t.Run("the query budget is spent across the whole lookup", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, func(c *Config) { c.MaxQueries = 4 })
		servers := threeServers(t, env, [3]func(*fakeNS){})
		// 1 NS lookup + 3 address lookups use the whole budget of 4.
		_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.ErrorIs(t, err, errBudget)
		require.ErrorIs(t, err, model.ErrUnavailable)
		for _, s := range servers {
			assert.Zero(t, s.hits())
		}
		assert.EqualValues(t, 1, env.count(t, "concord_dns_authoritative_limit_total", "limit", "query_budget"))
	})

	t.Run("a budget that runs out during the queries leaves a partial answer", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, func(c *Config) { c.MaxQueries = 5 })
		threeServers(t, env, [3]func(*fakeNS){})
		got, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.NoError(t, err)
		assert.Len(t, got, 1)
		assert.EqualValues(t, 1, env.count(t, "concord_dns_authoritative_partial_total", "", ""))
	})

	t.Run("no more nameservers than the bound are asked", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, func(c *Config) { c.MaxNameservers = 2 })
		servers := make([]*fakeNS, 0, 5)
		for i := range 5 {
			servers = append(servers, startNS(t, fmt.Sprintf("ns%d.dns.test", i+1), nil, txtAt))
		}
		env.recursive.addZone("acme.test.", servers...)
		_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.NoError(t, err)
		asked := 0
		for _, s := range servers {
			asked += s.hits()
		}
		assert.Equal(t, 2, asked)
		assert.Equal(t, 1, servers[0].hits()+servers[1].hits()-1, "the first hosts in name order")
		assert.EqualValues(t, 1, env.count(t, "concord_dns_authoritative_limit_total", "limit", "nameservers"))
	})
}

func TestZoneCut(t *testing.T) {
	t.Parallel()

	t.Run("the nearest ancestor with NS records is the zone", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		parent := startNS(t, "ns1.parent.test", nil, `sub.acme.test. 300 IN TXT "wrong zone"`)
		child := startNS(t, "ns1.child.test", nil, `sub.acme.test. 300 IN TXT "right zone"`)
		env.recursive.addZone("acme.test.", parent)
		env.recursive.addZone("sub.acme.test.", child)
		got, err := env.resolver.LookupTXT(t.Context(), "sub.acme.test")
		require.NoError(t, err)
		assert.Equal(t, []string{"right zone"}, got)
		assert.Zero(t, parent.hits())
	})

	t.Run("no zone at all is not found", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("a recursive resolver failure is temporary", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		env.recursive.errs["ns:acme.test."] = model.ErrUnavailable
		_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.ErrorIs(t, err, model.ErrUnavailable)
		require.NotErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("a nameserver host that does not resolve is a failed server", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){})
		env.recursive.errs["ip:ns3.dns.test"] = model.ErrNotFound
		got, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.NoError(t, err)
		assert.Len(t, got, 1)
		assert.EqualValues(t, 1, env.count(t, "concord_dns_authoritative_partial_total", "", ""))
	})

	t.Run("no nameserver host resolves: temporary", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		threeServers(t, env, [3]func(*fakeNS){})
		for _, host := range []string{"ns1.dns.test", "ns2.dns.test", "ns3.dns.test"} {
			env.recursive.errs["ip:"+host] = model.ErrNotFound
		}
		_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
		require.ErrorIs(t, err, model.ErrUnavailable)
		require.NotErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("the nameservers of a zone are resolved once for several hops", func(t *testing.T) {
		t.Parallel()
		env := newEnv(t, nil)
		ns := startNS(t, "ns1.dns.test", func(f *fakeNS) { f.noChase = true },
			`a.acme.test. 300 IN CNAME b.acme.test.`, `b.acme.test. 300 IN TXT "end"`)
		env.recursive.addZone("acme.test.", ns)
		_, err := env.resolver.LookupTXT(t.Context(), "a.acme.test")
		require.NoError(t, err)
		assert.EqualValues(t, 4, env.recursive.nsCalls.Load(), "each name walks up to acme.test")
		assert.EqualValues(t, 1, env.recursive.ipCalls.Load(), "the zone's nameservers are resolved once")
	})
}

func TestRecordTypes(t *testing.T) {
	t.Parallel()
	env := newEnv(t, nil)
	threeServers(t, env, [3]func(*fakeNS){}, txtAt,
		`acme.test. 300 IN MX 20 MX2.concord.example.`, `acme.test. 300 IN MX 10 mx1.concord.example.`,
		`_imaps._tcp.acme.test. 300 IN SRV 10 1 993 imap.concord.example.`,
		`_imap._tcp.acme.test. 300 IN SRV 0 0 0 .`,
		`bounce.acme.test. 300 IN CNAME bounces.concord.example.`,
		`long.acme.test. 300 IN TXT "part one, " "part two"`)

	mx, err := env.resolver.LookupMX(t.Context(), "acme.test")
	require.NoError(t, err)
	assert.Equal(t, []model.MX{{Host: "mx1.concord.example", Preference: 10}, {Host: "mx2.concord.example", Preference: 20}}, mx)

	srv, err := env.resolver.LookupSRV(t.Context(), "_imaps._tcp.acme.test")
	require.NoError(t, err)
	assert.Equal(t, []model.SRV{{Target: "imap.concord.example", Priority: 10, Weight: 1, Port: 993}}, srv)
	null, err := env.resolver.LookupSRV(t.Context(), "_imap._tcp.acme.test.")
	require.NoError(t, err)
	assert.Equal(t, []model.SRV{{Target: ".", Priority: 0, Weight: 0, Port: 0}}, null)

	cname, err := env.resolver.LookupCNAME(t.Context(), "bounce.acme.test")
	require.NoError(t, err)
	assert.Equal(t, "bounces.concord.example", cname)

	txt, err := env.resolver.LookupTXT(t.Context(), "long.acme.test")
	require.NoError(t, err)
	assert.Equal(t, []string{"part one, part two"}, txt, "the strings of one record are joined")
}

func TestHostAndNameserverLookupsPassThrough(t *testing.T) {
	t.Parallel()
	env := newEnv(t, nil)
	ns := startNS(t, "ns1.dns.test", nil, txtAt)
	env.recursive.addZone("acme.test.", ns)
	ips, err := env.resolver.LookupIP(t.Context(), "ns1.dns.test")
	require.NoError(t, err)
	assert.Equal(t, []netip.Addr{netip.MustParseAddr("127.0.0.1")}, ips)
	hosts, err := env.resolver.LookupNS(t.Context(), "acme.test.")
	require.NoError(t, err)
	assert.Equal(t, []string{"ns1.dns.test."}, hosts)
}

func TestInvalidNames(t *testing.T) {
	t.Parallel()
	env := newEnv(t, nil)
	label := strings.Repeat("a", 64)
	for name, input := range map[string]string{
		"empty":          "",
		"only a dot":     ".",
		"space":          "acme .test",
		"empty label":    "a..test",
		"label too long": label + ".test",
		"null byte":      "a\x00.test",
		"backslash":      `a\.test`,
		"non-ASCII":      "b\u00fccher.test",
		"invalid UTF-8":  "a\xd1.test",
		"too long":       strings.Repeat("a.", 130) + "test",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := env.resolver.LookupTXT(t.Context(), input)
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
	assert.Zero(t, env.recursive.nsCalls.Load(), "an invalid name reaches no resolver")
}

func TestNewRequiresARecursiveResolver(t *testing.T) {
	t.Parallel()
	_, err := New(Config{})
	require.Error(t, err)
}

func TestDefaults(t *testing.T) {
	t.Parallel()
	r, err := New(Config{Recursive: newFakeRecursive()})
	require.NoError(t, err)
	assert.Equal(t, DefaultQueryTimeout, r.limits.queryTimeout)
	assert.Equal(t, DefaultLookupTimeout, r.limits.lookupTimeout)
	assert.Equal(t, DefaultMaxQueries, r.limits.maxQueries)
	assert.Equal(t, DefaultMaxCNAMEChain, r.limits.maxCNAMEChain)
	assert.Equal(t, DefaultMaxNameservers, r.limits.maxNameservers)
	assert.Equal(t, "192.0.2.1:53", r.endpoint("ns", netip.MustParseAddr("192.0.2.1")))
	assert.Equal(t, "[2001:db8::1]:53", r.endpoint("ns", netip.MustParseAddr("2001:db8::1")))
}

func mustRR(t *testing.T, line string) dns.RR {
	t.Helper()
	rr, err := dns.NewRR(line)
	require.NoError(t, err)
	return rr
}
