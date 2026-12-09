package rulecheck

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const code = `package x

import "go.opentelemetry.io/otel/metric"

func setup(m metric.Meter) {
	m.Int64Counter("concord_sends_total")
	m.Int64Counter("concord_bare")
	m.Float64Histogram("concord_wait_seconds", metric.WithUnit("s"))
	m.Float64Histogram("concord_sized", metric.WithUnit("By"), metric.WithExplicitBucketBoundaries(0.5, 1, 2))
	m.Int64UpDownCounter("concord_inflight")
	m.Int64Gauge("concord_listed")
	m.Int64Counter(dynamicName)
	m.Float64Histogram("concord_wait_ms", metric.WithUnit("ms"))
	m.Int64Histogram("concord_items", metric.WithUnit("{item}"))
	m.Float64Gauge("concord_share", metric.WithUnit("1"))
	otelhttp.NewHandler(h, "x")
	otelconnect.NewInterceptor()
}
`

// views is a central-buckets file like internal/platform/telemetry/views.go.
const views = `package telemetry

var durationSeconds = []float64{0.005, 0.035, (1), 2.5}

var sizeBytes = []float64{64, 1 << 10, 4 * 1024}
`

const runbook = "# Runbook\n\n## Symptoms\n\n## Impact\n\n## Immediate mitigation\n\n## Diagnosis\n\n## Fix\n\n## Verification\n"

const base = "https://example.test/runbooks/"

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixture writes the code, a runbook and one PrometheusRule holding rules
// (YAML list items indented for spec.groups[0].rules) and returns the config.
func fixture(t *testing.T, rules string) Config {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "code", "x.go"), code)
	write(t, filepath.Join(dir, "views.go"), views)
	write(t, filepath.Join(dir, "code", "x_test.go"), "package x\nfunc f(m M) { m.Int64Counter(\"concord_only_in_tests_total\") }\n")
	write(t, filepath.Join(dir, "runbooks", "ok.md"), runbook)
	write(t, filepath.Join(dir, "runbooks", "thin.md"), "# Runbook\n\n## Symptoms\n")
	write(t, filepath.Join(dir, "rules", "r.yaml"), `apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata: {name: r}
spec:
  groups:
    - name: g
      rules:
`+rules)
	return Config{
		RulesDir:    filepath.Join(dir, "rules"),
		RunbookDir:  filepath.Join(dir, "runbooks"),
		RunbookBase: base,
		CodeDirs:    []string{filepath.Join(dir, "code")},
		BucketsFile: filepath.Join(dir, "views.go"),
		External:    []string{"kube_", "up"},
		OutDir:      filepath.Join(dir, "out"),
	}
}

func alert(name, expr, labels, annotations string) string {
	return "        - alert: " + name + "\n          expr: '" + expr + "'\n" +
		"          labels: {" + labels + "}\n          annotations: {" + annotations + "}\n"
}

const goodLabels = "severity: warning, priority: P2"

func goodAnn(file string) string {
	return "summary: s, runbook_url: " + base + file
}

func TestScanCode(t *testing.T) {
	cfg := fixture(t, "")
	central, err := LoadCentralBuckets(cfg.BucketsFile)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := ScanCode(central, cfg.CodeDirs...)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"concord_sends_total", "concord_bare_total",
		"concord_wait_seconds_bucket", "concord_wait_seconds_sum", "concord_wait_seconds_count",
		"concord_sized_bytes_bucket", "concord_inflight", "concord_listed",
		"concord_wait_ms_milliseconds_bucket", "concord_items_bucket", "concord_share_ratio",
		"http_server_request_duration_seconds_bucket", "http_server_request_body_size_bytes_bucket",
		"rpc_server_call_duration_seconds_count", "rpc_client_call_duration_seconds_bucket",
	} {
		if _, ok := inv.Lookup(name); !ok {
			t.Errorf("Lookup(%q) = false, want an exported series", name)
		}
	}
	for _, name := range []string{
		"concord_sends_total_total", "concord_wait_seconds", "concord_only_in_tests_total", "concord_sized_bucket",
		"rpc_server_requests_per_rpc_bucket", "rpc_server_duration_milliseconds_count",
		"http.server.request.duration_bucket",
	} {
		if _, ok := inv.Lookup(name); ok {
			t.Errorf("Lookup(%q) = true, want not exported", name)
		}
	}
	if got := inv.Instruments["concord_sized"].Buckets; !slices.Equal(got, []float64{0.5, 1, 2}) {
		t.Errorf("explicit buckets = %v", got)
	}
	for name, want := range map[string][]float64{
		"concord_wait_seconds":           {0.005, 0.035, 1, 2.5},
		"concord_wait_ms":                {5, 35, 1000, 2500},
		"concord_items":                  DefaultBuckets,
		"http.server.request.duration":   semconvHTTPDuration,
		"http.server.response.body.size": {64, 1024, 4096},
		"rpc.server.call.duration":       {0.005, 0.035, 1, 2.5},
		"rpc.client.call.duration":       {0.005, 0.035, 1, 2.5},
	} {
		if got := inv.Instruments[name].Buckets; !slices.Equal(got, want) {
			t.Errorf("%s buckets = %v, want %v", name, got, want)
		}
	}
	noCentral, err := ScanCode(nil, cfg.CodeDirs...)
	if err != nil {
		t.Fatal(err)
	}
	if got := noCentral.Instruments["concord_wait_seconds"].Buckets; !slices.Equal(got, DefaultBuckets) {
		t.Errorf("buckets without central buckets = %v, want the SDK defaults", got)
	}
}

func TestLoadCentralBucketsRejectsBadFiles(t *testing.T) {
	for name, content := range map[string]string{
		"missing variables": "package telemetry\n\nvar other = []float64{1}\n",
		"not a literal":     "package telemetry\n\nvar durationSeconds = make([]float64, 1)\nvar sizeBytes = []float64{1}\n",
		"not constant":      "package telemetry\n\nvar durationSeconds = []float64{x}\nvar sizeBytes = []float64{1}\n",
		"not Go":            "package",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "views.go")
			write(t, path, content)
			if _, err := LoadCentralBuckets(path); err == nil {
				t.Error("LoadCentralBuckets succeeded, want an error")
			}
		})
	}
}

func TestLoadCentralBucketsReadsTheTelemetryPackage(t *testing.T) {
	central, err := LoadCentralBuckets(filepath.Join("..", "..", "..", "..", "internal", "platform", "telemetry", "views.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(central["s"], 0.035) || !slices.Contains(central["ms"], 35) || !slices.Contains(central["By"], 1<<20) {
		t.Errorf("central buckets = %v, want the 35 ms SLO bucket and 1 MiB", central)
	}
}

func TestCheck(t *testing.T) {
	tests := []struct {
		name  string
		rules string
		want  []string // substrings, one per expected problem; none means clean
	}{
		{
			name: "valid rules",
			rules: alert("A", `sum(rate(concord_sends_total[5m])) > 0`, goodLabels, goodAnn("ok.md")) +
				alert("B", `histogram_quantile(0.99, rate(concord_wait_seconds_bucket{le="2.5"}[5m])) > 1 and on() rate(concord_sized_bytes_bucket{le="0.5"}[5m]) > 0`, goodLabels, goodAnn("ok.md#diagnosis")) +
				alert("C", `kube_pod_info == 1 or up == 0 or concord:recorded > 1 or ALERTS > 0`, "severity: none", goodAnn("ok.md")) +
				"        - record: concord:recorded\n          expr: sum(concord_inflight) + sum(concord_listed)\n",
		},
		{name: "missing runbook_url", rules: alert("A", `up == 0`, goodLabels, "summary: s"), want: []string{"runbook_url is missing"}},
		{name: "runbook file missing", rules: alert("A", `up == 0`, goodLabels, goodAnn("gone.md")), want: []string{"gone.md does not exist"}},
		{name: "runbook without sections", rules: alert("A", `up == 0`, goodLabels, goodAnn("thin.md")), want: []string{"lacks the sections Impact"}},
		{name: "runbook outside the base", rules: alert("A", `up == 0`, goodLabels, "summary: s, runbook_url: https://wiki.example/x.md"), want: []string{"does not start with"}},
		{name: "templated runbook", rules: alert("A", `up == 0`, goodLabels, "summary: s, runbook_url: \""+base+"{{ $labels.job }}.md\""), want: []string{"must name one"}},
		{name: "missing summary", rules: alert("A", `up == 0`, goodLabels, "runbook_url: "+base+"ok.md"), want: []string{"summary is missing"}},
		{name: "bad severity", rules: alert("A", `up == 0`, "severity: page, priority: P1", goodAnn("ok.md")), want: []string{"labels.severity"}},
		{name: "missing priority", rules: alert("A", `up == 0`, "severity: critical", goodAnn("ok.md")), want: []string{"labels.priority"}},
		{name: "unknown metric", rules: alert("A", `rate(concord_typo_total[5m]) > 0`, goodLabels, goodAnn("ok.md")), want: []string{"concord_typo_total is not exported"}},
		{name: "metric only in tests", rules: alert("A", `rate(concord_only_in_tests_total[5m]) > 0`, goodLabels, goodAnn("ok.md")), want: []string{"concord_only_in_tests_total is not exported"}},
		{name: "counter without _total", rules: alert("A", `rate(concord_bare[5m]) > 0`, goodLabels, goodAnn("ok.md")), want: []string{"concord_bare is not exported"}},
		{name: "bucket the histogram lacks", rules: alert("A", `rate(concord_wait_seconds_bucket{le="5"}[5m]) > 0`, goodLabels, goodAnn("ok.md")), want: []string{`le="5"`}},
		{name: "central bucket", rules: alert("A", `rate(concord_wait_seconds_bucket{le="0.035"}[5m]) > 0 and rate(rpc_server_call_duration_seconds_bucket{le="0.035"}[5m]) > 0`, goodLabels, goodAnn("ok.md"))},
		{name: "library bucket the semconv advice lacks", rules: alert("A", `rate(http_server_request_duration_seconds_bucket{le="0.035"}[5m]) > 0`, goodLabels, goodAnn("ok.md")), want: []string{`le="0.035"`}},
		{name: "invalid PromQL", rules: alert("A", `sum(rate(concord_sends_total[5m])`, goodLabels, goodAnn("ok.md")), want: []string{"invalid PromQL"}},
		{name: "selector without a name", rules: alert("A", `{job="x"} == 0`, goodLabels, goodAnn("ok.md")), want: []string{"has no metric name"}},
		{name: "recording rule reads an unknown metric", rules: "        - record: x:y\n          expr: sum(nope)\n", want: []string{"metric nope is not exported"}},
		{name: "neither alert nor record", rules: "        - expr: up\n", want: []string{"neither alert nor record"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			problems, err := Check(fixture(t, tc.rules))
			if err != nil {
				t.Fatal(err)
			}
			if len(problems) != len(tc.want) {
				t.Fatalf("problems = %q, want %d matching %q", problems, len(tc.want), tc.want)
			}
			for i, w := range tc.want {
				if !strings.Contains(problems[i], w) {
					t.Errorf("problem %q does not contain %q", problems[i], w)
				}
			}
		})
	}
}

func TestCheckWritesPlainRules(t *testing.T) {
	cfg := fixture(t, alert("A", `up == 0`, goodLabels, goodAnn("ok.md")))
	if _, err := Check(cfg); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(cfg.OutDir, "r.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	if !strings.HasPrefix(got, "groups:\n") || !strings.Contains(got, "alert: A") || strings.Contains(got, "PrometheusRule") {
		t.Errorf("plain rule file:\n%s", got)
	}
}

func TestCheckRejectsOtherDocuments(t *testing.T) {
	cfg := fixture(t, "")
	write(t, filepath.Join(cfg.RulesDir, "cm.yaml"), "apiVersion: v1\nkind: ConfigMap\n")
	if _, err := Check(cfg); err == nil || !strings.Contains(err.Error(), "expected a monitoring.coreos.com PrometheusRule") {
		t.Fatalf("Check() error = %v", err)
	}
}

func TestCheckNeedsInputs(t *testing.T) {
	cfg := fixture(t, "")
	cfg.CodeDirs = []string{t.TempDir()}
	if _, err := Check(cfg); err == nil {
		t.Error("Check() with no instruments succeeded")
	}
	cfg = fixture(t, "")
	cfg.RulesDir = t.TempDir()
	if _, err := Check(cfg); err == nil {
		t.Error("Check() with no rule files succeeded")
	}
	cfg = fixture(t, "")
	cfg.BucketsFile = filepath.Join(t.TempDir(), "gone.go")
	if _, err := Check(cfg); err == nil {
		t.Error("Check() with a missing buckets file succeeded")
	}
}

func TestCheckDashboards(t *testing.T) {
	cfg := fixture(t, alert("A", `up == 0`, goodLabels, goodAnn("ok.md")))
	cfg.DashboardsDir = filepath.Join(t.TempDir(), "d")
	write(t, filepath.Join(cfg.DashboardsDir, "a.json"), `{"panels":[{"targets":[
		{"expr":"sum(rate(concord_sends_total[$__rate_interval]))"},
		{"expr":"rate(concord_missing_total[$__interval])"},
		{"expr":"sum(rate(concord_sends_total[5m]"}]}]}`)
	problems, err := Check(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 2 || !strings.Contains(problems[0]+problems[1], "concord_missing_total") || !strings.Contains(problems[0]+problems[1], "invalid PromQL") {
		t.Fatalf("problems = %q", problems)
	}
}

func TestCheckProbes(t *testing.T) {
	cfg := fixture(t, alert("A", `probe_success{job="synthetic",probe="api"} == 0`, goodLabels, goodAnn("ok.md"))+
		alert("B", `probe_success{job="synthetic",probe="imap"} == 0 or probe_duration_seconds{job="other"} > 1`, goodLabels, goodAnn("ok.md")))
	cfg.External = append(cfg.External, "probe_")
	cfg.ProbesFile = filepath.Join(t.TempDir(), "probes.yaml")
	write(t, cfg.ProbesFile, `apiVersion: monitoring.coreos.com/v1
kind: Probe
spec:
  jobName: synthetic
  targets:
    staticConfig:
      labels: {probe: api}
---
apiVersion: v1
kind: ConfigMap
`)
	problems, err := Check(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 2 || !strings.Contains(problems[0], `probe="imap"`) || !strings.Contains(problems[1], `job="other"`) {
		t.Fatalf("problems = %q", problems)
	}

	write(t, cfg.ProbesFile, "kind: Probe\nspec: {jobName: x}\n")
	if _, err := Check(cfg); err == nil || !strings.Contains(err.Error(), "probe label") {
		t.Fatalf("Check() with a Probe without labels: error = %v", err)
	}
	write(t, cfg.ProbesFile, "kind: ConfigMap\n")
	if _, err := Check(cfg); err == nil || !strings.Contains(err.Error(), "no Probe") {
		t.Fatalf("Check() without a Probe: error = %v", err)
	}
}
