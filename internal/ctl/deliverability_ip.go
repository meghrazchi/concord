package ctl

import (
	"context"
	"flag"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/platform/dnsbl"
)

// runDNSBL checks every egress IP of the inventory against the DNSBLs.
func runDNSBL(ctx context.Context, args []string, sio IO, deps DeliverabilityDeps) int {
	fs := flag.NewFlagSet("dnsbl", flag.ContinueOnError)
	inventory := fs.String("inventory", "", "egress inventory file (deploy/kumomta/egress-inventory.json)")
	zones := fs.String("zones", "", "comma-separated lists: spamhaus, barracuda, spamcop or zone names (default $"+
		EnvDNSBLZones+", else "+dnsbl.DefaultZones+")")
	timeout := fs.Duration("timeout", dnsbl.DefaultTimeout, "timeout of one DNS lookup")
	if code, ok := parseFlags(fs, args, 0, sio); !ok {
		return code
	}
	if *inventory == "" {
		return usageError(sio, "dnsbl", "--inventory is required")
	}
	spec := *zones
	if spec == "" {
		spec = lookupEnv(sio, EnvDNSBLZones)
	}
	if spec == "" {
		spec = dnsbl.DefaultZones
	}
	list, err := dnsbl.ParseZones(spec, lookupEnv(sio, EnvSpamhausDQSKey))
	if err != nil {
		return usageError(sio, "dnsbl", err.Error())
	}
	ips, err := readInventory(*inventory)
	if err != nil {
		return usageError(sio, "dnsbl", err.Error())
	}
	checker, err := dnsbl.NewChecker(deps.Resolver, list, dnsbl.WithTimeout(*timeout))
	if err != nil {
		return usageError(sio, "dnsbl", err.Error())
	}
	addrs := make([]netip.Addr, len(ips))
	for i := range ips {
		addrs[i] = ips[i].IP
	}
	results := checker.CheckAll(ctx, addrs)
	rep := &checkReport{w: sio.Stdout}
	perIP := len(list)
	for i := range ips {
		reportDNSBL(rep, ips[i], results[i*perIP:(i+1)*perIP])
	}
	return rep.done()
}

func reportDNSBL(rep *checkReport, ip egressIP, results []dnsbl.Result) {
	clean := 0
	for _, r := range results {
		who := fmt.Sprintf("%s (%s, pool %s) on %s", ip.IP, ip.Hostname, ip.Pool, r.Zone)
		switch r.Status {
		case dnsbl.StatusClean:
			clean++
		case dnsbl.StatusListed:
			rep.fail(who+": LISTED, "+r.Detail,
				"drain the IP (status draining in the inventory), find the cause, request delisting; see docs/runbooks/ip-blocklisted.md")
		case dnsbl.StatusError:
			rep.fail(who+": could not check, "+r.Detail,
				"fix the resolver or list access (a Spamhaus DQS key in "+EnvSpamhausDQSKey+") and run again")
		}
	}
	if clean == len(results) {
		rep.ok("%s (%s, pool %s) is on none of %d lists", ip.IP, ip.Hostname, ip.Pool, len(results))
	}
}

// runFCrDNS checks the forward-confirmed reverse DNS of every egress IP:
// its PTR names the inventory hostname and the hostname resolves back to
// the IP (the hostname is also the EHLO name).
func runFCrDNS(ctx context.Context, args []string, sio IO, deps DeliverabilityDeps) int {
	fs := flag.NewFlagSet("fcrdns", flag.ContinueOnError)
	inventory := fs.String("inventory", "", "egress inventory file (deploy/kumomta/egress-inventory.json)")
	timeout := fs.Duration("timeout", 10*time.Second, "timeout of one DNS lookup")
	if code, ok := parseFlags(fs, args, 0, sio); !ok {
		return code
	}
	if *inventory == "" {
		return usageError(sio, "fcrdns", "--inventory is required")
	}
	ips, err := readInventory(*inventory)
	if err != nil {
		return usageError(sio, "fcrdns", err.Error())
	}
	rep := &checkReport{w: sio.Stdout}
	for i := range ips {
		checkFCrDNS(ctx, rep, deps.Resolver, ips[i], *timeout)
	}
	return rep.done()
}

func checkFCrDNS(ctx context.Context, rep *checkReport, res DNSResolver, ip egressIP, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fixPTR := "set the PTR of " + ip.IP.String() + " to " + ip.Hostname + " (deploy/infra, OpenTofu)"
	names, err := res.LookupAddr(ctx, ip.IP.String())
	if err != nil {
		rep.fail(fmt.Sprintf("%s: no PTR record (%s)", ip.IP, dnsErrText(err)), fixPTR)
		return
	}
	for i := range names {
		names[i] = strings.ToLower(strings.TrimSuffix(names[i], "."))
	}
	if !slices.Contains(names, ip.Hostname) {
		rep.fail(fmt.Sprintf("%s: PTR is %s, not %s", ip.IP, strings.Join(names, ", "), ip.Hostname), fixPTR)
		return
	}
	fixA := "publish an A/AAAA record " + ip.Hostname + " -> " + ip.IP.String() + " (deploy/dns)"
	addrs, err := res.LookupHost(ctx, ip.Hostname)
	if err != nil {
		rep.fail(fmt.Sprintf("%s: %s does not resolve (%s)", ip.IP, ip.Hostname, dnsErrText(err)), fixA)
		return
	}
	for _, a := range addrs {
		if p, err := netip.ParseAddr(a); err == nil && p.Unmap() == ip.IP {
			rep.ok("%s <-> %s", ip.IP, ip.Hostname)
			return
		}
	}
	rep.fail(fmt.Sprintf("%s: %s resolves to %s, not back to the IP", ip.IP, ip.Hostname, strings.Join(addrs, ", ")), fixA)
}
