package model_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func segmentContact() *model.Contact {
	return &model.Contact{
		Email: "ada@example.com", Status: model.ContactSubscribed, Timezone: "Europe/Berlin",
		Attributes: map[string]any{"plan": "pro", "seats": float64(12), "beta": true},
		Consent:    model.Consent{Source: "signup_form", At: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
		CreatedAt:  time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC),
	}
}

func TestSegmentFilterMatch(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		filter string
		want   bool
	}{
		{"status equals", `{"field":"status","op":"eq","value":"subscribed"}`, true},
		{"status differs", `{"field":"status","op":"neq","value":"subscribed"}`, false},
		{"status in list", `{"field":"status","op":"in","value":["pending","subscribed"]}`, true},
		{"email contains", `{"field":"email","op":"contains","value":"@example"}`, true},
		{"email starts with", `{"field":"email","op":"starts_with","value":"bob"}`, false},
		{"attribute equals", `{"field":"attributes.plan","op":"eq","value":"pro"}`, true},
		{"attribute number greater", `{"field":"attributes.seats","op":"gt","value":10}`, true},
		{"attribute number not less", `{"field":"attributes.seats","op":"lt","value":10}`, false},
		{"attribute exists", `{"field":"attributes.beta","op":"exists"}`, true},
		{"attribute missing", `{"field":"attributes.nope","op":"missing"}`, true},
		{"consent after", `{"field":"consent_at","op":"gte","value":"2026-10-31T00:00:00Z"}`, true},
		{"created before", `{"field":"created_at","op":"lt","value":"2026-11-01T00:00:00Z"}`, false},
		{"and", `{"and":[{"field":"status","op":"eq","value":"subscribed"},{"field":"timezone","op":"eq","value":"Europe/Berlin"}]}`, true},
		{"or", `{"or":[{"field":"status","op":"eq","value":"pending"},{"field":"attributes.plan","op":"eq","value":"pro"}]}`, true},
		{"not", `{"not":{"field":"attributes.plan","op":"eq","value":"free"}}`, true},
		{"a missing attribute never equals", `{"field":"attributes.nope","op":"eq","value":"x"}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			filter, err := model.ParseSegmentFilter([]byte(tt.filter))
			require.NoError(t, err)
			assert.Equal(t, tt.want, filter.Match(segmentContact()))
		})
	}
}

func TestParseSegmentFilterRefusals(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat(`{"not":`, model.MaxSegmentDepth+1) + `{"field":"status","op":"eq","value":"pending"}` + strings.Repeat("}", model.MaxSegmentDepth+1)
	many := `{"and":[` + strings.Repeat(`{"field":"status","op":"eq","value":"pending"},`, model.MaxSegmentConditions) + `{"field":"status","op":"eq","value":"pending"}]}`
	tests := []struct {
		name   string
		filter string
	}{
		{"empty", ``},
		{"not json", `{`},
		{"unknown member", `{"field":"status","op":"eq","value":"pending","extra":1}`},
		{"trailing data", `{"field":"status","op":"eq","value":"pending"} {}`},
		{"unknown field", `{"field":"password_hash","op":"eq","value":"x"}`},
		{"unknown operator", `{"field":"status","op":"like","value":"x"}`},
		{"invalid status value", `{"field":"status","op":"eq","value":"vip"}`},
		{"bad attribute key", `{"field":"attributes.a b","op":"eq","value":"x"}`},
		{"node with two kinds", `{"and":[],"or":[]}`},
		{"empty and", `{"and":[]}`},
		{"in without values", `{"field":"status","op":"in","value":[]}`},
		{"too deep", deep},
		{"too many conditions", many},
		{"oversized", `{"field":"email","op":"eq","value":"` + strings.Repeat("a", model.MaxSegmentFilterBytes) + `"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := model.ParseSegmentFilter([]byte(tt.filter))
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
}

func FuzzParseSegmentFilter(f *testing.F) {
	f.Add([]byte(`{"field":"status","op":"eq","value":"subscribed"}`))
	f.Add([]byte(`{"and":[{"or":[{"field":"attributes.plan","op":"in","value":["a","b"]}]},{"not":{"field":"consent_at","op":"gt","value":"2026-01-01T00:00:00Z"}}]}`))
	f.Add([]byte(`{"field":"attributes.seats","op":"lte","value":1e999}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		filter, err := model.ParseSegmentFilter(data)
		if err != nil {
			require.ErrorIs(t, err, model.ErrInvalid)
			return
		}
		// What parses is valid, evaluates without panicking and survives a
		// round trip through its JSON form with the same meaning.
		require.NoError(t, filter.Validate())
		contact := segmentContact()
		want := filter.Match(contact)
		encoded, err := filter.MarshalJSON()
		require.NoError(t, err)
		again, err := model.ParseSegmentFilter(encoded)
		require.NoError(t, err, "re-parsing %s", encoded)
		assert.Equal(t, want, again.Match(contact), "round trip of %s", encoded)
	})
}
