package ctl

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Environment variables of "concordctl deliverability".
const (
	// EnvDNSBLZones overrides the DNSBL zone specification (dnsbl.ParseZones).
	EnvDNSBLZones = "CONCORD_DNSBL_ZONES"
	// EnvSpamhausDQSKey is the Spamhaus Data Query Service key; never
	// printed.
	EnvSpamhausDQSKey = "SPAMHAUS_DQS_KEY"
)

const deliverabilityUsage = `Usage: concordctl deliverability <check> [flags]

Platform deliverability checks (docs/DELIVERABILITY.md §7). Each check prints
one line per finding and exits 0 when everything passed, 1 when it found a
problem (or could not run a check: checks fail closed), 2 on a usage error.

Checks:
  dnsbl          Every egress IP of the inventory against the DNS blocklists
  fcrdns         Forward-confirmed reverse DNS (PTR <-> A/AAAA) of every egress IP
  audit-dns      The platform zone's SPF, DMARC, DKIM, MTA-STS and TLS-RPT records
  tls-expiry     Certificate validity of the MTA-STS host and other TLS endpoints
  seed-test      Seed-inbox placement test (not implemented yet: fails closed)
  import-report  Send one DMARC or TLS-RPT report file to the Mail Core

Run "concordctl deliverability <check> -h" for the flags of a check.
`

// DNSResolver is the DNS client of the deliverability checks.
// *net.Resolver satisfies it.
type DNSResolver interface {
	LookupHost(ctx context.Context, host string) ([]string, error)
	LookupTXT(ctx context.Context, name string) ([]string, error)
	LookupAddr(ctx context.Context, addr string) ([]string, error)
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
}

// DeliverabilityDeps are the network dependencies of the deliverability
// checks. Nil fields use the real network.
type DeliverabilityDeps struct {
	// Resolver answers DNS queries.
	Resolver DNSResolver
	// HTTPClient fetches the MTA-STS policy. It must not follow redirects
	// (RFC 8461 §3.3); the default does not.
	HTTPClient *http.Client
	// Dial opens TCP connections for tls-expiry.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// TLSRoots verifies certificates in tls-expiry (nil: the system roots).
	TLSRoots *x509.CertPool
	// Now is the current time.
	Now func() time.Time
}

// withDefaults fills nil fields with the real network.
func (d *DeliverabilityDeps) withDefaults() DeliverabilityDeps {
	var out DeliverabilityDeps
	if d != nil {
		out = *d
	}
	if out.Resolver == nil {
		out.Resolver = net.DefaultResolver
	}
	if out.HTTPClient == nil {
		out.HTTPClient = &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if out.Dial == nil {
		dialer := &net.Dialer{Timeout: 15 * time.Second}
		out.Dial = dialer.DialContext
	}
	if out.Now == nil {
		out.Now = time.Now
	}
	return out
}

func runDeliverability(ctx context.Context, args []string, sio IO) int {
	if len(args) == 0 {
		printText(sio.Stderr, deliverabilityUsage)
		return ExitUsage
	}
	deps := sio.Deliverability.withDefaults()
	switch args[0] {
	case "dnsbl":
		return runDNSBL(ctx, args[1:], sio, deps)
	case "fcrdns":
		return runFCrDNS(ctx, args[1:], sio, deps)
	case "audit-dns":
		return runAuditDNS(ctx, args[1:], sio, deps)
	case "tls-expiry":
		return runTLSExpiry(ctx, args[1:], sio, deps)
	case "seed-test":
		return runSeedTest(args[1:], sio)
	case "import-report":
		return runImportReport(ctx, args[1:], sio)
	case "help", "-h", "-help", "--help":
		printText(sio.Stdout, deliverabilityUsage)
		return ExitOK
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl deliverability: unknown check %q\n\n%s", args[0], deliverabilityUsage))
		return ExitUsage
	}
}

// parseFlags parses args into fs and refuses positional arguments beyond
// maxArgs. ok is false with the exit code to return.
func parseFlags(fs *flag.FlagSet, args []string, maxArgs int, sio IO) (code int, ok bool) {
	fs.SetOutput(sio.Stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK, false
		}
		return ExitUsage, false
	}
	if fs.NArg() > maxArgs {
		printText(sio.Stderr, fmt.Sprintf("concordctl deliverability %s: unexpected argument %q\n", fs.Name(), fs.Arg(maxArgs)))
		return ExitUsage, false
	}
	return 0, true
}

// usageError prints msg for the check and returns ExitUsage.
func usageError(sio IO, check, msg string) int {
	printText(sio.Stderr, "concordctl deliverability "+check+": "+msg+"\n")
	return ExitUsage
}

// checkReport prints the findings of a check and counts its problems.
type checkReport struct {
	w        io.Writer
	problems int
}

func (r *checkReport) ok(format string, a ...any) {
	printText(r.w, "ok    "+fmt.Sprintf(format, a...)+"\n")
}

func (r *checkReport) note(format string, a ...any) {
	printText(r.w, "note  "+fmt.Sprintf(format, a...)+"\n")
}

// fail records a problem and how to fix it.
func (r *checkReport) fail(problem, fix string) {
	r.problems++
	printText(r.w, "FAIL  "+problem+"\n")
	if fix != "" {
		printText(r.w, "      fix: "+fix+"\n")
	}
}

// done prints the summary and returns the exit code.
func (r *checkReport) done() int {
	if r.problems > 0 {
		printText(r.w, fmt.Sprintf("%d problem(s) found\n", r.problems))
		return ExitError
	}
	printText(r.w, "all checks passed\n")
	return ExitOK
}

// maxInventoryBytes bounds the inventory file.
const maxInventoryBytes = 1 << 20

// inventoryFile is the egress inventory (deploy/kumomta/egress-inventory.json),
// the same format the Mail Core syncs (reputation.Inventory). Decoding is
// strict, so a change to the format fails here and in its test.
type inventoryFile struct {
	Schedule *struct {
		DailyCaps []int `json:"daily_caps"`
	} `json:"schedule,omitempty"`
	IPs []inventoryIP `json:"ips"`
}

type inventoryIP struct {
	IP       string `json:"ip"`
	Pool     string `json:"pool"`
	Hostname string `json:"hostname"`
	Status   string `json:"status,omitempty"`
}

// egressIP is one IP of the inventory that may carry mail.
type egressIP struct {
	IP       netip.Addr
	Pool     string
	Hostname string
}

var inventoryStatuses = map[string]bool{
	"": true, "warming": true, "active": true, "paused": true, "draining": true, "quarantined": true, "retired": true,
}

// readInventory reads the inventory file and returns its IPs, retired ones
// left out.
func readInventory(path string) ([]egressIP, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("inventory: %w", err)
	}
	defer f.Close()
	return parseInventory(f)
}

func parseInventory(r io.Reader) ([]egressIP, error) {
	dec := json.NewDecoder(io.LimitReader(r, maxInventoryBytes+1))
	dec.DisallowUnknownFields()
	var inv inventoryFile
	if err := dec.Decode(&inv); err != nil {
		return nil, fmt.Errorf("inventory: not valid inventory JSON: %w", err)
	}
	out := make([]egressIP, 0, len(inv.IPs))
	for i, spec := range inv.IPs {
		addr, err := netip.ParseAddr(spec.IP)
		if err != nil {
			return nil, fmt.Errorf("inventory: ips[%d].ip is not an IP address", i)
		}
		host := strings.ToLower(strings.TrimSuffix(spec.Hostname, "."))
		if host == "" || !strings.Contains(host, ".") || spec.Pool == "" || !inventoryStatuses[spec.Status] {
			return nil, fmt.Errorf("inventory: ips[%d] needs a pool, a hostname and a known status", i)
		}
		if spec.Status == "retired" {
			continue
		}
		out = append(out, egressIP{IP: addr.Unmap(), Pool: spec.Pool, Hostname: host})
	}
	if len(out) == 0 {
		return nil, errors.New("inventory: no egress IPs to check")
	}
	return out, nil
}

// lookupEnv reads a variable through sio (empty when unset).
func lookupEnv(sio IO, name string) string {
	if sio.LookupEnv == nil {
		return ""
	}
	v, _ := sio.LookupEnv(name)
	return strings.TrimSpace(v)
}

const seedTestUsage = `Usage: concordctl deliverability seed-test [--pools tx,mkt,probation] [--timeout 5m]

Sends a message through each egress pool to seed mailboxes at Gmail, Outlook
and Yahoo and asserts Inbox placement with spf=pass, dkim=pass and dmarc=pass.

NOT IMPLEMENTED YET: it needs provisioned seed mailboxes and their IMAP
credentials (docs/DELIVERABILITY.md §7). Until then it always fails, so a
pipeline that relies on it can never pass by accident.
`

// runSeedTest is the seed-inbox placement test. It is a stub that fails
// closed until seed mailboxes exist.
func runSeedTest(args []string, sio IO) int {
	fs := flag.NewFlagSet("seed-test", flag.ContinueOnError)
	fs.Usage = func() { printText(sio.Stderr, seedTestUsage) }
	fs.String("pools", "tx,mkt,probation", "comma-separated egress pools to test")
	fs.Duration("timeout", 5*time.Minute, "how long to wait for each seed message")
	if code, ok := parseFlags(fs, args, 0, sio); !ok {
		return code
	}
	printText(sio.Stderr, "concordctl deliverability seed-test: not implemented yet (needs seed mailboxes, "+
		"see docs/DELIVERABILITY.md §7); failing closed\n")
	return ExitError
}
