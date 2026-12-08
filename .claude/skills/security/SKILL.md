---
name: security
description: Security review checklist for Concord (multi-tenant email platform). Use when writing or reviewing code that handles authentication, authorization, tenant data, secrets, cryptography, SMTP/MIME/DNS parsing, MCP tools, webhooks, file uploads, CI workflows, Kubernetes manifests, or when the user asks for a security review or threat model.
---

# Concord security skill

Threat model in one sentence: **an attacker wants to send spam or phishing from our warmed IPs, read another tenant's mail, or steal DKIM keys.** Review every change against that. Report each finding with severity (critical/high/medium/low), file:line, exploit scenario, and fix.

## 1. Tenancy & authorization

- Tenant tables are accessed only inside `WithTenantTx(ctx, orgID, …)`. `org_id` comes from the authenticated `Principal`, **never** from request bodies or URLs.
- Every core RPC checks (a) caller SPIFFE identity is allowed for the RPC and (b) principal scopes. Default deny.
- New tables with `org_id` are added to the RLS loop (`ENABLE` + `FORCE` + policy), with an integration test proving cross-tenant denial.
- Search: Meilisearch queries use tenant tokens. Object storage keys are prefixed by `org_id` and never built from user input without validation.

## 2. Mail-specific attack surface

- **Header/CRLF injection:** reject `\r`, `\n`, `\0` in any header-bound field. Strip caller `DKIM-Signature`, `Received`, `Return-Path`, `Authentication-Results`.
- **SMTP smuggling:** reject bare `<LF>`/`<CR>`, and only accept `<CRLF>.<CRLF>` as end of data. Keep a fuzz target for every parser change.
- **Spoofing:** envelope `MAIL FROM` and header `From:`/`Sender:` must belong to an active domain owned by the principal's org. Respect `allowed_from` on keys.
- **Open relay:** `concord-smtp` must never relay without AUTH (ports 465/587) or mTLS identity (2525). Add a test for unauthenticated `RCPT` to an external domain.
- **MIME bombs:** bound nesting depth, part count, decoded size, and archive ratios. ClamAV fails **closed**.
- **Backscatter:** reject at SMTP time; never accept-then-bounce.

## 3. Credentials & crypto

- Keys are generated with `crypto/rand`, ≥ 32 bytes of entropy, and carry a typed prefix (`concord_live_`, `concord_test_`, `concord_smtp_`, `concord_mcp_`) so GitHub secret scanning can match them. Store only Argon2id hashes and use a constant-time compare.
- DKIM keys, provider tokens, and webhook secrets are envelope-encrypted (AES-256-GCM, per-record DEK, KEK in KMS/OpenBao) with `org_id || resource_id` as AAD.
- TLS ≥ 1.2 everywhere, with TLS 1.3 preferred. AUTH is refused before STARTTLS.
- Never log secrets, tokens, `Authorization` headers, message bodies, subjects, or full recipient addresses. The slog redaction handler must cover any new field.

## 4. MCP / tool calling

- Every tool declares scope + risk class. Send tools enforce the per-token budget and explicit-recipient rule.
- Email content returned to models is wrapped as `untrusted_content`, plain text, and length-capped.
- No tool performs bulk or marketing sends. Drafting only.
- Every invocation is audited.

## 5. Web & API

- Validate input in the Mail Core use cases (every channel reaches them) and at the adapter edge, plus `http.MaxBytesReader` and strict JSON decoding (`DisallowUnknownFields` on public JSON).
- SSRF: customer webhook URLs and inbound-route URLs must resolve to public IPs only (block RFC 1918, link-local, metadata IPs). Re-check after DNS resolution and on redirects.
- Webhooks are signed with HMAC-SHA256 plus a timestamp, with a 5-minute replay window.
- Webmail renders HTML in a sandboxed iframe with a strict CSP. Remote images are proxied.

## 6. Supply chain & CI

- New dependencies: check license (no AGPL in Go code), maintenance, and `scripts/check-vulns.sh` (govulncheck on every Go module). Prefer the stdlib. A new manifest (a nested `go.mod`, a `package.json`, an OpenTofu root) is added to `.github/dependabot.yml`.
- Workflows use `permissions: {}` with per-job grants, SHA-pinned actions, no `pull_request_target` with PR checkout, and no `${{ }}` interpolation of untrusted input inside `run:` (pass it via `env:`). Run `zizmor`.
- Images use ko + a distroless base, run as non-root with a read-only root FS, and are signed with cosign. Manifests reference digests.

## 7. Kubernetes

- Pods drop all capabilities, set `runAsNonRoot`, `readOnlyRootFilesystem`, and the `seccompProfile: RuntimeDefault`.
- Each new service gets a CiliumNetworkPolicy plus an Istio AuthorizationPolicy (default deny).
- Secrets are mounted as files from ESO and never baked into images or set as plain env in Git.

## 8. Before you finish

Run `golangci-lint run` (gosec enabled), `scripts/check-vulns.sh`, and the cross-tenant integration suite. Add a regression test for every security fix.
