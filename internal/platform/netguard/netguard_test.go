package netguard_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/netguard"
)

func TestCheckProduction(t *testing.T) {
	t.Parallel()
	blocked := []string{
		"0.0.0.0", "0.1.2.3", "10.0.0.1", "10.255.255.255", "100.64.0.1", "100.127.255.254",
		"127.0.0.1", "127.8.8.8", "169.254.169.254", "172.16.0.1", "172.31.255.255", "192.0.0.8",
		"192.0.2.1", "192.88.99.1", "192.168.1.1", "198.18.0.1", "198.19.255.255", "198.51.100.7",
		"203.0.113.9", "224.0.0.1", "239.255.255.250", "240.0.0.1", "255.255.255.255",
		"::", "::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:169.254.169.254", "::127.0.0.1",
		"64:ff9b::a00:1", "64:ff9b:1::1", "100::1", "2001::1", "2001:0:4136:e378:8000:63bf:3fff:fdd2",
		"2001:2::1", "2001:10::1", "2001:20::1", "2001:db8::1", "2002:a00:1::1", "3fff::1", "5f00::1",
		"fc00::1", "fd00:ec2::254", "fe80::1", "fe80::1%eth0", "fec0::1", "ff02::1", "ff05::1:3",
	}
	for _, s := range blocked {
		t.Run(s, func(t *testing.T) {
			t.Parallel()
			err := netguard.Policy{}.Check(netip.MustParseAddr(s))
			require.ErrorIs(t, err, netguard.ErrBlocked)
			var be *netguard.BlockedError
			require.ErrorAs(t, err, &be)
			assert.NotEmpty(t, be.Range)
			assert.Contains(t, be.Error(), "blocked range")
		})
	}
	allowed := []string{
		"1.1.1.1", "8.8.8.8", "93.184.215.14", "100.63.255.255", "100.128.0.0", "172.15.255.255",
		"172.32.0.0", "192.169.0.1", "198.17.255.255", "198.20.0.0", "223.255.255.255", "::ffff:8.8.8.8",
		"2606:4700:4700::1111", "2a01:4f8::1", "2001:4860:4860::8888",
	}
	for _, s := range allowed {
		t.Run(s, func(t *testing.T) {
			t.Parallel()
			require.NoError(t, netguard.Policy{}.Check(netip.MustParseAddr(s)))
		})
	}
}

func TestCheckDevelopment(t *testing.T) {
	t.Parallel()
	dev := netguard.Policy{AllowPrivate: true}
	for _, s := range []string{"127.0.0.1", "::1", "10.1.2.3", "192.168.0.10", "172.20.0.5", "100.64.1.1", "fd12::1", "::ffff:127.0.0.1"} {
		require.NoError(t, dev.Check(netip.MustParseAddr(s)), s)
	}
	for _, s := range []string{"169.254.169.254", "0.0.0.0", "::", "224.0.0.1", "fe80::1", "ff02::1", "240.0.0.1"} {
		require.ErrorIs(t, dev.Check(netip.MustParseAddr(s)), netguard.ErrBlocked, s)
	}
}

func TestCheckInvalidAndAll(t *testing.T) {
	t.Parallel()
	p := netguard.Policy{}
	require.ErrorIs(t, p.Check(netip.Addr{}), netguard.ErrBlocked)
	require.ErrorIs(t, p.CheckAll(nil), netguard.ErrBlocked)
	require.NoError(t, p.CheckAll([]netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("2606:4700::1")}))
	// One private address among public ones refuses the whole set.
	err := p.CheckAll([]netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("10.0.0.1")})
	require.ErrorIs(t, err, netguard.ErrBlocked)
}

func TestControl(t *testing.T) {
	t.Parallel()
	p := netguard.Policy{}
	require.NoError(t, p.Control("tcp4", "8.8.8.8:443", nil))
	require.NoError(t, p.Control("tcp6", "[2606:4700::1]:443", nil))
	require.ErrorIs(t, p.Control("tcp4", "127.0.0.1:443", nil), netguard.ErrBlocked)
	require.ErrorIs(t, p.Control("tcp6", "[::1]:443", nil), netguard.ErrBlocked)
	require.ErrorIs(t, p.Control("tcp", "no-port", nil), netguard.ErrBlocked)
	require.ErrorIs(t, p.Control("tcp", "example.com:443", nil), netguard.ErrBlocked)
}

func FuzzCheck(f *testing.F) {
	for _, s := range []string{"127.0.0.1", "::ffff:10.0.0.1", "2002:a00:1::1", "8.8.8.8", "fe80::1%lo"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			return
		}
		prod := netguard.Policy{}.Check(addr)
		dev := netguard.Policy{AllowPrivate: true}.Check(addr)
		// Development may only ever allow more than production.
		if prod == nil && dev != nil {
			t.Fatalf("%s allowed in prod but blocked in dev", raw)
		}
		// The mapped and unmapped forms of an IPv4 address agree.
		if addr.Is4() {
			m := netip.AddrFrom16(addr.As16())
			if (netguard.Policy{}.Check(m) == nil) != (prod == nil) {
				t.Fatalf("%s and its mapped form disagree", raw)
			}
		}
	})
}
