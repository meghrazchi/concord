# Changelog

All notable changes to Concord are recorded here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html). The release process is described in [docs/GIT_FLOW.md](./docs/GIT_FLOW.md).

## [Unreleased]

### Added

- Mail Core contracts in `proto/concord/core/v1` (credentials, domains, suppressions, messages, audit) with generated ConnectRPC code.
- Ports for every replaceable part (stores, transactions, outbox, idempotency, dispatcher, key manager, DNS resolver, rate limiter, scanner) with shared contract test suites and in-memory drivers.
- Platform packages: configuration, structured logging with redaction, OpenTelemetry, health endpoints, graceful HTTP server lifecycle, and API key parsing.
- Service entry points in `cmd/` and the `concordctl` CLI skeleton.
- CI workflows, the git flow release check, and the tag-on-merge release pipeline.
- `BlobStore` port for raw message content, with a memory driver, contract suite and `CONCORD_BLOB_DRIVER`.
- Principal context helpers and the `Authenticator` interface for Mail Core RPC handlers.
- DKIM key storage on `DomainStore` (sealed private keys bound to their domain) and `rpc.ToConnect`, which maps every use-case error to a stable reason code.
