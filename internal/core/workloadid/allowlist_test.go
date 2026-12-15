package workloadid_test

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	_ "github.com/meghrazchi/concord/gen/concord/core/v1" // registers the service descriptors
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/workloadid"
)

// servedProcedures lists every procedure of every concord.core.v1 service,
// from the descriptors registered by the generated code.
func servedProcedures(t *testing.T) []string {
	t.Helper()
	var procedures []string
	protoregistry.GlobalFiles.RangeFilesByPackage("concord.core.v1", func(file protoreflect.FileDescriptor) bool {
		services := file.Services()
		for i := range services.Len() {
			service := services.Get(i)
			methods := service.Methods()
			for j := range methods.Len() {
				procedures = append(procedures, "/"+string(service.FullName())+"/"+string(methods.Get(j).Name()))
			}
		}
		return true
	})
	require.NotEmpty(t, procedures, "the generated services are registered")
	return procedures
}

// TestEveryProcedureIsListed fails when a Mail Core RPC has no allow-list
// entry: a new RPC must say which workloads may call it.
func TestEveryProcedureIsListed(t *testing.T) {
	t.Parallel()
	for _, procedure := range servedProcedures(t) {
		assert.NotEmpty(t, workloadid.AllowedWorkloads(procedure),
			"%s has no allow-list entry: add it to allowList in internal/core/workloadid/allowlist.go with the workloads that call it", procedure)
	}
}

// TestNoProcedureIsListedThatDoesNotExist keeps the table free of entries of
// removed or renamed RPCs.
func TestNoProcedureIsListedThatDoesNotExist(t *testing.T) {
	t.Parallel()
	served := servedProcedures(t)
	for _, procedure := range workloadid.Procedures() {
		assert.Contains(t, served, procedure, "the allow-list names a procedure no service serves")
	}
}

func TestAllowedWorkloadsOfAnUnlistedProcedureIsNobody(t *testing.T) {
	t.Parallel()
	assert.Empty(t, workloadid.AllowedWorkloads("/concord.core.v1.NewService/NewMethod"))
}

// TestAllowListEntriesAreWellFormed checks every entry names known
// workloads, once each.
func TestAllowListEntriesAreWellFormed(t *testing.T) {
	t.Parallel()
	known := []workloadid.Workload{
		workloadid.API, workloadid.APIEdge, workloadid.MCP, workloadid.SMTP,
		workloadid.Worker, workloadid.Inbox, workloadid.InboxReconciler, workloadid.Scheduler, workloadid.Operator,
	}
	for _, procedure := range workloadid.Procedures() {
		allowed := workloadid.AllowedWorkloads(procedure)
		for i, w := range allowed {
			assert.Contains(t, known, w, "%s lists an unknown workload", procedure)
			assert.NotContains(t, allowed[i+1:], w, "%s lists %s twice", procedure, w)
		}
	}
}

// TestPlatformRPCsAreForTheirOwnWorkloads pins the calls that must stay
// narrow: the worker's delivery RPCs, the staff RPCs and the edge's.
func TestPlatformRPCsAreForTheirOwnWorkloads(t *testing.T) {
	t.Parallel()
	tests := []struct {
		procedure string
		want      []workloadid.Workload
	}{
		{corev1connect.DeliveryServiceDeliverMessageProcedure, []workloadid.Workload{workloadid.Worker}},
		{corev1connect.DeliveryEventServiceRecordDeliveryResultsProcedure, []workloadid.Workload{workloadid.Worker}},
		{corev1connect.AdminServiceSuspendOrganizationProcedure, []workloadid.Workload{workloadid.Operator}},
		{corev1connect.MailScanServiceScanMessageProcedure, []workloadid.Workload{workloadid.Operator}},
		{corev1connect.EdgeServiceUnsubscribeProcedure, []workloadid.Workload{workloadid.APIEdge}},
		{corev1connect.MailboxRelayServiceRelayMessageProcedure, []workloadid.Workload{workloadid.SMTP}},
		{corev1connect.MessageServiceSubmitMessageProcedure, []workloadid.Workload{workloadid.SMTP}},
		{corev1connect.IdentityServiceLoginProcedure, []workloadid.Workload{workloadid.API}},
		{corev1connect.SchedulerServiceClaimDueSchedulesProcedure, []workloadid.Workload{workloadid.Scheduler}},
		{corev1connect.SchedulerServiceExecuteScheduleRunProcedure, []workloadid.Workload{workloadid.Scheduler}},
		{corev1connect.SchedulerServiceRenewScheduleLeaseProcedure, []workloadid.Workload{workloadid.Scheduler}},
	}
	for _, tt := range tests {
		t.Run(tt.procedure, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, workloadid.AllowedWorkloads(tt.procedure))
		})
	}
}

// TestAgentSurfaceStaysNarrow: concord-mcp is allowed only what the tool
// registry calls, all of which concord-api serves too, and never mints
// credentials.
func TestAgentSurfaceStaysNarrow(t *testing.T) {
	t.Parallel()
	for _, procedure := range workloadid.Procedures() {
		if slices.Contains(workloadid.AllowedWorkloads(procedure), workloadid.MCP) {
			assert.Contains(t, workloadid.AllowedWorkloads(procedure), workloadid.API,
				"%s: concord-mcp calls only what the tool registry needs, and concord-api serves the same tools", procedure)
		}
	}
	assert.NotContains(t, workloadid.AllowedWorkloads(corev1connect.CredentialServiceCreateCredentialProcedure), workloadid.MCP,
		"an agent never mints credentials")
}

// authorizationPolicyValues is the part of the core chart's values the Istio
// AuthorizationPolicy is rendered from.
type authorizationPolicyValues struct {
	AuthorizationPolicy struct {
		AllowedServiceAccounts []struct {
			Name string `yaml:"name"`
		} `yaml:"allowedServiceAccounts"`
	} `yaml:"authorizationPolicy"`
}

// TestAllowListAgreesWithTheIstioAuthorizationPolicy: the service accounts
// the mesh lets reach the core are exactly the workloads the allow-list
// knows, except the ones that never cross the mesh.
func TestAllowListAgreesWithTheIstioAuthorizationPolicy(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "charts", "concord-core", "values.yaml"))
	require.NoError(t, err)
	var values authorizationPolicyValues
	require.NoError(t, yaml.Unmarshal(raw, &values))

	mesh := make([]string, 0, len(values.AuthorizationPolicy.AllowedServiceAccounts))
	for _, account := range values.AuthorizationPolicy.AllowedServiceAccounts {
		mesh = append(mesh, account.Name)
	}
	var listed []string
	for _, w := range workloadid.Workloads() {
		if !slices.Contains(workloadid.OutsideMesh, w) {
			listed = append(listed, string(w))
		}
	}
	sort.Strings(mesh)
	sort.Strings(listed)

	assert.Equal(t, mesh, listed,
		"deploy/charts/concord-core/values.yaml authorizationPolicy.allowedServiceAccounts and the workloads of allowList must agree")
}
