package ctl

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// reportAuthProbe is the policy domain used to probe the external report
// authorization record (RFC 7489 §7.1): customer domains are not known
// here, and the wildcard *._report._dmarc.<report domain> answers for any
// of them.
const reportAuthProbe = "concord-audit.example"

// maxPolicyBytes bounds the MTA-STS policy fetched (RFC 8461 suggests 64 KiB).
const maxPolicyBytes = 64 << 10

// stringList is a repeatable string flag.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

type auditDNS struct {
	res      DNSResolver
	http     *http.Client
	rep      *checkReport
	zone     string
	reportTo string
}

// runAuditDNS audits the platform zone's authentication records.
func runAuditDNS(ctx context.Context, args []string, sio IO, deps DeliverabilityDeps) int {
	fs := flag.NewFlagSet("audit-dns", flag.ContinueOnError)
	zone := fs.String("zone", "", "platform zone, for example concord.example (required)")
	reportDomain := fs.String("report-domain", "", "domain of the DMARC rua addresses customers publish (default dmarc.<zone>)")
	var selectors stringList
	fs.Var(&selectors, "dkim-selector", "DKIM selector of the platform zone to check (repeatable)")
	timeout := fs.Duration("timeout", 2*time.Minute, "timeout of the whole audit")
	if code, ok := parseFlags(fs, args, 0, sio); !ok {
		return code
	}
	z := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(*zone), "."))
	if z == "" || !strings.Contains(z, ".") {
		return usageError(sio, "audit-dns", "--zone must be a domain name such as concord.example")
	}
	rd := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(*reportDomain), "."))
	if rd == "" {
		rd = "dmarc." + z
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	a := &auditDNS{res: deps.Resolver, http: deps.HTTPClient, rep: &checkReport{w: sio.Stdout}, zone: z, reportTo: rd}
	a.spf(ctx)
	a.dmarc(ctx)
	a.dkim(ctx, selectors)
	a.reportAuthorization(ctx)
	a.mtaSTS(ctx)
	a.tlsRPT(ctx)
	return a.rep.done()
}

// records returns the TXT records at name that start with prefix (case
// insensitive). ok is false when the lookup failed (NXDOMAIN counts as no
// records).
func (a *auditDNS) records(ctx context.Context, name, prefix string) (out []string, ok bool) {
	txt, err := a.res.LookupTXT(ctx, name)
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return nil, true
		}
		a.rep.fail("TXT lookup of "+name+" failed ("+dnsErrText(err)+")", "check the zone's name servers and run again")
		return nil, false
	}
	for _, t := range txt {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(t)), strings.ToLower(prefix)) {
			out = append(out, strings.TrimSpace(t))
		}
	}
	return out, true
}

// one returns the single record at name with prefix; zero or several are
// a problem.
func (a *auditDNS) one(ctx context.Context, what, name, prefix, fix string) (string, bool) {
	recs, ok := a.records(ctx, name, prefix)
	if !ok {
		return "", false
	}
	switch len(recs) {
	case 1:
		return recs[0], true
	case 0:
		a.rep.fail(what+": no "+prefix+" record at "+name, fix)
	default:
		a.rep.fail(fmt.Sprintf("%s: %d %s records at %s (exactly one is allowed)", what, len(recs), prefix, name), "delete all but one (deploy/dns)")
	}
	return "", false
}

func (a *auditDNS) spf(ctx context.Context) {
	rec, ok := a.one(ctx, "SPF", a.zone, "v=spf1", "publish one SPF record at "+a.zone+" (deploy/dns)")
	if !ok {
		return
	}
	a.rep.ok("SPF at %s: %s", a.zone, rec)
	includes := 0
	for _, f := range strings.Fields(rec) {
		target, found := strings.CutPrefix(strings.ToLower(f), "include:")
		if !found {
			continue
		}
		includes++
		if includes > 10 {
			a.rep.fail("SPF at "+a.zone+" has more than 10 includes (RFC 7208 lookup limit)", "flatten the record")
			return
		}
		if inc, ok := a.one(ctx, "SPF include", target, "v=spf1", "publish the SPF record "+target+" (deploy/dns)"); ok {
			a.rep.ok("SPF include %s: %s", target, inc)
		}
	}
}

var dmarcPolicy = regexp.MustCompile(`(?i)(?:^|;)\s*p\s*=\s*([a-z]+)`)

func (a *auditDNS) dmarc(ctx context.Context) {
	name := "_dmarc." + a.zone
	rec, ok := a.one(ctx, "DMARC", name, "v=DMARC1", "publish one DMARC record at "+name+" with p=reject (deploy/dns)")
	if !ok {
		return
	}
	m := dmarcPolicy.FindStringSubmatch(rec)
	if len(m) < 2 || (!strings.EqualFold(m[1], "reject") && !strings.EqualFold(m[1], "quarantine")) {
		a.rep.fail("DMARC at "+name+" does not enforce (p=quarantine or p=reject): "+rec, "set p=reject on the platform zone (deploy/dns)")
		return
	}
	a.rep.ok("DMARC at %s: %s", name, rec)
}

func (a *auditDNS) dkim(ctx context.Context, selectors []string) {
	if len(selectors) == 0 {
		a.rep.note("DKIM: no --dkim-selector given, skipped")
		return
	}
	for _, sel := range selectors {
		name := strings.ToLower(strings.TrimSpace(sel)) + "._domainkey." + a.zone
		recs, ok := a.records(ctx, name, "")
		if !ok {
			continue
		}
		if !hasDKIMKey(recs) {
			a.rep.fail("DKIM: no public key at "+name, "publish the selector's key (deploy/dns)")
			continue
		}
		a.rep.ok("DKIM key at %s", name)
	}
}

// hasDKIMKey reports whether one of recs is a DKIM key record with a
// non-empty p= (an empty p= is a revoked key).
func hasDKIMKey(recs []string) bool {
	for _, r := range recs {
		for tag := range strings.SplitSeq(strings.Join(strings.Fields(r), ""), ";") {
			if v, ok := strings.CutPrefix(tag, "p="); ok && v != "" {
				return true
			}
		}
	}
	return false
}

// reportAuthorization checks that the report domain accepts DMARC reports
// for any domain (RFC 7489 §7.1): customer domains publish
// rua=mailto:dmarc+<token>@<report domain>, so receivers query
// <customer domain>._report._dmarc.<report domain>, which the wildcard
// *._report._dmarc.<report domain> answers.
func (a *auditDNS) reportAuthorization(ctx context.Context) {
	name := reportAuthProbe + "._report._dmarc." + a.reportTo
	fix := "publish TXT \"v=DMARC1\" at *._report._dmarc." + a.reportTo + " (deploy/dns); without it receivers drop customer reports"
	recs, ok := a.records(ctx, name, "v=DMARC1")
	if !ok {
		return
	}
	if len(recs) == 0 {
		a.rep.fail("DMARC report authorization: no v=DMARC1 record answers "+name, fix)
		return
	}
	a.rep.ok("DMARC report authorization: *._report._dmarc.%s", a.reportTo)
	a.mx(ctx, a.reportTo, "DMARC report mailbox")
}

// mx checks that domain receives mail.
func (a *auditDNS) mx(ctx context.Context, domain, what string) {
	mxs, err := a.res.LookupMX(ctx, domain)
	if err != nil || len(mxs) == 0 {
		a.rep.fail(what+": no MX record at "+domain, "publish the MX of "+domain+" (deploy/dns)")
		return
	}
	a.rep.ok("%s: %s has %d MX record(s)", what, domain, len(mxs))
}

var stsID = regexp.MustCompile(`(?i)^v=STSv1;\s*id=[a-z0-9]{1,32};?\s*$`)

func (a *auditDNS) mtaSTS(ctx context.Context) {
	name := "_mta-sts." + a.zone
	rec, ok := a.one(ctx, "MTA-STS", name, "v=STSv1", "publish \"v=STSv1; id=<id>\" at "+name+" (deploy/dns)")
	if ok {
		if stsID.MatchString(rec) {
			a.rep.ok("MTA-STS record at %s: %s", name, rec)
		} else {
			a.rep.fail("MTA-STS record at "+name+" is malformed: "+rec, "use \"v=STSv1; id=<1-32 letters or digits>\"")
		}
	}
	a.mtaSTSPolicy(ctx)
}

func (a *auditDNS) mtaSTSPolicy(ctx context.Context) {
	url := "https://mta-sts." + a.zone + "/.well-known/mta-sts.txt"
	fix := "serve the platform policy at " + url + " (the edge role of concord-api)"
	policy, err := a.fetchPolicy(ctx, url)
	if err != nil {
		a.rep.fail("MTA-STS policy "+url+": "+err.Error(), fix)
		return
	}
	if err := checkPolicy(policy); err != nil {
		a.rep.fail("MTA-STS policy "+url+": "+err.Error(), fix)
		return
	}
	a.rep.ok("MTA-STS policy %s: mode %s, max_age %s, %d mx", url, policy["mode"][0], policy["max_age"][0], len(policy["mx"]))
}

func (a *auditDNS) fetchPolicy(ctx context.Context, url string) (map[string][]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("bad URL: %w", err)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, errors.New("fetch failed")
	}
	defer func() { _ = resp.Body.Close() }() //nolint:gosec // close error is not actionable
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d (redirects are not followed, RFC 8461 §3.3)", resp.StatusCode)
	}
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || mt != "text/plain" {
		return nil, errors.New("Content-Type is not text/plain")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPolicyBytes+1))
	if err != nil {
		return nil, errors.New("read failed")
	}
	if len(body) > maxPolicyBytes {
		return nil, errors.New("larger than 64 KiB")
	}
	policy := map[string][]string{}
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if ok {
			k = strings.TrimSpace(k)
			policy[k] = append(policy[k], strings.TrimSpace(v))
		}
	}
	return policy, nil
}

// checkPolicy validates an MTA-STS policy (RFC 8461 §3.2).
func checkPolicy(policy map[string][]string) error {
	if len(policy["version"]) != 1 || policy["version"][0] != "STSv1" {
		return errors.New("version is not STSv1")
	}
	if len(policy["mode"]) != 1 || (policy["mode"][0] != "enforce" && policy["mode"][0] != "testing") {
		return errors.New("mode is not enforce or testing")
	}
	if len(policy["mx"]) == 0 {
		return errors.New("no mx lines")
	}
	if len(policy["max_age"]) != 1 {
		return errors.New("max_age is missing")
	}
	age, err := strconv.ParseInt(policy["max_age"][0], 10, 64)
	if err != nil || age < 86400 || age > 31557600 {
		return errors.New("max_age must be between 86400 (1 day) and 31557600 seconds")
	}
	return nil
}

var tlsRPTRUA = regexp.MustCompile(`(?i);\s*rua\s*=\s*\S+`)

func (a *auditDNS) tlsRPT(ctx context.Context) {
	name := "_smtp._tls." + a.zone
	rec, ok := a.one(ctx, "TLS-RPT", name, "v=TLSRPTv1", "publish \"v=TLSRPTv1; rua=mailto:tlsrpt@"+a.zone+"\" at "+name+" (deploy/dns)")
	if !ok {
		return
	}
	if !tlsRPTRUA.MatchString(rec) {
		a.rep.fail("TLS-RPT at "+name+" has no rua: "+rec, "add rua=mailto:tlsrpt@"+a.zone)
		return
	}
	a.rep.ok("TLS-RPT at %s: %s", name, rec)
	a.mx(ctx, a.zone, "TLS-RPT mailbox")
}

// dnsErrText is a short description of a DNS error.
func dnsErrText(err error) string {
	var dnsErr *net.DNSError
	switch {
	case errors.As(err, &dnsErr) && dnsErr.IsNotFound:
		return "NXDOMAIN"
	case errors.As(err, &dnsErr) && dnsErr.IsTimeout, errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "DNS error"
	}
}
