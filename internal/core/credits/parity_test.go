package credits_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/ctl"
	"github.com/meghrazchi/concord/internal/staff/stafftest"
	"github.com/meghrazchi/concord/internal/tools"
)

// ADR-032 parity of the credit RPCs: each has a concordctl command and an
// agent tool, or a written reason why not. The test reads the generated
// service descriptors, the concordctl usage texts and the tool registry, so a
// new credit RPC fails it until a person has decided.

const (
	noLedgerTool   = "the agent-relevant fact is the balance (credits.get); the entry history carries staff-written reasons and is read by people through concordctl and the console (ADR-027 addendum: one read tool, no tool writes credits)"
	creditsUsage   = "credits"
	adminCreditsOf = "admin credits"
)

type creditSurface struct {
	// usage locates the concordctl command: the words before "help", and the
	// action as it appears in the usage text.
	usage         []string
	action        string
	tool          string
	toolExemption string
}

var creditRPCSurfaces = map[string]creditSurface{
	"concord.core.v1.CreditService/GetCredits":       {usage: []string{creditsUsage, "help"}, action: "balance", tool: "credits.get"},
	"concord.core.v1.CreditService/ListCreditLedger": {usage: []string{creditsUsage, "help"}, action: "ledger", toolExemption: noLedgerTool},

	"concord.core.v1.AdminService/GrantCredit":                  {usage: strings.Fields(adminCreditsOf + " help"), action: "grant", tool: "admin.credits_grant"},
	"concord.core.v1.AdminService/ReverseCreditEntry":           {usage: strings.Fields(adminCreditsOf + " help"), action: "reverse", tool: "admin.credits_reverse"},
	"concord.core.v1.AdminService/ListOrganizationCreditLedger": {usage: strings.Fields(adminCreditsOf + " help"), action: "ledger", tool: "admin.credits_ledger"},
}

// creditRPCs lists every RPC of CreditService and every credit RPC of
// AdminService, read from the descriptors.
func creditRPCs() []string {
	var names []string
	creditServices := corev1.File_concord_core_v1_credit_proto.Services()
	for i := range creditServices.Len() {
		methods := creditServices.Get(i).Methods()
		for j := range methods.Len() {
			names = append(names, string(creditServices.Get(i).FullName())+"/"+string(methods.Get(j).Name()))
		}
	}
	adminServices := corev1.File_concord_core_v1_admin_proto.Services()
	for i := range adminServices.Len() {
		methods := adminServices.Get(i).Methods()
		for j := range methods.Len() {
			if name := string(methods.Get(j).Name()); strings.Contains(name, "Credit") {
				names = append(names, string(adminServices.Get(i).FullName())+"/"+name)
			}
		}
	}
	return names
}

func TestEveryCreditRPCHasACommandAndAToolOrAReason(t *testing.T) {
	t.Parallel()
	registry, err := tools.NewDefaultRegistry(tools.Core{})
	require.NoError(t, err)

	rpcs := creditRPCs()
	require.Len(t, rpcs, len(creditRPCSurfaces))
	for _, rpc := range rpcs {
		row, ok := creditRPCSurfaces[rpc]
		require.True(t, ok, "%s has no row in creditRPCSurfaces: give it a concordctl command and a tool, or exempt it with a reason", rpc)

		var usage bytes.Buffer
		code := ctl.RunIO(t.Context(), row.usage, ctl.IO{Stdout: &usage, Stderr: &usage})
		require.Equal(t, ctl.ExitOK, code, usage.String())
		assert.Contains(t, usage.String(), "\n  "+row.action+" ", "%s: concordctl %q is not in its usage text", rpc, row.action)

		if row.tool == "" {
			assert.NotEmpty(t, row.toolExemption, "%s: no tool needs a reason", rpc)
			continue
		}
		_, registered := registry.Lookup(row.tool)
		if !registered {
			_, registered = stafftest.Registry(t).Lookup(row.tool)
		}
		assert.True(t, registered, "%s: tool %q is not registered", rpc, row.tool)
	}
}
