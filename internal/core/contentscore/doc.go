// Package contentscore groups the ports.ContentScorer drivers: memory
// (development and tests) and rspamd (Rspamd's /checkv2 HTTP API). The
// driver is selected by CONCORD_CONTENT_SCORER_DRIVER; unset runs the core
// with the built-in content lint only (ADR-023 policy v2).
package contentscore
