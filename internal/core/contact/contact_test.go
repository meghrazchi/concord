package contact_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var epoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type fixture struct {
	store   *memory.Store
	stores  ports.Stores
	svc     *contact.Service
	runner  *contact.Runner
	blobs   *blobmemory.Store
	codec   *contact.ConfirmCodec
	clock   *clock.Manual
	orgA    model.OrgID
	orgB    model.OrgID
	adminA  model.Principal
	adminB  model.Principal
	readerA model.Principal
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	store := memory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	blobs := blobmemory.New()
	keyring, err := unsubscribe.New([]byte(strings.Repeat("k", 32)))
	require.NoError(t, err)
	codec, err := contact.NewConfirmCodec(keyring)
	require.NoError(t, err)
	svc, err := contact.NewService(contact.Deps{
		Tx: store, Idempotency: store.Stores().Idempotency, IDs: ids, Clock: clk,
		Audit: audit.NewRecorder(ids, clk), Blobs: blobs, Confirm: codec,
	})
	require.NoError(t, err)
	runner, err := contact.NewRunner(contact.RunnerDeps{
		Contacts: store.Stores().Contacts, Tx: store, Blobs: blobs, IDs: ids, Clock: clk,
	}, contact.RunnerConfig{})
	require.NoError(t, err)
	fix := fixture{store: store, stores: store.Stores(), svc: svc, runner: runner, blobs: blobs, codec: codec, clock: clk}
	for i, slug := range []string{"acme", "globex"} {
		u, err := ids.NewUUID()
		require.NoError(t, err)
		id := model.NewOrgID(u)
		require.NoError(t, fix.stores.Organizations.CreateOrganization(t.Context(), model.Organization{
			ID: id, Slug: slug, Name: slug, TrustTier: model.TrustProbation, CreatedAt: epoch,
		}))
		admin := model.Principal{OrgID: id, CredentialID: "key_x", Kind: model.CredentialLive, Scopes: model.AllScopes()}
		if i == 0 {
			fix.orgA, fix.adminA = id, admin
			fix.readerA = model.Principal{OrgID: id, CredentialID: "key_r", Kind: model.CredentialLive, Scopes: []model.Scope{model.ScopeContactRead}}
		} else {
			fix.orgB, fix.adminB = id, admin
		}
	}
	return fix
}

func consent() model.Consent {
	return model.Consent{Source: "signup_form", At: epoch.Add(-time.Hour), IP: "203.0.113.7"}
}

func upsertInput(email string, provenance model.Provenance) contact.UpsertInput {
	return contact.UpsertInput{Email: email, Consent: consent(), Provenance: provenance}
}

func (f fixture) suppress(t *testing.T, org model.OrgID, email string, why model.SuppressionReason) {
	t.Helper()
	require.NoError(t, f.stores.Suppressions.AddSuppression(t.Context(), org, model.Suppression{
		ID: model.SuppressionID("sup_" + strings.ReplaceAll(email, "@", "_")), OrgID: org, Email: email, Reason: why,
		Stream: model.StreamMarketing, CreatedAt: epoch,
	}))
}

func TestUpsertStatusFollowsProvenance(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		provenance model.Provenance
		status     model.ContactStatus
		want       model.ContactStatus
	}{
		{"unknown provenance waits for confirmation", model.ProvenanceUnknown, "", model.ContactPending},
		{"default provenance is unknown", "", "", model.ContactPending},
		{"known provenance subscribes", model.ProvenanceKnown, "", model.ContactSubscribed},
		{"known provenance may ask for pending", model.ProvenanceKnown, model.ContactPending, model.ContactPending},
		{"unknown provenance cannot subscribe itself", model.ProvenanceUnknown, model.ContactSubscribed, model.ContactPending},
		{"unsubscribed is honored", model.ProvenanceKnown, model.ContactUnsubscribed, model.ContactUnsubscribed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t)
			in := upsertInput("ada@example.com", tt.provenance)
			in.Status = tt.status
			got, err := fix.svc.UpsertContact(t.Context(), fix.adminA, in)
			require.NoError(t, err)
			assert.True(t, got.Created)
			assert.Equal(t, tt.want, got.Contact.Status)
			assert.Equal(t, "signup_form", got.Contact.Consent.Source)
		})
	}
}

func TestUpsertNeverSubscribesSuppressedAddress(t *testing.T) {
	t.Parallel()
	tests := []struct {
		reason model.SuppressionReason
		want   model.ContactStatus
	}{
		{model.SuppressUnsubscribed, model.ContactUnsubscribed},
		{model.SuppressHardBounce, model.ContactBounced},
		{model.SuppressComplaint, model.ContactComplained},
		{model.SuppressVirusSender, model.ContactUnsubscribed},
	}
	for _, tt := range tests {
		t.Run(string(tt.reason), func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t)
			fix.suppress(t, fix.orgA, "gone@example.com", tt.reason)
			got, err := fix.svc.UpsertContact(t.Context(), fix.adminA, upsertInput("gone@example.com", model.ProvenanceKnown))
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Contact.Status)
		})
	}
}

func TestUpsertExistingContact(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	first, err := fix.svc.UpsertContact(ctx, fix.adminA, upsertInput("ada@example.com", model.ProvenanceUnknown))
	require.NoError(t, err)

	again := upsertInput("ADA@example.com", model.ProvenanceUnknown)
	again.Attributes = map[string]any{"plan": "pro"}
	again.Timezone = "Europe/Berlin"
	second, err := fix.svc.UpsertContact(ctx, fix.adminA, again)
	require.NoError(t, err)
	assert.False(t, second.Created)
	assert.Equal(t, first.Contact.ID, second.Contact.ID)
	assert.Equal(t, model.ContactPending, second.Contact.Status, "an unasked upsert leaves the status")
	assert.Equal(t, "Europe/Berlin", second.Contact.Timezone)

	vouched, err := fix.svc.UpsertContact(ctx, fix.adminA, upsertInput("ada@example.com", model.ProvenanceKnown))
	require.NoError(t, err)
	assert.Equal(t, model.ContactSubscribed, vouched.Contact.Status, "known provenance confirms a pending contact")

	unsub := upsertInput("ada@example.com", model.ProvenanceKnown)
	unsub.Status = model.ContactUnsubscribed
	moved, err := fix.svc.UpsertContact(ctx, fix.adminA, unsub)
	require.NoError(t, err)
	assert.Equal(t, model.ContactUnsubscribed, moved.Contact.Status)
}

func TestUpsertComplainedContactStaysComplained(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	created, err := fix.svc.UpsertContact(ctx, fix.adminA, upsertInput("ada@example.com", model.ProvenanceKnown))
	require.NoError(t, err)
	_, err = fix.stores.Contacts.SetContactStatus(ctx, fix.orgA, created.Contact.ID,
		model.ContactStatusChange{To: model.ContactComplained, At: epoch})
	require.NoError(t, err)

	again := upsertInput("ada@example.com", model.ProvenanceKnown)
	again.Status = model.ContactSubscribed
	_, err = fix.svc.UpsertContact(ctx, fix.adminA, again)
	require.ErrorIs(t, err, model.ErrConflict)
}

func TestUpsertValidation(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	tests := []struct {
		name   string
		mutate func(*contact.UpsertInput)
	}{
		{"bad email", func(in *contact.UpsertInput) { in.Email = "nope" }},
		{"consent source missing", func(in *contact.UpsertInput) { in.Consent.Source = "" }},
		{"consent time missing", func(in *contact.UpsertInput) { in.Consent.At = time.Time{} }},
		{"consent in the future", func(in *contact.UpsertInput) { in.Consent.At = epoch.Add(time.Hour) }},
		{"consent ip invalid", func(in *contact.UpsertInput) { in.Consent.IP = "999.1.1.1" }},
		{"unknown provenance value", func(in *contact.UpsertInput) { in.Provenance = "maybe" }},
		{"bounced cannot be requested", func(in *contact.UpsertInput) { in.Status = model.ContactBounced }},
		{"timezone not IANA", func(in *contact.UpsertInput) { in.Timezone = "Mars/Base" }},
		{"attributes over 16 KB", func(in *contact.UpsertInput) {
			in.Attributes = map[string]any{"bio": strings.Repeat("x", model.MaxContactAttributesBytes+1)}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := upsertInput("ada@example.com", model.ProvenanceKnown)
			tt.mutate(&in)
			_, err := fix.svc.UpsertContact(t.Context(), fix.adminA, in)
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
}

func TestUpsertIdempotency(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	in := upsertInput("ada@example.com", model.ProvenanceKnown)
	in.IdempotencyKey = "key-1"
	first, err := fix.svc.UpsertContact(ctx, fix.adminA, in)
	require.NoError(t, err)
	assert.True(t, first.Created)
	replay, err := fix.svc.UpsertContact(ctx, fix.adminA, in)
	require.NoError(t, err)
	assert.False(t, replay.Created)
	assert.Equal(t, first.Contact.ID, replay.Contact.ID)

	in.Timezone = "Europe/Berlin"
	_, err = fix.svc.UpsertContact(ctx, fix.adminA, in)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict)
}

func TestScopesAndTenantIsolation(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	_, err := fix.svc.UpsertContact(ctx, fix.readerA, upsertInput("ada@example.com", model.ProvenanceKnown))
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fix.svc.UpsertContact(ctx, model.Principal{}, upsertInput("ada@example.com", model.ProvenanceKnown))
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	stored, err := fix.svc.UpsertContact(ctx, fix.adminA, upsertInput("ada@example.com", model.ProvenanceKnown))
	require.NoError(t, err)
	_, err = fix.svc.GetContact(ctx, fix.readerA, stored.Contact.ID)
	require.NoError(t, err)
	_, err = fix.svc.GetContact(ctx, fix.adminB, stored.Contact.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "another organization cannot read the contact")
	require.ErrorIs(t, fix.svc.DeleteContact(ctx, fix.adminB, stored.Contact.ID), model.ErrNotFound)
	require.ErrorIs(t, fix.svc.DeleteContact(ctx, fix.readerA, stored.Contact.ID), model.ErrPermissionDenied)

	page, err := fix.svc.ListContacts(ctx, fix.adminB, model.ContactFilter{}, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
}

func TestEraseAndExport(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	_, err := fix.svc.UpsertContact(ctx, fix.adminA, upsertInput("ada@example.com", model.ProvenanceKnown))
	require.NoError(t, err)

	exported, err := fix.svc.ExportContact(ctx, fix.readerA, "ADA@example.com")
	require.NoError(t, err)
	assert.Equal(t, "ada@example.com", exported.Email)

	existed, err := fix.svc.EraseContact(ctx, fix.adminA, "ada@example.com")
	require.NoError(t, err)
	assert.True(t, existed)
	existed, err = fix.svc.EraseContact(ctx, fix.adminA, "ada@example.com")
	require.NoError(t, err)
	assert.False(t, existed)
	_, err = fix.svc.ExportContact(ctx, fix.adminA, "ada@example.com")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = fix.svc.EraseContact(ctx, fix.readerA, "ada@example.com")
	require.ErrorIs(t, err, model.ErrPermissionDenied)
}

func TestDoubleOptIn(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	pending, err := fix.svc.UpsertContact(ctx, fix.adminA, upsertInput("ada@example.com", model.ProvenanceUnknown))
	require.NoError(t, err)
	require.Equal(t, model.ContactPending, pending.Contact.Status)

	issued, err := fix.svc.IssueConfirmationToken(ctx, fix.adminA, pending.Contact.ID)
	require.NoError(t, err)
	assert.Equal(t, epoch.Add(contact.ConfirmTokenTTL), issued.Expires)

	already, err := fix.svc.Confirm(ctx, issued.Token)
	require.NoError(t, err)
	assert.False(t, already)
	confirmed, err := fix.svc.GetContact(ctx, fix.adminA, pending.Contact.ID)
	require.NoError(t, err)
	assert.Equal(t, model.ContactSubscribed, confirmed.Status)
	assert.Equal(t, epoch, confirmed.DoubleOptInAt)

	already, err = fix.svc.Confirm(ctx, issued.Token)
	require.NoError(t, err)
	assert.True(t, already, "a second click is a no-op")
	_, err = fix.svc.IssueConfirmationToken(ctx, fix.adminA, pending.Contact.ID)
	require.ErrorIs(t, err, model.ErrConflict, "only pending contacts confirm")
}

func TestConfirmRefusals(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	pending, err := fix.svc.UpsertContact(ctx, fix.adminA, upsertInput("ada@example.com", model.ProvenanceUnknown))
	require.NoError(t, err)
	issued, err := fix.svc.IssueConfirmationToken(ctx, fix.adminA, pending.Contact.ID)
	require.NoError(t, err)

	_, err = fix.svc.Confirm(ctx, "not-a-token")
	require.ErrorIs(t, err, contact.ErrInvalidConfirmToken)
	_, err = fix.svc.Confirm(ctx, tamperToken(issued.Token))
	require.ErrorIs(t, err, contact.ErrInvalidConfirmToken, "a tampered token")

	fix.suppress(t, fix.orgA, "ada@example.com", model.SuppressUnsubscribed)
	_, err = fix.svc.Confirm(ctx, issued.Token)
	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, reason.Suppressed, rejection.Reason, "a suppressed address never becomes subscribed")

	fix.clock.Advance(contact.ConfirmTokenTTL + time.Second)
	_, err = fix.svc.Confirm(ctx, issued.Token)
	require.ErrorIs(t, err, contact.ErrInvalidConfirmToken, "an expired token")

	require.NoError(t, fix.svc.DeleteContact(ctx, fix.adminA, pending.Contact.ID))
	fix.clock.Advance(-contact.ConfirmTokenTTL)
	_, err = fix.svc.Confirm(ctx, issued.Token)
	require.ErrorIs(t, err, contact.ErrInvalidConfirmToken, "a deleted contact looks like a stale token")
}

func TestConfirmationNeedsKeyring(t *testing.T) {
	t.Parallel()
	store := memory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	svc, err := contact.NewService(contact.Deps{
		Tx: store, Idempotency: store.Stores().Idempotency, IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk), Blobs: blobmemory.New(),
	})
	require.NoError(t, err)
	_, err = svc.Confirm(t.Context(), "token")
	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, reason.Unavailable, rejection.Reason)
}

func TestNewServiceRequiresDependencies(t *testing.T) {
	t.Parallel()
	_, err := contact.NewService(contact.Deps{})
	require.Error(t, err)
	_, err = contact.NewRunner(contact.RunnerDeps{}, contact.RunnerConfig{})
	require.Error(t, err)
	_, err = contact.NewConfirmCodec(nil)
	require.Error(t, err)
}

// tamperToken changes one character inside the HMAC of token, always to a
// different one. (Overwriting the tail with fixed characters is a no-op
// whenever the token already ends with them, which made the check flaky.)
func tamperToken(token string) string {
	tampered := []byte(token)
	inHMAC := len(tampered) - 10
	if tampered[inHMAC] == 'A' {
		tampered[inHMAC] = 'B'
	} else {
		tampered[inHMAC] = 'A'
	}
	return string(tampered)
}
