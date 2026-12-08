// Package rulecheck validates Concord's PrometheusRule files: every alert
// carries severity, priority, summary and a runbook_url that points to an
// existing runbook with the standard sections, and every metric a rule reads
// is exported by the Go code, recorded by another rule, or comes from an
// allow-listed external exporter. It also writes the rule groups as plain
// Prometheus rule files, so promtool can check and unit-test them.
package rulecheck

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	yaml "go.yaml.in/yaml/v3"
)

// Severities an alert may carry; "none" is only for the dead man's switch.
var Severities = []string{"critical", "warning", "info", "none"}

// Priorities map to docs/OPERATIONS.md §1; every alert except severity
// "none" has one.
var Priorities = []string{"P1", "P2", "P3"}

// RunbookSections are the headings every runbook has (docs/runbooks/README.md).
var RunbookSections = []string{"Symptoms", "Impact", "Immediate mitigation", "Diagnosis", "Fix", "Verification"}

// builtins are series Prometheus itself creates.
var builtins = map[string]bool{"ALERTS": true, "ALERTS_FOR_STATE": true}

// Config configures Check.
type Config struct {
	RulesDir      string   // PrometheusRule YAML, searched recursively
	RunbookDir    string   // docs/runbooks
	RunbookBase   string   // URL prefix that maps to RunbookDir
	DashboardsDir string   // Grafana dashboard JSON whose queries are checked too (optional)
	CodeDirs      []string // Go source scanned for instruments
	BucketsFile   string   // Go file declaring the central histogram boundaries (optional; else SDK defaults)
	External      []string // allowed name prefixes of external exporters
	ProbesFile    string   // Probe manifests; when set, probe and job matchers on probe_* metrics must name one (optional)
	OutDir        string   // when set, plain rule files are written here
}

// sources is everything a series name may legitimately come from.
type sources struct {
	inv      Inventory
	recorded map[string]bool
	external []string
	// probes holds the defined Probe job names and probe labels; nil skips
	// the probe check.
	probes map[string]map[string]bool
}

// Rule is one alerting or recording rule.
type Rule struct {
	Alert       string            `yaml:"alert"`
	Record      string            `yaml:"record"`
	Expr        string            `yaml:"expr"`
	For         string            `yaml:"for,omitempty"`
	Labels      map[string]string `yaml:"labels,omitempty"`
	Annotations map[string]string `yaml:"annotations,omitempty"`
}

// Group is one rule group.
type Group struct {
	Name     string `yaml:"name"`
	Interval string `yaml:"interval,omitempty"`
	Rules    []Rule `yaml:"rules"`
}

type ruleFile struct {
	rel    string
	groups []Group
}

type prometheusRule struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Spec       struct {
		Groups []Group `yaml:"groups"`
	} `yaml:"spec"`
}

// Check validates every rule file and returns one message per problem.
// An error means the check itself could not run.
func Check(cfg Config) ([]string, error) {
	var central map[string][]float64
	if cfg.BucketsFile != "" {
		var err error
		if central, err = LoadCentralBuckets(cfg.BucketsFile); err != nil {
			return nil, err
		}
	}
	inv, err := ScanCode(central, cfg.CodeDirs...)
	if err != nil {
		return nil, err
	}
	if len(inv.Instruments) == 0 {
		return nil, fmt.Errorf("no metric instruments found under %v", cfg.CodeDirs)
	}
	files, err := loadRules(cfg.RulesDir)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no PrometheusRule files under %s", cfg.RulesDir)
	}

	recorded := map[string]bool{}
	for _, f := range files {
		for _, g := range f.groups {
			for _, r := range g.Rules {
				if r.Record != "" {
					recorded[r.Record] = true
				}
			}
		}
	}

	src := sources{inv: inv, recorded: recorded, external: cfg.External}
	if cfg.ProbesFile != "" {
		if src.probes, err = loadProbes(cfg.ProbesFile); err != nil {
			return nil, err
		}
	}

	var problems []string
	report := func(f ruleFile, g Group, r Rule, format string, args ...any) {
		name := r.Alert
		if name == "" {
			name = r.Record
		}
		problems = append(problems, fmt.Sprintf("%s: group %s: %s: %s", f.rel, g.Name, name, fmt.Sprintf(format, args...)))
	}
	runbooks := map[string]error{}
	p := parser.NewParser(parser.Options{})
	for _, f := range files {
		for _, g := range f.groups {
			for _, r := range g.Rules {
				switch {
				case r.Alert == "" && r.Record == "":
					report(f, g, r, "rule has neither alert nor record")
					continue
				case r.Alert != "":
					for _, msg := range checkAlert(cfg, r, runbooks) {
						report(f, g, r, "%s", msg)
					}
				}
				expr, err := p.ParseExpr(r.Expr)
				if err != nil {
					report(f, g, r, "invalid PromQL: %v", err)
					continue
				}
				for _, msg := range checkMetrics(expr, src) {
					report(f, g, r, "%s", msg)
				}
			}
		}
	}
	if cfg.DashboardsDir != "" {
		dp, err := checkDashboards(cfg.DashboardsDir, p, src)
		if err != nil {
			return nil, err
		}
		problems = append(problems, dp...)
	}
	if cfg.OutDir != "" {
		if err := writePlain(cfg.OutDir, files); err != nil {
			return nil, err
		}
	}
	return problems, nil
}

func checkAlert(cfg Config, r Rule, runbooks map[string]error) []string {
	var out []string
	sev := r.Labels["severity"]
	if !slices.Contains(Severities, sev) {
		out = append(out, fmt.Sprintf("labels.severity %q is not one of %v", sev, Severities))
	}
	if prio := r.Labels["priority"]; sev != "none" && !slices.Contains(Priorities, prio) {
		out = append(out, fmt.Sprintf("labels.priority %q is not one of %v", prio, Priorities))
	}
	if strings.TrimSpace(r.Annotations["summary"]) == "" {
		out = append(out, "annotations.summary is missing")
	}
	url := r.Annotations["runbook_url"]
	if url == "" {
		return append(out, "annotations.runbook_url is missing")
	}
	file, ok := strings.CutPrefix(url, cfg.RunbookBase)
	if !ok {
		return append(out, fmt.Sprintf("runbook_url %q does not start with %s", url, cfg.RunbookBase))
	}
	file, _, _ = strings.Cut(file, "#")
	if file == "" || strings.ContainsAny(file, "/{}\\") || !strings.HasSuffix(file, ".md") {
		return append(out, fmt.Sprintf("runbook_url %q must name one docs/runbooks/*.md file", url))
	}
	err, seen := runbooks[file]
	if !seen {
		err = checkRunbook(filepath.Join(cfg.RunbookDir, file))
		runbooks[file] = err
	}
	if err != nil {
		out = append(out, fmt.Sprintf("runbook_url %q: %v", url, err))
	}
	return out
}

// checkRunbook reports a missing runbook or one without the standard
// sections.
func checkRunbook(path string) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s does not exist", path)
	}
	if err != nil {
		return err
	}
	headings := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if h, ok := strings.CutPrefix(sc.Text(), "## "); ok {
			headings[strings.TrimSpace(h)] = true
		}
	}
	var missing []string
	for _, s := range RunbookSections {
		if !headings[s] {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s lacks the sections %s", path, strings.Join(missing, ", "))
	}
	return nil
}

// checkMetrics reports every series name expr reads that nothing produces,
// and every "le" bucket a rule selects that the histogram does not export.
func checkMetrics(expr parser.Expr, src sources) []string {
	var out []string
	seen := map[string]bool{}
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		vs, ok := node.(*parser.VectorSelector)
		if !ok {
			return nil
		}
		name := vs.Name
		for _, m := range vs.LabelMatchers {
			if m.Name == labels.MetricName && m.Type == labels.MatchEqual {
				name = m.Value
			}
		}
		if name == "" {
			msg := fmt.Sprintf("selector %s has no metric name", vs)
			if !seen[msg] {
				seen[msg] = true
				out = append(out, msg)
			}
			return nil
		}
		var msg string
		in, fromCode := src.inv.Lookup(name)
		switch {
		case fromCode:
			msg = checkBucket(vs, name, in)
		case src.recorded[name] || builtins[name]:
		case strings.HasPrefix(name, "probe_") && src.probes != nil:
			msg = checkProbe(vs, name, src.probes)
		case slices.ContainsFunc(src.external, func(p string) bool { return strings.HasPrefix(name, p) }):
		default:
			msg = fmt.Sprintf("metric %s is not exported by the code (no instrument in the scanned Go files), not recorded by a rule, and not an allow-listed external metric", name)
		}
		if msg != "" && !seen[msg] {
			seen[msg] = true
			out = append(out, msg)
		}
		return nil
	})
	return out
}

func checkBucket(vs *parser.VectorSelector, name string, in Instrument) string {
	if in.Kind != KindHistogram || !strings.HasSuffix(name, "_bucket") {
		return ""
	}
	for _, m := range vs.LabelMatchers {
		if m.Name != "le" || m.Type != labels.MatchEqual {
			continue
		}
		if m.Value == "+Inf" {
			return ""
		}
		v, err := strconv.ParseFloat(m.Value, 64)
		if err != nil || !slices.Contains(in.Buckets, v) {
			return fmt.Sprintf("%s{le=%q}: the histogram (%s) has no such bucket; its boundaries are %v", name, m.Value, in.Pos, in.Buckets)
		}
	}
	return ""
}

func loadRules(dir string) ([]ruleFile, error) {
	var files []ruleFile
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !(strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml")) {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		groups, err := readPrometheusRules(path)
		if err != nil {
			return err
		}
		files = append(files, ruleFile{rel: rel, groups: groups})
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })
	return files, err
}

func readPrometheusRules(path string) ([]Group, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var groups []Group
	docs := 0
	for {
		var pr prometheusRule
		err := dec.Decode(&pr)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if pr.Kind == "" && pr.APIVersion == "" {
			continue // empty document
		}
		if pr.Kind != "PrometheusRule" || !strings.HasPrefix(pr.APIVersion, "monitoring.coreos.com/") {
			return nil, fmt.Errorf("%s: expected a monitoring.coreos.com PrometheusRule, got %s %s", path, pr.APIVersion, pr.Kind)
		}
		docs++
		groups = append(groups, pr.Spec.Groups...)
	}
	if docs == 0 {
		return nil, fmt.Errorf("%s: no PrometheusRule document", path)
	}
	return groups, nil
}

// writePlain writes each file's groups as a Prometheus rule file at the same
// relative path under dir.
func writePlain(dir string, files []ruleFile) error {
	for _, f := range files {
		out := filepath.Join(dir, f.rel)
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(map[string][]Group{"groups": f.groups}); err != nil {
			return fmt.Errorf("%s: %w", f.rel, err)
		}
		if err := os.WriteFile(out, buf.Bytes(), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// grafanaVars replaces Grafana's interval variables with a duration so the
// query parses as PromQL.
var grafanaVars = strings.NewReplacer("$__rate_interval", "5m", "$__interval", "1m", "$__range", "1h")

// checkDashboards checks the PromQL of every "expr" in the dashboard JSON
// files under dir like a rule expression.
func checkDashboards(dir string, p parser.Parser, src sources) ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no dashboards in %s", dir)
	}
	var problems []string
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var doc any
		if err := json.Unmarshal(b, &doc); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		for _, e := range exprs(doc) {
			expr, err := p.ParseExpr(grafanaVars.Replace(e))
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s: invalid PromQL %q: %v", filepath.Base(path), e, err))
				continue
			}
			for _, msg := range checkMetrics(expr, src) {
				problems = append(problems, fmt.Sprintf("%s: %s", filepath.Base(path), msg))
			}
		}
	}
	return problems, nil
}

func exprs(v any) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		for k, c := range t {
			if s, ok := c.(string); ok && k == "expr" {
				out = append(out, s)
				continue
			}
			out = append(out, exprs(c)...)
		}
	case []any:
		for _, c := range t {
			out = append(out, exprs(c)...)
		}
	}
	return out
}

// checkProbe reports a blackbox metric selected by a job or probe label that
// no Probe defines: the rule would never match a series.
func checkProbe(vs *parser.VectorSelector, name string, probes map[string]map[string]bool) string {
	for _, m := range vs.LabelMatchers {
		if m.Type != labels.MatchEqual || (m.Name != "job" && m.Name != "probe") {
			continue
		}
		if !probes[m.Name][m.Value] {
			return fmt.Sprintf("%s{%s=%q}: no Probe defines this %s", name, m.Name, m.Value, m.Name)
		}
	}
	return ""
}

type probeDoc struct {
	Kind string `yaml:"kind"`
	Spec struct {
		JobName string `yaml:"jobName"`
		Targets struct {
			StaticConfig struct {
				Labels map[string]string `yaml:"labels"`
			} `yaml:"staticConfig"`
		} `yaml:"targets"`
	} `yaml:"spec"`
}

// loadProbes returns the job names and probe labels the Probe manifests in
// path define.
func loadProbes(path string) (map[string]map[string]bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]bool{"job": {}, "probe": {}}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	for {
		var d probeDoc
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if d.Kind != "Probe" {
			continue
		}
		if d.Spec.JobName == "" || d.Spec.Targets.StaticConfig.Labels["probe"] == "" {
			return nil, fmt.Errorf("%s: every Probe needs spec.jobName and a probe label", path)
		}
		out["job"][d.Spec.JobName] = true
		out["probe"][d.Spec.Targets.StaticConfig.Labels["probe"]] = true
	}
	if len(out["job"]) == 0 {
		return nil, fmt.Errorf("%s: no Probe", path)
	}
	return out, nil
}
