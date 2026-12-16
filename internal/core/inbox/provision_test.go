package inbox_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const provisionPlans = `
version: 1
default_plan: small
restricted_plan: small
plans:
  small: {daily_sends: 100, mailboxes: 2, storage_bytes: 2097152, mcp_hourly_budget: 10, max_body_retention_days: 30}
  large: {daily_sends: 100, mailboxes: 3, storage_bytes: 4194304, mcp_hourly_budget: 10, max_body_retention_days: 30}
`

// withCatalog returns the fixture's service wired to the settings catalog.
func (f *fixture) withCatalog() (*inbox.Service, *settings.Service) {
	f.t.Helper()
	plans, err := plan.Parse([]byte(provisionPlans))
	require.NoError(f.t, err)
	catalog, err := settings.New(settings.Deps{
		Settings: f.mem, Orgs: f.mem, Tx: f.mem, Audit: f.deps.Audit, Clock: f.clock, Plans: plans,
	})
	require.NoError(f.t, err)
	deps := f.deps
	deps.Limits = catalog
	svc, err := inbox.New(deps)
	require.NoError(f.t, err)
	return svc, catalog
}

// A mailbox takes its quota from the plan through the catalog and is refused
// at the plan's mailbox count (ADR-032 point 4); the same request again
// replays and changes nothing.
func TestCreateMailboxAppliesThePlanThroughTheCatalog(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		plan      string
		requested int64
		wantQuota int64
	}{
		"no quota asked takes the plan's storage": {plan: "small", wantQuota: 2 << 20},
		"an explicit quota is kept":               {plan: "small", requested: 8 << 20, wantQuota: 8 << 20},
		"a larger plan, a larger quota":           {plan: "large", wantQuota: 4 << 20},
		"no plan keeps the platform default":      {plan: "", wantQuota: model.DefaultMailboxQuota},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newFixture(t)
			svc, _ := fixture.withCatalog()
			if tt.plan != "" {
				_, err := fixture.mem.SetOrganizationPlan(t.Context(), fixture.orgA, tt.plan)
				require.NoError(t, err)
			}
			fixture.enable(fixture.adminA, fixture.domA)
			in := inbox.CreateMailboxInput{DomainID: string(fixture.domA.ID), LocalPart: "ana", QuotaBytes: tt.requested, IdempotencyKey: "mbx-ana"}
			first, err := svc.CreateMailbox(t.Context(), fixture.adminA, in)
			require.NoError(t, err)
			assert.Equal(t, tt.wantQuota, first.QuotaBytes)

			again, err := svc.CreateMailbox(t.Context(), fixture.adminA, in)
			require.NoError(t, err)
			assert.Equal(t, first.ID, again.ID, "the same request again is the same mailbox")
			count, err := fixture.mem.Stores().Inbox.CountMailboxes(t.Context(), fixture.orgA)
			require.NoError(t, err)
			assert.Equal(t, 1, count)
		})
	}
}

func TestCreateMailboxRefusesPastThePlanCount(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	svc, catalog := fixture.withCatalog()
	_, err := fixture.mem.SetOrganizationPlan(t.Context(), fixture.orgA, "small")
	require.NoError(t, err)
	fixture.enable(fixture.adminA, fixture.domA)
	fixture.enable(fixture.adminA, fixture.domA2)
	create := func(domain model.Domain, local string) error {
		_, err := svc.CreateMailbox(t.Context(), fixture.adminA, inbox.CreateMailboxInput{DomainID: string(domain.ID), LocalPart: local, IdempotencyKey: "k-" + local})
		return err
	}
	require.NoError(t, create(fixture.domA, "one"))
	require.NoError(t, create(fixture.domA2, "two"), "the count is per organization, across domains")

	err = create(fixture.domA, "three")
	assert.Equal(t, reason.QuotaExceeded, reasonOf(err))
	require.NoError(t, create(fixture.domA, "one"), "a replay of an accepted request is not counted again")

	// An organization without a plan has no mailbox limit.
	fixture.enable(fixture.adminB, fixture.domB)
	_, err = svc.CreateMailbox(t.Context(), fixture.adminB, inbox.CreateMailboxInput{DomainID: string(fixture.domB.ID), LocalPart: "bob", IdempotencyKey: "k-bob"})
	require.NoError(t, err, "an organization without a plan has no mailbox limit")

	// A staff override raises the limit for one organization.
	_, err = catalog.SetOverride(t.Context(), settings.Staff{ID: "staff_ada", Role: settings.StaffAdmin}, settings.OverrideInput{
		OrgID: fixture.orgA, Key: settings.KeyMailboxCount, Value: int64(5), Reason: "pilot", Ticket: "SUP-3",
	})
	require.NoError(t, err)
	require.NoError(t, create(fixture.domA, "three"))
}
