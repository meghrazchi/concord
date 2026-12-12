package authoritative

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func askForTXT(name string) *dns.Msg {
	msg, _ := newQuery(name, dns.TypeTXT)
	return msg
}

func replyTo(query *dns.Msg, edit func(*dns.Msg)) *dns.Msg {
	resp := new(dns.Msg)
	resp.SetReply(query)
	resp.Authoritative = true
	if edit != nil {
		edit(resp)
	}
	return resp
}

func TestValidateResponse(t *testing.T) {
	t.Parallel()
	query := askForTXT("acme.test.")
	cases := map[string]struct {
		edit func(*dns.Msg)
		want error
	}{
		"matching response":        {nil, nil},
		"question case is ignored": {func(m *dns.Msg) { m.Question[0].Name = "ACME.test." }, nil},
		"different ID":             {func(m *dns.Msg) { m.Id++ }, errStray},
		"not a response":           {func(m *dns.Msg) { m.Response = false }, errStray},
		"not a query opcode":       {func(m *dns.Msg) { m.Opcode = dns.OpcodeNotify }, errStray},
		"no question":              {func(m *dns.Msg) { m.Question = nil }, errStray},
		"two questions":            {func(m *dns.Msg) { m.Question = append(m.Question, m.Question[0]) }, errStray},
		"different name":           {func(m *dns.Msg) { m.Question[0].Name = "evil.test." }, errStray},
		"different type":           {func(m *dns.Msg) { m.Question[0].Qtype = dns.TypeA }, errStray},
		"different class":          {func(m *dns.Msg) { m.Question[0].Qclass = dns.ClassCHAOS }, errStray},
		"too many answers": {func(m *dns.Msg) {
			for range maxRecordsPerSection + 1 {
				m.Answer = append(m.Answer, mustRR(t, `acme.test. 1 IN A 192.0.2.1`))
			}
		}, errBadResponse},
		"too many authority records": {func(m *dns.Msg) {
			for range maxRecordsPerSection + 1 {
				m.Ns = append(m.Ns, mustRR(t, `acme.test. 1 IN A 192.0.2.1`))
			}
		}, errBadResponse},
		"too many additional records": {func(m *dns.Msg) {
			for range maxRecordsPerSection + 1 {
				m.Extra = append(m.Extra, mustRR(t, `acme.test. 1 IN A 192.0.2.1`))
			}
		}, errBadResponse},
		"too large": {func(m *dns.Msg) {
			for range maxRecordsPerSection {
				m.Answer = append(m.Answer, &dns.TXT{Hdr: dns.RR_Header{Name: "acme.test.", Rrtype: dns.TypeTXT, Class: dns.ClassINET}, Txt: []string{string(make([]byte, 255))}})
			}
		}, errBadResponse},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := validateResponse(query, replyTo(query, tc.edit))
			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestParseAnswerRcodes(t *testing.T) {
	t.Parallel()
	query := askForTXT("acme.test.")
	for rcode, name := range map[int]string{dns.RcodeServerFailure: "SERVFAIL", dns.RcodeRefused: "REFUSED", dns.RcodeFormatError: "FORMERR", dns.RcodeNotImplemented: "NOTIMP"} {
		_, err := parseAnswer(replyTo(query, func(m *dns.Msg) { m.Rcode = rcode }), "acme.test.", dns.TypeTXT)
		require.ErrorIs(t, err, errServerRcode, name)
	}
	_, err := parseAnswer(replyTo(query, func(m *dns.Msg) { m.Authoritative = false }), "acme.test.", dns.TypeTXT)
	require.ErrorIs(t, err, errNotAuthority)
	ans, err := parseAnswer(replyTo(query, func(m *dns.Msg) { m.Rcode = dns.RcodeNameError }), "acme.test.", dns.TypeTXT)
	require.NoError(t, err)
	assert.True(t, ans.absent)
}

func TestParseAnswerChains(t *testing.T) {
	t.Parallel()
	query := askForTXT("a.acme.test.")
	ans, err := parseAnswer(replyTo(query, func(m *dns.Msg) {
		m.Answer = []dns.RR{mustRR(t, `a.acme.test. 60 IN CNAME b.acme.test.`), mustRR(t, `b.acme.test. 60 IN CNAME c.other.test.`)}
	}), "a.acme.test.", dns.TypeTXT)
	require.NoError(t, err)
	assert.Equal(t, "c.other.test.", ans.continueAt, "the chain leaves the zone")
	assert.Empty(t, ans.records)

	ans, err = parseAnswer(replyTo(query, func(m *dns.Msg) {
		m.Answer = []dns.RR{mustRR(t, `a.acme.test. 60 IN CNAME b.acme.test.`), mustRR(t, `b.acme.test. 60 IN TXT "x"`), mustRR(t, `unrelated.test. 60 IN TXT "y"`)}
	}), "a.acme.test.", dns.TypeTXT)
	require.NoError(t, err)
	require.Len(t, ans.records, 1, "only the records at the end of the chain count")
	assert.Equal(t, "x", ans.records[0].(*dns.TXT).Txt[0])
}

func TestRecordData(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "192.0.2.1", recordData(mustRR(t, `acme.test. 60 IN A 192.0.2.1`)))
	assert.Equal(t, "10 mx.example.", recordData(mustRR(t, `acme.test. 60 IN MX 10 MX.example.`)))
	assert.Equal(t, "1 2 3 host.example.", recordData(mustRR(t, `acme.test. 60 IN SRV 1 2 3 HOST.example.`)))
}

func TestOutcomeOf(t *testing.T) {
	t.Parallel()
	assert.Equal(t, outcomeAnswered, outcomeOf(nil))
	assert.Equal(t, outcomeBudget, outcomeOf(errBudget))
	assert.Equal(t, outcomeTimeout, outcomeOf(context.DeadlineExceeded))
	assert.Equal(t, outcomeTimeout, outcomeOf(&net.OpError{Err: timeoutError{}}))
	assert.Equal(t, outcomeBadResponse, outcomeOf(errStray))
	assert.Equal(t, outcomeBadResponse, outcomeOf(errBadResponse))
	assert.Equal(t, outcomeNetworkError, outcomeOf(errors.New("connection refused")))
	assert.Equal(t, outcomeNetworkError, outcomeOf(errServerRcode))
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestInconsistentErrorServersAreTheMinority(t *testing.T) {
	t.Parallel()
	same := &answer{signature: "a"}
	other := &answer{signature: "b"}
	third := &answer{signature: "c"}
	results := []serverResult{{host: "ns1", ans: same}, {host: "ns2", ans: other}, {host: "ns3", ans: other}, {host: "ns4", ans: third}, {host: "ns5", err: errBadResponse}}
	_, _, err := consensus(results)
	var inconsistent *model.InconsistentError
	require.ErrorAs(t, err, &inconsistent)
	assert.Equal(t, []string{"ns1", "ns4"}, inconsistent.Servers)
	assert.Contains(t, err.Error(), "2")
}

func TestUnreadableResponseIsAFailedServer(t *testing.T) {
	t.Parallel()
	// A server that answers with bytes that are not a DNS message.
	env := newEnv(t, nil)
	packetConn, listener := listenUDPAndTCP(t)
	t.Cleanup(func() { _ = packetConn.Close(); _ = listener.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			_, addr, err := packetConn.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = packetConn.WriteTo([]byte("not dns"), addr)
		}
	}()
	env.recursive.mu.Lock()
	env.recursive.ns["acme.test."] = []string{"ns1.dns.test."}
	env.recursive.ips["ns1.dns.test"] = nil
	env.recursive.mu.Unlock()
	env.recursive.addZone("acme.test.", &fakeNS{host: "ns1.dns.test", port: packetConn.LocalAddr().(*net.UDPAddr).Port})
	env.recursive.mu.Lock()
	env.recursive.ns["acme.test."] = []string{"ns1.dns.test."}
	env.recursive.mu.Unlock()
	_, err := env.resolver.LookupTXT(t.Context(), "acme.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.NotErrorIs(t, err, model.ErrNotFound)
}

func FuzzParseAnswer(f *testing.F) {
	query := askForTXT("acme.test.")
	for _, edit := range []func(*dns.Msg){nil, func(m *dns.Msg) { m.Rcode = dns.RcodeNameError }} {
		if packed, err := replyTo(query, edit).Pack(); err == nil {
			f.Add(packed)
		}
	}
	f.Fuzz(func(t *testing.T, wire []byte) {
		var msg dns.Msg
		if msg.Unpack(wire) != nil {
			return
		}
		// Whatever a nameserver sends must never panic the validation or
		// the parsing, and a parsed answer always has a signature.
		if validateResponse(query, &msg) != nil {
			return
		}
		if ans, err := parseAnswer(&msg, "acme.test.", dns.TypeTXT); err == nil {
			assert.NotEmpty(t, ans.signature)
		}
	})
}

func FuzzQueryName(f *testing.F) {
	for _, seed := range []string{"acme.test", "ACME.test.", "a..b", " x ", "\x00", "xn--bcher-kva.example"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, name string) {
		canonical, err := queryName(name)
		if err != nil {
			return
		}
		// Idempotent: the canonical form is itself a valid, unchanged name.
		again, err := queryName(canonical)
		require.NoError(t, err)
		assert.Equal(t, canonical, again)
		assert.LessOrEqual(t, len(canonical), maxNameLength+1)
	})
}

func TestEveryLookupReportsFailuresAndTiesAreOrdered(t *testing.T) {
	t.Parallel()
	env := newEnv(t, nil) // no zone at all: every lookup is not found
	ctx := t.Context()
	_, err := env.resolver.LookupMX(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.resolver.LookupSRV(ctx, "_imaps._tcp.acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.resolver.LookupCNAME(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)

	env.recursive.errs["ip:ns1.dns.test"] = model.ErrUnavailable
	env.recursive.errs["ns:acme.test."] = model.ErrUnavailable
	_, err = env.resolver.LookupIP(ctx, "ns1.dns.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = env.resolver.LookupNS(ctx, "acme.test.")
	require.ErrorIs(t, err, model.ErrUnavailable)

	ordered := newEnv(t, nil)
	ns := startNS(t, "ns1.dns.test", nil,
		`acme.test. 60 IN MX 10 b.concord.example.`, `acme.test. 60 IN MX 10 a.concord.example.`,
		`_s._tcp.acme.test. 60 IN SRV 5 1 25 z.concord.example.`, `_s._tcp.acme.test. 60 IN SRV 5 1 25 y.concord.example.`)
	ordered.recursive.addZone("acme.test.", ns)
	mx, err := ordered.resolver.LookupMX(ctx, "acme.test")
	require.NoError(t, err)
	assert.Equal(t, []string{"a.concord.example", "b.concord.example"}, []string{mx[0].Host, mx[1].Host})
	srv, err := ordered.resolver.LookupSRV(ctx, "_s._tcp.acme.test")
	require.NoError(t, err)
	assert.Equal(t, []string{"y.concord.example", "z.concord.example"}, []string{srv[0].Target, srv[1].Target})
}

func TestRecordsOfAnotherTypeAreNotValues(t *testing.T) {
	t.Parallel()
	// A response whose answer holds only unrelated types yields no values.
	query := askForTXT("acme.test.")
	ans, err := parseAnswer(replyTo(query, func(m *dns.Msg) {
		m.Answer = []dns.RR{mustRR(t, `acme.test. 60 IN A 192.0.2.1`)}
	}), "acme.test.", dns.TypeTXT)
	require.NoError(t, err)
	assert.True(t, ans.absent)
}
