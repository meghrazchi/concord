// Command dashboards writes Concord's Grafana dashboards as JSON
// (make observability). Usage: dashboards -out deploy/observability/dashboards
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/meghrazchi/concord/deploy/observability/tools/dashboards"
)

func main() {
	out := flag.String("out", "deploy/observability/dashboards", "output directory")
	flag.Parse()
	if err := run(*out); err != nil {
		fmt.Fprintln(os.Stderr, "dashboards:", err)
		os.Exit(1)
	}
}

func run(out string) error {
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	// Remove dashboards that are no longer defined, so the directory always
	// equals the code.
	old, err := filepath.Glob(filepath.Join(out, "*.json"))
	if err != nil {
		return err
	}
	for _, f := range old {
		if err := os.Remove(f); err != nil {
			return err
		}
	}
	for _, s := range dashboards.All() {
		d, err := dashboards.Build(s)
		if err != nil {
			return fmt.Errorf("%s: %w", s.UID, err)
		}
		b, err := json.MarshalIndent(d, "", "  ")
		if err != nil {
			return fmt.Errorf("%s: %w", s.UID, err)
		}
		name := filepath.Join(out, strings.TrimPrefix(s.UID, "concord-")+".json")
		if err := os.WriteFile(name, append(b, '\n'), 0o644); err != nil {
			return err
		}
	}
	return nil
}
