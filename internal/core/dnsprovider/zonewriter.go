package dnsprovider

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// zoneWriter writes a ZoneDiff to a provider zone safely: record set by
// record set, every step read back, every failed set undone. The customer
// zone applies (Service) and the platform's _dk zone (KeyZone) share it.
type zoneWriter struct {
	// timeout bounds an undo, which runs after the caller's deadline.
	timeout time.Duration
	log     *slog.Logger
	// quiet leaves zone and record names out of the logs: the names of the
	// platform's _dk zone contain tenants' domain names.
	quiet bool
}

// write applies diff one record set (name and type) at a time, so a
// failure touches a single set and earlier sets stay correctly applied.
// Within a set it deletes first, then appends, and reads the zone back
// after each step: drivers write one record per provider call and are not
// atomic, and a provider may report a change it did not make. A set whose
// read-back does not show the change is undone (undo). An SPF record is
// never appended next to another one at the same name.
func (w zoneWriter) write(ctx context.Context, client ports.DNSZoneClient, zone string, diff domain.ZoneDiff) error {
	for _, set := range recordSets(diff) {
		if err := w.writeSet(ctx, client, zone, set); err != nil {
			return err
		}
	}
	return nil
}

// recordSet is the part of an apply that changes one name and type.
type recordSet struct {
	name string
	typ  model.DNSRecordType
	del  []model.ZoneRecord
	add  []model.ZoneRecord
}

func recordKey(r model.ZoneRecord) string {
	return strings.ToLower(strings.TrimSuffix(r.Name, ".")) + " " + string(r.Type)
}

// recordSets groups diff by name and type, in the order the sets first
// appear (deletes before appends).
func recordSets(diff domain.ZoneDiff) []*recordSet {
	var out []*recordSet
	byKey := map[string]*recordSet{}
	get := func(r model.ZoneRecord) *recordSet {
		k := recordKey(r)
		if set, ok := byKey[k]; ok {
			return set
		}
		set := &recordSet{name: strings.ToLower(strings.TrimSuffix(r.Name, ".")), typ: r.Type}
		byKey[k] = set
		out = append(out, set)
		return set
	}
	for _, r := range diff.Delete {
		set := get(r)
		set.del = append(set.del, r)
	}
	for _, r := range diff.Append {
		set := get(r)
		set.add = append(set.add, r)
	}
	return out
}

// present returns the records of want that zone holds.
func present(zone, want []model.ZoneRecord) []model.ZoneRecord {
	var out []model.ZoneRecord
	for _, w := range want {
		if slices.ContainsFunc(zone, w.Same) {
			out = append(out, w)
		}
	}
	return out
}

// missing returns the records of want that zone does not hold.
func missing(zone, want []model.ZoneRecord) []model.ZoneRecord {
	var out []model.ZoneRecord
	for _, w := range want {
		if !slices.ContainsFunc(zone, w.Same) {
			out = append(out, w)
		}
	}
	return out
}

// spfCount counts the SPF records of zone at the set's name.
func (set *recordSet) spfCount(zone []model.ZoneRecord) int {
	n := 0
	for _, r := range zone {
		if r.Type == model.DNSTypeTXT && strings.EqualFold(strings.TrimSuffix(r.Name, "."), set.name) && domain.IsSPF(r.Value) {
			n++
		}
	}
	return n
}

func hasSPF(recs []model.ZoneRecord) bool {
	return slices.ContainsFunc(recs, func(r model.ZoneRecord) bool { return r.Type == model.DNSTypeTXT && domain.IsSPF(r.Value) })
}

// writeSet deletes and appends one record set, checking each step by
// reading the zone back, and undoes the set when a step did not happen as
// asked.
func (w zoneWriter) writeSet(ctx context.Context, client ports.DNSZoneClient, zone string, set *recordSet) error {
	var have []model.ZoneRecord
	if len(set.del) > 0 {
		derr := client.DeleteRecords(ctx, zone, set.del)
		var gerr error
		have, gerr = client.GetRecords(ctx, zone)
		if err := cmp.Or(derr, gerr); err != nil || len(present(have, set.del)) > 0 {
			return w.undo(ctx, client, zone, set, err)
		}
	}
	if len(set.add) == 0 {
		return nil
	}
	spf := hasSPF(set.add)
	if spf && have == nil {
		var gerr error
		if have, gerr = client.GetRecords(ctx, zone); gerr != nil {
			return w.undo(ctx, client, zone, set, gerr)
		}
	}
	if spf && set.spfCount(have) > 0 {
		// Another SPF record appeared since the zone was read (or a delete
		// did not happen): a second one would break SPF for the domain.
		return w.undo(ctx, client, zone, set, nil)
	}
	aerr := client.AppendRecords(ctx, zone, set.add)
	have, gerr := client.GetRecords(ctx, zone)
	if err := cmp.Or(aerr, gerr); err != nil || len(missing(have, set.add)) > 0 || (spf && set.spfCount(have) > 1) {
		return w.undo(ctx, client, zone, set, err)
	}
	return nil
}

// undo puts a record set back as it was before writeSet: it deletes the
// records writeSet added that are present and re-adds the deleted ones
// that are missing, never next to another SPF record. It runs on its own
// deadline, so it also completes after the caller's context ends, and
// trusts only what it reads back. It returns the error to report: cause
// (change_incomplete when cause is nil) when the set is back as it was,
// partially_applied, naming the set, when it is not.
func (w zoneWriter) undo(ctx context.Context, client ports.DNSZoneClient, zone string, set *recordSet, cause error) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.timeout)
	defer cancel()
	// Write errors only explain a failed undo: success is judged by the
	// reads.
	var werr error
	have, err := client.GetRecords(rctx, zone)
	if added := present(have, set.add); err == nil && len(added) > 0 {
		werr = client.DeleteRecords(rctx, zone, added)
		have, err = client.GetRecords(rctx, zone)
	}
	if lost := missing(have, set.del); err == nil && len(lost) > 0 && (!hasSPF(lost) || set.spfCount(have) == 0) {
		werr = cmp.Or(werr, client.AppendRecords(rctx, zone, lost))
		have, err = client.GetRecords(rctx, zone)
	}
	if err != nil || len(present(have, set.add)) > 0 || len(missing(have, set.del)) > 0 {
		w.log.ErrorContext(ctx, "dns apply: undoing a partial change failed",
			w.where(zone, set, errorCode(cmp.Or(err, werr)))...)
		return &model.DNSProviderError{Code: model.DNSErrPartial, Name: set.name, Type: set.typ}
	}
	w.log.WarnContext(ctx, "dns apply: a partial change was undone", w.where(zone, set, errorCode(cause))...)
	if cause != nil {
		return cause
	}
	return &model.DNSProviderError{Code: model.DNSErrIncomplete}
}

// where returns the log attributes that say which record set failed and
// why: the zone and the name unless the writer is quiet, never a value.
func (w zoneWriter) where(zone string, set *recordSet, code model.DNSProviderErrorCode) []any {
	attrs := make([]any, 0, 8)
	attrs = append(attrs, "type", string(set.typ), "code", string(code))
	if w.quiet {
		return attrs
	}
	return append(attrs, "zone", zone, "name", set.name)
}
