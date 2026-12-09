package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// SPF limits (RFC 7208 §4.6.4).
const (
	// MaxSPFLookups is the maximum number of DNS-querying terms.
	MaxSPFLookups = 10
	maxSPFLen     = 4096
	maxSPFTerms   = 256
)

var (
	errSPFSyntax   = errors.New("spf: syntax error")
	errSPFTooMany  = errors.New("spf: more than 10 DNS lookups")
	errSPFNone     = errors.New("spf: no SPF record")
	errSPFMultiple = errors.New("spf: more than one SPF record")
)

// spfTerm is one mechanism or modifier.
type spfTerm struct {
	// qualifier is '+', '-', '~' or '?' for mechanisms; 0 for modifiers.
	qualifier byte
	// name is the lower-case mechanism or modifier name.
	name string
	// value is the domain-spec or argument after ':' or '='.
	value string
	// modifier reports a name=value term.
	modifier bool
}

type spfRecord struct {
	terms []spfTerm
}

var spfMechanisms = map[string]bool{
	"all": true, "include": true, "a": true, "mx": true, "ptr": true, "ip4": true, "ip6": true, "exists": true,
}

// IsSPF reports whether a TXT value is an SPF record (RFC 7208 §4.5: it
// starts with "v=spf1" followed by a space or nothing).
func IsSPF(txt string) bool { return hasSPFVersion(txt) }

// hasSPFVersion reports whether txt starts with the "v=spf1" version tag
// followed by a space or the end.
func hasSPFVersion(txt string) bool {
	t := strings.TrimSpace(txt)
	return len(t) >= 6 && strings.EqualFold(t[:6], "v=spf1") && (len(t) == 6 || t[6] == ' ')
}

// parseSPF parses an SPF record into its terms.
func parseSPF(rec string) (spfRecord, error) {
	if len(rec) > maxSPFLen || !hasSPFVersion(rec) {
		return spfRecord{}, errSPFSyntax
	}
	fields := strings.Fields(rec)[1:]
	if len(fields) > maxSPFTerms {
		return spfRecord{}, errSPFSyntax
	}
	out := spfRecord{terms: make([]spfTerm, 0, len(fields))}
	for _, f := range fields {
		t, err := parseSPFTerm(f)
		if err != nil {
			return spfRecord{}, err
		}
		out.terms = append(out.terms, t)
	}
	return out, nil
}

func parseSPFTerm(field string) (spfTerm, error) {
	// A modifier is name=value where name contains no ':' or '/'.
	if i := strings.IndexByte(field, '='); i > 0 && !strings.ContainsAny(field[:i], ":/") {
		name := strings.ToLower(field[:i])
		if !validSPFName(name) {
			return spfTerm{}, errSPFSyntax
		}
		return spfTerm{name: name, value: field[i+1:], modifier: true}, nil
	}
	term := spfTerm{qualifier: '+'}
	if strings.ContainsRune("+-~?", rune(field[0])) {
		term.qualifier = field[0]
		field = field[1:]
	}
	end := strings.IndexAny(field, ":/")
	if end < 0 {
		end = len(field)
	}
	term.name = strings.ToLower(field[:end])
	if !spfMechanisms[term.name] {
		return spfTerm{}, errSPFSyntax
	}
	if end < len(field) && field[end] == ':' {
		term.value = field[end+1:]
		if term.value == "" {
			return spfTerm{}, errSPFSyntax
		}
	}
	switch term.name {
	case "include", "exists", "ip4", "ip6":
		if term.value == "" {
			return spfTerm{}, errSPFSyntax
		}
	case "all":
		if end != len(field) {
			return spfTerm{}, errSPFSyntax
		}
	default:
	}
	return term, nil
}

func validSPFName(name string) bool {
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' && c != '.' {
			return false
		}
	}
	return true
}

// includes reports whether the record has include:<domain>.
func (r spfRecord) includes(domain string) bool {
	for _, t := range r.terms {
		if !t.modifier && t.name == "include" && strings.EqualFold(strings.TrimSuffix(t.value, "."), domain) {
			return true
		}
	}
	return false
}

// passAll reports whether the record ends in "+all" (anyone may send).
func (r spfRecord) passAll() bool {
	for _, t := range r.terms {
		if !t.modifier && t.name == "all" && t.qualifier == '+' {
			return true
		}
	}
	return false
}

func (r spfRecord) redirect() string {
	for _, t := range r.terms {
		if t.modifier && t.name == "redirect" {
			return t.value
		}
	}
	return ""
}

func (r spfRecord) hasAll() bool {
	for _, t := range r.terms {
		if !t.modifier && t.name == "all" {
			return true
		}
	}
	return false
}

// withInclude returns the record text with include:<domain> inserted before
// the all mechanism (or appended), for fix instructions.
func withInclude(rec, domain string) string {
	fields := strings.Fields(rec)
	out := make([]string, 0, len(fields)+1)
	inserted := false
	for _, f := range fields {
		low := strings.ToLower(strings.TrimLeft(f, "+-~?"))
		if !inserted && (low == "all" || strings.HasPrefix(low, "redirect=")) {
			out = append(out, "include:"+domain)
			inserted = true
		}
		out = append(out, f)
	}
	if !inserted {
		out = append(out, "include:"+domain)
	}
	return strings.Join(out, " ")
}

// spfCounter counts the DNS-querying terms of an SPF record, following
// include and redirect through a resolver (RFC 7208 §4.6.4).
type spfCounter struct {
	r       ports.Resolver
	lookups int
}

// count adds the lookups of rec and of every record it includes. It stops
// with errSPFTooMany as soon as the limit is exceeded, which also bounds the
// recursion.
func (c *spfCounter) count(ctx context.Context, rec spfRecord) error {
	for _, t := range rec.terms {
		if t.modifier {
			continue
		}
		switch t.name {
		case "a", "mx", "ptr", "exists":
			if err := c.add(); err != nil {
				return err
			}
		case "include":
			if err := c.follow(ctx, t.value); err != nil {
				return err
			}
		default:
		}
	}
	// redirect is ignored when the record has an all mechanism.
	if target := rec.redirect(); target != "" && !rec.hasAll() {
		return c.follow(ctx, target)
	}
	return nil
}

func (c *spfCounter) add() error {
	c.lookups++
	if c.lookups > MaxSPFLookups {
		return errSPFTooMany
	}
	return nil
}

func (c *spfCounter) follow(ctx context.Context, target string) error {
	if err := c.add(); err != nil {
		return err
	}
	if strings.Contains(target, "%") {
		return nil // macros expand per message; the term is counted, not followed
	}
	rec, err := fetchSPF(ctx, c.r, target)
	if err != nil {
		return err
	}
	return c.count(ctx, rec)
}

// fetchSPF looks up and parses the single SPF record of name.
func fetchSPF(ctx context.Context, r ports.Resolver, name string) (spfRecord, error) {
	txt, err := r.LookupTXT(ctx, strings.TrimSuffix(name, "."))
	if errors.Is(err, model.ErrNotFound) {
		return spfRecord{}, fmt.Errorf("%w at %s", errSPFNone, name)
	}
	if err != nil {
		return spfRecord{}, fmt.Errorf("spf lookup: %w", err)
	}
	var found []string
	for _, v := range txt {
		if hasSPFVersion(v) {
			found = append(found, v)
		}
	}
	switch len(found) {
	case 0:
		return spfRecord{}, fmt.Errorf("%w at %s", errSPFNone, name)
	case 1:
		rec, err := parseSPF(found[0])
		if err != nil {
			return spfRecord{}, fmt.Errorf("%w at %s", err, name)
		}
		return rec, nil
	default:
		return spfRecord{}, fmt.Errorf("%w at %s", errSPFMultiple, name)
	}
}
