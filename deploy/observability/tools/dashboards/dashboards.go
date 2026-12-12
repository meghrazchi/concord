// Package dashboards defines Concord's Grafana dashboards as code (ADR-024)
// with the Grafana Foundation SDK. cmd/dashboards writes them as JSON to
// deploy/observability/dashboards; never edit the JSON by hand.
//
// Each service dashboard has the golden signals the code exports (rate,
// errors, duration, saturation) and the Go runtime of its pods. Panels only
// query metrics the Go code exports or allow-listed exporters provide:
// scripts/check-observability.sh checks every expression.
package dashboards

import (
	"fmt"

	"github.com/grafana/grafana-foundation-sdk/go/cog"
	"github.com/grafana/grafana-foundation-sdk/go/common"
	"github.com/grafana/grafana-foundation-sdk/go/dashboard"
	"github.com/grafana/grafana-foundation-sdk/go/prometheus"
	"github.com/grafana/grafana-foundation-sdk/go/stat"
	"github.com/grafana/grafana-foundation-sdk/go/timeseries"
)

// Query is one PromQL expression with its legend.
type Query struct {
	Expr   string
	Legend string
}

// Panel is one panel. Stat panels show the last value; the others are time
// series.
type Panel struct {
	Title       string
	Description string
	Unit        string
	Stat        bool
	Queries     []Query
}

// Row groups panels under a heading.
type Row struct {
	Title  string
	Panels []Panel
}

// Spec is one dashboard.
type Spec struct {
	UID         string
	Title       string
	Description string
	Tags        []string
	Rows        []Row
}

const datasourceVar = "datasource"

func q(expr, legend string) Query { return Query{Expr: expr, Legend: legend} }

// runtimeRow is the saturation row of a Go service: its pods' scrape health,
// memory, CPU and goroutines.
func runtimeRow(job string) Row {
	sel := fmt.Sprintf(`{job=%q}`, job)
	return Row{Title: "Saturation (Go runtime)", Panels: []Panel{
		{Title: "Instances up", Stat: true, Unit: "short", Queries: []Query{q("sum(up"+sel+")", "up")}},
		{Title: "Resident memory", Unit: "bytes", Queries: []Query{q("process_resident_memory_bytes"+sel, "{{instance}}")}},
		{Title: "CPU", Unit: "percentunit", Queries: []Query{q("rate(process_cpu_seconds_total"+sel+"[$__rate_interval])", "{{instance}}")}},
		{Title: "Goroutines", Unit: "short", Queries: []Query{q("go_goroutines"+sel, "{{instance}}")}},
	}}
}

func p99(metric, by string) string {
	return fmt.Sprintf("histogram_quantile(0.99, sum by (le%s) (rate(%s_bucket[$__rate_interval])))", by, metric)
}

// All returns every dashboard.
func All() []Spec {
	return []Spec{
		{
			UID: "concord-core", Title: "Concord / Mail Core", Tags: []string{"concord", "golden-signals"},
			Description: "Mail Core: RPCs, policy, rate limits, outbox relay, webhooks, DNS and DKIM jobs.",
			Rows: []Row{
				{Title: "RPCs (rate, errors, duration)", Panels: []Panel{
					{Title: "RPCs by service", Unit: "reqps", Queries: []Query{q(`sum by (rpc_service) (label_replace(rate(rpc_server_call_duration_seconds_count{job="concord-core"}[$__rate_interval]), "rpc_service", "$1", "rpc_method", "(.*)/.*"))`, "{{rpc_service}}")}},
					{Title: "RPC errors by code", Unit: "reqps", Queries: []Query{q(`sum by (error_type) (rate(rpc_server_call_duration_seconds_count{job="concord-core",error_type!=""}[$__rate_interval]))`, "{{error_type}}")}},
					{Title: "SendMessage p99", Unit: "s", Queries: []Query{q(`histogram_quantile(0.99, sum by (le) (rate(rpc_server_call_duration_seconds_bucket{job="concord-core",rpc_method="concord.core.v1.MessageService/SendMessage"}[$__rate_interval])))`, "p99")}},
					{Title: "Transactional end to end p99", Unit: "s", Queries: []Query{q(p99("concord_tx_e2e_duration_seconds", ""), "p99")}},
				}},
				{Title: "Send path", Panels: []Panel{
					{Title: "Policy rejections by gate", Unit: "reqps", Queries: []Query{q("sum by (gate) (rate(concord_policy_rejections_total[$__rate_interval]))", "{{gate}}")}},
					{Title: "Rate-limit decisions", Unit: "reqps", Queries: []Query{q("sum by (decision) (rate(concord_ratelimit_decisions_total[$__rate_interval]))", "{{decision}}")}},
					{Title: "Rate-limit check p99", Unit: "s", Queries: []Query{q(p99("concord_ratelimit_check_duration_seconds", ", driver"), "{{driver}}")}},
				}},
				{Title: "Content checks and blob store", Panels: []Panel{
					{Title: "Content lint verdicts", Unit: "ops", Queries: []Query{q("sum by (verdict, tier) (rate(concord_content_lint_verdicts_total[$__rate_interval]))", "{{verdict}} {{tier}}")}},
					{Title: "Spam score verdicts", Unit: "ops", Queries: []Query{q("sum by (verdict, tier) (rate(concord_content_spam_verdicts_total[$__rate_interval]))", "{{verdict}} {{tier}}")}},
					{Title: "Content lint p99", Unit: "s", Queries: []Query{q(p99("concord_content_lint_duration_seconds", ""), "p99")}},
					{Title: "Blob store p99 and errors", Unit: "s", Queries: []Query{
						q(p99("concord_blob_operation_duration_seconds", ", op"), "p99 {{op}}"),
						q("sum by (op, kind) (rate(concord_blob_operation_errors_total[$__rate_interval]))", "errors/s {{op}} {{kind}}"),
					}},
				}},
				{Title: "Outbox and webhooks", Panels: []Panel{
					{Title: "Outbox dispatches by outcome", Unit: "ops", Queries: []Query{q("sum by (outcome) (rate(concord_outbox_dispatches_total[$__rate_interval]))", "{{outcome}}")}},
					{Title: "Webhook deliveries by outcome", Unit: "ops", Queries: []Query{q("sum by (outcome) (rate(concord_webhook_deliveries_total[$__rate_interval]))", "{{outcome}}")}},
					{Title: "MTA delivery results", Unit: "ops", Queries: []Query{q("sum by (kind, outcome) (rate(concord_delivery_results_total[$__rate_interval]))", "{{kind}} {{outcome}}")}},
					{Title: "Deferral ratio by provider and pool", Unit: "percentunit", Queries: []Query{q("concord_isp_deferral_ratio", "{{isp}} {{pool}}")}},
				}},
				{Title: "Background jobs", Panels: []Panel{
					{Title: "Domain DNS checks by outcome", Unit: "ops", Queries: []Query{q("sum by (outcome) (rate(concord_domain_dns_checks_total[$__rate_interval]))", "{{outcome}}")}},
					{Title: "Reconciler errors by stage", Unit: "ops", Queries: []Query{q("sum by (stage) (rate(concord_domain_reconcile_errors_total[$__rate_interval]))", "{{stage}}")}},
					{Title: "DKIM rotation failures by step", Unit: "short", Queries: []Query{q("sum by (step) (increase(concord_dkim_rotation_failures_total[1h]))", "{{step}}")}},
					{Title: "Delegated DKIM _dk publish failures by source", Unit: "short", Queries: []Query{q("sum by (source) (increase(concord_dkim_delegated_publish_failures_total[1h]))", "{{source}}")}},
					{Title: "Job failures", Unit: "short", Queries: []Query{
						q("sum(increase(concord_body_purge_failures_total[1h]))", "body purge"),
						q("sum(increase(concord_usage_meter_failures_total[1h]))", "usage metering"),
						q("sum by (operation) (increase(concord_reputation_errors_total[1h]))", "reputation {{operation}}"),
					}},
				}},
				runtimeRow("concord-core"),
			},
		},
		{
			UID: "concord-api", Title: "Concord / API", Tags: []string{"concord", "golden-signals"},
			Description: "Public API: requests by route template, and the synthetic probes.",
			Rows: []Row{
				{Title: "Rate, errors, duration", Panels: []Panel{
					{Title: "Requests by route", Unit: "reqps", Queries: []Query{q(`sum by (http_route) (rate(http_server_request_duration_seconds_count{job="concord-api"}[$__rate_interval]))`, "{{http_route}}")}},
					{Title: "5xx ratio by route", Unit: "percentunit", Queries: []Query{q(`sum by (http_route) (rate(http_server_request_duration_seconds_count{job="concord-api",http_response_status_code=~"5.."}[$__rate_interval])) / sum by (http_route) (rate(http_server_request_duration_seconds_count{job="concord-api"}[$__rate_interval]))`, "{{http_route}}")}},
					{Title: "p99 by route", Unit: "s", Queries: []Query{q(`histogram_quantile(0.99, sum by (le, http_route) (rate(http_server_request_duration_seconds_bucket{job="concord-api"}[$__rate_interval])))`, "{{http_route}}")}},
				}},
				{Title: "Synthetic probes", Panels: []Panel{
					{Title: "Probe success", Unit: "percentunit", Queries: []Query{q(`avg_over_time(probe_success{job="concord-synthetic",probe="api"}[$__rate_interval])`, "{{instance}}")}},
					{Title: "Probe duration", Unit: "s", Queries: []Query{q(`probe_duration_seconds{job="concord-synthetic",probe="api"}`, "{{instance}}")}},
					{Title: "Certificate expiry", Unit: "s", Stat: true, Queries: []Query{q(`min(probe_ssl_earliest_cert_expiry{job="concord-synthetic"}) - time()`, "earliest")}},
				}},
				runtimeRow("concord-api"),
			},
		},
		{
			UID: "concord-smtp", Title: "Concord / SMTP submission", Tags: []string{"concord", "golden-signals"},
			Description: "SMTP submission (465/587): transactions, AUTH, connection caps, PROXY protocol headers.",
			Rows: []Row{
				{Title: "Rate, errors, duration", Panels: []Panel{
					{Title: "Messages by reply class", Unit: "ops", Queries: []Query{q("sum by (code_class) (rate(concord_smtp_messages_total[$__rate_interval]))", "{{code_class}}")}},
					{Title: "4xx ratio", Unit: "percentunit", Queries: []Query{q(`sum(rate(concord_smtp_messages_total{code_class="4xx"}[$__rate_interval])) / sum(rate(concord_smtp_messages_total[$__rate_interval]))`, "4xx")}},
					{Title: "DATA to reply p99", Unit: "s", Queries: []Query{q(p99("concord_smtp_data_duration_seconds", ", code_class"), "{{code_class}}")}},
				}},
				{Title: "Sessions and AUTH", Panels: []Panel{
					{Title: "Active sessions", Unit: "short", Queries: []Query{q("sum(concord_smtp_sessions_active)", "sessions")}},
					{Title: "Connections refused at the caps", Unit: "ops", Queries: []Query{q("sum(rate(concord_smtp_connections_rejected_total[$__rate_interval]))", "refused")}},
					{Title: "AUTH results", Unit: "ops", Queries: []Query{q("sum by (result) (rate(concord_smtp_auth_total[$__rate_interval]))", "{{result}}")}},
				}},
				{Title: "PROXY protocol", Panels: []Panel{
					{Title: "PROXY headers by result", Unit: "ops", Queries: []Query{q("sum by (result) (rate(concord_smtp_proxy_headers_total[$__rate_interval]))", "{{result}}")}},
					{Title: "Connections closed at the header", Unit: "percentunit", Queries: []Query{q(`sum(rate(concord_smtp_proxy_headers_total{result=~"missing|invalid|timeout|overload"}[$__rate_interval])) / sum(rate(concord_smtp_proxy_headers_total[$__rate_interval]))`, "closed")}},
				}},
				runtimeRow("concord-smtp"),
			},
		},
		{
			UID: "concord-worker", Title: "Concord / Delivery worker", Tags: []string{"concord", "golden-signals"},
			Description: "Queue consumers: entries processed, outcomes, handoff time and in-flight deliveries.",
			Rows: []Row{
				{Title: "Rate, errors, duration", Panels: []Panel{
					{Title: "Entries by stream and outcome", Unit: "ops", Queries: []Query{q("sum by (stream, outcome) (rate(concord_worker_deliveries_total[$__rate_interval]))", "{{stream}} {{outcome}}")}},
					{Title: "Dead letters", Unit: "short", Queries: []Query{q(`sum by (stream, outcome) (increase(concord_worker_deliveries_total{outcome=~"exhausted|rejected"}[1h]))`, "{{stream}} {{outcome}}")}},
					{Title: "Processing p99", Unit: "s", Queries: []Query{q(p99("concord_worker_delivery_duration_seconds", ", stream"), "{{stream}}")}},
				}},
				{Title: "Saturation", Panels: []Panel{
					{Title: "In flight", Unit: "short", Queries: []Query{q("sum by (stream) (concord_worker_inflight)", "{{stream}}")}},
					{Title: "Core RPC duration p99 (client)", Unit: "s", Queries: []Query{q(`histogram_quantile(0.99, sum by (le) (rate(rpc_client_call_duration_seconds_bucket{job="concord-worker"}[$__rate_interval])))`, "p99")}},
				}},
				runtimeRow("concord-worker"),
			},
		},
		{
			UID: "concord-mcp", Title: "Concord / MCP and tools", Tags: []string{"concord", "golden-signals"},
			Description: "Tool calls over MCP and REST.",
			Rows: []Row{
				{Title: "Rate, errors, duration", Panels: []Panel{
					{Title: "Calls by transport", Unit: "ops", Queries: []Query{q("sum by (transport) (rate(concord_tools_calls_total[$__rate_interval]))", "{{transport}}")}},
					{Title: "Calls by reason (not OK)", Unit: "ops", Queries: []Query{q(`sum by (reason) (rate(concord_tools_calls_total{reason!="OK"}[$__rate_interval]))`, "{{reason}}")}},
					{Title: "Call p99 by tool", Unit: "s", Queries: []Query{q(p99("concord_tools_call_duration_seconds", ", tool"), "{{tool}}")}},
				}},
				{Title: "Synthetic probes", Panels: []Panel{
					{Title: "Probe success", Unit: "percentunit", Queries: []Query{q(`avg_over_time(probe_success{job="concord-synthetic",probe="mcp"}[$__rate_interval])`, "{{instance}}")}},
				}},
				runtimeRow("concord-mcp"),
			},
		},
		{
			UID: "concord-deliverability", Title: "Concord / Deliverability", Tags: []string{"concord", "deliverability"},
			Description: "Platform reputation: blocklists, breakers, warmup, bounces, feedback reports, unsubscribe.",
			Rows: []Row{
				{Title: "Blocklists", Panels: []Panel{
					{Title: "Listed egress IPs", Stat: true, Unit: "short", Queries: []Query{q("sum(max by (ip, rbl) (concord_ip_dnsbl_listed))", "listed")}},
					{Title: "DNSBL checks by status", Unit: "ops", Queries: []Query{q("sum by (rbl, status) (rate(concord_dnsbl_checks_total[$__rate_interval]))", "{{rbl}} {{status}}")}},
					{Title: "Quarantines by pool", Unit: "short", Queries: []Query{q("sum by (pool) (increase(concord_dnsbl_quarantines_total[1h]))", "{{pool}}")}},
				}},
				{Title: "Reputation", Panels: []Panel{
					{Title: "Breaker transitions to open", Unit: "short", Queries: []Query{q(`sum by (scope, cause) (increase(concord_reputation_breaker_transitions_total{to="open"}[1h]))`, "{{scope}} {{cause}}")}},
					{Title: "Outcomes observed", Unit: "ops", Queries: []Query{q("sum by (outcome) (rate(concord_reputation_outcomes_total[$__rate_interval]))", "{{outcome}}")}},
					{Title: "Warmup decisions", Unit: "ops", Queries: []Query{q("sum by (pool, verdict) (rate(concord_warmup_decisions_total[$__rate_interval]))", "{{pool}} {{verdict}}")}},
					{Title: "Bounces by class", Unit: "ops", Queries: []Query{q("sum by (class) (rate(concord_bounces_total[$__rate_interval]))", "{{class}}")}},
				}},
				{Title: "Feedback and compliance", Panels: []Panel{
					{Title: "Feedback reports by outcome", Unit: "short", Queries: []Query{q("sum by (kind, outcome) (increase(concord_feedback_reports_total[1h]))", "{{kind}} {{outcome}}")}},
					{Title: "DMARC failures from platform IPs", Unit: "short", Queries: []Query{q("sum(increase(concord_feedback_dmarc_platform_failures_total[1d]))", "messages")}},
					{Title: "One-click unsubscribe", Unit: "ops", Queries: []Query{q("sum by (operation, outcome) (rate(concord_unsubscribe_requests_total[$__rate_interval]))", "{{operation}} {{outcome}}")}},
					{Title: "Domains moving status", Unit: "short", Queries: []Query{q("sum by (to) (increase(concord_domain_status_transitions_total[1h]))", "{{to}}")}},
				}},
				{Title: "Content", Panels: []Panel{
					{Title: "Content lint findings by rule", Unit: "short", Queries: []Query{q("topk(10, sum by (rule) (increase(concord_content_lint_findings_total[1h])))", "{{rule}}")}},
					{Title: "Content rejections by tier", Unit: "short", Queries: []Query{
						q(`sum by (tier) (increase(concord_content_lint_verdicts_total{verdict="reject"}[1h]))`, "lint {{tier}}"),
						q(`sum by (tier) (increase(concord_content_spam_verdicts_total{verdict="reject"}[1h]))`, "spam score {{tier}}"),
					}},
				}},
			},
		},
		{
			UID: "concord-slos", Title: "Concord / SLOs", Tags: []string{"concord", "slo"},
			Description: "Error ratio and remaining error budget of every Sloth SLO (deploy/observability/slos).",
			Rows: []Row{
				{Title: "Service levels", Panels: []Panel{
					{Title: "Error budget remaining (30 d)", Unit: "percentunit", Queries: []Query{q("slo:period_error_budget_remaining:ratio", "{{sloth_service}} {{sloth_slo}}")}},
					{Title: "Burn rate (current)", Unit: "short", Queries: []Query{q("slo:current_burn_rate:ratio", "{{sloth_service}} {{sloth_slo}}")}},
					{Title: "Error ratio (5 m)", Unit: "percentunit", Queries: []Query{q("slo:sli_error:ratio_rate5m", "{{sloth_service}} {{sloth_slo}}")}},
				}},
			},
		},
	}
}

// Build turns a spec into a Grafana dashboard.
func Build(s Spec) (dashboard.Dashboard, error) {
	ds := common.DataSourceRef{Type: cog.ToPtr("prometheus"), Uid: cog.ToPtr("${" + datasourceVar + "}")}
	b := dashboard.NewDashboardBuilder(s.Title).
		Uid(s.UID).
		Description(s.Description).
		Tags(s.Tags).
		Refresh("1m").
		Time("now-6h", "now").
		Timezone(common.TimeZoneUtc).
		Readonly().
		WithVariable(dashboard.NewDatasourceVariableBuilder(datasourceVar).Label("Data source").Type("prometheus"))
	id := uint32(0)
	for _, r := range s.Rows {
		id++
		b = b.WithRow(dashboard.NewRowBuilder(r.Title).Id(id))
		span := uint32(24 / max(1, min(4, len(r.Panels))))
		for _, p := range r.Panels {
			id++
			b = b.WithPanel(panel(p, ds, span, id))
		}
	}
	return b.Build()
}

func panel(p Panel, ds common.DataSourceRef, span, id uint32) cog.Builder[dashboard.Panel] {
	if p.Stat {
		sb := stat.NewPanelBuilder().Id(id).Title(p.Title).Description(p.Description).Datasource(ds).Unit(p.Unit).Span(span).Height(8)
		for _, query := range p.Queries {
			sb = sb.WithTarget(prometheus.NewDataqueryBuilder().Expr(query.Expr).LegendFormat(query.Legend).Instant())
		}
		return sb
	}
	tb := timeseries.NewPanelBuilder().Id(id).Title(p.Title).Description(p.Description).Datasource(ds).Unit(p.Unit).Span(span).Height(8).
		Legend(common.NewVizLegendOptionsBuilder().ShowLegend(true).DisplayMode(common.LegendDisplayModeList).Placement(common.LegendPlacementBottom)).
		Tooltip(common.NewVizTooltipOptionsBuilder().Mode(common.TooltipDisplayModeMulti).Sort(common.SortOrderDescending))
	for _, query := range p.Queries {
		tb = tb.WithTarget(prometheus.NewDataqueryBuilder().Expr(query.Expr).LegendFormat(query.Legend))
	}
	return tb
}
