package template

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var epoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// fakeLinter returns a fixed report and remembers the last message it saw.
type fakeLinter struct {
	report policy.ContentReport
	err    error
	last   []byte
}

func (f *fakeLinter) LintContent(_ context.Context, _ model.OrgID, raw []byte) (policy.ContentReport, error) {
	f.last = raw
	return f.report, f.err
}

type fixture struct {
	t      *testing.T
	mem    *memory.Store
	stores ports.Stores
	clock  *clock.Manual
	ids    *idgen.Generator
	mjml   *fakeMJML
	linter *fakeLinter
	svc    *Service
	orgA   model.OrgID
	orgB   model.OrgID
	devA   model.Principal
	devB   model.Principal
}

type option func(*Deps)

func newFixture(t *testing.T, opts ...option) *fixture {
	t.Helper()
	memStore := memory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	env := &fixture{
		t: t, mem: memStore, stores: memStore.Stores(), clock: clk, ids: ids, mjml: &fakeMJML{},
		linter: &fakeLinter{report: policy.ContentReport{Score: 3, Verdict: policy.VerdictWarn, WarnScore: 3, RejectScore: 10}},
	}
	deps := Deps{
		Templates: memStore.Stores().Templates, Tx: memStore, Idempotency: memStore.Stores().Idempotency, IDs: ids, Clock: clk,
		Audit: audit.NewRecorder(ids, clk), Compiler: NewCompiler(env.mjml, nil), Lint: env.linter,
	}
	for _, apply := range opts {
		apply(&deps)
	}
	svc, err := New(deps)
	require.NoError(t, err)
	env.svc = svc
	env.orgA, env.orgB = env.newOrg("acme"), env.newOrg("globex")
	env.devA = model.Principal{OrgID: env.orgA, CredentialID: "key_a", Kind: model.CredentialLive, Scopes: []model.Scope{model.ScopeTemplateRead, model.ScopeTemplateWrite}}
	env.devB = model.Principal{OrgID: env.orgB, CredentialID: "key_b", Kind: model.CredentialLive, Scopes: []model.Scope{model.ScopeTemplateRead, model.ScopeTemplateWrite}}
	return env
}

func (f *fixture) newOrg(slug string) model.OrgID {
	u, err := f.ids.NewUUID()
	require.NoError(f.t, err)
	id := model.NewOrgID(u)
	require.NoError(f.t, f.stores.Organizations.CreateOrganization(f.t.Context(), model.Organization{
		ID: id, Slug: slug, Name: slug, TrustTier: model.TrustProbation, CreatedAt: epoch,
	}))
	return id
}

// receipt is a valid HTML template input.
func receipt() UpsertInput {
	return UpsertInput{
		Slug: "receipt", Name: "Receipt", Stream: model.StreamTransactional,
		Source: Source{Subject: "Receipt {{ order_id }}", HTML: "<p>Hi {{ name }}, total {{ total }}</p>"},
	}
}

// upsert stores in for p and fails the test on error.
func (f *fixture) upsert(p model.Principal, in UpsertInput) Saved {
	f.t.Helper()
	saved, err := f.svc.Upsert(f.t.Context(), p, in)
	require.NoError(f.t, err)
	return saved
}

func (f *fixture) auditActions(org model.OrgID) []string {
	f.t.Helper()
	page, err := f.stores.Audit.ListAudit(f.t.Context(), org, model.AuditFilter{}, model.PageRequest{Size: 100})
	require.NoError(f.t, err)
	out := make([]string, 0, len(page.Items))
	for i := range page.Items {
		out = append(out, page.Items[i].Action)
	}
	return out
}

var errBoom = errors.New("boom")
