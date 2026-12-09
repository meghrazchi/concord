package dnsprovider

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// faultyZones wraps the memory provider like a real libdns driver: every
// delete and append is one provider call per record, so a failure can stop
// a call partway. It also checks, after every call, that the zone never
// holds two SPF records at the apex.
type faultyZones struct {
	ports.DNSProviders
	zones interface {
		Records(name string) []model.ZoneRecord
	}

	mu sync.Mutex
	// budget is the number of record writes that still succeed; negative
	// means unlimited.
	budget int
	// code is the error of the write that exceeds the budget.
	code model.DNSProviderErrorCode
	// commitThenFail makes the failing write happen and still report the
	// error (a timeout after the provider committed).
	commitThenFail bool
	// once lifts the budget after the first failure, so the undo that
	// follows can write.
	once bool
	// ignoreDeletes makes deletes report success without deleting.
	ignoreDeletes bool
	// twoSPF counts calls after which the apex held two SPF records.
	twoSPF int
}

func (z *faultyZones) Open(provider string, creds map[string]string) (ports.DNSZoneClient, error) {
	c, err := z.DNSProviders.Open(provider, creds)
	if err != nil {
		return nil, err
	}
	return &faultyClient{next: c, z: z}, nil
}

func (z *faultyZones) set(budget int, code model.DNSProviderErrorCode) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.budget, z.code = budget, code
}

// take reports whether one more record write is allowed and whether it
// should still be made when it is not.
func (z *faultyZones) take() (ok, commit bool) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.budget < 0 {
		return true, true
	}
	if z.budget == 0 {
		if z.once {
			z.budget = -1
		}
		return false, z.commitThenFail
	}
	z.budget--
	return true, true
}

func (z *faultyZones) checkSPF() {
	n := 0
	for _, r := range z.zones.Records("acme.com") {
		if r.Name == "acme.com" && r.Type == model.DNSTypeTXT && domain.IsSPF(r.Value) {
			n++
		}
	}
	if n > 1 {
		z.mu.Lock()
		z.twoSPF++
		z.mu.Unlock()
	}
}

type faultyClient struct {
	next ports.DNSZoneClient
	z    *faultyZones
}

func (c *faultyClient) GetRecords(ctx context.Context, zone string) ([]model.ZoneRecord, error) {
	return c.next.GetRecords(ctx, zone)
}

func (c *faultyClient) each(ctx context.Context, zone string, recs []model.ZoneRecord,
	write func(context.Context, string, []model.ZoneRecord) error,
) error {
	defer c.z.checkSPF()
	for _, r := range recs {
		ok, commit := c.z.take()
		if commit {
			if err := write(ctx, zone, []model.ZoneRecord{r}); err != nil {
				return err
			}
		}
		if !ok {
			return &model.DNSProviderError{Code: c.z.code}
		}
	}
	return nil
}

func (c *faultyClient) DeleteRecords(ctx context.Context, zone string, recs []model.ZoneRecord) error {
	c.z.mu.Lock()
	ignore := c.z.ignoreDeletes
	c.z.mu.Unlock()
	if ignore {
		return nil
	}
	return c.each(ctx, zone, recs, c.next.DeleteRecords)
}

func (c *faultyClient) AppendRecords(ctx context.Context, zone string, recs []model.ZoneRecord) error {
	return c.each(ctx, zone, recs, c.next.AppendRecords)
}

func newFaultyFixture(t *testing.T, zone ...model.ZoneRecord) (*fixture, *faultyZones) {
	t.Helper()
	z := &faultyZones{budget: -1}
	f := newFixture(t, func(d *Deps) { z.DNSProviders = d.Providers; d.Providers = z })
	z.zones = f.zones
	f.resolver.SetTXT("_spf.acme.example", "v=spf1 ip4:198.51.100.0/24 -all")
	f.zones.AddZone("acme.com", secretToken, zone...)
	f.connect(f.adminA, f.domA, secretToken)
	return f, z
}

func (f *fixture) apply(t *testing.T) error {
	t.Helper()
	_, err := f.svc.Apply(t.Context(), f.adminA, ApplyInput{DomainID: string(f.domA.ID)})
	return err
}

func spfAt(zone []model.ZoneRecord) []string {
	var out []string
	for _, r := range zone {
		if r.Name == "acme.com" && r.Type == model.DNSTypeTXT && domain.IsSPF(r.Value) {
			out = append(out, r.Value)
		}
	}
	return out
}

var customerSPF = model.ZoneRecord{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 include:_spf.acme.example -all", TTL: 300}

// TestApplyNeverLeavesTwoSPFRecords fails the provider at every point of
// the write sequence, with and without the failing write being committed:
// the apex never holds two SPF records, and every failure either leaves
// the customer's SPF record or the merged one, never neither.
func TestApplyNeverLeavesTwoSPFRecords(t *testing.T) {
	t.Parallel()
	for _, commit := range []bool{false, true} {
		for budget := range 12 {
			env, faulty := newFaultyFixture(t, customerSPF)
			faulty.commitThenFail, faulty.once = commit, true
			faulty.set(budget, model.DNSErrUnavailable)
			err := env.apply(t)
			zone := env.zones.Records("acme.com")
			assert.Zero(t, faulty.twoSPF, "budget %d commit %v: two SPF records after a call", budget, commit)
			spf := spfAt(zone)
			require.Len(t, spf, 1, "budget %d commit %v: %v", budget, commit, spf)
			if err != nil {
				code := rejection(t, err).Metadata[MetadataErrorCode]
				assert.Contains(t, []string{string(model.DNSErrUnavailable), string(model.DNSErrIncomplete)}, code)
			}
			// A later apply that is not interrupted completes the plan.
			faulty.set(-1, "")
			require.NoError(t, env.apply(t))
			assert.Equal(t, []string{"v=spf1 include:_spf.acme.example include:spf.concord.example -all"}, spfAt(env.zones.Records("acme.com")))
			assert.Zero(t, faulty.twoSPF)
		}
	}
}

// TestApplyUndoesAPartialDelete deletes one of two stale ownership tokens
// and then fails: the deleted token is put back.
func TestApplyUndoesAPartialDelete(t *testing.T) {
	t.Parallel()
	stale := []model.ZoneRecord{
		{Name: "_concord.acme.com", Type: model.DNSTypeTXT, Value: "concord-verify=old-1", TTL: 300},
		{Name: "_concord.acme.com", Type: model.DNSTypeTXT, Value: "concord-verify=old-2", TTL: 300},
	}
	env, z := newFaultyFixture(t, stale...)
	z.once = true
	z.set(1, model.DNSErrRateLimited)
	err := env.apply(t)
	assert.Equal(t, string(model.DNSErrRateLimited), rejection(t, err).Metadata[MetadataErrorCode])
	var tokens []model.ZoneRecord
	for _, r := range env.zones.Records("acme.com") {
		if r.Name == "_concord.acme.com" {
			tokens = append(tokens, r)
		}
	}
	assert.ElementsMatch(t, stale, tokens, "the token deleted before the failure is back")
	c, err := env.svc.Get(t.Context(), env.adminA, string(env.domA.ID))
	require.NoError(t, err)
	assert.Equal(t, model.DNSErrRateLimited, c.LastErrorCode)
}

// TestApplyWithAProviderThatIgnoresDeletes: the delete of the old SPF
// record reports success but does nothing. The merged record is not added
// next to it, and the apply reports change_incomplete instead of success.
func TestApplyWithAProviderThatIgnoresDeletes(t *testing.T) {
	t.Parallel()
	f, z := newFaultyFixture(t, customerSPF)
	z.ignoreDeletes = true
	err := f.apply(t)
	assert.Equal(t, string(model.DNSErrIncomplete), rejection(t, err).Metadata[MetadataErrorCode])
	assert.Equal(t, []string{customerSPF.Value}, spfAt(f.zones.Records("acme.com")))
	assert.Zero(t, z.twoSPF)
	c, err := f.svc.Get(t.Context(), f.adminA, string(f.domA.ID))
	require.NoError(t, err)
	assert.Equal(t, model.DNSConnectionFailing, c.Status)
	assert.Equal(t, model.DNSErrIncomplete, c.LastErrorCode)
	assert.True(t, c.LastAppliedAt.IsZero(), "a failed apply is not recorded as applied")
}

// TestApplyReportsAnUndoThatFails: the append of the merged SPF record and
// the restore of the old one both fail. The apply reports
// partially_applied and names the record set.
func TestApplyReportsAnUndoThatFails(t *testing.T) {
	t.Parallel()
	f, z := newFaultyFixture(t, customerSPF)
	z.set(1, model.DNSErrUnavailable) // the delete succeeds, every append fails
	err := f.apply(t)
	rej := rejection(t, err)
	assert.Equal(t, string(model.DNSErrPartial), rej.Metadata[MetadataErrorCode])
	assert.Contains(t, rej.Message, "acme.com TXT")
	assert.Contains(t, f.logs.String(), "undoing a partial change failed")
	assert.NotContains(t, f.logs.String(), customerSPF.Value, "record values are not logged")
	c, err := f.svc.Get(t.Context(), f.adminA, string(f.domA.ID))
	require.NoError(t, err)
	assert.Equal(t, model.DNSErrPartial, c.LastErrorCode)
}

// TestApplyDoesNotAddASecondSPFRecord: an SPF record appears while the apply
// runs. Concord does not add its own next to it.
func TestApplyDoesNotAddASecondSPFRecord(t *testing.T) {
	t.Parallel()
	foreign := model.ZoneRecord{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 a -all", TTL: 300}

	t.Run("before the append", func(t *testing.T) {
		t.Parallel()
		h := &hookedProviders{}
		env := newFixture(t, hooked(h))
		env.connect(env.adminA, env.domA, secretToken)
		reads := 0
		h.get = func(ctx context.Context, next ports.DNSZoneClient, zone string) ([]model.ZoneRecord, error) {
			reads++
			if reads == 2 {
				require.NoError(t, next.AppendRecords(ctx, zone, []model.ZoneRecord{foreign}))
			}
			return next.GetRecords(ctx, zone)
		}
		err := env.apply(t)
		assert.Equal(t, string(model.DNSErrIncomplete), rejection(t, err).Metadata[MetadataErrorCode])
		assert.Equal(t, []string{foreign.Value}, spfAt(env.zones.Records("acme.com")))
	})

	t.Run("with the append", func(t *testing.T) {
		t.Parallel()
		h := &hookedProviders{}
		f := newFixture(t, hooked(h))
		f.connect(f.adminA, f.domA, secretToken)
		h.app = func(ctx context.Context, next ports.DNSZoneClient, zone string, recs []model.ZoneRecord) error {
			if hasSPF(recs) && !slices.Contains(recs, foreign) {
				require.NoError(t, next.AppendRecords(ctx, zone, []model.ZoneRecord{foreign}))
			}
			return next.AppendRecords(ctx, zone, recs)
		}
		err := f.apply(t)
		assert.Equal(t, string(model.DNSErrIncomplete), rejection(t, err).Metadata[MetadataErrorCode])
		assert.Equal(t, []string{foreign.Value}, spfAt(f.zones.Records("acme.com")), "Concord's record is taken out again")
	})
}

// TestApplyUndoWithAnUnreadableZone: the zone cannot be read back after a
// failed write, so the state is unknown and reported as partial.
func TestApplyUndoWithAnUnreadableZone(t *testing.T) {
	t.Parallel()
	hooks := &hookedProviders{}
	env := newFixture(t, hooked(hooks))
	env.zones.AddZone("acme.com", secretToken, customerSPF)
	env.resolver.SetTXT("_spf.acme.example", "v=spf1 ip4:198.51.100.0/24 -all")
	env.connect(env.adminA, env.domA, secretToken)
	broken := false
	hooks.get = func(ctx context.Context, next ports.DNSZoneClient, zone string) ([]model.ZoneRecord, error) {
		if broken {
			return nil, &model.DNSProviderError{Code: model.DNSErrUnavailable}
		}
		return next.GetRecords(ctx, zone)
	}
	hooks.del = func(ctx context.Context, next ports.DNSZoneClient, zone string, recs []model.ZoneRecord) error {
		broken = true
		return next.DeleteRecords(ctx, zone, recs)
	}
	err := env.apply(t)
	rej := rejection(t, err)
	assert.Equal(t, string(model.DNSErrPartial), rej.Metadata[MetadataErrorCode])
	assert.True(t, strings.HasSuffix(rej.Message, "Records: acme.com TXT."), rej.Message)
}

func TestRecordSetsGroupByNameAndType(t *testing.T) {
	t.Parallel()
	sets := recordSets(domain.ZoneDiff{
		Delete: []model.ZoneRecord{
			{Name: "Acme.com.", Type: model.DNSTypeTXT, Value: "v=spf1 -all"},
			{Name: "bounce.acme.com", Type: model.DNSTypeCNAME, Value: "old.example"},
		},
		Append: []model.ZoneRecord{
			{Name: "_concord.acme.com", Type: model.DNSTypeTXT, Value: "concord-verify=x"},
			{Name: "acme.com", Type: model.DNSTypeTXT, Value: "v=spf1 include:spf.concord.example -all"},
			{Name: "bounce.acme.com", Type: model.DNSTypeCNAME, Value: "new.example"},
		},
	})
	require.Len(t, sets, 3)
	assert.Equal(t, "acme.com", sets[0].name)
	assert.Len(t, sets[0].del, 1)
	assert.Len(t, sets[0].add, 1)
	assert.Equal(t, model.DNSTypeCNAME, sets[1].typ)
	assert.Equal(t, "_concord.acme.com", sets[2].name)
	assert.Empty(t, sets[2].del)
}
