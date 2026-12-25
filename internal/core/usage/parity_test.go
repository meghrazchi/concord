package usage_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/ctl"
	"github.com/meghrazchi/concord/internal/tools"
)

// ADR-032 parity of the plan read: it has a concordctl command and an agent
// tool. GetUsage predates the parity rule and has a tool but no command.
func TestThePlanReadHasACommandAndATool(t *testing.T) {
	t.Parallel()
	require.NotNil(t, corev1.File_concord_core_v1_usage_proto.Services().ByName("UsageService").Methods().ByName("GetPlanLimits"))

	var help bytes.Buffer
	require.Equal(t, ctl.ExitOK, ctl.RunIO(t.Context(), []string{"plan", "help"}, ctl.IO{Stdout: &help, Stderr: &help}))
	assert.Contains(t, help.String(), "\n  show ")

	registry, err := tools.NewDefaultRegistry(tools.Core{})
	require.NoError(t, err)
	_, registered := registry.Lookup("plan.get")
	assert.True(t, registered)
}
