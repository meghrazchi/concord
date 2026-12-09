package domain

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

const inc = "spf.concord.example"

func TestMergeSPF(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		txt    []string
		action model.DNSApplyAction
		value  string
		reason string
	}{
		{"no records", nil, model.DNSApplyCreate, "v=spf1 include:" + inc + " ~all", ""},
		{"only other TXT", []string{"google-site-verification=x", "v=spf10 nope"}, model.DNSApplyCreate, "v=spf1 include:" + inc + " ~all", ""},
		{"already included", []string{"v=spf1 include:SPF.Concord.Example. -all"}, model.DNSApplyUnchanged, "v=spf1 include:SPF.Concord.Example. -all", ""},
		{"insert before all", []string{"v=spf1 include:_spf.google.com -all"}, model.DNSApplyUpdate, "v=spf1 include:_spf.google.com include:" + inc + " -all", ""},
		{"keeps qualifier", []string{"v=spf1 ip4:192.0.2.0/24 ?all"}, model.DNSApplyUpdate, "v=spf1 ip4:192.0.2.0/24 include:" + inc + " ?all", ""},
		{"insert before redirect", []string{"v=spf1 a redirect=_spf.acme.com"}, model.DNSApplyUpdate, "v=spf1 a include:" + inc + " redirect=_spf.acme.com", ""},
		{"append when no all", []string{"v=spf1 mx"}, model.DNSApplyUpdate, "v=spf1 mx include:" + inc, ""},
		{"normalizes spaces", []string{"v=spf1   mx    -all "}, model.DNSApplyUpdate, "v=spf1 mx include:" + inc + " -all", ""},
		{"keeps other TXT", []string{"verify=1", "v=spf1 -all", "other"}, model.DNSApplyUpdate, "v=spf1 include:" + inc + " -all", ""},
		{"two SPF records", []string{"v=spf1 -all", "v=spf1 mx -all"}, model.DNSApplyConflict, "", ReasonSPFMultiple},
		{"invalid syntax", []string{"v=spf1 foo -all"}, model.DNSApplyConflict, "", ReasonSPFInvalid},
		{"pass all", []string{"v=spf1 +all"}, model.DNSApplyConflict, "", ReasonSPFPassAll},
		{"pass all implicit qualifier", []string{"v=spf1 mx all"}, model.DNSApplyConflict, "", ReasonSPFPassAll},
		{"pass all already included", []string{"v=spf1 include:" + inc + " +all"}, model.DNSApplyConflict, "", ReasonSPFPassAll},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := MergeSPF(tc.txt, inc+".")
			assert.Equal(t, tc.action, m.Action)
			assert.Equal(t, tc.value, m.Value)
			assert.Equal(t, tc.reason, m.Reason)
			if tc.action == model.DNSApplyConflict {
				assert.NotEmpty(t, m.Detail)
			}
			if tc.action == model.DNSApplyUpdate || tc.action == model.DNSApplyUnchanged {
				assert.NotEmpty(t, m.Previous)
			}
		})
	}
}

// FuzzMergeSPF checks the merge invariants on arbitrary TXT sets: it never
// yields a second SPF record, a written value always parses and includes
// the platform once, every original term survives in order, and conflicts
// write nothing.
func FuzzMergeSPF(f *testing.F) {
	for _, s := range []string{
		"", "v=spf1 -all", "v=spf1 include:_spf.google.com ~all", "v=spf1 a mx redirect=x.example",
		"v=spf1 +all", "v=spf1 -all\nv=spf1 mx", "google=1\nv=spf1 ip4:192.0.2.1 ?all", "v=spf1 include:" + inc,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		txt := strings.Split(raw, "\n")
		merged := MergeSPF(txt, inc)
		switch merged.Action {
		case model.DNSApplyConflict:
			if merged.Value != "" || merged.Reason == "" {
				t.Fatalf("a conflict writes nothing and has a reason: %+v", merged)
			}
			return
		case model.DNSApplyUnchanged:
			if merged.Value != merged.Previous {
				t.Fatalf("unchanged keeps the record: %+v", merged)
			}
		case model.DNSApplyCreate, model.DNSApplyUpdate:
		default:
			t.Fatalf("unknown action %q", merged.Action)
		}
		p, err := parseSPF(merged.Value)
		if err != nil || !p.includes(inc) || p.passAll() {
			t.Fatalf("result %q must parse, include the platform and not pass all", merged.Value)
		}
		n := 0
		for _, term := range p.terms {
			if !term.modifier && term.name == "include" && strings.EqualFold(strings.TrimSuffix(term.value, "."), inc) {
				n++
			}
		}
		if merged.Action != model.DNSApplyUnchanged && n != 1 {
			t.Fatalf("the include is added exactly once: %q", merged.Value)
		}
		if merged.Action == model.DNSApplyUpdate {
			got := strings.Fields(merged.Value)
			want := strings.Fields(merged.Previous)
			got = removeOnce(got, "include:"+inc)
			if strings.Join(got, " ") != strings.Join(want, " ") {
				t.Fatalf("the merge changed other terms: %q -> %q", merged.Previous, merged.Value)
			}
		}
	})
}

func removeOnce(fields []string, f string) []string {
	for i, v := range fields {
		if v == f {
			return append(fields[:i:i], fields[i+1:]...)
		}
	}
	return fields
}

func TestServiceMergeSPFCountsLookups(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.resolver.SetTXT(inc, "v=spf1 ip4:192.0.2.0/24 -all")
	merged := fixture.svc.MergeSPF(t.Context(), []string{"v=spf1 mx -all"})
	require.Equal(t, model.DNSApplyUpdate, merged.Action)

	many := make([]string, 0, 10)
	for i := range 10 {
		many = append(many, "a:h"+string(rune('a'+i))+".example")
	}
	merged = fixture.svc.MergeSPF(t.Context(), []string{"v=spf1 " + strings.Join(many, " ") + " -all"})
	assert.Equal(t, model.DNSApplyConflict, merged.Action)
	assert.Equal(t, ReasonSPFTooMany, merged.Reason)

	fixture.resolver.SetTXT("broken.example", "v=spf1 -all")
	fixture.resolver.SetError("broken.example", model.ErrUnavailable)
	merged = fixture.svc.MergeSPF(t.Context(), []string{"v=spf1 include:broken.example -all"})
	assert.Equal(t, model.DNSApplyConflict, merged.Action)
	assert.Equal(t, ReasonSPFUnverifiable, merged.Reason)

	merged = fixture.svc.MergeSPF(t.Context(), []string{"v=spf1 +all"})
	assert.Equal(t, ReasonSPFPassAll, merged.Reason, "conflicts are returned before counting")

	noResolver := newFixture(t, func(d *Deps) { d.Resolver = nil })
	merged = noResolver.svc.MergeSPF(t.Context(), nil)
	assert.Equal(t, ReasonSPFUnverifiable, merged.Reason, "without a resolver nothing is written")
}

// zrec is a zone record helper.
func zrec(name string, typ model.DNSRecordType, value string) model.ZoneRecord {
	return model.ZoneRecord{Name: name, Type: typ, Value: value, TTL: 300}
}

func changeFor(t *testing.T, d ZoneDiff, purpose model.DNSRecordPurpose, typ model.DNSRecordType) model.DNSApplyChange {
	t.Helper()
	for i := range d.Changes {
		if c := d.Changes[i]; c.Record.Purpose == purpose && c.Record.Type == typ {
			return c
		}
	}
	require.FailNow(t, "no change for "+string(purpose))
	return model.DNSApplyChange{}
}

func TestDiffEmptyZoneCreatesRequiredRecordsOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.resolver.SetTXT(inc, "v=spf1 -all")
	_, plan := f.create(f.adminA, "acme.com")
	zoneDiff := f.svc.Diff(t.Context(), plan, nil, nil)
	require.Len(t, zoneDiff.Changes, len(plan))
	assert.Empty(t, zoneDiff.Delete)
	for i, c := range zoneDiff.Changes {
		assert.Equal(t, plan[i].Name, c.Record.Name, "plan order")
		switch c.Record.Purpose {
		case model.DNSMX, model.DNSMTASTS, model.DNSTLSRPT:
			assert.Equal(t, model.DNSApplySkip, c.Action, c.Record.Name)
			assert.Equal(t, ReasonOptional, c.Reason)
		default:
			assert.Equal(t, model.DNSApplyCreate, c.Action, c.Record.Name)
		}
	}
	for _, r := range zoneDiff.Append {
		assert.Contains(t, []model.DNSRecordType{model.DNSTypeTXT, model.DNSTypeCNAME}, r.Type, "no MX is ever published")
	}
}

func TestDiffAgainstExistingZone(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.resolver.SetTXT(inc, "v=spf1 -all")
	fixture.resolver.SetTXT("_spf.google.com", "v=spf1 ip4:198.51.100.0/24 ~all")
	dom, plan := fixture.create(fixture.adminA, "acme.com")
	var dkim []model.DNSRecord
	for _, r := range plan {
		if r.Purpose == model.DNSDKIM {
			dkim = append(dkim, r)
		}
	}
	require.Len(t, dkim, 2)
	zone := []model.ZoneRecord{
		zrec("acme.com", model.DNSTypeTXT, "google-site-verification=keep"),
		zrec("acme.com", model.DNSTypeTXT, "v=spf1 include:_spf.google.com -all"),
		zrec("acme.com", model.DNSTypeMX, "aspmx.l.google.com"),
		zrec("_concord.acme.com", model.DNSTypeTXT, "concord-verify=stale"),
		zrec("_concord.acme.com", model.DNSTypeTXT, "someone-else=keep"),
		zrec(dkim[0].Name, model.DNSTypeTXT, dkim[0].Value), // already right
		zrec(dkim[1].Name, model.DNSTypeTXT, "v=DKIM1; k=ed25519; p=old"),
		zrec(dkim[1].Name, model.DNSTypeTXT, "not-a-key=keep"),
		zrec("BOUNCE.acme.com.", model.DNSTypeCNAME, "old-esp.example"),
		zrec("_dmarc.acme.com", model.DNSTypeTXT, "v=DMARC1; p=reject; rua=mailto:x@acme.com"),
	}
	zoneDiff := fixture.svc.Diff(t.Context(), plan, nil, zone)

	spf := changeFor(t, zoneDiff, model.DNSSPF, model.DNSTypeTXT)
	assert.Equal(t, model.DNSApplyUpdate, spf.Action)
	assert.Equal(t, "v=spf1 include:_spf.google.com include:"+inc+" -all", spf.Record.Value)
	assert.ElementsMatch(t, []string{"google-site-verification=keep", "v=spf1 include:_spf.google.com -all"}, spf.Previous)

	own := changeFor(t, zoneDiff, model.DNSOwnership, model.DNSTypeTXT)
	assert.Equal(t, model.DNSApplyUpdate, own.Action)
	assert.Equal(t, "concord-verify="+dom.VerifyToken, own.Record.Value)

	dmarc := changeFor(t, zoneDiff, model.DNSDMARC, model.DNSTypeTXT)
	assert.Equal(t, model.DNSApplyUnchanged, dmarc.Action, "a stricter customer policy is kept")
	assert.Contains(t, dmarc.Record.Value, "p=reject")

	rp := changeFor(t, zoneDiff, model.DNSReturnPath, model.DNSTypeCNAME)
	assert.Equal(t, model.DNSApplyUpdate, rp.Action)

	assert.ElementsMatch(t, []model.ZoneRecord{
		zrec("acme.com", model.DNSTypeTXT, "v=spf1 include:_spf.google.com -all"),
		zrec("_concord.acme.com", model.DNSTypeTXT, "concord-verify=stale"),
		zrec(dkim[1].Name, model.DNSTypeTXT, "v=DKIM1; k=ed25519; p=old"),
		zrec("BOUNCE.acme.com.", model.DNSTypeCNAME, "old-esp.example"),
	}, zoneDiff.Delete, "only Concord-owned values and the merged SPF record are deleted")
	for _, r := range zoneDiff.Append {
		assert.NotEqual(t, model.DNSTypeMX, r.Type)
		assert.Equal(t, uint32(300), r.TTL, "appends reuse the TTL of the existing set when there is one")
	}
	assert.Len(t, zoneDiff.Append, 4, "SPF, ownership, one DKIM key, return path")
}

func TestDiffConflicts(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.resolver.SetTXT(inc, "v=spf1 -all")
	_, plan := fixture.create(fixture.adminA, "acme.com")
	cases := []struct {
		name    string
		zone    []model.ZoneRecord
		purpose model.DNSRecordPurpose
		reason  string
	}{
		{"two SPF", []model.ZoneRecord{zrec("acme.com", model.DNSTypeTXT, "v=spf1 -all"), zrec("acme.com", model.DNSTypeTXT, "v=spf1 mx -all")}, model.DNSSPF, ReasonSPFMultiple},
		{"apex CNAME", []model.ZoneRecord{zrec("acme.com", model.DNSTypeCNAME, "flattened.example")}, model.DNSSPF, ReasonCNAMEAtName},
		{"two DMARC", []model.ZoneRecord{zrec("_dmarc.acme.com", model.DNSTypeTXT, "v=DMARC1; p=none"), zrec("_dmarc.acme.com", model.DNSTypeTXT, "v=DMARC1; p=reject")}, model.DNSDMARC, ReasonDMARCMultiple},
		{"bad DMARC", []model.ZoneRecord{zrec("_dmarc.acme.com", model.DNSTypeTXT, "v=DMARC1; p=maybe")}, model.DNSDMARC, ReasonDMARCInvalid},
		{"return path in use", []model.ZoneRecord{zrec("bounce.acme.com", "A", "192.0.2.1")}, model.DNSReturnPath, ReasonNameInUse},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			zoneDiff := fixture.svc.Diff(t.Context(), plan, nil, tc.zone)
			var found bool
			for _, c := range zoneDiff.Changes {
				if c.Record.Purpose == tc.purpose {
					found = true
					assert.Equal(t, model.DNSApplyConflict, c.Action)
					assert.Equal(t, tc.reason, c.Reason)
					assert.NotEmpty(t, c.Detail)
				}
			}
			assert.True(t, found)
			assert.Empty(t, zoneDiff.Delete, "a conflict never deletes")
		})
	}
}

func TestDiffIsIdempotent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.resolver.SetTXT(inc, "v=spf1 -all")
	_, plan := f.create(f.adminA, "acme.com")
	zone := []model.ZoneRecord{zrec("acme.com", model.DNSTypeTXT, "v=spf1 mx -all"), zrec("bounce.acme.com", model.DNSTypeCNAME, "x.example")}
	d := f.svc.Diff(t.Context(), plan, nil, zone)
	zone = applyDiff(zone, d)
	again := f.svc.Diff(t.Context(), plan, nil, zone)
	assert.Empty(t, again.Delete)
	assert.Empty(t, again.Append)
	for _, c := range again.Changes {
		assert.Contains(t, []model.DNSApplyAction{model.DNSApplyUnchanged, model.DNSApplySkip}, c.Action, c.Record.Name)
	}
}

func applyDiff(zone []model.ZoneRecord, zoneDiff ZoneDiff) []model.ZoneRecord {
	var out []model.ZoneRecord
	for _, r := range zone {
		deleted := false
		for _, del := range zoneDiff.Delete {
			deleted = deleted || r == del
		}
		if !deleted {
			out = append(out, r)
		}
	}
	return append(out, zoneDiff.Append...)
}

// FuzzDiffNeverDeletesForeignRecords builds arbitrary zones around a real
// plan and checks that every deletion is one Concord may make.
func FuzzDiffNeverDeletesForeignRecords(f *testing.F) {
	f.Add("acme.com|TXT|v=spf1 -all\n_concord.acme.com|TXT|concord-verify=x\nbounce.acme.com|CNAME|e.example")
	f.Add("acme.com|TXT|v=spf1 include:a.example ~all\nacme.com|TXT|keep\n_dmarc.acme.com|TXT|v=DMARC1; p=none")
	f.Add("x.acme.com|A|192.0.2.1\nacme.com|MX|mx.example")
	fixture := newFixture(f)
	fixture.resolver.SetTXT(inc, "v=spf1 -all")
	_, plan := fixture.create(fixture.adminA, "acme.com")
	selectors := map[string]bool{}
	for _, r := range plan {
		if r.Purpose == model.DNSDKIM {
			selectors[r.Name] = true
		}
	}
	// An erased key at its own name: its exact record may be withdrawn.
	gone := model.DNSRecord{
		Purpose: model.DNSDKIM, Type: model.DNSTypeTXT, Name: "c202501._domainkey.acme.com",
		Value: "v=DKIM1; k=rsa; p=AAAA",
	}
	withdraw := []model.DNSRecord{gone}
	f.Add("c202501._domainkey.acme.com|TXT|v=DKIM1; k=rsa; p=AAAA\nc202501._domainkey.acme.com|TXT|v=DKIM1; p=BBBB")
	f.Fuzz(func(t *testing.T, raw string) {
		var zone []model.ZoneRecord
		for line := range strings.SplitSeq(raw, "\n") {
			parts := strings.SplitN(line, "|", 3)
			if len(parts) != 3 {
				continue
			}
			zone = append(zone, zrec(parts[0], model.DNSRecordType(strings.ToUpper(parts[1])), parts[2]))
		}
		zoneDiff := fixture.svc.Diff(t.Context(), plan, withdraw, zone)
		if len(zoneDiff.Changes) != len(plan) {
			t.Fatalf("one change per plan record")
		}
		spfDeletes := 0
		for _, del := range zoneDiff.Delete {
			name := strings.ToLower(strings.TrimSuffix(del.Name, "."))
			switch {
			case name == "acme.com" && del.Type == model.DNSTypeTXT && hasSPFVersion(del.Value):
				spfDeletes++
			case name == "_concord.acme.com" && del.Type == model.DNSTypeTXT && strings.HasPrefix(strings.ToLower(strings.TrimSpace(del.Value)), verifyPrefix):
			case selectors[name] && del.Type == model.DNSTypeTXT:
				if _, ok := parseTags(del.Value)["p"]; !ok {
					t.Fatalf("deleted a non-key TXT at a selector: %+v", del)
				}
			case name == "bounce.acme.com" && del.Type == model.DNSTypeCNAME:
			case name == gone.Name && del.Type == model.DNSTypeTXT:
				if !dkimMatches(gone.Value)(del.Value) {
					t.Fatalf("withdrew a record that is not the erased key: %+v", del)
				}
			default:
				t.Fatalf("deleted a record Concord does not own: %+v", del)
			}
		}
		if spfDeletes > 1 {
			t.Fatalf("deleted %d SPF records", spfDeletes)
		}
		for _, a := range zoneDiff.Append {
			if a.Type == model.DNSTypeMX {
				t.Fatalf("appended an MX record")
			}
		}
	})
}

func TestDiffWithdrawsOnlyErasedKeyRecords(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.resolver.SetTXT(inc, "v=spf1 -all")
	_, plan := fixture.create(fixture.adminA, "acme.com")
	var live model.DNSRecord
	for _, r := range plan {
		if r.Purpose == model.DNSDKIM {
			live = r
			break
		}
	}
	const name = "c202501._domainkey.acme.com"
	gone := model.DNSRecord{Purpose: model.DNSDKIM, Type: model.DNSTypeTXT, Name: name, Value: "v=DKIM1; k=rsa; p=AAAA"}
	exact := zrec(name+".", model.DNSTypeTXT, "v=DKIM1; p=AA AA")
	zone := []model.ZoneRecord{
		exact,
		zrec(name, model.DNSTypeTXT, "v=DKIM1; k=rsa; p=BBBB"),
		zrec(name, model.DNSTypeTXT, "v=DKIM1; k=ed25519; p=AAAA"),
		zrec(name, model.DNSTypeTXT, "someone-else=keep"),
		zrec(name, model.DNSTypeCNAME, "keys.example"),
		zrec(live.Name, model.DNSTypeTXT, live.Value),
	}
	cases := []struct {
		name     string
		withdraw []model.DNSRecord
		want     []model.ZoneRecord
	}{
		{"exact key only", []model.DNSRecord{gone}, []model.ZoneRecord{exact}},
		{"nothing withdrawn", nil, nil},
		{"planned name is never withdrawn", []model.DNSRecord{{Purpose: model.DNSDKIM, Type: model.DNSTypeTXT, Name: live.Name, Value: live.Value}}, nil},
		{"only DKIM records", []model.DNSRecord{{Purpose: model.DNSSPF, Type: model.DNSTypeTXT, Name: name, Value: gone.Value}}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := fixture.svc.Diff(t.Context(), plan, tc.withdraw, zone)
			assert.Len(t, d.Changes, len(plan), "withdrawn records add no change rows")
			assert.ElementsMatch(t, tc.want, d.Delete)
		})
	}
}
