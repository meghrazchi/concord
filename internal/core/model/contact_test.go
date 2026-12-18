package model_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestContactStatusTransitions(t *testing.T) {
	t.Parallel()
	all := []model.ContactStatus{model.ContactPending, model.ContactSubscribed, model.ContactUnsubscribed, model.ContactBounced, model.ContactComplained}
	allowed := map[model.ContactStatus][]model.ContactStatus{
		model.ContactPending:      {model.ContactSubscribed, model.ContactUnsubscribed, model.ContactBounced, model.ContactComplained},
		model.ContactSubscribed:   {model.ContactUnsubscribed, model.ContactBounced, model.ContactComplained},
		model.ContactUnsubscribed: {model.ContactPending, model.ContactSubscribed, model.ContactComplained},
		model.ContactBounced:      {model.ContactPending, model.ContactSubscribed, model.ContactComplained},
	}
	for _, from := range all {
		for _, to := range all {
			want := from == to || contains(allowed[from], to)
			assert.Equal(t, want, from.CanTransition(to), "%s -> %s", from, to)
		}
	}
	assert.False(t, model.ContactStatus("vip").CanTransition(model.ContactPending))
	assert.False(t, model.ContactPending.CanTransition("vip"))
	assert.Equal(t, []model.ContactStatus{model.ContactPending, model.ContactUnsubscribed, model.ContactBounced},
		model.ContactStatusBefore(model.ContactPending))
	assert.Equal(t, all, model.ContactStatusBefore(model.ContactComplained), "every status may complain")
}

func contains(list []model.ContactStatus, status model.ContactStatus) bool {
	for _, candidate := range list {
		if candidate == status {
			return true
		}
	}
	return false
}

func TestContactStatusForSuppression(t *testing.T) {
	t.Parallel()
	tests := map[model.SuppressionReason]model.ContactStatus{
		model.SuppressHardBounce: model.ContactBounced, model.SuppressComplaint: model.ContactComplained,
		model.SuppressUnsubscribed: model.ContactUnsubscribed, model.SuppressManual: model.ContactUnsubscribed,
	}
	for suppression, want := range tests {
		got, ok := model.ContactStatusForSuppression(suppression)
		assert.True(t, ok)
		assert.Equal(t, want, got)
	}
	_, ok := model.ContactStatusForSuppression(model.SuppressVirusSender)
	assert.False(t, ok, "a virus sender says nothing about marketing consent")
}

func TestConsentValidate(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	good := model.Consent{Source: "signup_form", At: now.Add(-time.Hour), IP: "2001:db8::1"}
	require.NoError(t, good.Validate(now))
	tests := []struct {
		name   string
		mutate func(*model.Consent)
	}{
		{"no source", func(c *model.Consent) { c.Source = "" }},
		{"upper-case source", func(c *model.Consent) { c.Source = "Form" }},
		{"long source", func(c *model.Consent) { c.Source = "a" + strings.Repeat("b", model.MaxConsentSourceLen) }},
		{"no time", func(c *model.Consent) { c.At = time.Time{} }},
		{"future time", func(c *model.Consent) { c.At = now.Add(time.Hour) }},
		{"bad ip", func(c *model.Consent) { c.IP = "example" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			consent := good
			tt.mutate(&consent)
			require.ErrorIs(t, consent.Validate(now), model.ErrInvalid)
		})
	}
	ip, err := model.NormalizeConsentIP("2001:0db8:0:0:0:0:0:1")
	require.NoError(t, err)
	assert.Equal(t, "2001:db8::1", ip)
	ip, err = model.NormalizeConsentIP("")
	require.NoError(t, err)
	assert.Empty(t, ip)
	_, err = model.NormalizeConsentIP("nope")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestValidateContactAttributes(t *testing.T) {
	t.Parallel()
	require.NoError(t, model.ValidateContactAttributes(nil))
	require.NoError(t, model.ValidateContactAttributes(map[string]any{"plan": "pro", "n": 1.5, "ok": true, "nil": nil, "tags": []any{"a"}}))
	tooMany := map[string]any{}
	for i := range model.MaxContactAttributes + 1 {
		tooMany[fmt.Sprintf("key_%d", i)] = "v"
	}
	tests := []struct {
		name       string
		attributes map[string]any
	}{
		{"too many attributes", tooMany},
		{"over 16 KB", map[string]any{"bio": strings.Repeat("x", model.MaxContactAttributesBytes)}},
		{"bad key", map[string]any{"first name": "Ada"}},
		{"too nested", map[string]any{"a": map[string]any{"b": map[string]any{"c": map[string]any{"d": "x"}}}}},
		{"unsupported value", map[string]any{"when": time.Now()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.ErrorIs(t, model.ValidateContactAttributes(tt.attributes), model.ErrInvalid)
		})
	}
}

func TestValidateTimezone(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"", "UTC", "Europe/Berlin", "America/Argentina/Buenos_Aires"} {
		require.NoError(t, model.ValidateTimezone(name), name)
	}
	for _, name := range []string{"Mars/Base", "local", "Local", "+02:00", "europe/berlin ", strings.Repeat("a", 100)} {
		require.ErrorIs(t, model.ValidateTimezone(name), model.ErrInvalid, name)
	}
}

func TestAudienceValidate(t *testing.T) {
	t.Parallel()
	filter, err := model.ParseSegmentFilter([]byte(`{"field":"status","op":"eq","value":"subscribed"}`))
	require.NoError(t, err)
	require.NoError(t, model.Audience{Name: "A", Kind: model.AudienceStatic}.Validate())
	require.NoError(t, model.Audience{Name: "A", Kind: model.AudienceSegment, Filter: filter}.Validate())
	require.Error(t, model.Audience{Name: "A", Kind: model.AudienceStatic, Filter: filter}.Validate())
	require.Error(t, model.Audience{Name: "A", Kind: model.AudienceSegment}.Validate())
	require.Error(t, model.Audience{Name: " A", Kind: model.AudienceStatic}.Validate())
	require.Error(t, model.Audience{Name: strings.Repeat("a", model.MaxAudienceNameLen+1), Kind: model.AudienceStatic}.Validate())
	assert.True(t, model.ImportSucceeded.Done())
	assert.False(t, model.ImportRunning.Done())
	assert.True(t, model.ProvenanceKnown.Valid())
	assert.False(t, model.Provenance("x").Valid())
}

func FuzzNormalizeConsentIP(f *testing.F) {
	for _, seed := range []string{"", "203.0.113.7", "2001:db8::1", "::ffff:203.0.113.7", "not an ip", "2001:DB8:0:0:0:0:0:1", "1.2.3"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, ip string) {
		once, err := model.NormalizeConsentIP(ip)
		if err != nil {
			return
		}
		twice, err := model.NormalizeConsentIP(once)
		require.NoError(t, err, "the normalised form is accepted")
		assert.Equal(t, once, twice, "normalising is idempotent")
	})
}
