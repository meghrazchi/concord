package domain

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func ptr[T any](v T) *T { return &v }

// bindCredential stores a credential of the principal's organization bound
// to domainID (empty: not bound).
func (fix *fixture) bindCredential(org model.OrgID, keyID string, domainID model.DomainID) model.Credential {
	fix.t.Helper()
	u, err := fix.ids.NewUUID()
	require.NoError(fix.t, err)
	cred := model.Credential{
		ID: model.NewCredentialID(u), OrgID: org, Name: "key", Kind: model.CredentialLive, KeyID: keyID,
		SecretHash: "hash", Scopes: []model.Scope{model.ScopeSendTx}, DomainID: domainID, CreatedAt: epoch,
	}
	require.NoError(fix.t, fix.stores.Credentials.CreateCredential(fix.t.Context(), org, cred))
	return cred
}

func (fix *fixture) auditActions(org model.OrgID) []string {
	fix.t.Helper()
	page, err := fix.stores.Audit.ListAudit(fix.t.Context(), org, model.AuditFilter{}, model.PageRequest{Size: 100})
	require.NoError(fix.t, err)
	actions := make([]string, 0, len(page.Items))
	for i := range page.Items {
		actions = append(actions, page.Items[i].Action)
	}
	return actions
}

func (fix *fixture) status(org model.OrgID, id model.DomainID) model.DomainStatus {
	fix.t.Helper()
	got, err := fix.stores.Domains.GetDomain(fix.t.Context(), org, id)
	require.NoError(fix.t, err)
	return got.Status
}

func TestPauseAndResumeAVerifiedDomain(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	created, plan := fix.create(fix.adminA, "acme.example")
	fix.publish(plan)
	_, _, err := fix.svc.Verify(t.Context(), fix.adminA, string(created.ID), "")
	require.NoError(t, err)
	require.Equal(t, model.DomainActive, fix.status(fix.orgA, created.ID))

	paused, err := fix.svc.Update(t.Context(), fix.adminA, string(created.ID), Update{Paused: ptr(true)})
	require.NoError(t, err)
	assert.Equal(t, model.DomainPaused, paused.Status)
	assert.False(t, paused.Status.CanSend(), "a paused domain does not send")

	// A manual check of a paused domain must not reactivate it.
	_, _, err = fix.svc.Verify(t.Context(), fix.adminA, string(created.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainPaused, fix.status(fix.orgA, created.ID))

	resumed, err := fix.svc.Update(t.Context(), fix.adminA, string(created.ID), Update{Paused: ptr(false)})
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, resumed.Status, "the records are still published, so the check reactivates it")
	assert.Contains(t, fix.auditActions(fix.orgA), ActionPause)
	assert.Contains(t, fix.auditActions(fix.orgA), ActionResume)
}

func TestResumeWithUnpublishedRecordsStaysPending(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	created, _ := fix.create(fix.adminA, "acme.example")
	_, err := fix.svc.Update(t.Context(), fix.adminA, string(created.ID), Update{Paused: ptr(true)})
	require.NoError(t, err)

	resumed, err := fix.svc.Update(t.Context(), fix.adminA, string(created.ID), Update{Paused: ptr(false)})
	require.NoError(t, err)
	assert.Equal(t, model.DomainPending, resumed.Status)
}

func TestResumeWithoutAResolverStaysPending(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, func(d *Deps) { d.Resolver = nil })
	created, _ := fix.create(fix.adminA, "acme.example")
	_, err := fix.svc.Update(t.Context(), fix.adminA, string(created.ID), Update{Paused: ptr(true)})
	require.NoError(t, err)
	resumed, err := fix.svc.Update(t.Context(), fix.adminA, string(created.ID), Update{Paused: ptr(false)})
	require.NoError(t, err)
	assert.Equal(t, model.DomainPending, resumed.Status, "the reconciler checks it later")
}

func TestUpdateIsIdempotent(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	created, _ := fix.create(fix.adminA, "acme.example")
	got, err := fix.svc.Update(t.Context(), fix.adminA, string(created.ID), Update{Paused: ptr(false)})
	require.NoError(t, err, "resuming a domain that is not paused changes nothing")
	assert.Equal(t, model.DomainPending, got.Status)

	for range 2 {
		got, err = fix.svc.Update(t.Context(), fix.adminA, string(created.ID), Update{Paused: ptr(true)})
		require.NoError(t, err)
		assert.Equal(t, model.DomainPaused, got.Status)
	}
	pauses := 0
	for _, action := range fix.auditActions(fix.orgA) {
		if action == ActionPause {
			pauses++
		}
	}
	assert.Equal(t, 1, pauses, "only the change is audited")
}

func TestUpdateRefusals(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	created, _ := fix.create(fix.adminA, "acme.example")
	other, _ := fix.create(fix.adminA, "other.example")
	id := string(created.ID)
	pause := Update{Paused: ptr(true)}

	readOnly := fix.adminA
	readOnly.Scopes = []model.Scope{model.ScopeDNSRead}
	_, err := fix.svc.Update(t.Context(), readOnly, id, pause)
	require.ErrorIs(t, err, model.ErrPermissionDenied)

	_, err = fix.svc.Update(t.Context(), model.Principal{}, id, pause)
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	_, err = fix.svc.Update(t.Context(), fix.adminB, id, pause)
	require.ErrorIs(t, err, model.ErrNotFound, "another tenant cannot see the domain")

	bound := fix.adminA
	bound.DomainID = other.ID
	_, err = fix.svc.Update(t.Context(), bound, id, pause)
	require.ErrorIs(t, err, model.ErrNotFound, "a key bound to another domain cannot see it")

	_, err = fix.svc.Update(t.Context(), fix.adminA, "dom_nope", pause)
	require.ErrorIs(t, err, model.ErrInvalid)

	_, err = fix.svc.Update(t.Context(), fix.adminA, id, Update{})
	require.ErrorIs(t, err, model.ErrInvalid, "an empty update is refused")

	assert.Equal(t, model.DomainPending, fix.status(fix.orgA, created.ID), "nothing changed")
	assert.NotContains(t, fix.auditActions(fix.orgA), ActionPause)
}

func TestUpdateOfAPlatformSuspendedDomainIsRefused(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	created, _ := fix.create(fix.adminA, "acme.example")
	_, err := fix.stores.Domains.UpdateDomainStatus(t.Context(), fix.orgA, created.ID, model.DomainSuspended, epoch)
	require.NoError(t, err)

	for _, paused := range []bool{true, false} {
		_, err = fix.svc.Update(t.Context(), fix.adminA, string(created.ID), Update{Paused: ptr(paused)})
		require.ErrorIs(t, err, model.ErrPermissionDenied)
	}
	assert.Equal(t, model.DomainSuspended, fix.status(fix.orgA, created.ID))
}

func TestDeleteRemovesTheDomainAndRevokesItsCredentials(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	target, _ := fix.create(fix.adminA, "acme.example")
	sibling, _ := fix.create(fix.adminA, "sibling.example")
	bound := fix.bindCredential(fix.orgA, "kid-bound", target.ID)
	boundToo := fix.bindCredential(fix.orgA, "kid-bound-too", target.ID)
	elsewhere := fix.bindCredential(fix.orgA, "kid-elsewhere", sibling.ID)
	unbound := fix.bindCredential(fix.orgA, "kid-unbound", "")

	require.NoError(t, fix.svc.Delete(t.Context(), fix.adminA, string(target.ID)))

	_, err := fix.stores.Domains.GetDomain(t.Context(), fix.orgA, target.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fix.stores.Domains.GetDomain(t.Context(), fix.orgA, sibling.ID)
	require.NoError(t, err, "the other domain stays")

	for _, revoked := range []model.Credential{bound, boundToo} {
		got, err := fix.stores.Credentials.GetCredential(t.Context(), fix.orgA, revoked.ID)
		require.NoError(t, err)
		assert.True(t, got.Revoked(), "a domain-bound credential is revoked")
	}
	for _, kept := range []model.Credential{elsewhere, unbound} {
		got, err := fix.stores.Credentials.GetCredential(t.Context(), fix.orgA, kept.ID)
		require.NoError(t, err)
		assert.False(t, got.Revoked())
	}
	assert.ElementsMatch(t, []model.CredentialID{bound.ID, boundToo.ID}, fix.revoked.all(),
		"every revoked credential's cached authentication is ended after the commit")
	assert.Contains(t, fix.auditActions(fix.orgA), ActionDelete)

	// The name is free again, for any organization.
	_, _, err = fix.svc.Create(t.Context(), fix.adminB, CreateInput{Name: "acme.example"})
	require.NoError(t, err)
}

func TestDeleteIsRefusedWhileInboxObjectsExist(t *testing.T) {
	t.Parallel()
	for name, add := range map[string]func(fix *fixture, dom model.Domain){
		"mailbox": func(fix *fixture, dom model.Domain) {
			require.NoError(fix.t, fix.stores.Inbox.CreateMailbox(fix.t.Context(), dom.OrgID, model.Mailbox{
				ID: model.NewMailboxID(fix.uuid()), OrgID: dom.OrgID, DomainID: dom.ID, LocalPart: "ana",
				QuotaBytes: model.DefaultMailboxQuota, Active: true, Status: model.MailboxProvisioning, CreatedAt: epoch, UpdatedAt: epoch,
			}))
		},
		"alias": func(fix *fixture, dom model.Domain) {
			require.NoError(fix.t, fix.stores.Inbox.CreateAlias(fix.t.Context(), dom.OrgID, model.Alias{
				ID: model.NewAliasID(fix.uuid()), OrgID: dom.OrgID, DomainID: dom.ID, LocalPart: "sales",
				Targets: []string{"ana@" + dom.Name}, CreatedAt: epoch,
			}))
		},
		"route": func(fix *fixture, dom model.Domain) {
			require.NoError(fix.t, fix.stores.Inbox.CreateInboundRoute(fix.t.Context(), dom.OrgID, model.InboundRoute{
				ID: model.NewInboundRouteID(fix.uuid()), OrgID: dom.OrgID, DomainID: dom.ID, Pattern: "reply+*",
				WebhookURL: "https://hooks.example.com/mail", SecretSealed: []byte("sealed"), CreatedAt: epoch,
			}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t)
			dom, _ := fix.create(fix.adminA, "acme.example")
			bound := fix.bindCredential(fix.orgA, "kid-bound", dom.ID)
			add(fix, dom)

			err := fix.svc.Delete(t.Context(), fix.adminA, string(dom.ID))
			var rejection *model.RejectionError
			require.ErrorAs(t, err, &rejection)
			assert.Equal(t, reason.DomainInUse, rejection.Reason)
			assert.Contains(t, rejection.Message, "Delete them first")

			_, err = fix.stores.Domains.GetDomain(t.Context(), fix.orgA, dom.ID)
			require.NoError(t, err, "the domain stays")
			got, err := fix.stores.Credentials.GetCredential(t.Context(), fix.orgA, bound.ID)
			require.NoError(t, err)
			assert.False(t, got.Revoked(), "a refused delete revokes nothing")
			assert.Empty(t, fix.revoked.all())
			assert.NotContains(t, fix.auditActions(fix.orgA), ActionDelete)
		})
	}
}

func TestDeleteRefusals(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	created, _ := fix.create(fix.adminA, "acme.example")
	id := string(created.ID)

	readOnly := fix.adminA
	readOnly.Scopes = []model.Scope{model.ScopeDNSRead}
	require.ErrorIs(t, fix.svc.Delete(t.Context(), readOnly, id), model.ErrPermissionDenied)
	require.ErrorIs(t, fix.svc.Delete(t.Context(), model.Principal{}, id), model.ErrUnauthenticated)
	require.ErrorIs(t, fix.svc.Delete(t.Context(), fix.adminB, id), model.ErrNotFound, "another tenant cannot delete it")
	require.ErrorIs(t, fix.svc.Delete(t.Context(), fix.adminA, "bad"), model.ErrInvalid)

	require.NoError(t, fix.svc.Delete(t.Context(), fix.adminA, id))
	require.ErrorIs(t, fix.svc.Delete(t.Context(), fix.adminA, id), model.ErrNotFound, "deleting twice")
	_, err := fix.stores.Domains.GetDomain(t.Context(), fix.orgA, created.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestNewRequiresACredentialInvalidator(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, err := New(Deps{
		Domains: fix.stores.Domains, Tx: fix.mem, Idempotency: fix.stores.Idempotency, IDs: fix.ids, Clock: fix.clock,
		Audit: fix.svc.audit, Logger: fix.svc.log,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Credentials")
}
