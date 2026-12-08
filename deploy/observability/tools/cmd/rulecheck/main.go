// Command rulecheck validates Concord's PrometheusRule files and writes them
// as plain Prometheus rule files for promtool (scripts/check-observability.sh).
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/meghrazchi/concord/deploy/observability/tools/rulecheck"
)

func main() {
	var cfg rulecheck.Config
	var code, external string
	flag.StringVar(&cfg.RulesDir, "rules", "deploy/observability/rules", "PrometheusRule directory")
	flag.StringVar(&cfg.RunbookDir, "runbooks", "docs/runbooks", "runbook directory")
	flag.StringVar(&cfg.RunbookBase, "runbook-base", "https://github.com/meghrazchi/concord/blob/main/docs/runbooks/", "URL prefix of the runbook directory")
	flag.StringVar(&code, "code", "internal,cmd,pkg", "comma-separated Go source directories")
	flag.StringVar(&cfg.BucketsFile, "buckets", "internal/platform/telemetry/views.go", "Go file declaring the central histogram bucket boundaries")
	flag.StringVar(&external, "external", "deploy/observability/external-metrics.txt", "allow-list of external exporter metric prefixes")
	flag.StringVar(&cfg.DashboardsDir, "dashboards", "", "Grafana dashboard JSON directory whose queries are checked too")
	flag.StringVar(&cfg.ProbesFile, "probes", "", "Probe manifests that define the probe_* job and probe labels")
	flag.StringVar(&cfg.OutDir, "out", "", "write plain rule files here")
	flag.Parse()

	for d := range strings.SplitSeq(code, ",") {
		if _, err := os.Stat(d); err == nil {
			cfg.CodeDirs = append(cfg.CodeDirs, d)
		}
	}
	prefixes, err := readList(external)
	if err != nil {
		fail(err)
	}
	cfg.External = prefixes

	problems, err := rulecheck.Check(cfg)
	if err != nil {
		fail(err)
	}
	for _, p := range problems {
		fmt.Fprintln(os.Stderr, p)
	}
	if len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "rulecheck: %d problem(s)\n", len(problems))
		os.Exit(1)
	}
}

// readList reads one entry per line; blank lines and # comments are skipped.
func readList(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out, sc.Err()
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "rulecheck:", err)
	os.Exit(2)
}
