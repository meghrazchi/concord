package system_test

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/resolver/system"
)

// fakeDNS is a minimal UDP DNS server answering from fixed tables.
type fakeDNS struct {
	txt   map[string][]string
	mx    map[string][]dnsmessage.MXResource
	srv   map[string][]dnsmessage.SRVResource
	cname map[string]string
	ns    map[string][]string
	fail  map[string]bool // SERVFAIL
	drop  map[string]bool // never answer (timeout)
}

func (f *fakeDNS) serve(t *testing.T) string {
	t.Helper()
	var listenConfig net.ListenConfig
	packetConn, err := listenConfig.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = packetConn.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := packetConn.ReadFrom(buf)
			if err != nil {
				return
			}
			resp, ok := f.answer(buf[:n])
			if !ok {
				continue
			}
			_, _ = packetConn.WriteTo(resp, addr)
		}
	}()
	return packetConn.LocalAddr().String()
}

func (f *fakeDNS) answer(req []byte) ([]byte, bool) {
	var parser dnsmessage.Parser
	hdr, err := parser.Start(req)
	if err != nil {
		return nil, false
	}
	question, err := parser.Question()
	if err != nil {
		return nil, false
	}
	name := strings.ToLower(question.Name.String())
	if f.drop[name] {
		return nil, false
	}
	responseHeader := dnsmessage.Header{ID: hdr.ID, Response: true, RecursionAvailable: true, RecursionDesired: hdr.RecursionDesired}
	switch {
	case f.fail[name]:
		responseHeader.RCode = dnsmessage.RCodeServerFailure
	case !f.known(name):
		responseHeader.RCode = dnsmessage.RCodeNameError
	}
	builder := dnsmessage.NewBuilder(nil, responseHeader)
	builder.EnableCompression()
	_ = builder.StartQuestions()
	_ = builder.Question(question)
	_ = builder.StartAnswers()
	if responseHeader.RCode == dnsmessage.RCodeSuccess {
		resourceHeader := dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: 60}
		switch question.Type {
		case dnsmessage.TypeTXT:
			for _, v := range f.txt[name] {
				_ = builder.TXTResource(resourceHeader, dnsmessage.TXTResource{TXT: []string{v}})
			}
		case dnsmessage.TypeMX:
			for i := range f.mx[name] {
				_ = builder.MXResource(resourceHeader, f.mx[name][i])
			}
		case dnsmessage.TypeNS:
			for _, host := range f.ns[name] {
				_ = builder.NSResource(resourceHeader, dnsmessage.NSResource{NS: dnsmessage.MustNewName(host)})
			}
		case dnsmessage.TypeSRV:
			for i := range f.srv[name] {
				_ = builder.SRVResource(resourceHeader, f.srv[name][i])
			}
		case dnsmessage.TypeCNAME, dnsmessage.TypeA:
			if target, ok := f.cname[name]; ok {
				_ = builder.CNAMEResource(resourceHeader, dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName(target)})
				if question.Type == dnsmessage.TypeA {
					tr := resourceHeader
					tr.Name = dnsmessage.MustNewName(target)
					_ = builder.AResource(tr, dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}})
				}
			} else if question.Type == dnsmessage.TypeA {
				_ = builder.AResource(resourceHeader, dnsmessage.AResource{A: [4]byte{192, 0, 2, 2}})
			}
		default:
		}
	}
	out, err := builder.Finish()
	return out, err == nil
}

func (f *fakeDNS) known(name string) bool {
	_, a := f.txt[name]
	_, b := f.mx[name]
	_, c := f.cname[name]
	_, d := f.srv[name]
	_, e := f.ns[name]
	return a || b || c || d || e
}

func newServer(t *testing.T) *system.Resolver {
	t.Helper()
	fake := &fakeDNS{
		txt: map[string][]string{
			"acme.test.":       {"v=spf1 include:spf.concord.example ~all", "google-site-verification=x"},
			"empty.acme.test.": {},
		},
		mx: map[string][]dnsmessage.MXResource{
			"acme.test.": {
				{Pref: 20, MX: dnsmessage.MustNewName("mx2.concord.example.")},
				{Pref: 10, MX: dnsmessage.MustNewName("mx1.concord.example.")},
			},
			"nomx.acme.test.": {},
		},
		cname: map[string]string{"bounce.acme.test.": "bounce.concord.example."},
		ns:    map[string][]string{"acme.test.": {"ns1.dns.example.", "ns2.dns.example."}, "child.acme.test.": {}},
		srv: map[string][]dnsmessage.SRVResource{
			"_imaps._tcp.acme.test.": {
				{Priority: 20, Weight: 1, Port: 993, Target: dnsmessage.MustNewName("backup.concord.example.")},
				{Priority: 10, Weight: 1, Port: 993, Target: dnsmessage.MustNewName("imap.concord.example.")},
			},
			"_imap._tcp.acme.test.":  {{Target: dnsmessage.MustNewName(".")}},
			"_nosrv._tcp.acme.test.": {},
		},
		fail: map[string]bool{"broken.acme.test.": true},
		drop: map[string]bool{"slow.acme.test.": true},
	}
	return system.New(system.Config{Server: fake.serve(t), Timeout: 300 * time.Millisecond})
}

func TestLookups(t *testing.T) {
	t.Parallel()
	resolver := newServer(t)
	ctx := t.Context()

	txt, err := resolver.LookupTXT(ctx, "ACME.test")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"v=spf1 include:spf.concord.example ~all", "google-site-verification=x"}, txt)

	mx, err := resolver.LookupMX(ctx, "acme.test.")
	require.NoError(t, err)
	assert.Equal(t, []model.MX{{Host: "mx1.concord.example", Preference: 10}, {Host: "mx2.concord.example", Preference: 20}}, mx)

	cname, err := resolver.LookupCNAME(ctx, "bounce.acme.test")
	require.NoError(t, err)
	assert.Equal(t, "bounce.concord.example", cname)
}

func TestLookupSRV(t *testing.T) {
	t.Parallel()
	resolver := newServer(t)
	ctx := t.Context()

	srv, err := resolver.LookupSRV(ctx, "_IMAPS._tcp.acme.test.")
	require.NoError(t, err)
	assert.Equal(t, []model.SRV{
		{Target: "imap.concord.example", Priority: 10, Weight: 1, Port: 993},
		{Target: "backup.concord.example", Priority: 20, Weight: 1, Port: 993},
	}, srv, "sorted by priority, targets without the trailing dot")

	srv, err = resolver.LookupSRV(ctx, "_imap._tcp.acme.test")
	require.NoError(t, err)
	assert.Equal(t, []model.SRV{{Target: "."}}, srv, "the null target is a dot")
}

func TestErrors(t *testing.T) {
	t.Parallel()
	resolver := newServer(t)
	tests := []struct {
		name   string
		lookup func(context.Context, string) error
		host   string
		want   error
	}{
		{"txt nxdomain", txt(resolver), "missing.acme.test", model.ErrNotFound},
		{"txt no records", txt(resolver), "empty.acme.test", model.ErrNotFound},
		{"txt servfail", txt(resolver), "broken.acme.test", model.ErrUnavailable},
		{"txt timeout", txt(resolver), "slow.acme.test", model.ErrUnavailable},
		{"txt invalid name", txt(resolver), "", model.ErrInvalid},
		{"txt long name", txt(resolver), strings.Repeat("a.", 130) + "test", model.ErrInvalid},
		{"mx nxdomain", mx(resolver), "missing.acme.test", model.ErrNotFound},
		{"mx no records", mx(resolver), "nomx.acme.test", model.ErrNotFound},
		{"mx servfail", mx(resolver), "broken.acme.test", model.ErrUnavailable},
		{"mx invalid", mx(resolver), "a b", model.ErrInvalid},
		{"cname none", cname(resolver), "empty.acme.test", model.ErrNotFound},
		{"cname nxdomain", cname(resolver), "missing.acme.test", model.ErrNotFound},
		{"cname servfail", cname(resolver), "broken.acme.test", model.ErrUnavailable},
		{"cname invalid", cname(resolver), "\x00", model.ErrInvalid},
		{"srv nxdomain", srv(resolver), "_missing._tcp.acme.test", model.ErrNotFound},
		{"srv no records", srv(resolver), "_nosrv._tcp.acme.test", model.ErrNotFound},
		{"srv servfail", srv(resolver), "broken.acme.test", model.ErrUnavailable},
		{"srv timeout", srv(resolver), "slow.acme.test", model.ErrUnavailable},
		{"srv invalid", srv(resolver), "a b", model.ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.lookup(t.Context(), tt.host)
			require.ErrorIs(t, err, tt.want)
			assert.NotContains(t, err.Error(), "127.0.0.1", "server details are not leaked")
		})
	}
}

func TestCanceled(t *testing.T) {
	t.Parallel()
	r := newServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := r.LookupTXT(ctx, "acme.test")
	require.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, model.ErrNotFound)
}

func TestDefaults(t *testing.T) {
	t.Parallel()
	require.NotNil(t, system.New(system.Config{}))
}

func txt(r *system.Resolver) func(context.Context, string) error {
	return func(ctx context.Context, n string) error { _, err := r.LookupTXT(ctx, n); return err }
}

func mx(r *system.Resolver) func(context.Context, string) error {
	return func(ctx context.Context, n string) error { _, err := r.LookupMX(ctx, n); return err }
}

func cname(r *system.Resolver) func(context.Context, string) error {
	return func(ctx context.Context, n string) error { _, err := r.LookupCNAME(ctx, n); return err }
}

func srv(r *system.Resolver) func(context.Context, string) error {
	return func(ctx context.Context, n string) error { _, err := r.LookupSRV(ctx, n); return err }
}

func TestLookupIP(t *testing.T) {
	t.Parallel()
	r := newServer(t)
	addrs, err := r.LookupIP(t.Context(), "acme.test")
	require.NoError(t, err)
	require.Len(t, addrs, 1)
	assert.Equal(t, "192.0.2.2", addrs[0].String())
	_, err = r.LookupIP(t.Context(), "missing.acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = r.LookupIP(t.Context(), "broken.acme.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = r.LookupIP(t.Context(), "")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestLookupNS(t *testing.T) {
	t.Parallel()
	r := newServer(t)
	hosts, err := r.LookupNS(t.Context(), "acme.test")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"ns1.dns.example", "ns2.dns.example"}, hosts)
	_, err = r.LookupNS(t.Context(), "child.acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = r.LookupNS(t.Context(), "missing.acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = r.LookupNS(t.Context(), "broken.acme.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = r.LookupNS(t.Context(), "")
	require.ErrorIs(t, err, model.ErrInvalid)
}
