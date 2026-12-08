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
ENV          ?= dev
VERSION      ?= $(shell git describe --tags --always --dirty)
COMPOSE      := docker compose -f deploy/compose/compose.yaml $(if $(E2E),-f deploy/compose/compose.e2e.yaml,) $(if $(KUMO),-f deploy/compose/compose.kumomta.yaml,)
KO_DOCKER_REPO ?= ko.local
export KO_DOCKER_REPO

GOLANGCI_LINT ?= golangci-lint
ACTIONLINT    ?= go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
MARKDOWNLINT  ?= npx --yes markdownlint-cli2@0.24.2
SQUAWK        ?= scripts/hooks/tool.sh squawk
KO            ?= ko
GREMLINS      ?= go run github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0
# Sloth's dependencies conflict with promtool's, so it runs from its own module.
# promtool and the Grafana Foundation SDK are pinned in deploy/observability/tools/go.mod.
SLOTH         ?= go run github.com/slok/sloth/cmd/sloth@v0.16.0
export SLOTH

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
	git config --unset core.hooksPath || true
	go tool lefthook install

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
	  else echo ">> mutation: $$p does not exist yet, skipping"; fi; \
	done

## images-local: build all service images into the local Docker daemon
images-local:
	$(KO) build --bare=false --preserve-import-paths --platform=linux/$(shell go env GOARCH) ./cmd/*

## dev: start the local stack with live services (KUMO=1 delivers through KumoMTA)
dev: images-local compose-up compose-wait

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

## e2e: end-to-end suite against the compose stack (with binary coverage)
e2e:
	go test -tags=e2e -count=1 -timeout=20m ./test/e2e/...

## load: k6 load test against local stack
load:
	k6 run test/load/full.js

## helm-check: lint, render and schema-validate charts
helm-check:
	./scripts/helm-lint.sh
	for c in deploy/charts/*/; do helm template $$c | kubeconform -strict -summary -ignore-missing-schemas; \
	  for v in $$c/ci/*.yaml; do [ -e "$$v" ] || continue; helm template $$c -f "$$v" | kubeconform -strict -summary -ignore-missing-schemas; done; done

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

.PHONY: help setup hooks preflight e2e-local generate observability observability-check lint fmt test test-integration fuzz cover mutation images-local dev \
	compose-certs compose-up compose-wait compose-logs compose-down e2e load helm-check policy-test verify-images \
	gitops-bump gitops-pr argocd-wait smoke deliverability-gate launch-check infra-check dns-check dns-audit
