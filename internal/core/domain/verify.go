package domain

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// checker verifies the records of one plan, memoizing lookups so that a name
// queried by several records is resolved once.
type checker struct {
	r        ports.Resolver
	cfg      Config
	now      time.Time
	mu       sync.Mutex
	txtMemo  map[string]lookupResult[[]string]
	mxMemo   map[string]lookupResult[[]model.MX]
	cnameMem map[string]lookupResult[string]
	srvMemo  map[string]lookupResult[[]model.SRV]
}

type lookupResult[T any] struct {
	v   T
	err error
}

func newChecker(r ports.Resolver, cfg Config, now time.Time) *checker {
	return &checker{
		r: r, cfg: cfg, now: now,
		txtMemo:  map[string]lookupResult[[]string]{},
		mxMemo:   map[string]lookupResult[[]model.MX]{},
		cnameMem: map[string]lookupResult[string]{},
		srvMemo:  map[string]lookupResult[[]model.SRV]{},
	}
}

func memo[T any](mu *sync.Mutex, m map[string]lookupResult[T], name string, fn func() (T, error)) (T, error) {
	mu.Lock()
	if r, ok := m[name]; ok {
		mu.Unlock()
		return r.v, r.err
	}
	mu.Unlock()
	v, err := fn()
	mu.Lock()
	m[name] = lookupResult[T]{v: v, err: err}
	mu.Unlock()
	return v, err
}

func (c *checker) txt(ctx context.Context, name string) ([]string, error) {
	return memo(&c.mu, c.txtMemo, name, func() ([]string, error) { return c.r.LookupTXT(ctx, name) })
}

func (c *checker) mx(ctx context.Context, name string) ([]model.MX, error) {
	return memo(&c.mu, c.mxMemo, name, func() ([]model.MX, error) { return c.r.LookupMX(ctx, name) })
}

func (c *checker) cname(ctx context.Context, name string) (string, error) {
	return memo(&c.mu, c.cnameMem, name, func() (string, error) { return c.r.LookupCNAME(ctx, name) })
}

func (c *checker) srv(ctx context.Context, name string) ([]model.SRV, error) {
	return memo(&c.mu, c.srvMemo, name, func() ([]model.SRV, error) { return c.r.LookupSRV(ctx, name) })
}

// checkAll verifies every record of plan in order.
func (c *checker) checkAll(ctx context.Context, plan []model.DNSRecord) []model.DNSCheck {
	out := make([]model.DNSCheck, 0, len(plan))
	for i := range plan {
		out = append(out, c.check(ctx, plan[i]))
	}
	return out
}

func (c *checker) check(ctx context.Context, rec model.DNSRecord) model.DNSCheck {
	var chk model.DNSCheck
	switch {
	case rec.Purpose == model.DNSDKIM && rec.Type == model.DNSTypeCNAME && rec.DKIMKey != "":
		chk = c.checkDelegatedDKIM(ctx, rec)
	case rec.Purpose == model.DNSOwnership:
		chk = c.checkOwnership(ctx, rec)
	case rec.Type == model.DNSTypeCNAME:
		chk = c.checkCNAME(ctx, rec)
	case rec.Type == model.DNSTypeMX:
		chk = c.checkMX(ctx, rec)
	case rec.Type == model.DNSTypeSRV:
		chk = c.checkSRV(ctx, rec)
	case rec.Purpose == model.DNSSPF:
		chk = c.checkSPF(ctx, rec)
	case rec.Purpose == model.DNSDKIM:
		chk = c.checkDirectDKIM(ctx, rec)
	case rec.Purpose == model.DNSDMARC:
		chk = c.checkDMARC(ctx, rec)
	default:
		chk = c.checkTXT(ctx, rec, txtMatcher(rec))
	}
	chk.Record = rec
	chk.CheckedAt = c.now
	if chk.Status == model.DNSCheckVerified {
		chk.Fix = ""
	}
	return chk
}

// txtMatcher is how the value of a TXT record is compared: BIMI, MTA-STS and
// TLS-RPT records by their own rules, every other record exactly.
func txtMatcher(rec model.DNSRecord) func(string) bool {
	switch rec.Purpose {
	case model.DNSBIMI:
		return bimiMatches(rec.Value)
	case model.DNSMTASTS:
		return mtastsMatches(rec.Value)
	case model.DNSTLSRPT:
		return prefixMatches("v=TLSRPTv1")
	default:
		return exactMatches(rec.Value)
	}
}

// lookupFailure converts a lookup error into a check result.
func lookupFailure(rec model.DNSRecord, err error) model.DNSCheck {
	if errors.Is(err, model.ErrNotFound) {
		return model.DNSCheck{Status: model.DNSCheckMissing, Fix: publishFix(rec)}
	}
	var inconsistent *model.InconsistentError
	if errors.As(err, &inconsistent) {
		return model.DNSCheck{Status: model.DNSCheckMismatch, Fix: inconsistentFix(rec, inconsistent.Servers)}
	}
	return model.DNSCheck{
		Status: model.DNSCheckError,
		Fix:    fmt.Sprintf("The DNS lookup of %s failed temporarily. Check that the domain's nameservers answer, then verify again.", rec.Name),
	}
}

// inconsistentFix explains that the zone's nameservers disagree about a
// record (a secondary that is stale or out of sync), and which ones differ.
func inconsistentFix(rec model.DNSRecord, servers []string) string {
	return fmt.Sprintf("The nameservers of your zone do not give the same answer for %s: %s differ from the others. "+
		"Make every nameserver serve the same records (check that your DNS provider's nameservers are in sync and that no old nameserver is still listed at your registrar), then verify again.",
		rec.Name, strings.Join(servers, ", "))
}

func publishFix(rec model.DNSRecord) string {
	if rec.Type == model.DNSTypeMX {
		return fmt.Sprintf("Add an MX record at %s with priority %d pointing to %s.", rec.Name, rec.Priority, rec.Value)
	}
	if rec.Type == model.DNSTypeSRV {
		return fmt.Sprintf("Add an SRV record at %s with priority %d and the value %q (weight, port, target).", rec.Name, rec.Priority, rec.Value)
	}
	return fmt.Sprintf("Add a %s record at %s with the value %q.", rec.Type, rec.Name, rec.Value)
}

func replaceFix(rec model.DNSRecord) string {
	return fmt.Sprintf("Change the %s record at %s to the value %q.", rec.Type, rec.Name, rec.Value)
}

func (c *checker) checkTXT(ctx context.Context, rec model.DNSRecord, match func(string) bool) model.DNSCheck {
	values, err := c.txt(ctx, rec.Name)
	if err != nil {
		return lookupFailure(rec, err)
	}
	if slices.ContainsFunc(values, match) {
		return model.DNSCheck{Status: model.DNSCheckVerified, Observed: values}
	}
	return model.DNSCheck{Status: model.DNSCheckMismatch, Observed: values, Fix: publishFix(rec)}
}

// checkOwnership verifies the ownership record in either form: the TXT
// concord-verify=<token> at _concord.<name>, or a CNAME there to
// <token>.<OwnershipZone>. A CNAME to any other target is a mismatch; the
// platform zone only has to answer addresses below the zone (a wildcard),
// because only the target name is compared.
func (c *checker) checkOwnership(ctx context.Context, rec model.DNSRecord) model.DNSCheck {
	want := c.cfg.OwnershipCNAMETarget(strings.TrimPrefix(rec.Value, verifyPrefix))
	fix := fmt.Sprintf("Add a TXT record at %s with the value %q, or a CNAME record at %s with the value %q.", rec.Name, rec.Value, rec.Name, want)
	values, txtErr := c.txt(ctx, rec.Name)
	if txtErr == nil && slices.ContainsFunc(values, exactMatches(rec.Value)) {
		return model.DNSCheck{Status: model.DNSCheckVerified, Observed: values}
	}
	if txtErr != nil && !errors.Is(txtErr, model.ErrNotFound) {
		return lookupFailure(rec, txtErr)
	}
	target, err := c.cname(ctx, rec.Name)
	switch {
	case err == nil && strings.EqualFold(strings.TrimSuffix(target, "."), want):
		return model.DNSCheck{Status: model.DNSCheckVerified, Observed: []string{target}}
	case err == nil:
		return model.DNSCheck{Status: model.DNSCheckMismatch, Observed: []string{target}, Fix: fix}
	case !errors.Is(err, model.ErrNotFound):
		return lookupFailure(rec, err)
	case txtErr == nil:
		return model.DNSCheck{Status: model.DNSCheckMismatch, Observed: values, Fix: fix}
	default:
		return model.DNSCheck{Status: model.DNSCheckMissing, Fix: fix}
	}
}

// checkDirectDKIM verifies a DKIM key published as a TXT record. A CNAME at
// the name instead (the customer delegated it, but the domain publishes
// directly) is a mismatch that says how to resolve it.
func (c *checker) checkDirectDKIM(ctx context.Context, rec model.DNSRecord) model.DNSCheck {
	chk := c.checkTXT(ctx, rec, dkimMatches(rec.Value))
	if chk.Status == model.DNSCheckVerified || chk.Status == model.DNSCheckError {
		return chk
	}
	target, err := c.cname(ctx, rec.Name)
	if err != nil {
		return chk
	}
	chk.Status = model.DNSCheckMismatch
	chk.Fix = fmt.Sprintf("%s is a CNAME to %s, but this domain publishes its DKIM keys directly. "+
		"Either remove the CNAME and add a TXT record there with the value %q, or switch the domain to delegated DKIM (dkim_mode \"delegated\") and keep the CNAME.",
		rec.Name, target, rec.Value)
	return chk
}

// checkDelegatedDKIM verifies a delegated DKIM selector: the customer's
// CNAME must point into Concord's _dk zone, and the key found through it
// must be the one in the plan (a stale or missing key is Concord's to
// repair, and the check says so). A TXT record where the CNAME belongs is a
// mismatch: a CNAME cannot share its name with other records.
func (c *checker) checkDelegatedDKIM(ctx context.Context, rec model.DNSRecord) model.DNSCheck {
	if _, err := c.cname(ctx, rec.Name); err != nil {
		if !errors.Is(err, model.ErrNotFound) {
			return lookupFailure(rec, err)
		}
		values, txtErr := c.txt(ctx, rec.Name)
		switch {
		case txtErr == nil:
			return model.DNSCheck{
				Status: model.DNSCheckMismatch, Observed: values,
				Fix: fmt.Sprintf("%s holds a TXT record, but this domain delegates its DKIM keys. Remove the TXT record and add a CNAME record at %s with the value %q, "+
					"so Concord can rotate the key without a change in your DNS.", rec.Name, rec.Name, rec.Value),
			}
		case errors.Is(txtErr, model.ErrNotFound):
			return lookupFailure(rec, err)
		default:
			return lookupFailure(rec, txtErr)
		}
	}
	if chk := c.checkCNAME(ctx, rec); chk.Status != model.DNSCheckVerified {
		return chk
	}
	values, err := c.txt(ctx, rec.Name)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return model.DNSCheck{
			Status: model.DNSCheckMissing,
			Fix: fmt.Sprintf("The CNAME at %s is right, but Concord's key record at %s is not published yet. Concord publishes it automatically; verify again in a few minutes.",
				rec.Name, rec.Value),
		}
	case err != nil:
		return lookupFailure(rec, err)
	case slices.ContainsFunc(values, dkimMatches(rec.DKIMKey)):
		return model.DNSCheck{Status: model.DNSCheckVerified, Observed: values}
	default:
		return model.DNSCheck{
			Status: model.DNSCheckMismatch, Observed: values,
			Fix: fmt.Sprintf("The key served through the CNAME at %s is not the key Concord signs with (a stale record, or a cache that has not expired). Concord repairs its own record automatically; verify again in a few minutes.",
				rec.Name),
		}
	}
}

func exactMatches(want string) func(string) bool {
	return func(got string) bool { return strings.TrimSpace(got) == want }
}

func prefixMatches(prefix string) func(string) bool {
	return func(got string) bool {
		got = strings.TrimSpace(got)
		return len(got) >= len(prefix) && strings.EqualFold(got[:len(prefix)], prefix)
	}
}

// dkimMatches compares the k= and p= tags of a published DKIM record with the
// expected value, ignoring whitespace inside p= (long keys are often split).
func dkimMatches(want string) func(string) bool {
	wantTags := parseTags(want)
	return func(got string) bool {
		tags := parseTags(got)
		if strings.Join(strings.Fields(tags["p"]), "") != wantTags["p"] {
			return false
		}
		k := tags["k"]
		if k == "" {
			k = "rsa"
		}
		return strings.EqualFold(k, wantTags["k"])
	}
}

// parseTags parses a DKIM/DMARC tag list "a=b; c=d" (names lower-cased).
func parseTags(s string) map[string]string {
	out := map[string]string{}
	for part := range strings.SplitSeq(s, ";") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		if _, dup := out[k]; !dup && k != "" {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

func (c *checker) checkCNAME(ctx context.Context, rec model.DNSRecord) model.DNSCheck {
	target, err := c.cname(ctx, rec.Name)
	if err != nil {
		return lookupFailure(rec, err)
	}
	observed := []string{target}
	target = strings.TrimSuffix(target, ".")
	if strings.EqualFold(target, rec.Value) {
		return model.DNSCheck{Status: model.DNSCheckVerified, Observed: observed}
	}
	// Resolvers such as the system one follow the whole chain and return the
	// final canonical name. When the platform target is itself a CNAME (for
	// example to a load balancer), the customer's record is right when both
	// chains end at the same name.
	if final, err := c.cname(ctx, rec.Value); err == nil && strings.EqualFold(strings.TrimSuffix(final, "."), target) {
		return model.DNSCheck{Status: model.DNSCheckVerified, Observed: observed}
	}
	return model.DNSCheck{Status: model.DNSCheckMismatch, Observed: observed, Fix: replaceFix(rec)}
}

func (c *checker) checkMX(ctx context.Context, rec model.DNSRecord) model.DNSCheck {
	records, err := c.mx(ctx, rec.Name)
	if err != nil {
		return lookupFailure(rec, err)
	}
	observed := make([]string, 0, len(records))
	found := false
	for _, m := range records {
		observed = append(observed, fmt.Sprintf("%d %s", m.Preference, m.Host))
		found = found || strings.EqualFold(strings.TrimSuffix(m.Host, "."), rec.Value)
	}
	if found {
		return model.DNSCheck{Status: model.DNSCheckVerified, Observed: observed}
	}
	return model.DNSCheck{Status: model.DNSCheckMismatch, Observed: observed, Fix: publishFix(rec)}
}

// checkSRV verifies an SRV record: one of the records at the name must have
// the expected priority, weight, port and target (the target compared
// without case or trailing dot).
func (c *checker) checkSRV(ctx context.Context, rec model.DNSRecord) model.DNSCheck {
	records, err := c.srv(ctx, rec.Name)
	if err != nil {
		return lookupFailure(rec, err)
	}
	observed := make([]string, 0, len(records))
	found := false
	for _, srv := range records {
		value := model.FormatSRVValue(srv.Weight, srv.Port, srv.Target)
		observed = append(observed, fmt.Sprintf("%d %s", srv.Priority, value))
		found = found || (srv.Priority == rec.Priority && model.SameSRV(value, rec.Value))
	}
	if found {
		return model.DNSCheck{Status: model.DNSCheckVerified, Observed: observed}
	}
	return model.DNSCheck{Status: model.DNSCheckMismatch, Observed: observed, Fix: publishFix(rec)}
}

func (c *checker) checkSPF(ctx context.Context, rec model.DNSRecord) model.DNSCheck {
	values, err := c.txt(ctx, rec.Name)
	if err != nil {
		return lookupFailure(rec, err)
	}
	var spf []string
	for _, v := range values {
		if hasSPFVersion(v) {
			spf = append(spf, v)
		}
	}
	mismatch := func(fix string) model.DNSCheck {
		return model.DNSCheck{Status: model.DNSCheckMismatch, Observed: spf, Fix: fix}
	}
	switch len(spf) {
	case 0:
		return model.DNSCheck{Status: model.DNSCheckMissing, Observed: spf, Fix: publishFix(rec)}
	case 1:
	default:
		return mismatch(fmt.Sprintf("%s has %d SPF records; a domain may have only one. Merge them into a single TXT record that contains include:%s.",
			rec.Name, len(spf), c.cfg.SPFInclude))
	}
	parsed, err := parseSPF(spf[0])
	if err != nil {
		return mismatch(fmt.Sprintf("The SPF record at %s is not valid SPF syntax. Replace it with %q.", rec.Name, rec.Value))
	}
	if !parsed.includes(c.cfg.SPFInclude) {
		return mismatch(fmt.Sprintf("Add include:%s to the SPF record at %s, before the all mechanism: %q.",
			c.cfg.SPFInclude, rec.Name, withInclude(spf[0], c.cfg.SPFInclude)))
	}
	if parsed.passAll() {
		return mismatch(fmt.Sprintf("The SPF record at %s ends in +all, which lets anyone send as the domain. Use ~all or -all.", rec.Name))
	}
	counter := &spfCounter{r: c.r}
	switch err := counter.count(ctx, parsed); {
	case err == nil:
		return model.DNSCheck{Status: model.DNSCheckVerified, Observed: spf}
	case errors.Is(err, errSPFTooMany):
		return mismatch(fmt.Sprintf("The SPF record at %s needs more than %d DNS lookups (RFC 7208). Remove includes you no longer use or replace them with ip4:/ip6: ranges.",
			rec.Name, MaxSPFLookups))
	case errors.Is(err, errSPFNone), errors.Is(err, errSPFMultiple), errors.Is(err, errSPFSyntax):
		return mismatch(fmt.Sprintf("The SPF record at %s includes a domain whose SPF record is missing, duplicated or invalid (%v). Fix or remove that include.",
			rec.Name, err))
	default:
		return model.DNSCheck{
			Status: model.DNSCheckError, Observed: spf,
			Fix: fmt.Sprintf("A DNS lookup needed to evaluate the SPF record at %s failed temporarily. Verify again later.", rec.Name),
		}
	}
}

var dmarcPolicies = []string{"none", "quarantine", "reject"}

func (c *checker) checkDMARC(ctx context.Context, rec model.DNSRecord) model.DNSCheck {
	values, err := c.txt(ctx, rec.Name)
	if err != nil {
		return lookupFailure(rec, err)
	}
	var dmarc []string
	for _, v := range values {
		if tags := parseTags(v); strings.EqualFold(tags["v"], "DMARC1") && strings.HasPrefix(strings.TrimSpace(v), "v=") {
			dmarc = append(dmarc, v)
		}
	}
	switch len(dmarc) {
	case 0:
		return model.DNSCheck{Status: model.DNSCheckMissing, Observed: values, Fix: publishFix(rec)}
	case 1:
	default:
		return model.DNSCheck{
			Status: model.DNSCheckMismatch, Observed: dmarc,
			Fix: fmt.Sprintf("%s has %d DMARC records; keep exactly one, for example %q.", rec.Name, len(dmarc), rec.Value),
		}
	}
	if p := strings.ToLower(parseTags(dmarc[0])["p"]); !slices.Contains(dmarcPolicies, p) {
		return model.DNSCheck{
			Status: model.DNSCheckMismatch, Observed: dmarc,
			Fix: fmt.Sprintf("The DMARC record at %s needs a policy tag p=none, p=quarantine or p=reject, for example %q.", rec.Name, rec.Value),
		}
	}
	return model.DNSCheck{Status: model.DNSCheckVerified, Observed: dmarc}
}

// nextStatus returns the domain status after a verification: pending and
// degraded_dns domains become active when every required record verifies;
// an active domain becomes degraded_dns when a required record is missing or
// wrong (temporary lookup errors never degrade it). Paused and suspended
// domains keep their status.
func nextStatus(current model.DomainStatus, checks []model.DNSCheck) model.DomainStatus {
	allVerified, broken := true, false
	for i := range checks {
		if !checks[i].Record.Required {
			continue
		}
		switch checks[i].Status {
		case model.DNSCheckVerified:
		case model.DNSCheckMissing, model.DNSCheckMismatch:
			allVerified, broken = false, true
		default:
			allVerified = false
		}
	}
	switch current {
	case model.DomainPending, model.DomainDegradedDNS:
		if allVerified {
			return model.DomainActive
		}
	case model.DomainActive:
		if broken {
			return model.DomainDegradedDNS
		}
	default:
	}
	return current
}
