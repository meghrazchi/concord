package billingaccount_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/ctl"
	"github.com/meghrazchi/concord/internal/staff/stafftest"
	"github.com/meghrazchi/concord/internal/tools"
)

// ADR-032 parity of the billing RPCs: each has a concordctl command and an
// agent tool, or a written reason why not. The test reads the generated
// service descriptors, the concordctl usage text and the tool registry, so a
// new billing RPC fails it until a person has decided.

const (
	noPaymentPageTool = "opening a payment page is not an agent action: an agent that could start a checkout could commit the " +
		"organization to a purchase, and the provider's page needs a person to enter the payment details (ADR-027, ADR-032)"
	noSyncTool = "the ADR-026 staff MCP write list has no payment-method sync: staff run it through concordctl and the console"
)

type billingSurface struct {
	// usage and action locate the concordctl command in a usage text.
	usage  []string
	action string
	tool   string
	// toolExemption says why there is no tool.
	toolExemption string
}

var billingRPCSurfaces = map[string]billingSurface{
	"concord.core.v1.BillingService/CreateCheckoutSession":       {usage: []string{"billing", "help"}, action: "checkout", toolExemption: noPaymentPageTool},
	"concord.core.v1.BillingService/CreatePortalSession":         {usage: []string{"billing", "help"}, action: "portal", toolExemption: noPaymentPageTool},
	"concord.core.v1.BillingService/CreateCreditCheckoutSession": {usage: []string{"billing", "help"}, action: "credits", toolExemption: noPaymentPageTool},
	"concord.core.v1.AdminService/SyncBillingPaymentMethods":     {usage: []string{"admin", "billing", "help"}, action: "sync", toolExemption: noSyncTool},
}

// billingRPCs lists every RPC of BillingService and every billing RPC of
// AdminService, read from the descriptors.
func billingRPCs() []string {
	var names []string
	billingServices := corev1.File_concord_core_v1_billing_proto.Services()
	for i := range billingServices.Len() {
		methods := billingServices.Get(i).Methods()
		for j := range methods.Len() {
			names = append(names, string(billingServices.Get(i).FullName())+"/"+string(methods.Get(j).Name()))
		}
	}
	adminServices := corev1.File_concord_core_v1_admin_proto.Services()
	for i := range adminServices.Len() {
		methods := adminServices.Get(i).Methods()
		for j := range methods.Len() {
			if name := string(methods.Get(j).Name()); name == "SyncBillingPaymentMethods" {
				names = append(names, string(adminServices.Get(i).FullName())+"/"+name)
			}
		}
	}
	return names
}

func TestEveryBillingRPCHasACommandAndAToolOrAReason(t *testing.T) {
	t.Parallel()
	registry, err := tools.NewDefaultRegistry(tools.Core{})
	require.NoError(t, err)

	rpcs := billingRPCs()
	require.Len(t, rpcs, len(billingRPCSurfaces))
	for _, rpc := range rpcs {
		row, ok := billingRPCSurfaces[rpc]
		require.True(t, ok, "%s has no row in billingRPCSurfaces: give it a concordctl command and a tool, or exempt it with a reason", rpc)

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
