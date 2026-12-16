package domain_test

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

// Parity of the domain dispute RPCs: each has a concordctl command and an
// agent tool, or a written reason why not (docs/MCP_AND_TOOLS.md). The test
// reads the generated service descriptors, the concordctl usage text and the
// tool registry, so a new dispute RPC fails it until a person has decided.

type disputeSurface struct {
	// usage and action locate the concordctl command in a usage text.
	usage  []string
	action string
	tool   string
	// toolExemption says why there is no tool.
	toolExemption string
}

var disputeRPCSurfaces = map[string]disputeSurface{
	"concord.core.v1.DomainService/OpenDomainDispute":   {usage: []string{"domains", "help"}, action: "dispute", tool: "domains.dispute_open"},
	"concord.core.v1.AdminService/ListDomainDisputes":   {usage: []string{"admin", "domains", "dispute", "help"}, action: "list", tool: "admin.domain_disputes_list"},
	"concord.core.v1.AdminService/GetDomainDispute":     {usage: []string{"admin", "domains", "dispute", "help"}, action: "show", tool: "admin.domain_dispute_get"},
	"concord.core.v1.AdminService/ResolveDomainDispute": {usage: []string{"admin", "domains", "dispute", "help"}, action: "resolve", tool: "admin.domain_dispute_resolve"},
}

func disputeRPCs(t *testing.T) []string {
	t.Helper()
	var names []string
	domainServices := corev1.File_concord_core_v1_domain_proto.Services()
	for i := range domainServices.Len() {
		methods := domainServices.Get(i).Methods()
		for j := range methods.Len() {
			if strings.Contains(string(methods.Get(j).Name()), "Dispute") {
				names = append(names, string(domainServices.Get(i).FullName())+"/"+string(methods.Get(j).Name()))
			}
		}
	}
	adminServices := corev1.File_concord_core_v1_admin_proto.Services()
	for i := range adminServices.Len() {
		methods := adminServices.Get(i).Methods()
		for j := range methods.Len() {
			if strings.Contains(string(methods.Get(j).Name()), "Dispute") {
				names = append(names, string(adminServices.Get(i).FullName())+"/"+string(methods.Get(j).Name()))
			}
		}
	}
	return names
}

func TestEveryDisputeRPCHasACommandAndAToolOrAReason(t *testing.T) {
	t.Parallel()
	registry, err := tools.NewDefaultRegistry(tools.Core{})
	require.NoError(t, err)

	rpcs := disputeRPCs(t)
	require.Len(t, rpcs, len(disputeRPCSurfaces))
	for _, rpc := range rpcs {
		row, ok := disputeRPCSurfaces[rpc]
		require.True(t, ok, "%s has no row in disputeRPCSurfaces: give it a concordctl command and a tool, or exempt it with a reason", rpc)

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
