# Concord developer entry points. CI calls these same targets, so local == CI.
# Go tools (buf, protoc-gen-go, protoc-gen-connect-go, protoc-gen-connect-openapi, sqlc,
# gofumpt, gocovmerge, go-test-coverage, lefthook) are pinned via `tool` directives in go.mod
# and invoked with `go tool <name>`. Tools that cannot share go.mod (their go directive or
# dependencies conflict) are pinned below and run with `go run <pkg>@<version>`.
# Every external tool is a variable, so callers can point at a local binary, for example
# `make lint GOLANGCI_LINT=$(go env GOPATH)/bin/golangci-lint`.

SHELL        := /usr/bin/env bash -euo pipefail
FUZZTIME     ?= 30s
TIMEOUT      ?= 120s
# make dev must see every service ready within this long after the stack
# starts (image builds and pulls come first and are excluded); see
# docs/DEVELOPMENT.md.
DEV_READY_TIMEOUT ?= 60s
ENV          ?= dev
VERSION      ?= $(shell git describe --tags --always --dirty)
COMPOSE      := docker compose -f deploy/compose/compose.yaml $(if $(KUMO),-f deploy/compose/compose.kumomta.yaml,)
KO_DOCKER_REPO ?= ko.local
export KO_DOCKER_REPO

GOLANGCI_LINT ?= golangci-lint
ACTIONLINT    ?= go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
MARKDOWNLINT  ?= npx --yes markdownlint-cli2@0.24.2
SQUAWK        ?= scripts/hooks/tool.sh squawk
KO            ?= ko
# The commands whose images carry a web export (scripts/stage-console-kodata.sh).
CONSOLE_CMDS  := ./cmd/console ./cmd/staff-console
GREMLINS      ?= go run github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0
# Sloth's dependencies conflict with promtool's, so it runs from its own module.
# promtool and the Grafana Foundation SDK are pinned in deploy/observability/tools/go.mod.
SLOTH         ?= go run github.com/slok/sloth/cmd/sloth@v0.16.0
export SLOTH

DOCS_SITE_DIR ?= dist/docs-site
SQL_QUERIES   := $(wildcard internal/core/store/postgres/queries/*.sql)
MIGRATIONS    := $(wildcard internal/core/store/postgres/migrations/*.sql)
MUTATION_PKGS := internal/core/policy internal/core/tenancy

.DEFAULT_GOAL := help

## help: list targets
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/## //' | column -t -s ':'

## setup: install git hooks
setup: hooks

## hooks: install the git hooks (pre-commit, commit-msg, pre-push)
hooks:
	scripts/install-hooks.sh

## preflight: run locally every CI check that matches the changed files (E2E=1 adds the local e2e)
preflight:
	./scripts/preflight.sh $(if $(E2E),--e2e)

## e2e-local: boot a throwaway stack and run test/e2e against it
e2e-local:
	./scripts/e2e-local.sh

## generate: protobuf/connect/openapi, sqlc (once queries exist), go:generate
generate:
	go tool buf generate
ifneq ($(SQL_QUERIES),)
	go tool sqlc generate
else
	@echo ">> sqlc: no queries in internal/core/store/postgres/queries yet, skipping"
endif
	go generate ./...
	$(MAKE) observability

## docs-site: build the developer documentation site into dist/docs-site (open dist/docs-site/index.html)
docs-site:
	mkdir -p dist
	go tool buf build -o dist/docs-proto-image.binpb
	test -n '$(DOCS_SITE_DIR)' && rm -rf -- '$(DOCS_SITE_DIR)'
	go run ./internal/devtools/docsite/cmd/docsite -proto-image dist/docs-proto-image.binpb -out '$(DOCS_SITE_DIR)'

## observability: Sloth SLO rules and Grafana dashboards from deploy/observability (committed, drift-checked)
observability:
	./scripts/check-observability.sh --generate

## observability-check: validate rules, runbooks, metric names, dashboards; promtool check + test
observability-check:
	./scripts/check-observability.sh

## lint: all linters (Go, proto, SQL, workflows, docs)
lint:
	$(GOLANGCI_LINT) run ./...
	go tool buf lint && go tool buf format --diff --exit-code
ifneq ($(MIGRATIONS),)
	$(SQUAWK) $(MIGRATIONS)
else
	@echo ">> squawk: no migrations yet, skipping"
endif
	$(ACTIONLINT)
	git ls-files -z '*.sh' | xargs -0 ./scripts/hooks/tool.sh shellcheck --severity=warning
	$(MARKDOWNLINT) "**/*.md"
	./scripts/check-observability.sh

## fmt: format code
fmt:
	$(GOLANGCI_LINT) fmt ./...
	go tool buf format -w

## test: unit tests (race, shuffled)
test:
	go test -short -race -shuffle=on -count=1 -covermode=atomic -coverpkg=./... -coverprofile=unit.cov ./...

## test-integration: testcontainers-based integration tests
test-integration:
	go test -tags=integration -race -count=1 -p 4 -covermode=atomic -coverpkg=./... -coverprofile=integration.cov ./...

## mcp-conformance: concord-mcp against the official Go SDK client (reference client), no Docker
mcp-conformance:
	go test -tags=conformance -race -count=1 ./cmd/mcp/...

## fuzz: run every Fuzz* target for FUZZTIME, or split FUZZ_BUDGET across them
fuzz:
	FUZZTIME=$(FUZZTIME) FUZZ_BUDGET=$(FUZZ_BUDGET) ./scripts/fuzz.sh

## cover: merge coverage profiles and enforce thresholds
cover:
	go tool gocovmerge $(wildcard *.cov) > coverage.out
	go tool go-test-coverage --config=.testcoverage.yml

## mutation: mutation testing on policy-critical packages, gated by .gremlins.yaml (MUTATION_FLAGS=--dry-run to only check it runs)
# gremlins takes a package directory and adds /... itself: never pass a pattern.
mutation:
	@for p in $(MUTATION_PKGS); do \
	  if [ -d "$$p" ]; then $(GREMLINS) unleash --config .gremlins.yaml $(MUTATION_FLAGS) ./$$p || exit 1; \
	  else echo ">> mutation: $$p does not exist" >&2; exit 1; fi; \
	done

## images-local: build the service images into the local Docker daemon (the console images need the web builds: console-images-local)
images-local:
	$(KO) build --bare=false --preserve-import-paths --platform=linux/$(shell go env GOARCH) $(filter-out $(CONSOLE_CMDS),$(wildcard ./cmd/*))

## console-kodata: build web/ and web-staff/ and stage their exports for the console images (cmd/*/kodata, not committed)
console-kodata:
	./scripts/stage-console-kodata.sh --build

## console-images-local: build the organization and staff console images into the local Docker daemon, from fresh web builds
console-images-local: console-kodata
	$(KO) build --bare=false --preserve-import-paths --platform=linux/$(shell go env GOARCH) $(CONSOLE_CMDS)

## dev: start the local stack with live services (KUMO=1 delivers through KumoMTA)
dev: images-local compose-up
	$(MAKE) --no-print-directory compose-wait TIMEOUT=$(DEV_READY_TIMEOUT)

## compose-certs: self-signed dev certificate for concord-smtp
compose-certs:
	./scripts/dev-tls.sh

compose-up: compose-certs
	$(COMPOSE) up -d --wait-timeout 180

compose-wait:
	$(if $(KUMO),CONCORD_WAIT_TARGETS="concord-core=http://127.0.0.1:9090 concord-api=http://127.0.0.1:9091 concord-mcp=http://127.0.0.1:9092 concord-smtp=http://127.0.0.1:9093 concord-worker=http://127.0.0.1:9094") ./scripts/wait-healthy.sh $(TIMEOUT)

compose-logs:
	$(COMPOSE) logs --no-color

compose-down:
	$(COMPOSE) down -v --remove-orphans

# The compose stack's published ports and its public development seed key
# (deploy/compose/compose.yaml); a variable set in the environment wins.
COMPOSE_TARGET := CONCORD_E2E_API_URL=$${CONCORD_E2E_API_URL:-http://127.0.0.1:8080} \
	CONCORD_E2E_CORE_URL=$${CONCORD_E2E_CORE_URL:-http://127.0.0.1:8082} \
	CONCORD_E2E_CORE_METRICS_URL=$${CONCORD_E2E_CORE_METRICS_URL:-http://127.0.0.1:9090/metrics} \
	CONCORD_E2E_MCP_URL=$${CONCORD_E2E_MCP_URL:-http://127.0.0.1:8081/mcp} \
	CONCORD_E2E_SMTP_ADDR=$${CONCORD_E2E_SMTP_ADDR:-127.0.0.1:5870} \
	CONCORD_E2E_MAILPIT_URL=$${CONCORD_E2E_MAILPIT_URL:-http://127.0.0.1:8025} \
	CONCORD_E2E_DOMAIN=$${CONCORD_E2E_DOMAIN:-example.test} \
	CONCORD_E2E_DATABASE_URL=$${CONCORD_E2E_DATABASE_URL:-postgres://postgres:postgres_dev_only@127.0.0.1:$${CONCORD_PG_PORT:-5432}/concord?sslmode=disable} \
	CONCORD_E2E_KEY=$${CONCORD_E2E_KEY:-concord_live_devseedkey22_devseedsecretdevseedsecretdevseedsecretdevseedsecaaa} # gitleaks:allow

## e2e: end-to-end suite against the compose stack (make compose-up compose-wait first)
e2e:
	$(COMPOSE_TARGET) go test -tags=e2e -count=1 -timeout=20m ./test/e2e/...

## load-smoke: short k6 run with SLO thresholds against the compose stack
load-smoke:
	$(COMPOSE_TARGET) k6 run test/load/smoke.js

## load: longer k6 run of the send path against the compose stack
load:
	$(COMPOSE_TARGET) k6 run test/load/full.js

## load-lib-test: node unit test of the k6 helpers that parse the core's /metrics (no k6, no stack)
load-lib-test:
	node --test test/load/metrics.test.js

## load-authenticate: k6 run of the core's Authenticate RPC (p99 < 2 ms) against the compose stack
load-authenticate:
	$(COMPOSE_TARGET) k6 run test/load/authenticate.js

## helm-check: lint, render and validate every chart and environment (kubeconform, kyverno)
helm-check:
	./scripts/helm-lint.sh

## env-wiring: every environment variable a binary reads is wired in its chart
env-wiring:
	./scripts/check-env-wiring.sh

## web-check: the console and webmail (web/): lint, types, unit tests, static export, entry size, end-to-end with axe (and Lighthouse when CHROME_PATH is set)
web-check:
	cd web && pnpm install --frozen-lockfile && pnpm lint && pnpm typecheck && pnpm test && pnpm build && pnpm size && pnpm exec playwright install chromium && pnpm e2e
	@if [ -n "$${CHROME_PATH:-}" ]; then cd web && pnpm lighthouse; else echo "web-check: CHROME_PATH not set, Lighthouse skipped (CI runs it)"; fi

## web-staff-check: the staff console (web-staff/): the same checks as web-check, with its own bundle budget
web-staff-check:
	cd web-staff && pnpm install --frozen-lockfile && pnpm lint && pnpm typecheck && pnpm test && pnpm build && pnpm size && pnpm exec playwright install chromium && pnpm e2e
	@if [ -n "$${CHROME_PATH:-}" ]; then cd web-staff && pnpm lighthouse; else echo "web-staff-check: CHROME_PATH not set, Lighthouse skipped (CI runs it)"; fi

## policy-test: Kyverno policy unit tests
policy-test:
	kyverno test deploy/policies

## verify-images: verify cosign signatures + provenance for VERSION
verify-images:
	./scripts/verify-images.sh $(VERSION)

## gitops-bump / gitops-pr: update image digests for ENV and open PR
gitops-bump:
	./scripts/gitops-bump.sh $(ENV) $(VERSION)
gitops-pr:
	./scripts/gitops-pr.sh $(ENV) $(VERSION) $(AUTOMERGE)

argocd-wait:
	./scripts/argocd-wait.sh $(ENV) $(TIMEOUT)

## smoke / deliverability-gate: post-deploy checks
smoke:
	go test -tags=e2e -count=1 -run 'TestSmoke' ./test/e2e/... -args -env=$(ENV)
deliverability-gate:
	go run ./cmd/concordctl deliverability seed-test --env $(ENV) --pools tx --timeout 5m

## launch-check: assert the automated items of the production readiness checklist (PLAN.md §8)
launch-check:
	./scripts/launch-check.sh $(ENV)

## infra-check: offline checks of deploy/infra (tofu fmt, validate, test; tflint; trivy)
infra-check:
	./scripts/check-infra.sh

## dns-check: dnscontrol check and the egress PTR/A/SPF cross-check
dns-check:
	./scripts/check-dns.sh

## dns-audit: authoritative audit of platform zones
dns-audit:
	go run ./cmd/concordctl deliverability audit-dns --zone concord.example

.PHONY: help setup hooks preflight e2e-local generate docs-site observability observability-check lint fmt test test-integration mcp-conformance fuzz cover mutation images-local console-kodata console-images-local dev \
	compose-certs compose-up compose-wait compose-logs compose-down e2e load-smoke load load-authenticate load-lib-test helm-check env-wiring web-check web-staff-check policy-test verify-images \
	gitops-bump gitops-pr argocd-wait smoke deliverability-gate launch-check infra-check dns-check dns-audit
