package httpapi_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// TestProblemReasonIsExtensibleEnum guards the class "a closed enum in a
// response forces a breaking-change exception on every endpoint": the problem
// document's reason lists the known codes as x-extensible-enum, never as a
// closed enum, and the list is exactly the shared reason table.
func TestProblemReasonIsExtensibleEnum(t *testing.T) {
	t.Parallel()
	var spec struct {
		Components struct {
			Schemas struct {
				Problem struct {
					Properties struct {
						Reason map[string]any `json:"reason"`
					} `json:"properties"`
				} `json:"Problem"`
			} `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(httpapi.OpenAPI(), &spec))
	problemReason := spec.Components.Schemas.Problem.Properties.Reason

	assert.NotContains(t, problemReason, "enum", "a closed enum makes every new reason code a breaking change; use x-extensible-enum")
	listed, ok := problemReason["x-extensible-enum"].([]any)
	require.True(t, ok, "Problem.reason must declare its known codes as x-extensible-enum")

	documented := make([]string, 0, len(listed))
	for _, code := range listed {
		documented = append(documented, code.(string))
	}
	knownInfos := reason.All()
	known := make([]string, 0, len(knownInfos))
	for _, info := range knownInfos {
		known = append(known, string(info.Reason))
	}
	assert.ElementsMatch(t, known, documented, "x-extensible-enum must list exactly the codes in internal/platform/reason")
}
