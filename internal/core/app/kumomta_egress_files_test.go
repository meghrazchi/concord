package app_test

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/reputation"
	"github.com/meghrazchi/concord/internal/core/transport/kumomta"
)

// updateKumoMTAEgress rewrites the committed files instead of comparing:
//
//	go test ./internal/core/app -run TestKumoMTAEgressFilesMatchInventory -update-kumomta-egress
var updateKumoMTAEgress = flag.Bool("update-kumomta-egress", false, "rewrite deploy/gitops/envs/*/kumomta-egress.values.yaml")

// kumomtaEgressEnvironments are the environments that run KumoMTA from
// deploy/gitops, and where each one's inventory file is declared.
var kumomtaEgressEnvironments = []string{"staging", "prod"}

var (
	mailNodeDeclaration = regexp.MustCompile(`(?m)^\s*([A-Za-z0-9_-]+)\s*=\s*\{[^}]*role\s*=\s*"mail"`)
	emptyEgressNodePin  = regexp.MustCompile(`(?s)variable "egress_node".*?default\s*=\s*\{\}`)
)

// TestKumoMTAEgressFilesMatchInventory keeps the egress sources KumoMTA
// loads (deploy/gitops/envs/<env>/kumomta-egress.values.yaml) equal to what
// `concord-core egress render` produces from the environment's inventory,
// per mail node. A Floating IP is configured on one mail node only, which
// deploy/infra/modules/mail picks round-robin over the sorted hostnames and
// sorted mail nodes: the same rule is applied here, and the test refuses
// the cases it does not model (pinned nodes, reserved hostnames), so an
// inventory or node change cannot leave KumoMTA sending from stale sources.
func TestKumoMTAEgressFilesMatchInventory(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..", "..")
	for _, env := range kumomtaEgressEnvironments {
		t.Run(env, func(t *testing.T) {
			t.Parallel()
			infra := filepath.Join(root, "deploy", "infra", "envs", env)
			ips, schedule := readEnvironmentInventory(t, infra)
			nodes := mailNodes(t, infra)
			byNode := egressByNode(ips, schedule, nodes)

			want := renderEgressValues(env, nodes, byNode)
			path := filepath.Join(root, "deploy", "gitops", "envs", env, "kumomta-egress.values.yaml")
			if *updateKumoMTAEgress {
				require.NoError(t, os.WriteFile(path, []byte(want), 0o600))
			}
			got, err := os.ReadFile(filepath.Clean(path))
			require.NoError(t, err)
			assert.Equal(t, want, string(got), "regenerate with: go test ./internal/core/app -run TestKumoMTAEgressFilesMatchInventory -update-kumomta-egress")
		})
	}
}

// readEnvironmentInventory returns the inventory deploy/infra allocates
// addresses for, and refuses an environment that reserves hostnames (they
// join the round-robin before they are in the inventory).
func readEnvironmentInventory(t *testing.T, infra string) ([]model.EgressIP, model.WarmupSchedule) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(infra, "egress.auto.tfvars.json")))
	require.NoError(t, err)
	var vars struct {
		InventoryFile string   `json:"egress_inventory_file"`
		Reserved      []string `json:"egress_reserved"`
	}
	require.NoError(t, json.Unmarshal(raw, &vars))
	require.Empty(t, vars.Reserved, "egress_reserved shifts the node assignment before the inventory lists the hostname; extend this test before reserving one")

	file, err := os.Open(filepath.Clean(filepath.Join(infra, vars.InventoryFile)))
	require.NoError(t, err)
	defer file.Close()
	ips, schedule, err := reputation.ParseInventory(file)
	require.NoError(t, err)
	return ips, schedule
}

// mailNodes returns the sorted names of the mail nodes of the environment.
func mailNodes(t *testing.T, infra string) []string {
	t.Helper()
	tfvars, err := os.ReadFile(filepath.Clean(filepath.Join(infra, "terraform.tfvars")))
	require.NoError(t, err)
	matches := mailNodeDeclaration.FindAllStringSubmatch(string(tfvars), -1)
	nodes := make([]string, 0, len(matches))
	for _, match := range matches {
		nodes = append(nodes, match[1])
	}
	require.NotEmpty(t, nodes, "no mail node in terraform.tfvars")
	slices.Sort(nodes)

	variables, err := os.ReadFile(filepath.Clean(filepath.Join(infra, "variables.tf")))
	require.NoError(t, err)
	assert.Regexp(t, emptyEgressNodePin, string(variables), "egress_node pins hostnames to nodes; extend this test before using it")
	assert.NotContains(t, string(tfvars), "egress_node", "egress_node pins hostnames to nodes; extend this test before using it")
	return nodes
}

// egressByNode renders each mail node's egress file: the sources of the
// addresses deploy/infra assigns to it.
func egressByNode(ips []model.EgressIP, schedule model.WarmupSchedule, nodes []string) map[string]string {
	hosts := make([]string, 0, len(ips))
	byHost := map[string]model.EgressIP{}
	for i := range ips {
		hosts = append(hosts, ips[i].Hostname)
		byHost[ips[i].Hostname] = ips[i]
	}
	slices.Sort(hosts)
	owned := map[string][]model.EgressIP{}
	for i, host := range hosts {
		node := nodes[i%len(nodes)]
		owned[node] = append(owned[node], byHost[host])
	}
	rendered := map[string]string{}
	for _, node := range nodes {
		rendered[node] = kumomta.RenderEgress(owned[node], schedule)
	}
	return rendered
}

func renderEgressValues(env string, nodes []string, byNode map[string]string) string {
	var out strings.Builder
	fmt.Fprintf(&out, "# Generated: the egress sources of each mail node of %s, rendered from its\n"+
		"# egress inventory and deploy/infra's node assignment. Do not edit by hand;\n"+
		"# regenerate with\n"+
		"#   go test ./internal/core/app -run TestKumoMTAEgressFilesMatchInventory -update-kumomta-egress\n"+
		"# (docs/OPERATIONS.md, \"Rolling KumoMTA\"). Pool weights follow the warmup\n"+
		"# stage of the inventory; the core enforces the daily caps in its policy.\n", env)
	out.WriteString("egress:\n  byNode:\n")
	for _, node := range nodes {
		fmt.Fprintf(&out, "    %s: |\n", node)
		for line := range strings.SplitSeq(strings.TrimRight(byNode[node], "\n"), "\n") {
			if line == "" {
				out.WriteString("\n")
				continue
			}
			fmt.Fprintf(&out, "      %s\n", line)
		}
	}
	return out.String()
}
