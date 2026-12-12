package domain

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Conflict and skip reason codes of an apply (model.DNSApplyChange.Reason).
const (
	ReasonSPFMultiple     = "spf_multiple"
	ReasonSPFInvalid      = "spf_invalid"
	ReasonSPFPassAll      = "spf_pass_all"
	ReasonSPFTooMany      = "spf_too_many_lookups"
	ReasonSPFUnverifiable = "spf_lookup_failed"
	ReasonDMARCMultiple   = "dmarc_multiple"
	ReasonDMARCInvalid    = "dmarc_invalid"
	ReasonCNAMEAtName     = "cname_at_name"
	ReasonNameInUse       = "name_in_use"
	ReasonOptional        = "optional_not_applied"
)

// SPFMerge is the outcome of merging the platform include into a name's
// existing TXT records.
type SPFMerge struct {
	// Action is create (no SPF record), update (include added),
	// unchanged (already included) or conflict (left alone).
	Action model.DNSApplyAction
	// Value is the SPF record to publish; empty on conflict.
	Value string
	// Previous is the existing SPF record; empty when there was none.
	Previous string
	// Reason is the conflict code (empty otherwise).
	Reason string
	// Detail explains a conflict.
	Detail string
}

// MergeSPF merges include:<include> into the SPF record among txt (every TXT
// value at the name). It never produces a second SPF record and never
// rewrites a record it cannot parse: zero records give a new one, one record
// without the include gets it inserted before its all or redirect term, and
// anything else (several records, invalid syntax, +all) is a conflict the
// customer must resolve. Lookup counting is separate (Service.MergeSPF).
func MergeSPF(txt []string, include string) SPFMerge {
	include = strings.ToLower(strings.TrimSuffix(include, "."))
	var spf []string
	for _, v := range txt {
		if hasSPFVersion(v) {
			spf = append(spf, v)
		}
	}
	switch len(spf) {
	case 0:
		return SPFMerge{Action: model.DNSApplyCreate, Value: "v=spf1 include:" + include + " ~all"}
	case 1:
	default:
		return SPFMerge{
			Action: model.DNSApplyConflict, Reason: ReasonSPFMultiple,
			Detail: fmt.Sprintf("The name has %d SPF records; a domain may have only one. Merge them into one record that contains include:%s.", len(spf), include),
		}
	}
	prev := spf[0]
	conflict := func(reason, detail string) SPFMerge {
		return SPFMerge{Action: model.DNSApplyConflict, Previous: prev, Reason: reason, Detail: detail}
	}
	parsed, err := parseSPF(prev)
	if err != nil {
		return conflict(ReasonSPFInvalid, "The existing SPF record is not valid SPF syntax, so it was left unchanged. Fix it, then apply again.")
	}
	if parsed.passAll() {
		return conflict(ReasonSPFPassAll, "The existing SPF record ends in +all, which lets anyone send as the domain. Change it to ~all or -all, then apply again.")
	}
	if parsed.includes(include) {
		return SPFMerge{Action: model.DNSApplyUnchanged, Value: prev, Previous: prev}
	}
	merged := withInclude(strings.Join(strings.Fields(prev), " "), include)
	if p, err := parseSPF(merged); err != nil || !p.includes(include) {
		return conflict(ReasonSPFInvalid, "The include could not be added to the existing SPF record without changing its meaning. Add include:"+include+" by hand.")
	}
	return SPFMerge{Action: model.DNSApplyUpdate, Value: merged, Previous: prev}
}

// MergeSPF merges the platform include into txt and, when it would write,
// checks that the result stays within the RFC 7208 limit of 10 DNS lookups
// (through the service's resolver). A record over the limit, or one whose
// lookups cannot be counted now, becomes a conflict: nothing is written.
func (s *Service) MergeSPF(ctx context.Context, txt []string) SPFMerge {
	merged := MergeSPF(txt, s.cfg.SPFInclude)
	if merged.Action != model.DNSApplyCreate && merged.Action != model.DNSApplyUpdate {
		return merged
	}
	parsed, err := parseSPF(merged.Value)
	if err == nil && s.resolver != nil {
		err = (&spfCounter{r: s.resolver}).count(ctx, parsed)
	}
	switch {
	case err == nil && s.resolver != nil:
		return merged
	case errors.Is(err, errSPFTooMany):
		return SPFMerge{
			Action: model.DNSApplyConflict, Previous: merged.Previous, Reason: ReasonSPFTooMany,
			Detail: fmt.Sprintf("Adding include:%s would make the SPF record need more than %d DNS lookups. Remove includes you no longer use, then apply again.",
				s.cfg.SPFInclude, MaxSPFLookups),
		}
	default:
		return SPFMerge{
			Action: model.DNSApplyConflict, Previous: merged.Previous, Reason: ReasonSPFUnverifiable,
			Detail: "The DNS lookups of the merged SPF record could not be counted now, so it was not written. Apply again later.",
		}
	}
}

// Plan returns a domain and its DNS plan. It is a platform operation for
// use cases that check the principal themselves (no scope check).
func (s *Service) Plan(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, []model.DNSRecord, error) {
	return s.planOf(ctx, orgID, id)
}

// ApplyPlan returns a domain, its DNS plan and the records of its erased
// DKIM keys (Config.Withdrawn), which an apply removes from the zone. It
// is a platform operation for use cases that check the principal
// themselves (no scope check).
func (s *Service) ApplyPlan(ctx context.Context, orgID model.OrgID, id model.DomainID) (d model.Domain, plan, withdraw []model.DNSRecord, err error) {
	d, keys, err := s.loadKeys(ctx, orgID, id)
	if err != nil {
		return model.Domain{}, nil, nil, err
	}
	plan, err = s.planFor(ctx, d, keys)
	if err != nil {
		return model.Domain{}, nil, nil, err
	}
	return d, plan, s.cfg.Withdrawn(d, keys), nil
}

// ZoneDiff is what applying a DNS plan to a zone does: one change per plan
// record, and the exact records to delete (first) and append.
type ZoneDiff struct {
	// Changes has one entry per plan record, in plan order.
	Changes []model.DNSApplyChange
	// Delete are exact existing records to remove, all Concord-owned or the
	// SPF record being replaced by its merge.
	Delete []model.ZoneRecord
	// Append are the records to add.
	Append []model.ZoneRecord
}

// Applied purposes. MX, MTA-STS, TLS-RPT and the mail-client records change how the customer
// receives mail, the tracking host decides where its links point and BIMI is the customer's brand statement; none is published automatically.
func applied(p model.DNSRecordPurpose) bool {
	switch p {
	case model.DNSOwnership, model.DNSSPF, model.DNSDKIM, model.DNSReturnPath, model.DNSDMARC:
		return true
	default:
		return false
	}
}

// Diff compares plan with the zone's records and returns the changes. It
// only ever deletes:
//
//   - stale ownership tokens (TXT values starting "concord-verify=") at
//     _concord.<domain>;
//   - DKIM key records (TXT values with a p= tag) at Concord's own selector
//     names, when none of them holds the current key;
//   - the records of withdrawn DKIM keys (Config.Withdrawn: erased keys at
//     Concord's own retired selectors), only where the TXT value holds
//     exactly that key, and never at a name the plan publishes;
//   - a CNAME at the return-path host that points elsewhere;
//   - the single SPF record it replaces with its merge.
//
// Every other record at those names, and every other name, is left alone.
// Records that would need anything else are conflicts.
//
// Changes has one entry per plan record; the deletions of withdrawn records
// are only in Delete.
func (s *Service) Diff(ctx context.Context, plan, withdraw []model.DNSRecord, zone []model.ZoneRecord) ZoneDiff {
	byName := map[string][]model.ZoneRecord{}
	for _, r := range zone {
		n := strings.ToLower(strings.TrimSuffix(r.Name, "."))
		byName[n] = append(byName[n], r)
	}
	var d ZoneDiff
	planned := map[string]bool{}
	for i := range plan {
		planned[strings.ToLower(plan[i].Name)] = true
		d.add(s.diffRecord(ctx, plan[i], byName[strings.ToLower(plan[i].Name)]))
	}
	for i := range withdraw {
		d.Delete = append(d.Delete, withdrawn(withdraw[i], byName, planned)...)
	}
	return d
}

// withdrawn returns the zone records that publish exactly the withdrawn
// DKIM key rec: TXT records at its name whose k= and p= match it. Names the
// plan publishes are never touched, and nothing but a DKIM record is
// withdrawn.
func withdrawn(rec model.DNSRecord, byName map[string][]model.ZoneRecord, planned map[string]bool) []model.ZoneRecord {
	name := strings.ToLower(rec.Name)
	if rec.Purpose != model.DNSDKIM || rec.Type != model.DNSTypeTXT || planned[name] {
		return nil
	}
	match := dkimMatches(rec.Value)
	var out []model.ZoneRecord
	for _, r := range byName[name] {
		if r.Type == model.DNSTypeTXT && match(r.Value) {
			out = append(out, r)
		}
	}
	return out
}

func (d *ZoneDiff) add(c model.DNSApplyChange, del, app []model.ZoneRecord) {
	d.Changes = append(d.Changes, c)
	d.Delete = append(d.Delete, del...)
	d.Append = append(d.Append, app...)
}

// ofType returns the records of typ and their values.
func ofType(at []model.ZoneRecord, typ model.DNSRecordType) ([]model.ZoneRecord, []string) {
	var recs []model.ZoneRecord
	var vals []string
	for _, r := range at {
		if r.Type == typ {
			recs = append(recs, r)
			vals = append(vals, r.Value)
		}
	}
	return recs, vals
}

// newRecord is rec as a zone record, with the TTL of an existing set so
// providers that keep one TTL per set accept the append.
func newRecord(rec model.DNSRecord, value string, same []model.ZoneRecord) model.ZoneRecord {
	ttl := rec.TTL
	if len(same) > 0 && same[0].TTL > 0 {
		ttl = same[0].TTL
	}
	return model.ZoneRecord{Name: rec.Name, Type: rec.Type, Value: value, Priority: rec.Priority, TTL: ttl}
}

func (s *Service) diffRecord(ctx context.Context, rec model.DNSRecord, existing []model.ZoneRecord) (out model.DNSApplyChange, del, app []model.ZoneRecord) {
	same, values := ofType(existing, rec.Type)
	change := model.DNSApplyChange{Record: rec, Previous: values}
	conflict := func(reason, detail string) (model.DNSApplyChange, []model.ZoneRecord, []model.ZoneRecord) {
		change.Action, change.Reason, change.Detail = model.DNSApplyConflict, reason, detail
		return change, nil, nil
	}
	if !applied(rec.Purpose) {
		change.Action, change.Reason = model.DNSApplySkip, ReasonOptional
		change.Detail = "Optional record (receiving mail through Concord, click and open tracking, or BIMI); it is never published automatically. Add it yourself if you need it."
		return change, nil, nil
	}
	if rec.Type == model.DNSTypeTXT {
		if cnames, _ := ofType(existing, model.DNSTypeCNAME); len(cnames) > 0 {
			return conflict(ReasonCNAMEAtName, rec.Name+" is a CNAME, so it cannot hold this TXT record. Remove the CNAME or publish the record by hand.")
		}
	}
	switch rec.Purpose {
	case model.DNSSPF:
		merged := s.MergeSPF(ctx, values)
		if merged.Action == model.DNSApplyConflict {
			return conflict(merged.Reason, merged.Detail)
		}
		change.Record.Value, change.Action = merged.Value, merged.Action
		if merged.Action == model.DNSApplyUnchanged {
			return change, nil, nil
		}
		for _, r := range same {
			if r.Value == merged.Previous && merged.Previous != "" {
				del = append(del, r)
			}
		}
		return change, del, []model.ZoneRecord{newRecord(rec, merged.Value, same)}
	case model.DNSDMARC:
		return diffDMARC(change, rec, same)
	case model.DNSReturnPath, model.DNSDKIM:
		if detail := cnameNameInUse(rec, same, existing); detail != "" {
			return conflict(ReasonNameInUse, detail)
		}
	default:
	}
	return diffOwned(change, rec, same)
}

// cnameNameInUse explains why a CNAME record (the return path, the CNAME of a
// delegated DKIM selector) cannot be written at its name: other records
// already live there, and a CNAME cannot share its name. It is empty when
// the record is not a CNAME or the name is free for it.
func cnameNameInUse(rec model.DNSRecord, sameType, existing []model.ZoneRecord) string {
	if rec.Type != model.DNSTypeCNAME || len(sameType) > 0 || len(existing) == 0 {
		return ""
	}
	if rec.Purpose == model.DNSDKIM {
		return rec.Name + " already has other records (a DKIM TXT record published directly?), so it cannot be a CNAME. Remove them, then apply again."
	}
	return rec.Name + " already has other records, so it cannot be a CNAME. Remove them or publish the return-path record by hand."
}

// diffOwned handles records at names Concord owns (ownership token, DKIM
// selectors, return-path CNAME): replace Concord's stale values, keep the
// rest.
func diffOwned(change model.DNSApplyChange, rec model.DNSRecord, same []model.ZoneRecord) (out model.DNSApplyChange, del, app []model.ZoneRecord) {
	match, owned := ownedMatcher(rec)
	if slices.ContainsFunc(same, func(r model.ZoneRecord) bool { return match(r.Value) }) {
		change.Action = model.DNSApplyUnchanged
		return change, nil, nil
	}
	for _, r := range same {
		if owned(r.Value) {
			del = append(del, r)
		}
	}
	change.Action = model.DNSApplyCreate
	if len(del) > 0 {
		change.Action = model.DNSApplyUpdate
	}
	return change, del, []model.ZoneRecord{newRecord(rec, rec.Value, same)}
}

// ownedMatcher returns, for an owned record, whether a value already
// satisfies it and whether a value is Concord's to replace.
func ownedMatcher(rec model.DNSRecord) (match, owned func(string) bool) {
	switch {
	case rec.Type == model.DNSTypeCNAME:
		return func(v string) bool { return strings.EqualFold(strings.TrimSuffix(v, "."), rec.Value) },
			func(string) bool { return true }
	case rec.Purpose == model.DNSDKIM:
		return dkimMatches(rec.Value), func(v string) bool { _, ok := parseTags(v)["p"]; return ok }
	default: // ownership token
		return exactMatches(rec.Value), prefixMatches(verifyPrefix)
	}
}

func diffDMARC(change model.DNSApplyChange, rec model.DNSRecord, same []model.ZoneRecord) (out model.DNSApplyChange, del, app []model.ZoneRecord) {
	var dmarc []string
	for _, r := range same {
		if tags := parseTags(r.Value); strings.EqualFold(tags["v"], "DMARC1") && strings.HasPrefix(strings.TrimSpace(r.Value), "v=") {
			dmarc = append(dmarc, r.Value)
		}
	}
	switch len(dmarc) {
	case 0:
		change.Action = model.DNSApplyCreate
		return change, nil, []model.ZoneRecord{newRecord(rec, rec.Value, same)}
	case 1:
	default:
		change.Action, change.Reason = model.DNSApplyConflict, ReasonDMARCMultiple
		change.Detail = fmt.Sprintf("%s has %d DMARC records; keep exactly one.", rec.Name, len(dmarc))
		return change, nil, nil
	}
	if p := strings.ToLower(parseTags(dmarc[0])["p"]); !slices.Contains(dmarcPolicies, p) {
		change.Action, change.Reason = model.DNSApplyConflict, ReasonDMARCInvalid
		change.Detail = fmt.Sprintf("The DMARC record at %s has no valid p= policy. Fix it by hand, for example %q.", rec.Name, rec.Value)
		return change, nil, nil
	}
	// An existing valid policy is the customer's choice (it may be stricter
	// than Concord's p=none starting point): keep it.
	change.Action, change.Record.Value = model.DNSApplyUnchanged, dmarc[0]
	return change, nil, nil
}
