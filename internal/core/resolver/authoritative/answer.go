package authoritative

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/miekg/dns"

	"github.com/meghrazchi/concord/internal/core/model"
)

// answer is what one nameserver says about a name, reduced to the part the
// comparison and the caller need.
type answer struct {
	// absent: the name or the record type does not exist (NXDOMAIN, or
	// NOERROR without data).
	absent bool
	// continueAt, when set, is the name the answer's CNAME chain ends at
	// without data for the asked type: the lookup goes on there, in
	// whichever zone holds it.
	continueAt string
	// records are the records of the asked type at the end of the chain
	// that the server's answer section holds.
	records []dns.RR
	// signature identifies the answer for comparison between servers; two
	// servers agree when their signatures are equal.
	signature string
}

// parseAnswer reduces a validated response for (name, qtype) to an answer.
// The server must be authoritative (AA) and answer with NOERROR or NXDOMAIN;
// anything else (SERVFAIL, REFUSED, a referral, a lame server) is a failure
// of that server, not an answer.
func parseAnswer(resp *dns.Msg, name string, qtype uint16) (*answer, error) {
	switch resp.Rcode {
	case dns.RcodeSuccess, dns.RcodeNameError:
	default:
		return nil, fmt.Errorf("%w (%s)", errServerRcode, dns.RcodeToString[resp.Rcode])
	}
	if !resp.Authoritative {
		return nil, errNotAuthority
	}
	owner := dns.CanonicalName(name)
	var chain []string
	var records []dns.RR
	for range maxRecordsPerSection {
		records = recordsAt(resp.Answer, owner, qtype)
		if len(records) > 0 || qtype == dns.TypeCNAME {
			break
		}
		target := cnameTarget(resp.Answer, owner)
		if target == "" || slices.Contains(chain, target) || target == dns.CanonicalName(name) {
			break
		}
		chain = append(chain, target)
		owner = target
	}
	ans := &answer{records: records}
	switch {
	case len(records) > 0:
	case len(chain) > 0:
		ans.continueAt = owner
	default:
		ans.absent = true
	}
	ans.signature = signatureOf(ans, chain)
	return ans, nil
}

// recordsAt returns the records of qtype owned by owner.
func recordsAt(section []dns.RR, owner string, qtype uint16) []dns.RR {
	var out []dns.RR
	for _, rr := range section {
		header := rr.Header()
		if header.Class == dns.ClassINET && header.Rrtype == qtype && dns.CanonicalName(header.Name) == owner {
			out = append(out, rr)
		}
	}
	return out
}

// cnameTarget returns the canonical target of the CNAME owned by owner ("" when
// there is none).
func cnameTarget(section []dns.RR, owner string) string {
	for _, rr := range recordsAt(section, owner, dns.TypeCNAME) {
		if cname, ok := rr.(*dns.CNAME); ok {
			return dns.CanonicalName(cname.Target)
		}
	}
	return ""
}

// signatureOf renders the comparable form of an answer: its kind, the CNAME
// chain inside the answer, and the record data without TTLs (servers may
// legitimately count TTLs down at different rates), sorted.
func signatureOf(ans *answer, chain []string) string {
	switch {
	case ans.absent:
		return "absent"
	case ans.continueAt != "":
		return "continue:" + strings.Join(chain, ">")
	}
	data := make([]string, 0, len(ans.records))
	for _, rr := range ans.records {
		data = append(data, recordData(rr))
	}
	slices.Sort(data)
	return "data:" + strings.Join(chain, ">") + "|" + strings.Join(slices.Compact(data), "\n")
}

// recordData is the rdata of rr as text, names lower-cased.
func recordData(record dns.RR) string {
	switch v := record.(type) {
	case *dns.TXT:
		return strings.Join(v.Txt, "")
	case *dns.CNAME:
		return dns.CanonicalName(v.Target)
	case *dns.MX:
		return fmt.Sprintf("%d %s", v.Preference, dns.CanonicalName(v.Mx))
	case *dns.SRV:
		return fmt.Sprintf("%d %d %d %s", v.Priority, v.Weight, v.Port, dns.CanonicalName(v.Target))
	}
	return strings.TrimPrefix(record.String(), record.Header().String())
}

// serverResult is the outcome of asking one nameserver.
type serverResult struct {
	host string
	ans  *answer
	err  error
}

// consensus compares what the nameservers said:
//   - no server answered: errAllFailed;
//   - the answers differ: *model.InconsistentError naming the servers that
//     differ from the majority;
//   - otherwise the common answer, and partial is true when some servers
//     failed.
func consensus(results []serverResult) (ans *answer, partial bool, err error) {
	bySignature := map[string][]string{}
	firstOf := map[string]*answer{}
	var order []string
	failed := 0
	for _, res := range results {
		if res.err != nil {
			failed++
			continue
		}
		if _, seen := bySignature[res.ans.signature]; !seen {
			order = append(order, res.ans.signature)
			firstOf[res.ans.signature] = res.ans
		}
		bySignature[res.ans.signature] = append(bySignature[res.ans.signature], res.host)
	}
	switch len(order) {
	case 0:
		for _, res := range results {
			if errors.Is(res.err, errBudget) {
				return nil, false, errBudget
			}
		}
		return nil, false, errAllFailed
	case 1:
		return firstOf[order[0]], failed > 0, nil
	}
	return nil, false, &model.InconsistentError{Servers: minority(bySignature, order)}
}

// minority returns the hosts outside the largest group of agreeing servers
// (the group seen first wins a tie), sorted.
func minority(bySignature map[string][]string, order []string) []string {
	largest := order[0]
	for _, sig := range order[1:] {
		if len(bySignature[sig]) > len(bySignature[largest]) {
			largest = sig
		}
	}
	var out []string
	for _, sig := range order {
		if sig != largest {
			out = append(out, bySignature[sig]...)
		}
	}
	slices.Sort(out)
	return out
}
