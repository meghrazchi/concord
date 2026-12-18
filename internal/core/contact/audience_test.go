package contact_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/model"
)

func TestStaticAudienceLifecycle(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	audience, err := fix.svc.UpsertAudience(ctx, fix.adminA, contact.AudienceInput{Name: "VIPs", Kind: model.AudienceStatic, IdempotencyKey: "a-1"})
	require.NoError(t, err)
	replayed, err := fix.svc.UpsertAudience(ctx, fix.adminA, contact.AudienceInput{Name: "VIPs", Kind: model.AudienceStatic, IdempotencyKey: "a-1"})
	require.NoError(t, err)
	assert.Equal(t, audience.ID, replayed.ID)

	_, err = fix.svc.UpsertAudience(ctx, fix.adminA, contact.AudienceInput{Name: "VIPs", Kind: model.AudienceStatic})
	require.ErrorIs(t, err, model.ErrConflict, "names are unique")

	ada, err := fix.svc.UpsertContact(ctx, fix.adminA, upsertInput("ada@example.com", model.ProvenanceKnown))
	require.NoError(t, err)
	added, err := fix.svc.AddAudienceMembers(ctx, fix.adminA, audience.ID, []model.ContactID{ada.Contact.ID})
	require.NoError(t, err)
	assert.Equal(t, 1, added)
	added, err = fix.svc.AddAudienceMembers(ctx, fix.adminA, audience.ID, []model.ContactID{ada.Contact.ID})
	require.NoError(t, err)
	assert.Zero(t, added, "a member is added once")

	preview, err := fix.svc.PreviewSegment(ctx, fix.readerA, audience.ID, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, preview.Count)

	_, err = fix.svc.AddAudienceMembers(ctx, fix.adminB, audience.ID, []model.ContactID{ada.Contact.ID})
	require.ErrorIs(t, err, model.ErrNotFound, "another organization cannot touch the audience")

	removed, err := fix.svc.RemoveAudienceMembers(ctx, fix.adminA, audience.ID, []model.ContactID{ada.Contact.ID})
	require.NoError(t, err)
	assert.Equal(t, 1, removed)

	renamed, err := fix.svc.UpsertAudience(ctx, fix.adminA, contact.AudienceInput{ID: audience.ID, Name: "Champions", Kind: model.AudienceStatic})
	require.NoError(t, err)
	assert.Equal(t, "Champions", renamed.Name)

	page, err := fix.svc.ListAudiences(ctx, fix.readerA, model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)
	require.NoError(t, fix.svc.DeleteAudience(ctx, fix.adminA, audience.ID))
	_, err = fix.svc.GetAudience(ctx, fix.adminA, audience.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, fix.svc.DeleteAudience(ctx, fix.readerA, audience.ID), model.ErrPermissionDenied)
}

func TestAudienceValidation(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	tests := []struct {
		name  string
		input contact.AudienceInput
	}{
		{"empty name", contact.AudienceInput{Name: "", Kind: model.AudienceStatic}},
		{"unknown kind", contact.AudienceInput{Name: "x", Kind: "dynamic"}},
		{"static with a filter", contact.AudienceInput{Name: "x", Kind: model.AudienceStatic, FilterJSON: []byte(`{"field":"status","op":"eq","value":"subscribed"}`)}},
		{"segment without a filter", contact.AudienceInput{Name: "x", Kind: model.AudienceSegment}},
		{"segment with an unknown field", contact.AudienceInput{Name: "x", Kind: model.AudienceSegment, FilterJSON: []byte(`{"field":"password","op":"eq","value":"a"}`)}},
		{"segment that is not JSON", contact.AudienceInput{Name: "x", Kind: model.AudienceSegment, FilterJSON: []byte(`{`)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := fix.svc.UpsertAudience(t.Context(), fix.adminA, tt.input)
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
}

func TestSegmentAudienceAndPreview(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	for _, email := range []string{"ada@example.com", "bob@example.org", "cy@example.com"} {
		_, err := fix.svc.UpsertContact(ctx, fix.adminA, upsertInput(email, model.ProvenanceKnown))
		require.NoError(t, err)
	}
	filter := []byte(`{"and":[{"field":"status","op":"eq","value":"subscribed"},{"field":"email","op":"contains","value":"@example.com"}]}`)
	preview, err := fix.svc.PreviewSegment(ctx, fix.readerA, "", filter)
	require.NoError(t, err)
	assert.Equal(t, 2, preview.Count)
	assert.Len(t, preview.Sample, 2)

	segment, err := fix.svc.UpsertAudience(ctx, fix.adminA, contact.AudienceInput{Name: "com", Kind: model.AudienceSegment, FilterJSON: filter})
	require.NoError(t, err)
	byAudience, err := fix.svc.PreviewSegment(ctx, fix.readerA, segment.ID, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, byAudience.Count)

	_, err = fix.svc.AddAudienceMembers(ctx, fix.adminA, segment.ID, []model.ContactID{preview.Sample[0].ID})
	require.ErrorIs(t, err, model.ErrInvalid, "a segment has no explicit members")

	_, err = fix.svc.PreviewSegment(ctx, fix.readerA, "", []byte(`{"field":"email","op":"matches","value":"x"}`))
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fix.svc.PreviewSegment(ctx, fix.readerA, model.AudienceID("aun_missing"), nil)
	require.Error(t, err)
}
