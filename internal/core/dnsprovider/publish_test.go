package dnsprovider

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// TestPublishDNS checks the system apply the DKIM rotator uses: it writes
// the plan, audits the system as the actor, and refuses without a
// connection or while another apply runs.
func TestPublishDNS(t *testing.T) {
	t.Parallel()
	h := &hookedProviders{}
	env := newFixture(t, hooked(h))
	ctx := t.Context()

	require.ErrorIs(t, env.svc.PublishDNS(ctx, env.orgA, env.domA.ID), model.ErrNotFound, "no provider connection")

	env.connect(env.adminA, env.domA, secretToken)
	var busy error
	h.app = func(ctx context.Context, next ports.DNSZoneClient, zone string, recs []model.ZoneRecord) error {
		if busy == nil {
			busy = env.svc.PublishDNS(ctx, env.orgA, env.domA.ID)
		}
		return next.AppendRecords(ctx, zone, recs)
	}
	require.NoError(t, env.svc.PublishDNS(ctx, env.orgA, env.domA.ID))
	require.ErrorIs(t, busy, model.ErrConflict, "the lease serializes system and customer applies")
	assert.NotEmpty(t, spfAt(env.zones.Records("acme.com")), "the plan is published")

	events, err := env.stores.Audit.ListAudit(ctx, env.orgA, model.AuditFilter{}, model.PageRequest{})
	require.NoError(t, err)
	var system int
	for _, e := range events.Items {
		if e.Action == ActionApply && e.ActorType == model.ActorSystem {
			system++
		}
	}
	assert.Equal(t, 1, system, "one system apply is audited")
}

// TestApplyWithdrawsErasedDKIMKeys checks that an apply removes the
// records of erased keys, exactly, and keeps every foreign record at the
// same name.
func TestApplyWithdrawsErasedDKIMKeys(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	ctx := t.Context()
	pub := []byte("erased-public-key")
	require.NoError(t, env.stores.Domains.PutDKIMKey(ctx, env.orgA, model.DKIMKey{
		OrgID: env.orgA, DomainID: env.domA.ID, Selector: "c202501", Algorithm: model.DKIMRSASHA256, PublicKey: pub,
		Status: model.DKIMKeyRetired, CreatedAt: epoch, RetiredAt: epoch, ErasedAt: epoch,
	}))
	const name = "c202501._domainkey.acme.com"
	erased := model.ZoneRecord{Name: name, Type: model.DNSTypeTXT, Value: "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(pub), TTL: 300}
	foreign := []model.ZoneRecord{
		{Name: name, Type: model.DNSTypeTXT, Value: "v=DKIM1; k=rsa; p=c29tZW9uZS1lbHNl", TTL: 300},
		{Name: name, Type: model.DNSTypeTXT, Value: "verification=keep", TTL: 300},
	}
	env.zones.AddZone("acme.com", secretToken, append([]model.ZoneRecord{erased}, foreign...)...)
	env.connect(env.adminA, env.domA, secretToken)

	require.NoError(t, env.apply(t))
	zone := env.zones.Records("acme.com")
	assert.NotContains(t, zone, erased, "the erased key's record is withdrawn")
	for _, r := range foreign {
		assert.Contains(t, zone, r, "foreign records at the selector are kept")
	}
}
