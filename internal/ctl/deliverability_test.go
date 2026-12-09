package ctl_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/ctl"
)

// fakeDNS answers from maps; a missing name is NXDOMAIN.
type fakeDNS struct {
	txt  map[string][]string
	host map[string][]string
	ptr  map[string][]string
	mx   map[string][]*net.MX
	fail map[string]error
}

func newFakeDNS() *fakeDNS {
	return &fakeDNS{
		txt: map[string][]string{}, host: map[string][]string{}, ptr: map[string][]string{},
		mx: map[string][]*net.MX{}, fail: map[string]error{},
	}
}

func nx(name string) error { return &net.DNSError{Err: "no such host", Name: name, IsNotFound: true} }

func lookup[T any](f *fakeDNS, m map[string]T, name string) (T, error) {
	var zero T
	if err := f.fail[name]; err != nil {
		return zero, err
	}
	v, ok := m[name]
	if !ok {
		return zero, nx(name)
	}
	return v, nil
}

func (f *fakeDNS) LookupHost(_ context.Context, h string) ([]string, error) {
	return lookup(f, f.host, h)
}

func (f *fakeDNS) LookupTXT(_ context.Context, n string) ([]string, error) {
	return lookup(f, f.txt, n)
}

func (f *fakeDNS) LookupAddr(_ context.Context, a string) ([]string, error) {
	return lookup(f, f.ptr, a)
}

func (f *fakeDNS) LookupMX(_ context.Context, n string) ([]*net.MX, error) {
	return lookup(f, f.mx, n)
}

type deliv struct {
	t    *testing.T
	deps *ctl.DeliverabilityDeps
	env  map[string]string
	hc   *http.Client
}

func (d deliv) run(args ...string) (code int, stdout, stderr string) {
	d.t.Helper()
	var out, errOut bytes.Buffer
	code = ctl.RunIO(d.t.Context(), append([]string{"deliverability"}, args...), ctl.IO{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut,
		LookupEnv: func(k string) (string, bool) {
			v, ok := d.env[k]
			return v, ok
		},
		HTTPClient: d.hc, Deliverability: d.deps,
	})
	return code, out.String(), errOut.String()
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

const inventoryJSON = `{"ips": [
 {"ip": "192.0.2.10", "pool": "tx", "hostname": "tx1.mail.example.net", "status": "active"},
 {"ip": "2001:db8::25", "pool": "mkt", "hostname": "mkt1.mail.example.net."},
 {"ip": "192.0.2.99", "pool": "tx", "hostname": "old.mail.example.net", "status": "retired"}
]}`

func TestDeliverabilityUsage(t *testing.T) {
	t.Parallel()
	harness := deliv{t: t, deps: &ctl.DeliverabilityDeps{Resolver: newFakeDNS()}}
	cases := []struct {
		args     []string
		code     int
		inStdout string
		inStderr string
	}{
		{nil, ctl.ExitUsage, "", "Checks:"},
		{[]string{"help"}, ctl.ExitOK, "Checks:", ""},
		{[]string{"nope"}, ctl.ExitUsage, "", `unknown check "nope"`},
		{[]string{"dnsbl"}, ctl.ExitUsage, "", "--inventory is required"},
		{[]string{"dnsbl", "-h"}, ctl.ExitOK, "", "-inventory"},
		{[]string{"dnsbl", "-bogus"}, ctl.ExitUsage, "", "not defined"},
		{[]string{"dnsbl", "--inventory", "x", "extra"}, ctl.ExitUsage, "", `unexpected argument "extra"`},
		{[]string{"dnsbl", "--inventory", "/nonexistent/inv.json"}, ctl.ExitUsage, "", "inventory:"},
		{[]string{"dnsbl", "--inventory", "x", "--zones", "nodots"}, ctl.ExitUsage, "", "is not a zone name"},
		{[]string{"fcrdns"}, ctl.ExitUsage, "", "--inventory is required"},
		{[]string{"fcrdns", "--inventory", "/nonexistent/inv.json"}, ctl.ExitUsage, "", "inventory:"},
		{[]string{"fcrdns", "-h"}, ctl.ExitOK, "", "-inventory"},
		{[]string{"audit-dns"}, ctl.ExitUsage, "", "--zone must be"},
		{[]string{"audit-dns", "-h"}, ctl.ExitOK, "", "-dkim-selector"},
		{[]string{"tls-expiry"}, ctl.ExitUsage, "", "give --zone or at least one --host"},
		{[]string{"tls-expiry", "--host", "nohostport"}, ctl.ExitUsage, "", "is not host:port"},
		{[]string{"tls-expiry", "--zone", "a.example", "--min-days", "-1"}, ctl.ExitUsage, "", "--min-days"},
		{[]string{"seed-test"}, ctl.ExitError, "", "not implemented yet"},
		{[]string{"seed-test", "--pools", "tx", "--timeout", "1m"}, ctl.ExitError, "", "failing closed"},
		{[]string{"seed-test", "-h"}, ctl.ExitOK, "", "NOT IMPLEMENTED YET"},
		{[]string{"import-report"}, ctl.ExitUsage, "", "give --recipient and one report file"},
		{[]string{"import-report", "-h"}, ctl.ExitOK, "", "CONCORD_REPORTS_TOKEN"},
		{[]string{"import-report", "--recipient", "a@b", "f1", "f2"}, ctl.ExitUsage, "", `unexpected argument "f2"`},
	}
	for _, tc := range cases {
		code, out, errOut := harness.run(tc.args...)
		assert.Equal(t, tc.code, code, tc.args)
		assert.Contains(t, out, tc.inStdout, tc.args)
		assert.Contains(t, errOut, tc.inStderr, tc.args)
	}
}

func TestInventoryParsing(t *testing.T) {
	t.Parallel()
	harness := deliv{t: t, deps: &ctl.DeliverabilityDeps{Resolver: newFakeDNS()}}
	bad := []string{
		`{"ips": [], "extra": 1}`,
		`{"ips": [{"ip": "nope", "pool": "tx", "hostname": "a.example"}]}`,
		`{"ips": [{"ip": "192.0.2.1", "pool": "", "hostname": "a.example"}]}`,
		`{"ips": [{"ip": "192.0.2.1", "pool": "tx", "hostname": "nodot"}]}`,
		`{"ips": [{"ip": "192.0.2.1", "pool": "tx", "hostname": "a.example", "status": "weird"}]}`,
		`{"ips": [{"ip": "192.0.2.1", "pool": "tx", "hostname": "a.example", "status": "retired"}]}`,
		`not json`,
	}
	for _, inv := range bad {
		code, _, errOut := harness.run("fcrdns", "--inventory", writeFile(t, "inv.json", inv))
		assert.Equal(t, ctl.ExitUsage, code, inv)
		assert.Contains(t, errOut, "inventory", inv)
	}
}

// TestRealInventoryParses keeps the reader in step with the inventory the
// Mail Core syncs (reputation.Inventory).
func TestRealInventoryParses(t *testing.T) {
	t.Parallel()
	dns := newFakeDNS()
	d := deliv{t: t, deps: &ctl.DeliverabilityDeps{Resolver: dns}}
	code, out, errOut := d.run("dnsbl", "--inventory", "../../deploy/kumomta/egress-inventory.json")
	assert.Equal(t, ctl.ExitOK, code, errOut)
	assert.Contains(t, out, "all checks passed")
	assert.Contains(t, out, "192.0.2.10 (probation1.mail.concord.example, pool probation) is on none of 3 lists")
}

func TestDNSBL(t *testing.T) {
	t.Parallel()
	const key = "testdqskey"
	inv := writeFile(t, "inv.json", inventoryJSON)

	dns := newFakeDNS()
	harness := deliv{t: t, deps: &ctl.DeliverabilityDeps{Resolver: dns}, env: map[string]string{"SPAMHAUS_DQS_KEY": key}}
	code, out, _ := harness.run("dnsbl", "--inventory", inv)
	assert.Equal(t, ctl.ExitOK, code, out)
	assert.Contains(t, out, "192.0.2.10 (tx1.mail.example.net, pool tx) is on none of 3 lists")
	assert.Contains(t, out, "2001:db8::25 (mkt1.mail.example.net, pool mkt)")
	assert.NotContains(t, out, "192.0.2.99", "retired IPs are skipped")

	dns.host["10.2.0.192."+key+".zen.dq.spamhaus.net"] = []string{"127.0.0.3"}
	dns.host["10.2.0.192.bl.spamcop.net"] = []string{"127.255.255.254"}
	code, out, errOut := harness.run("dnsbl", "--inventory", inv)
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, out, "192.0.2.10 (tx1.mail.example.net, pool tx) on zen.dq.spamhaus.net: LISTED, listed with code 127.0.0.3")
	assert.Contains(t, out, "on bl.spamcop.net: could not check")
	assert.Contains(t, out, "docs/runbooks/ip-blocklisted.md")
	assert.Contains(t, out, "2 problem(s) found")
	assert.NotContains(t, out+errOut, key)

	// Zones from the environment, then the flag.
	harness.env["CONCORD_DNSBL_ZONES"] = "barracuda"
	code, out, _ = harness.run("dnsbl", "--inventory", inv)
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "is on none of 1 lists")
	code, out, _ = harness.run("dnsbl", "--inventory", inv, "--zones", "spamhaus")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, out, "LISTED")
}

func TestFCrDNS(t *testing.T) {
	t.Parallel()
	inv := writeFile(t, "inv.json", inventoryJSON)
	dns := newFakeDNS()
	d := deliv{t: t, deps: &ctl.DeliverabilityDeps{Resolver: dns}}
	dns.ptr["192.0.2.10"] = []string{"TX1.mail.example.net."}
	dns.host["tx1.mail.example.net"] = []string{"192.0.2.10"}
	dns.ptr["2001:db8::25"] = []string{"mkt1.mail.example.net."}
	dns.host["mkt1.mail.example.net"] = []string{"2001:db8::25"}
	code, out, _ := d.run("fcrdns", "--inventory", inv)
	assert.Equal(t, ctl.ExitOK, code, out)
	assert.Contains(t, out, "192.0.2.10 <-> tx1.mail.example.net")

	cases := []struct {
		name  string
		setup func(*fakeDNS)
		want  string
	}{
		{"no ptr", func(f *fakeDNS) { delete(f.ptr, "192.0.2.10") }, "192.0.2.10: no PTR record (NXDOMAIN)"},
		{"ptr timeout", func(f *fakeDNS) { f.fail["192.0.2.10"] = &net.DNSError{IsTimeout: true} }, "no PTR record (timeout)"},
		{"wrong ptr", func(f *fakeDNS) { f.ptr["192.0.2.10"] = []string{"other.example."} }, "PTR is other.example, not tx1.mail.example.net"},
		{"no forward", func(f *fakeDNS) { delete(f.host, "tx1.mail.example.net") }, "tx1.mail.example.net does not resolve"},
		{"forward mismatch", func(f *fakeDNS) { f.host["tx1.mail.example.net"] = []string{"198.51.100.1", "bad"} }, "resolves to 198.51.100.1, bad, not back"},
		{"dns error", func(f *fakeDNS) { f.fail["tx1.mail.example.net"] = errors.New("x") }, "does not resolve (DNS error)"},
	}
	for _, tc := range cases {
		f := newFakeDNS()
		f.ptr["192.0.2.10"] = []string{"tx1.mail.example.net."}
		f.host["tx1.mail.example.net"] = []string{"192.0.2.10"}
		f.ptr["2001:db8::25"] = []string{"mkt1.mail.example.net."}
		f.host["mkt1.mail.example.net"] = []string{"2001:db8::25"}
		tc.setup(f)
		dd := deliv{t: t, deps: &ctl.DeliverabilityDeps{Resolver: f}}
		code, out, _ := dd.run("fcrdns", "--inventory", inv)
		assert.Equal(t, ctl.ExitError, code, tc.name)
		assert.Contains(t, out, tc.want, tc.name)
		assert.Contains(t, out, "1 problem(s) found", tc.name)
	}
}

// policyTransport serves the MTA-STS policy.
type policyTransport struct {
	status int
	ctype  string
	body   string
	err    error
}

func (p policyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if p.err != nil {
		return nil, p.err
	}
	if r.URL.String() != "https://mta-sts.concord.example/.well-known/mta-sts.txt" {
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	}
	h := http.Header{}
	h.Set("Content-Type", p.ctype)
	return &http.Response{StatusCode: p.status, Body: io.NopCloser(strings.NewReader(p.body)), Header: h, Request: r}, nil
}

const goodPolicy = "version: STSv1\r\nmode: enforce\r\nmx: mx1.concord.example\r\nmx: mx2.concord.example\r\nmax_age: 604800\r\n"

func goodZone() *fakeDNS {
	f := newFakeDNS()
	f.txt["concord.example"] = []string{"v=spf1 include:spf.concord.example -all", "google-site-verification=x"}
	f.txt["spf.concord.example"] = []string{"v=spf1 ip4:192.0.2.0/24 -all"}
	f.txt["_dmarc.concord.example"] = []string{"v=DMARC1; p=reject; rua=mailto:dmarc@concord.example; adkim=s; aspf=s"}
	f.txt["s1._domainkey.concord.example"] = []string{"v=DKIM1; k=ed25519; p=abc"}
	f.txt["concord-audit.example._report._dmarc.dmarc.concord.example"] = []string{"v=DMARC1"}
	f.txt["_mta-sts.concord.example"] = []string{"v=STSv1; id=20261208"}
	f.txt["_smtp._tls.concord.example"] = []string{"v=TLSRPTv1; rua=mailto:tlsrpt@concord.example"}
	f.mx["dmarc.concord.example"] = []*net.MX{{Host: "mx1.concord.example.", Pref: 10}}
	f.mx["concord.example"] = []*net.MX{{Host: "mx1.concord.example.", Pref: 10}}
	return f
}

func TestAuditDNS(t *testing.T) {
	t.Parallel()
	good := policyTransport{status: 200, ctype: "text/plain; charset=utf-8", body: goodPolicy}
	run := func(f *fakeDNS, tr http.RoundTripper, args ...string) (int, string) {
		d := deliv{t: t, deps: &ctl.DeliverabilityDeps{Resolver: f, HTTPClient: &http.Client{Transport: tr}}}
		code, out, _ := d.run(append([]string{"audit-dns", "--zone", "Concord.Example."}, args...)...)
		return code, out
	}
	code, out := run(goodZone(), good, "--dkim-selector", "s1")
	assert.Equal(t, ctl.ExitOK, code, out)
	for _, want := range []string{
		"ok    SPF at concord.example", "ok    SPF include spf.concord.example", "ok    DMARC at _dmarc.concord.example",
		"ok    DKIM key at s1._domainkey.concord.example", "ok    DMARC report authorization: *._report._dmarc.dmarc.concord.example",
		"ok    DMARC report mailbox: dmarc.concord.example has 1 MX", "ok    MTA-STS record", "mode enforce, max_age 604800, 2 mx",
		"ok    TLS-RPT at _smtp._tls.concord.example", "ok    TLS-RPT mailbox", "all checks passed",
	} {
		assert.Contains(t, out, want)
	}
	code, out = run(goodZone(), good)
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "note  DKIM: no --dkim-selector given, skipped")
	_, out = run(goodZone(), good, "--report-domain", "reports.example")
	assert.Contains(t, out, "no v=DMARC1 record answers concord-audit.example._report._dmarc.reports.example")

	cases := []struct {
		name  string
		setup func(*fakeDNS)
		tr    http.RoundTripper
		want  string
	}{
		{"no spf", func(f *fakeDNS) { delete(f.txt, "concord.example") }, good, "SPF: no v=spf1 record at concord.example"},
		{"two spf", func(f *fakeDNS) { f.txt["concord.example"] = []string{"v=spf1 -all", "V=SPF1 ~all"} }, good, "2 v=spf1 records"},
		{"include missing", func(f *fakeDNS) { delete(f.txt, "spf.concord.example") }, good, "SPF include: no v=spf1 record at spf.concord.example"},
		{"too many includes", func(f *fakeDNS) {
			f.txt["concord.example"] = []string{"v=spf1" + strings.Repeat(" include:spf.concord.example", 11) + " -all"}
		}, good, "more than 10 includes"},
		{"txt servfail", func(f *fakeDNS) { f.fail["_dmarc.concord.example"] = &net.DNSError{IsTemporary: true} }, good, "TXT lookup of _dmarc.concord.example failed (DNS error)"},
		{"dmarc none", func(f *fakeDNS) { f.txt["_dmarc.concord.example"] = []string{"v=DMARC1; p=none"} }, good, "does not enforce"},
		{"dmarc no policy", func(f *fakeDNS) { f.txt["_dmarc.concord.example"] = []string{"v=DMARC1; sp=reject"} }, good, "does not enforce"},
		{"dkim missing", func(f *fakeDNS) { delete(f.txt, "s1._domainkey.concord.example") }, good, "no public key at s1._domainkey"},
		{"dkim revoked", func(f *fakeDNS) { f.txt["s1._domainkey.concord.example"] = []string{"v=DKIM1; p="} }, good, "no public key"},
		{"no report auth", func(f *fakeDNS) { delete(f.txt, "concord-audit.example._report._dmarc.dmarc.concord.example") }, good, "*._report._dmarc.dmarc.concord.example"},
		{"no report mx", func(f *fakeDNS) { delete(f.mx, "dmarc.concord.example") }, good, "no MX record at dmarc.concord.example"},
		{"bad sts id", func(f *fakeDNS) { f.txt["_mta-sts.concord.example"] = []string{"v=STSv1; id=has-dash"} }, good, "is malformed"},
		{"no tlsrpt", func(f *fakeDNS) { delete(f.txt, "_smtp._tls.concord.example") }, good, "no v=TLSRPTv1 record"},
		{"tlsrpt no rua", func(f *fakeDNS) { f.txt["_smtp._tls.concord.example"] = []string{"v=TLSRPTv1;"} }, good, "has no rua"},
		{"policy fetch fails", nil, policyTransport{err: errors.New("dial")}, "fetch failed"},
		{"policy 301", nil, policyTransport{status: 301, ctype: "text/plain"}, "HTTP 301"},
		{"policy html", nil, policyTransport{status: 200, ctype: "text/html", body: goodPolicy}, "not text/plain"},
		{"policy huge", nil, policyTransport{status: 200, ctype: "text/plain", body: strings.Repeat("x", 70<<10)}, "larger than 64 KiB"},
		{"policy version", nil, policyTransport{status: 200, ctype: "text/plain", body: "version: STSv2\n"}, "version is not STSv1"},
		{"policy mode", nil, policyTransport{status: 200, ctype: "text/plain", body: "version: STSv1\nmode: none\n"}, "mode is not enforce"},
		{"policy no mx", nil, policyTransport{status: 200, ctype: "text/plain", body: "version: STSv1\nmode: testing\n"}, "no mx lines"},
		{"policy no age", nil, policyTransport{status: 200, ctype: "text/plain", body: "version: STSv1\nmode: enforce\nmx: a\n"}, "max_age is missing"},
		{"policy short age", nil, policyTransport{status: 200, ctype: "text/plain", body: "version: STSv1\nmode: enforce\nmx: a\nmax_age: 60\n"}, "max_age must be"},
	}
	for _, tc := range cases {
		f := goodZone()
		if tc.setup != nil {
			tc.setup(f)
		}
		code, out := run(f, tc.tr, "--dkim-selector", "s1")
		assert.Equal(t, ctl.ExitError, code, tc.name)
		assert.Contains(t, out, tc.want, tc.name)
	}
}

// testCA issues certificates for the TLS tests.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(10 * 365 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

func (ca *testCA) leaf(t *testing.T, host string, notAfter time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// listen serves every connection of a loopback listener with serve.
func listen(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return listener.Addr().String()
}

// serveSMTP is a minimal SMTP server that offers STARTTLS.
func serveSMTP(conn net.Conn, cfg *tls.Config) {
	defer func() { _ = conn.Close() }()
	var stream io.ReadWriter = conn
	_, _ = io.WriteString(stream, "220 mx ESMTP\r\n")
	reader := bufio.NewReader(stream)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		switch cmd := strings.ToUpper(strings.TrimSpace(line)); {
		case strings.HasPrefix(cmd, "EHLO"):
			_, _ = io.WriteString(stream, "250-mx\r\n250 STARTTLS\r\n")
		case cmd == "STARTTLS":
			_, _ = io.WriteString(stream, "220 go ahead\r\n")
			tc := tls.Server(conn, cfg)
			if tc.HandshakeContext(context.Background()) != nil {
				return
			}
			stream, reader = tc, bufio.NewReader(tc)
		case cmd == "QUIT":
			_, _ = io.WriteString(stream, "221 bye\r\n")
			return
		default:
			_, _ = io.WriteString(stream, "500 what\r\n")
		}
	}
}

func TestTLSExpiry(t *testing.T) {
	t.Parallel()
	authority := newTestCA(t)
	now := time.Now()
	certs := map[string]tls.Certificate{
		"mta-sts.concord.example": authority.leaf(t, "mta-sts.concord.example", now.Add(60*24*time.Hour)),
		"mx1.concord.example":     authority.leaf(t, "mx1.concord.example", now.Add(90*24*time.Hour)),
		"soon.concord.example":    authority.leaf(t, "soon.concord.example", now.Add(5*24*time.Hour)),
		"wrong.concord.example":   authority.leaf(t, "other.concord.example", now.Add(90*24*time.Hour)),
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
		c, ok := certs[h.ServerName]
		if !ok {
			return nil, errors.New("unknown name")
		}
		return &c, nil
	}}
	tlsAddr := listen(t, func(c net.Conn) {
		tc := tls.Server(c, cfg)
		_ = tc.HandshakeContext(context.Background())
		_, _ = io.Copy(io.Discard, tc)
		_ = tc.Close()
	})
	smtpAddr := listen(t, func(c net.Conn) { serveSMTP(c, cfg) })
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, _ := net.SplitHostPort(addr)
		if _, ok := certs[host]; !ok {
			return nil, errors.New("refused")
		}
		to := tlsAddr
		if port == "25" {
			to = smtpAddr
		}
		var d net.Dialer
		return d.DialContext(ctx, network, to)
	}
	harness := deliv{t: t, deps: &ctl.DeliverabilityDeps{Resolver: newFakeDNS(), Dial: dial, TLSRoots: authority.pool, Now: func() time.Time { return now }}}

	code, out, _ := harness.run("tls-expiry", "--min-days", "14", "--zone", "concord.example", "--host", "mx1.concord.example:25")
	assert.Equal(t, ctl.ExitOK, code, out)
	assert.Contains(t, out, "mta-sts.concord.example:443: certificate chain valid until")
	assert.Contains(t, out, "(59 days)")
	assert.Contains(t, out, "mx1.concord.example:25: certificate chain valid")

	code, out, _ = harness.run("tls-expiry", "--host", "soon.concord.example:443", "--host", "wrong.concord.example:443",
		"--host", "gone.concord.example:443", "--host", "soon.concord.example:25")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, out, "soon.concord.example:443: certificate chain expires")
	assert.Contains(t, out, "minimum 14")
	assert.Contains(t, out, "wrong.concord.example:443: TLS check failed: handshake")
	assert.Contains(t, out, "gone.concord.example:443: TLS check failed: connect failed")
	assert.Contains(t, out, "soon.concord.example:25: certificate chain expires")
	assert.Contains(t, out, "4 problem(s) found")

	// Untrusted chain (system roots do not know the test CA).
	harness.deps.TLSRoots = x509.NewCertPool()
	code, out, _ = harness.run("tls-expiry", "--zone", "concord.example", "--host", "mx1.concord.example:25")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, out, "mta-sts.concord.example:443: TLS check failed")
	assert.Contains(t, out, "mx1.concord.example:25: TLS check failed: STARTTLS")
}

func TestTLSExpiryNoGreeting(t *testing.T) {
	t.Parallel()
	dial := func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			_, _ = io.WriteString(server, "554 go away\r\n")
			_ = server.Close()
		}()
		return client, nil
	}
	d := deliv{t: t, deps: &ctl.DeliverabilityDeps{Resolver: newFakeDNS(), Dial: dial}}
	code, out, _ := d.run("tls-expiry", "--host", "mx.example:25")
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, out, "no SMTP greeting")
}
