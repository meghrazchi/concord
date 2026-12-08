package kumomta_test

import (
	"flag"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/transport/kumomta"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		require.NoError(t, os.WriteFile(path, []byte(got), 0o600))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(want), got)
}

func TestRenderKumoMTAConfig(t *testing.T) {
	t.Parallel()
	ips := []model.EgressIP{
		{IP: netip.MustParseAddr("192.0.2.11"), Pool: model.PoolTx, Hostname: "tx2.mta.example.net", Status: model.EgressWarming, WarmupStage: 1},
		{IP: netip.MustParseAddr("192.0.2.10"), Pool: model.PoolTx, Hostname: "tx1.mta.example.net", Status: model.EgressActive, WarmupStage: 3},
		{IP: netip.MustParseAddr("192.0.2.20"), Pool: model.PoolMkt, Hostname: "mkt1.mta.example.net", Status: model.EgressWarming},
		{IP: netip.MustParseAddr("192.0.2.30"), Pool: model.PoolProbation, Hostname: "pr1.mta.example.net", Status: model.EgressPaused},
		{IP: netip.MustParseAddr("2001:db8::40"), Pool: "ded_org_x", Hostname: "ded1.mta.example.net", Status: model.EgressRetired},
	}
	schedule := model.WarmupSchedule{DailyCaps: []int{10, 50, 200}}
	golden(t, "egress.toml.golden", kumomta.RenderEgress(ips, schedule))
	golden(t, "shaping.toml.golden", kumomta.RenderShaping(ips, schedule))
}
