package porttest

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func contactInput(t *testing.T, n int, email string, status model.ContactStatus) model.ContactUpsert {
	t.Helper()
	return model.ContactUpsert{
		ID: model.NewContactID(newUUID(t)), Email: email, Attributes: map[string]any{"plan": "free", "seats": float64(n)},
		Timezone: "Europe/Berlin", Status: status,
		Consent: model.Consent{Source: "signup_form", At: at(n), IP: "203.0.113.7"}, At: at(n),
	}
}

func upsertOne(ctx context.Context, t *testing.T, stores ports.Stores, orgID model.OrgID, in model.ContactUpsert) model.ContactUpsertResult {
	t.Helper()
	out, err := stores.Contacts.UpsertContacts(ctx, orgID, []model.ContactUpsert{in})
	require.NoError(t, err)
	require.Len(t, out, 1)
	return out[0]
}

func audienceInput(t *testing.T, orgID model.OrgID, n int, name string) model.Audience {
	t.Helper()
	return model.Audience{
		ID: model.NewAudienceID(newUUID(t)), OrgID: orgID, Name: name, Kind: model.AudienceStatic, CreatedAt: at(n), UpdatedAt: at(n),
	}
}

// RunContactStoreSuite runs the ports.ContactStore contract.
func RunContactStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("UpsertCreatesThenUpdatesByAddress", func(t *testing.T) { t.Parallel(); contactUpsertRoundTrip(t, newStores) })
	t.Run("UpsertBatchRules", func(t *testing.T) { t.Parallel(); contactUpsertBatchRules(t, newStores) })
	t.Run("GetAndFindAreTenantScoped", func(t *testing.T) { t.Parallel(); contactTenantScope(t, newStores) })
	t.Run("StatusTransitions", func(t *testing.T) { t.Parallel(); contactStatusTransitions(t, newStores) })
	t.Run("StatusByEmail", func(t *testing.T) { t.Parallel(); contactStatusByEmail(t, newStores) })
	t.Run("ListAndCountPaginate", func(t *testing.T) { t.Parallel(); contactListPagination(t, newStores) })
	t.Run("SegmentsSelectWhatMatchSays", func(t *testing.T) { t.Parallel(); contactSegmentParity(t, newStores) })
	t.Run("DeleteRemovesMemberships", func(t *testing.T) { t.Parallel(); contactDelete(t, newStores) })
	t.Run("AudienceLifecycle", func(t *testing.T) { t.Parallel(); audienceLifecycle(t, newStores) })
	t.Run("AudienceMembers", func(t *testing.T) { t.Parallel(); audienceMembers(t, newStores) })
	t.Run("ImportJobLifecycle", func(t *testing.T) { t.Parallel(); importJobLifecycle(t, newStores) })
}

func contactUpsertRoundTrip(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	first := contactInput(t, 1, "Ada.Lovelace@Example.test", model.ContactPending)
	created := upsertOne(ctx, t, stores, org.ID, first)
	assert.True(t, created.Created)
	got := created.Contact
	assert.Equal(t, first.ID, got.ID)
	assert.Equal(t, model.ContactPending, got.Status)
	assert.Equal(t, "Europe/Berlin", got.Timezone)
	assert.Equal(t, "203.0.113.7", got.Consent.IP)
	assert.Equal(t, "signup_form", got.Consent.Source)
	assert.InDelta(t, 1, got.Attributes["seats"], 0)
	sameTime(t, at(1), got.CreatedAt)
	assert.True(t, got.DoubleOptInAt.IsZero())

	// The same address in another case updates the contact: it keeps its
	// ID, status and creation time, and takes the new attributes and consent.
	second := contactInput(t, 2, "ada.lovelace@example.test", model.ContactSubscribed)
	second.Attributes = map[string]any{"plan": "pro"}
	second.Timezone = ""
	second.Consent = model.Consent{Source: "api", At: at(2)}
	updated := upsertOne(ctx, t, stores, org.ID, second)
	assert.False(t, updated.Created)
	assert.Equal(t, first.ID, updated.Contact.ID, "an existing contact keeps its ID")
	assert.Equal(t, model.ContactPending, updated.Contact.Status, "an upsert never changes the status of an existing contact")
	assert.Equal(t, map[string]any{"plan": "pro"}, updated.Contact.Attributes)
	assert.Empty(t, updated.Contact.Timezone)
	assert.Equal(t, "api", updated.Contact.Consent.Source)
	assert.Empty(t, updated.Contact.Consent.IP)
	sameTime(t, at(1), updated.Contact.CreatedAt)
	sameTime(t, at(2), updated.Contact.UpdatedAt)

	byEmail, err := stores.Contacts.FindContactByEmail(ctx, org.ID, "ADA.LOVELACE@example.test")
	require.NoError(t, err)
	assert.Equal(t, first.ID, byEmail.ID, "addresses compare case-insensitively")

	confirmed := contactInput(t, 3, "grace@example.test", model.ContactSubscribed)
	confirmed.DoubleOptInAt = at(3)
	stored := upsertOne(ctx, t, stores, org.ID, confirmed)
	sameTime(t, at(3), stored.Contact.DoubleOptInAt)
}

func contactUpsertBatchRules(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	store := stores.Contacts

	out, err := store.UpsertContacts(ctx, org.ID, []model.ContactUpsert{
		contactInput(t, 1, "a@example.test", model.ContactPending), contactInput(t, 2, "b@example.test", model.ContactPending),
	})
	require.NoError(t, err)
	require.Len(t, out, 2)
	assert.Equal(t, "a@example.test", out[0].Contact.Email, "results follow the input order")
	assert.Equal(t, "b@example.test", out[1].Contact.Email)

	_, err = store.UpsertContacts(ctx, org.ID, nil)
	require.ErrorIs(t, err, model.ErrInvalid, "an empty batch")
	tooMany := make([]model.ContactUpsert, ports.MaxContactUpsertBatch+1)
	_, err = store.UpsertContacts(ctx, org.ID, tooMany)
	require.ErrorIs(t, err, model.ErrInvalid, "an oversized batch")
	_, err = store.UpsertContacts(ctx, org.ID, []model.ContactUpsert{
		contactInput(t, 3, "dup@example.test", model.ContactPending), contactInput(t, 3, "DUP@example.test", model.ContactPending),
	})
	require.ErrorIs(t, err, model.ErrInvalid, "an address twice in one batch")

	noConsent := contactInput(t, 4, "c@example.test", model.ContactPending)
	noConsent.Consent = model.Consent{}
	_, err = store.UpsertContacts(ctx, org.ID, []model.ContactUpsert{noConsent})
	require.ErrorIs(t, err, model.ErrInvalid, "consent provenance is required")
	badStatus := contactInput(t, 4, "c@example.test", "limbo")
	_, err = store.UpsertContacts(ctx, org.ID, []model.ContactUpsert{badStatus})
	require.ErrorIs(t, err, model.ErrInvalid)

	// The batch is atomic: a failing member leaves the others unwritten.
	good := contactInput(t, 5, "atomic@example.test", model.ContactPending)
	clash := contactInput(t, 5, "clash@example.test", model.ContactPending)
	clash.ID = out[0].Contact.ID // the ID of another contact
	_, err = store.UpsertContacts(ctx, org.ID, []model.ContactUpsert{good, clash})
	require.ErrorIs(t, err, model.ErrConflict)
	_, err = store.FindContactByEmail(ctx, org.ID, "atomic@example.test")
	require.ErrorIs(t, err, model.ErrNotFound, "a failed batch writes nothing")

	_, err = store.UpsertContacts(ctx, missingOrg(t), []model.ContactUpsert{contactInput(t, 6, "x@example.test", model.ContactPending)})
	require.ErrorIs(t, err, model.ErrNotFound, "an unknown organization")
}

func contactTenantScope(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	contact := upsertOne(ctx, t, stores, orgA.ID, contactInput(t, 1, "shared@example.test", model.ContactSubscribed)).Contact

	_, err := stores.Contacts.GetContact(ctx, orgB.ID, contact.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Contacts.FindContactByEmail(ctx, orgB.ID, "shared@example.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Contacts.GetContact(ctx, orgA.ID, model.NewContactID(newUUID(t)))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Contacts.GetContact(ctx, orgA.ID, "garbage")
	require.ErrorIs(t, err, model.ErrNotFound, "a malformed ID is not found")
	require.ErrorIs(t, stores.Contacts.DeleteContact(ctx, orgB.ID, contact.ID), model.ErrNotFound)
	_, err = stores.Contacts.SetContactStatus(ctx, orgB.ID, contact.ID, model.ContactStatusChange{To: model.ContactUnsubscribed, At: at(2)})
	require.ErrorIs(t, err, model.ErrNotFound)
	changed, err := stores.Contacts.SetContactStatusByEmail(ctx, orgB.ID, "shared@example.test", model.ContactUnsubscribed, at(2))
	require.NoError(t, err)
	assert.False(t, changed, "another tenant's contact is untouched")

	// The same address is a different contact in another organization.
	other := upsertOne(ctx, t, stores, orgB.ID, contactInput(t, 3, "shared@example.test", model.ContactPending))
	assert.True(t, other.Created)
	assert.NotEqual(t, contact.ID, other.Contact.ID)
	page, err := stores.Contacts.ListContacts(ctx, orgA.ID, model.ContactFilter{}, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, contact.ID, page.Items[0].ID)
}

func contactStatusTransitions(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	store := stores.Contacts
	contact := upsertOne(ctx, t, stores, org.ID, contactInput(t, 1, "status@example.test", model.ContactPending)).Contact

	confirmed, err := store.SetContactStatus(ctx, org.ID, contact.ID, model.ContactStatusChange{
		To: model.ContactSubscribed, At: at(2), ConfirmedAt: at(2),
	})
	require.NoError(t, err)
	assert.Equal(t, model.ContactSubscribed, confirmed.Status)
	sameTime(t, at(2), confirmed.DoubleOptInAt)
	sameTime(t, at(2), confirmed.UpdatedAt)

	same, err := store.SetContactStatus(ctx, org.ID, contact.ID, model.ContactStatusChange{To: model.ContactSubscribed, At: at(3)})
	require.NoError(t, err, "moving to the current status succeeds")
	assert.Equal(t, model.ContactSubscribed, same.Status)

	gone, err := store.SetContactStatus(ctx, org.ID, contact.ID, model.ContactStatusChange{To: model.ContactUnsubscribed, At: at(4)})
	require.NoError(t, err)
	assert.Equal(t, model.ContactUnsubscribed, gone.Status)
	sameTime(t, at(2), gone.DoubleOptInAt)

	again, err := store.SetContactStatus(ctx, org.ID, contact.ID, model.ContactStatusChange{
		To: model.ContactSubscribed, At: at(5), Consent: model.Consent{Source: "signup_form", At: at(5), IP: "2001:db8::1"},
	})
	require.NoError(t, err, "an unsubscribed contact may subscribe again with fresh consent")
	assert.Equal(t, "2001:db8::1", again.Consent.IP)
	sameTime(t, at(5), again.Consent.At)

	_, err = store.SetContactStatus(ctx, org.ID, contact.ID, model.ContactStatusChange{To: model.ContactComplained, At: at(6)})
	require.NoError(t, err)
	_, err = store.SetContactStatus(ctx, org.ID, contact.ID, model.ContactStatusChange{To: model.ContactSubscribed, At: at(7)})
	require.ErrorIs(t, err, model.ErrConflict, "a complaint is terminal")
	_, err = store.SetContactStatus(ctx, org.ID, contact.ID, model.ContactStatusChange{To: "limbo", At: at(7)})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = store.SetContactStatus(ctx, org.ID, contact.ID, model.ContactStatusChange{To: model.ContactSubscribed})
	require.ErrorIs(t, err, model.ErrInvalid, "a time is required")
	_, err = store.SetContactStatus(ctx, org.ID, model.NewContactID(newUUID(t)), model.ContactStatusChange{To: model.ContactSubscribed, At: at(7)})
	require.ErrorIs(t, err, model.ErrNotFound)
}

func contactStatusByEmail(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	store := stores.Contacts
	upsertOne(ctx, t, stores, org.ID, contactInput(t, 1, "event@example.test", model.ContactSubscribed))

	changed, err := store.SetContactStatusByEmail(ctx, org.ID, "EVENT@example.test", model.ContactBounced, at(2))
	require.NoError(t, err)
	assert.True(t, changed)
	changed, err = store.SetContactStatusByEmail(ctx, org.ID, "event@example.test", model.ContactBounced, at(3))
	require.NoError(t, err)
	assert.False(t, changed, "a contact already in the status is unchanged")
	changed, err = store.SetContactStatusByEmail(ctx, org.ID, "nobody@example.test", model.ContactBounced, at(3))
	require.NoError(t, err)
	assert.False(t, changed, "an unknown address is not an error")

	_, err = store.SetContactStatusByEmail(ctx, org.ID, "event@example.test", model.ContactComplained, at(4))
	require.NoError(t, err)
	changed, err = store.SetContactStatusByEmail(ctx, org.ID, "event@example.test", model.ContactSubscribed, at(5))
	require.NoError(t, err)
	assert.False(t, changed, "a forbidden move is skipped, not an error")
	got, err := store.FindContactByEmail(ctx, org.ID, "event@example.test")
	require.NoError(t, err)
	assert.Equal(t, model.ContactComplained, got.Status)
	_, err = store.SetContactStatusByEmail(ctx, org.ID, "event@example.test", "limbo", at(5))
	require.ErrorIs(t, err, model.ErrInvalid)
}

func contactListPagination(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	store := stores.Contacts
	const total = 7
	for i := range total {
		status := model.ContactPending
		if i%2 == 0 {
			status = model.ContactSubscribed
		}
		upsertOne(ctx, t, stores, org.ID, contactInput(t, i+1, fmt.Sprintf("person%d@example.test", i), status))
	}
	all := collect(t, 3, func(p model.PageRequest) (model.Page[model.Contact], error) {
		return store.ListContacts(ctx, org.ID, model.ContactFilter{}, p)
	})
	require.Len(t, all, total)
	assert.Equal(t, "person6@example.test", all[0].Email, "newest first")
	assert.Equal(t, "person0@example.test", all[total-1].Email)

	subscribed := collect(t, 2, func(p model.PageRequest) (model.Page[model.Contact], error) {
		return store.ListContacts(ctx, org.ID, model.ContactFilter{Status: model.ContactSubscribed}, p)
	})
	assert.Len(t, subscribed, 4)
	count, err := store.CountContacts(ctx, org.ID, model.ContactFilter{})
	require.NoError(t, err)
	assert.Equal(t, total, count)
	count, err = store.CountContacts(ctx, org.ID, model.ContactFilter{Status: model.ContactPending})
	require.NoError(t, err)
	assert.Equal(t, 3, count)

	_, err = store.ListContacts(ctx, org.ID, model.ContactFilter{Status: "limbo"}, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = store.ListContacts(ctx, org.ID, model.ContactFilter{}, model.PageRequest{Cursor: "garbage"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = store.ListContacts(ctx, org.ID, model.ContactFilter{AudienceID: model.NewAudienceID(newUUID(t))}, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = store.CountContacts(ctx, org.ID, model.ContactFilter{AudienceID: model.NewAudienceID(newUUID(t))})
	require.ErrorIs(t, err, model.ErrNotFound)
}

// segmentFilters are the filters contactSegmentParity compares with
// SegmentFilter.Match, one per operator and field kind.
var segmentFilters = []string{
	`{"field":"status","op":"eq","value":"subscribed"}`,
	`{"field":"status","op":"in","value":["pending","bounced"]}`,
	`{"field":"email","op":"eq","value":"ADA@example.test"}`,
	`{"field":"email","op":"neq","value":"ada@example.test"}`,
	`{"field":"email","op":"in","value":["Grace@Example.test","nobody@example.test"]}`,
	`{"field":"email","op":"contains","value":"EXAMPLE.org"}`,
	`{"field":"email","op":"starts_with","value":"g"}`,
	`{"field":"email","op":"contains","value":"%"}`,
	`{"field":"timezone","op":"eq","value":"Europe/Berlin"}`,
	`{"field":"timezone","op":"exists"}`,
	`{"field":"timezone","op":"missing"}`,
	`{"field":"timezone","op":"neq","value":"Europe/Berlin"}`,
	`{"field":"consent_source","op":"starts_with","value":"sign"}`,
	`{"field":"consent_at","op":"gte","value":"2026-01-02T03:04:07Z"}`,
	`{"field":"created_at","op":"lt","value":"2026-01-02T03:04:07Z"}`,
	`{"field":"attributes.plan","op":"eq","value":"pro"}`,
	`{"field":"attributes.plan","op":"neq","value":"pro"}`,
	`{"field":"attributes.plan","op":"in","value":["pro","team"]}`,
	`{"field":"attributes.plan","op":"contains","value":"ea"}`,
	`{"field":"attributes.plan","op":"starts_with","value":"p"}`,
	`{"field":"attributes.seats","op":"eq","value":3}`,
	`{"field":"attributes.seats","op":"in","value":[1,3]}`,
	`{"field":"attributes.seats","op":"gt","value":2}`,
	`{"field":"attributes.seats","op":"lte","value":2}`,
	`{"field":"attributes.vip","op":"eq","value":true}`,
	`{"field":"attributes.vip","op":"neq","value":true}`,
	`{"field":"attributes.vip","op":"exists"}`,
	`{"field":"attributes.vip","op":"missing"}`,
	`{"field":"attributes.note","op":"eq","value":"3"}`,
	`{"and":[{"field":"status","op":"eq","value":"subscribed"},{"field":"attributes.seats","op":"gte","value":1}]}`,
	`{"or":[{"field":"attributes.plan","op":"eq","value":"free"},{"field":"attributes.vip","op":"exists"}]}`,
	`{"not":{"or":[{"field":"status","op":"eq","value":"pending"},{"field":"attributes.plan","op":"eq","value":"pro"}]}}`,
	`{"and":[{"not":{"field":"attributes.missing_everywhere","op":"eq","value":"x"}},{"field":"email","op":"contains","value":"@"}]}`,
}

// contactSegmentParity stores contacts that exercise every operator and
// checks that each filter selects exactly what SegmentFilter.Match accepts:
// the in-memory reference and the SQL of a driver must agree.
func contactSegmentParity(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	store := stores.Contacts
	people := []struct {
		email, tz string
		status    model.ContactStatus
		attrs     map[string]any
	}{
		{"ada@example.test", "Europe/Berlin", model.ContactSubscribed, map[string]any{"plan": "pro", "seats": 3, "vip": true, "note": "3"}},
		{"grace@example.test", "", model.ContactPending, map[string]any{"plan": "free", "seats": 1, "vip": false}},
		{"linus@example.org", "America/New_York", model.ContactSubscribed, map[string]any{"plan": "team", "seats": "3", "note": 3}},
		{"under_score@example.test", "Europe/Berlin", model.ContactBounced, map[string]any{"plan": "Pro 100%", "seats": 0}},
		{"plain@example.test", "", model.ContactUnsubscribed, map[string]any{}},
		{"nested@example.test", "Asia/Tokyo", model.ContactSubscribed, map[string]any{"plan": nil, "tags": []any{"a", "b"}, "address": map[string]any{"city": "x"}}},
	}
	contacts := make([]model.Contact, 0, len(people))
	for i, person := range people {
		in := contactInput(t, i+1, person.email, person.status)
		in.Timezone, in.Attributes = person.tz, person.attrs
		contacts = append(contacts, upsertOne(ctx, t, stores, org.ID, in).Contact)
	}
	for _, text := range segmentFilters {
		t.Run(text, func(t *testing.T) {
			filter, err := model.ParseSegmentFilter([]byte(text))
			require.NoError(t, err)
			var want []string
			for i := range contacts {
				if filter.Match(&contacts[i]) {
					want = append(want, contacts[i].Email)
				}
			}
			listed := collect(t, 2, func(p model.PageRequest) (model.Page[model.Contact], error) {
				return store.ListContacts(ctx, org.ID, model.ContactFilter{Segment: filter}, p)
			})
			var got []string
			for i := range listed {
				got = append(got, listed[i].Email)
			}
			slices.Sort(want)
			slices.Sort(got)
			assert.Equal(t, want, got)
			count, err := store.CountContacts(ctx, org.ID, model.ContactFilter{Segment: filter})
			require.NoError(t, err)
			assert.Equal(t, len(want), count)
		})
	}
}

func contactDelete(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	org := newOrg(t, stores)
	store := stores.Contacts
	keep := upsertOne(ctx, t, stores, org.ID, contactInput(t, 1, "keep@example.test", model.ContactSubscribed)).Contact
	drop := upsertOne(ctx, t, stores, org.ID, contactInput(t, 2, "drop@example.test", model.ContactSubscribed)).Contact
	audience := audienceInput(t, org.ID, 1, "everyone")
	require.NoError(t, store.CreateAudience(ctx, org.ID, audience))
	added, err := store.AddAudienceMembers(ctx, org.ID, audience.ID, []model.ContactID{keep.ID, drop.ID}, at(3))
	require.NoError(t, err)
	assert.Equal(t, 2, added)

	require.NoError(t, store.DeleteContact(ctx, org.ID, drop.ID))
	require.ErrorIs(t, store.DeleteContact(ctx, org.ID, drop.ID), model.ErrNotFound)
	count, err := store.CountContacts(ctx, org.ID, model.ContactFilter{AudienceID: audience.ID})
	require.NoError(t, err)
	assert.Equal(t, 1, count, "deleting a contact removes it from its audiences")

	deleted, err := store.DeleteContactByEmail(ctx, org.ID, "KEEP@example.test")
	require.NoError(t, err)
	assert.True(t, deleted)
	deleted, err = store.DeleteContactByEmail(ctx, org.ID, "keep@example.test")
	require.NoError(t, err)
	assert.False(t, deleted, "an address without a contact is not an error")
	count, err = store.CountContacts(ctx, org.ID, model.ContactFilter{AudienceID: audience.ID})
	require.NoError(t, err)
	assert.Zero(t, count)
}

func audienceLifecycle(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	store := stores.Contacts

	static := audienceInput(t, orgA.ID, 1, "Newsletter")
	require.NoError(t, store.CreateAudience(ctx, orgA.ID, static))
	filter, err := model.ParseSegmentFilter([]byte(`{"field":"status","op":"eq","value":"subscribed"}`))
	require.NoError(t, err)
	segment := model.Audience{ID: model.NewAudienceID(newUUID(t)), OrgID: orgA.ID, Name: "Active", Kind: model.AudienceSegment, Filter: filter, CreatedAt: at(2), UpdatedAt: at(2)}
	require.NoError(t, store.CreateAudience(ctx, orgA.ID, segment))

	got, err := store.GetAudience(ctx, orgA.ID, segment.ID)
	require.NoError(t, err)
	assert.Equal(t, model.AudienceSegment, got.Kind)
	require.NotNil(t, got.Filter)
	assert.True(t, got.Filter.Condition != nil && got.Filter.Condition.Field == "status")

	clash := audienceInput(t, orgA.ID, 3, "Newsletter")
	require.ErrorIs(t, store.CreateAudience(ctx, orgA.ID, clash), model.ErrConflict, "names are unique per organization")
	clashB := clash
	clashB.ID, clashB.OrgID = model.NewAudienceID(newUUID(t)), orgB.ID
	require.NoError(t, store.CreateAudience(ctx, orgB.ID, clashB), "another organization may reuse the name")
	sameID := audienceInput(t, orgA.ID, 3, "Other")
	sameID.ID = static.ID
	require.ErrorIs(t, store.CreateAudience(ctx, orgA.ID, sameID), model.ErrConflict)
	wrongOrg := audienceInput(t, orgA.ID, 3, "Wrong")
	require.ErrorIs(t, store.CreateAudience(ctx, orgB.ID, wrongOrg), model.ErrInvalid, "an audience owned by another organization")
	require.ErrorIs(t, store.CreateAudience(ctx, orgA.ID, model.Audience{
		ID: model.NewAudienceID(newUUID(t)), OrgID: orgA.ID, Name: "Broken", Kind: model.AudienceSegment, CreatedAt: at(3), UpdatedAt: at(3),
	}), model.ErrInvalid, "a segment needs a filter")

	_, err = store.GetAudience(ctx, orgB.ID, static.ID)
	require.ErrorIs(t, err, model.ErrNotFound)

	renamed := static
	renamed.Name, renamed.UpdatedAt = "Weekly", at(4)
	updated, err := store.UpdateAudience(ctx, orgA.ID, renamed)
	require.NoError(t, err)
	assert.Equal(t, "Weekly", updated.Name)
	sameTime(t, at(4), updated.UpdatedAt)
	sameTime(t, at(1), updated.CreatedAt)
	taken := static
	taken.Name, taken.UpdatedAt = "Active", at(5)
	_, err = store.UpdateAudience(ctx, orgA.ID, taken)
	require.ErrorIs(t, err, model.ErrConflict)
	flipped := static
	flipped.Kind, flipped.Filter, flipped.UpdatedAt = model.AudienceSegment, filter, at(5)
	_, err = store.UpdateAudience(ctx, orgA.ID, flipped)
	require.ErrorIs(t, err, model.ErrInvalid, "the kind never changes")
	_, err = store.UpdateAudience(ctx, orgB.ID, renamed)
	require.ErrorIs(t, err, model.ErrNotFound)

	list := collect(t, 1, func(p model.PageRequest) (model.Page[model.Audience], error) {
		return store.ListAudiences(ctx, orgA.ID, p)
	})
	require.Len(t, list, 2)
	assert.Equal(t, "Active", list[0].Name, "newest first")

	require.ErrorIs(t, store.DeleteAudience(ctx, orgB.ID, static.ID), model.ErrNotFound)
	require.NoError(t, store.DeleteAudience(ctx, orgA.ID, static.ID))
	require.ErrorIs(t, store.DeleteAudience(ctx, orgA.ID, static.ID), model.ErrNotFound)
	require.NoError(t, store.CreateAudience(ctx, orgA.ID, audienceInput(t, orgA.ID, 6, "Weekly")), "a deleted name is free again")
}

func audienceMembers(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	store := stores.Contacts
	one := upsertOne(ctx, t, stores, orgA.ID, contactInput(t, 1, "one@example.test", model.ContactSubscribed)).Contact
	two := upsertOne(ctx, t, stores, orgA.ID, contactInput(t, 2, "two@example.test", model.ContactPending)).Contact
	foreign := upsertOne(ctx, t, stores, orgB.ID, contactInput(t, 3, "foreign@example.test", model.ContactSubscribed)).Contact
	audience := audienceInput(t, orgA.ID, 1, "list")
	require.NoError(t, store.CreateAudience(ctx, orgA.ID, audience))

	added, err := store.AddAudienceMembers(ctx, orgA.ID, audience.ID, []model.ContactID{one.ID, two.ID, one.ID}, at(2))
	require.NoError(t, err)
	assert.Equal(t, 2, added, "a repeated contact counts once")
	added, err = store.AddAudienceMembers(ctx, orgA.ID, audience.ID, []model.ContactID{one.ID}, at(3))
	require.NoError(t, err)
	assert.Zero(t, added, "an existing member is skipped")

	members := collect(t, 1, func(p model.PageRequest) (model.Page[model.Contact], error) {
		return store.ListContacts(ctx, orgA.ID, model.ContactFilter{AudienceID: audience.ID}, p)
	})
	assert.Len(t, members, 2)
	subscribed, err := store.CountContacts(ctx, orgA.ID, model.ContactFilter{AudienceID: audience.ID, Status: model.ContactSubscribed})
	require.NoError(t, err)
	assert.Equal(t, 1, subscribed, "the audience and the status filters combine")

	_, err = store.AddAudienceMembers(ctx, orgA.ID, audience.ID, []model.ContactID{foreign.ID}, at(4))
	require.ErrorIs(t, err, model.ErrNotFound, "another organization's contact cannot be added")
	_, err = store.AddAudienceMembers(ctx, orgA.ID, audience.ID, []model.ContactID{model.NewContactID(newUUID(t)), one.ID}, at(4))
	require.ErrorIs(t, err, model.ErrNotFound, "nothing is added when one contact is unknown")
	_, err = store.AddAudienceMembers(ctx, orgB.ID, audience.ID, []model.ContactID{foreign.ID}, at(4))
	require.ErrorIs(t, err, model.ErrNotFound, "another organization's audience")
	_, err = store.AddAudienceMembers(ctx, orgA.ID, audience.ID, nil, at(4))
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = store.AddAudienceMembers(ctx, orgA.ID, audience.ID, []model.ContactID{one.ID}, time.Time{})
	require.ErrorIs(t, err, model.ErrInvalid)

	filter, err := model.ParseSegmentFilter([]byte(`{"field":"status","op":"eq","value":"subscribed"}`))
	require.NoError(t, err)
	segment := model.Audience{ID: model.NewAudienceID(newUUID(t)), OrgID: orgA.ID, Name: "seg", Kind: model.AudienceSegment, Filter: filter, CreatedAt: at(5), UpdatedAt: at(5)}
	require.NoError(t, store.CreateAudience(ctx, orgA.ID, segment))
	_, err = store.AddAudienceMembers(ctx, orgA.ID, segment.ID, []model.ContactID{one.ID}, at(6))
	require.ErrorIs(t, err, model.ErrInvalid, "a segment has no stored members")
	_, err = store.CountContacts(ctx, orgA.ID, model.ContactFilter{AudienceID: segment.ID})
	require.ErrorIs(t, err, model.ErrInvalid, "a segment is counted by its filter")

	removed, err := store.RemoveAudienceMembers(ctx, orgA.ID, audience.ID, []model.ContactID{one.ID, foreign.ID})
	require.NoError(t, err)
	assert.Equal(t, 1, removed, "only members are removed")
	_, err = store.RemoveAudienceMembers(ctx, orgB.ID, audience.ID, []model.ContactID{one.ID})
	require.ErrorIs(t, err, model.ErrNotFound)
	require.NoError(t, store.DeleteAudience(ctx, orgA.ID, audience.ID))
	_, err = store.GetContact(ctx, orgA.ID, two.ID)
	require.NoError(t, err, "deleting an audience keeps its contacts")
}

func importJobLifecycle(t *testing.T, newStores Factory) {
	t.Helper()
	ctx := t.Context()
	stores := newStores(t)
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	store := stores.Contacts
	newJob := func(org model.OrgID, n int) model.ImportJob {
		id := model.NewImportJobID(newUUID(t))
		return model.ImportJob{
			ID: id, OrgID: org, Provenance: model.ProvenanceUnknown, BlobKey: "contact-imports/" + string(id) + ".csv",
			SizeBytes: 1234, CreatedAt: at(n),
		}
	}
	job := newJob(orgA.ID, 1)
	require.NoError(t, store.CreateImportJob(ctx, orgA.ID, job))
	require.ErrorIs(t, store.CreateImportJob(ctx, orgA.ID, job), model.ErrConflict)
	require.ErrorIs(t, store.CreateImportJob(ctx, orgB.ID, job), model.ErrInvalid, "a job owned by another organization")
	bad := newJob(orgA.ID, 1)
	bad.Provenance = "maybe"
	require.ErrorIs(t, store.CreateImportJob(ctx, orgA.ID, bad), model.ErrInvalid)

	got, err := store.GetImportJob(ctx, orgA.ID, job.ID)
	require.NoError(t, err)
	assert.Equal(t, model.ImportQueued, got.Status)
	assert.Equal(t, model.ProvenanceUnknown, got.Provenance)
	assert.Equal(t, int64(1234), got.SizeBytes)
	assert.Empty(t, got.Errors)
	_, err = store.GetImportJob(ctx, orgB.ID, job.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = store.GetImportJob(ctx, orgA.ID, "garbage")
	require.ErrorIs(t, err, model.ErrNotFound)

	_, err = store.ClaimImportJobs(ctx, at(2), 0, 1)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = store.ClaimImportJobs(ctx, at(2), time.Minute, 0)
	require.ErrorIs(t, err, model.ErrInvalid)
	other := newJob(orgB.ID, 2)
	require.NoError(t, store.CreateImportJob(ctx, orgB.ID, other))
	early, err := store.ClaimImportJobs(ctx, at(0), time.Minute, 10)
	require.NoError(t, err)
	assert.Empty(t, early, "a job is due at its creation time")

	claimed, err := store.ClaimImportJobs(ctx, at(10), time.Minute, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1, "the limit applies")
	assert.Equal(t, job.ID, claimed[0].ID, "the oldest job first, across organizations")
	assert.Equal(t, model.ImportRunning, claimed[0].Status)
	assert.Equal(t, 1, claimed[0].Attempts)
	sameTime(t, at(10).Add(time.Minute), claimed[0].LeaseUntil)
	sameTime(t, at(10), claimed[0].StartedAt)
	none, err := store.ClaimImportJobs(ctx, at(20), time.Minute, 1)
	require.NoError(t, err)
	require.Len(t, none, 1)
	assert.Equal(t, other.ID, none[0].ID, "a leased job is not claimed again")

	claim := claimed[0]
	claim.TotalRows, claim.Created, claim.Updated, claim.Duplicates, claim.Invalid, claim.Suppressed = 10, 5, 2, 1, 2, 1
	claim.Errors = []model.ImportRowError{{Row: 4, Field: "email", Code: model.ImportRowInvalidEmail}}
	claim.LeaseUntil = at(40)
	require.NoError(t, store.SaveImportJob(ctx, orgA.ID, claim))
	stale := claim
	stale.Attempts = 0
	require.ErrorIs(t, store.SaveImportJob(ctx, orgA.ID, stale), model.ErrNotFound, "a lost claim changes nothing")
	require.ErrorIs(t, store.SaveImportJob(ctx, orgB.ID, claim), model.ErrNotFound)

	// An expired lease is claimed again, with a higher attempt count.
	again, err := store.ClaimImportJobs(ctx, at(100), time.Minute, 5)
	require.NoError(t, err)
	var retried model.ImportJob
	for i := range again {
		if again[i].ID == job.ID {
			retried = again[i]
		}
	}
	require.Equal(t, job.ID, retried.ID)
	assert.Equal(t, 2, retried.Attempts)
	assert.Equal(t, 10, retried.TotalRows, "progress survives a lost claim")
	assert.Equal(t, []model.ImportRowError{{Row: 4, Field: "email", Code: model.ImportRowInvalidEmail}}, retried.Errors)
	require.ErrorIs(t, store.SaveImportJob(ctx, orgA.ID, claim), model.ErrNotFound, "the first runner lost its claim")

	retried.Status, retried.FinishedAt, retried.FailureCode = model.ImportFailed, at(101), model.ImportFailureNoData
	require.NoError(t, store.SaveImportJob(ctx, orgA.ID, retried))
	final, err := store.GetImportJob(ctx, orgA.ID, job.ID)
	require.NoError(t, err)
	assert.Equal(t, model.ImportFailed, final.Status)
	assert.Equal(t, model.ImportFailureNoData, final.FailureCode)
	sameTime(t, at(101), final.FinishedAt)
	require.ErrorIs(t, store.SaveImportJob(ctx, orgA.ID, retried), model.ErrNotFound, "a finished job is final")
	late, err := store.ClaimImportJobs(ctx, at(1000), time.Minute, 5)
	require.NoError(t, err)
	for i := range late {
		assert.NotEqual(t, job.ID, late[i].ID, "a finished job is never claimed")
	}
	retried.Status = "limbo"
	require.ErrorIs(t, store.SaveImportJob(ctx, orgA.ID, retried), model.ErrInvalid)
}
