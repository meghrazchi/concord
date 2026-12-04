# Concord developer entry points. CI calls these same targets, so local == CI.
# Go tools (sqlc, buf, goose, mockgen, gofumpt, gocovmerge, gremlins, lefthook) are pinned
# via `tool` directives in go.mod and invoked with `go tool <name>`.

SHELL        := /usr/bin/env bash -euo pipefail
FUZZTIME     ?= 30s
TIMEOUT      ?= 120s
ENV          ?= dev
VERSION      ?= $(shell git describe --tags --always --dirty)
COMPOSE      := docker compose -f deploy/compose/compose.yaml $(if $(E2E),-f deploy/compose/compose.e2e.yaml,)
KO_DOCKER_REPO ?= ko.local
export KO_DOCKER_REPO

.DEFAULT_GOAL := help

## help: list targets
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/## //' | column -t -s ':'

## setup: install git hooks
setup:
	go tool lefthook install

## generate: protobuf/connect/openapi, sqlc, mocks
generate:
	go tool buf generate
	go tool sqlc generate
	go generate ./...

## lint: all linters (Go, proto, SQL, workflows, docs)
lint:
	golangci-lint run ./...
	go tool buf lint && go tool buf format --diff --exit-code
	squawk internal/core/store/migrations/*.sql
	actionlint
	markdownlint-cli2 "**/*.md"

## fmt: format code
fmt:
	golangci-lint fmt ./...
	go tool buf format -w

## test: unit tests (race, shuffled)
test:
	go test -short -race -shuffle=on -count=1 -covermode=atomic -coverpkg=./... -coverprofile=unit.cov ./...

## test-integration: testcontainers-based integration tests
test-integration:
	go test -tags=integration -race -count=1 -p 4 -covermode=atomic -coverpkg=./... -coverprofile=integration.cov ./...

## fuzz: run every Fuzz* target for FUZZTIME
fuzz:
	@for pkg in $$(go list ./...); do \
	  for f in $$(go test -list '^Fuzz' $$pkg 2>/dev/null | grep '^Fuzz' || true); do \
	    echo ">> $$pkg $$f"; \
	    go test -run='^$$' -fuzz="^$$f$$" -fuzztime=$(FUZZTIME) $$pkg; \
	  done; \
	done

## cover: merge coverage profiles and enforce thresholds
cover:
	go tool gocovmerge $(wildcard *.cov) > coverage.out
	go tool go-test-coverage --config=.testcoverage.yml

## mutation: mutation testing on policy-critical packages
mutation:
	go tool gremlins unleash --threshold-efficacy 80 ./internal/core/policy/...
	go tool gremlins unleash --threshold-efficacy 80 ./internal/core/tenancy/...

## images-local: build all service images into the local Docker daemon
images-local:
	ko build --bare=false --platform=linux/$(shell go env GOARCH) ./cmd/...

## dev: start the local stack with live services
dev: images-local compose-up compose-wait

compose-up:
	$(COMPOSE) up -d --wait-timeout 180

compose-wait:
	./scripts/wait-healthy.sh $(TIMEOUT)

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
	for c in deploy/charts/*/; do helm lint --strict $$c; done
	for c in deploy/charts/*/; do helm template $$c | kubeconform -strict -summary -ignore-missing-schemas; done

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

## dns-audit: authoritative audit of platform zones
dns-audit:
	go run ./cmd/concordctl deliverability audit-dns --zone concord.example

.PHONY: help setup generate lint fmt test test-integration fuzz cover mutation images-local dev \
	compose-up compose-wait compose-logs compose-down e2e load helm-check policy-test verify-images \
	gitops-bump gitops-pr argocd-wait smoke deliverability-gate launch-check dns-audit
