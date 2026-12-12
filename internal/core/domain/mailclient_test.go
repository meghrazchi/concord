package domain

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

// enableInbox turns inbound mail on for the domain.
func (f *fixture) enableInbox(target model.Domain) {
	f.t.Helper()
	require.NoError(f.t, f.stores.Inbox.PutInboundSettings(f.t.Context(), target.OrgID, model.InboundSettings{
		OrgID: target.OrgID, DomainID: target.ID, Enabled: true, Shard: "s1", UpdatedAt: f.clock.Now(),
	}))
}

func clientConfigRecords(plan []model.DNSRecord) []model.DNSRecord {
	var out []model.DNSRecord
	for _, rec := range plan {
		if rec.Purpose == model.DNSClientConfig {
			out = append(out, rec)
		}
	}
	return out
}

// verifiedAcme creates and verifies acme.test.
func verifiedAcme(t *testing.T, fixture *fixture) model.Domain {
	t.Helper()
	acme, plan := fixture.create(fixture.adminA, "acme.test")
	fixture.publish(plan)
	_, _, err := fixture.svc.Verify(t.Context(), fixture.adminA, string(acme.ID), "")
	require.NoError(t, err)
	return acme
}

func TestPlanHasMailClientRecordsOnlyForInboxDomains(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.svc.inbox = fixture.stores.Inbox
	acme, _ := fixture.create(fixture.adminA, "acme.test")

	_, plan, err := fixture.svc.GetDNSPlan(t.Context(), fixture.adminA, string(acme.ID))
	require.NoError(t, err)
	assert.Empty(t, clientConfigRecords(plan), "no inbox, no client records")

	fixture.enableInbox(acme)
	_, plan, err = fixture.svc.GetDNSPlan(t.Context(), fixture.adminA, string(acme.ID))
	require.NoError(t, err)
	records := clientConfigRecords(plan)
	require.Len(t, records, 9, "two CNAMEs and seven SRV records")
	assert.Equal(t, "autoconfig.acme.test", records[0].Name)
	assert.Equal(t, "autodiscover.acme.test", records[1].Name)
	for _, rec := range records[:2] {
		assert.Equal(t, model.DNSTypeCNAME, rec.Type)
		assert.Equal(t, "autoconfig.concord.example", rec.Value)
	}
	for _, rec := range records {
		assert.False(t, rec.Required, "mail clients fall back to manual setup: %s", rec.Name)
	}

	_, applied, _, err := fixture.svc.ApplyPlan(t.Context(), acme.OrgID, acme.ID)
	require.NoError(t, err)
	assert.Len(t, clientConfigRecords(applied), 9, "apply and verification see the same plan")
}

func TestPlanWithoutInboxStoreHasNoMailClientRecords(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	acme, _ := fixture.create(fixture.adminA, "acme.test")
	fixture.enableInbox(acme)
	_, plan, err := fixture.svc.GetDNSPlan(t.Context(), fixture.adminA, string(acme.ID))
	require.NoError(t, err)
	assert.Empty(t, clientConfigRecords(plan))
}

func TestMailClientServersFor(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.svc.inbox = fixture.stores.Inbox
	ctx := t.Context()
	acme := verifiedAcme(t, fixture)

	_, err := fixture.svc.MailClientServersFor(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound, "a verified domain without inbound mail has no client config")

	fixture.enableInbox(acme)
	servers, err := fixture.svc.MailClientServersFor(ctx, "acme.test")
	require.NoError(t, err)
	assert.Equal(t, []MailClientServer{
		{MailProtocolIMAP, "imap.concord.example", 993, MailSecurityTLS},
		{MailProtocolPOP3, "pop.concord.example", 995, MailSecurityTLS},
		{MailProtocolSMTP, "smtp.concord.example", 465, MailSecurityTLS},
		{MailProtocolSMTP, "smtp.concord.example", 587, MailSecurityStartTLS},
	}, servers)

	for _, name := range []string{"", "unknown.test", "ACME.test", "a b"} {
		_, err := fixture.svc.MailClientServersFor(ctx, name)
		require.ErrorIs(t, err, model.ErrNotFound, name)
	}

	_, err = fixture.stores.Domains.UpdateDomainStatus(ctx, fixture.orgA, acme.ID, model.DomainSuspended, fixture.clock.Now())
	require.NoError(t, err)
	_, err = fixture.svc.MailClientServersFor(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound, "a suspended domain has no client config")
}

func TestMailClientServersForWithoutInboxStore(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	verifiedAcme(t, fixture)
	_, err := fixture.svc.MailClientServersFor(t.Context(), "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
}
