# Development Guide — Local Setup & Daily Workflow

> Related: [CLAUDE.md](../CLAUDE.md) · [TESTING.md](./TESTING.md) · [CI_CD.md](./CI_CD.md) · [`go-service` skill](../.claude/skills/go-service/SKILL.md) · [CONTRIBUTING.md](../CONTRIBUTING.md)
>
> **Status:** Phases 0 to 2 and 5 are mostly built, 3 and 4 partly; see the status note of each phase in [PLAN.md §6](../PLAN.md#6-implementation-roadmap). The local stack runs the real services: `make dev` starts PostgreSQL, Valkey, NATS, SeaweedFS, Meilisearch, Mailpit, the Mail Core, the worker, the REST API, MCP and SMTP submission; `KUMO=1` adds KumoMTA, and `compose.inbox.yaml` adds Stalwart, ClamAV and `concord-inbox`.

## 1. Prerequisites

| Tool | Version | Notes |
| :--- | :--- | :--- |
| Go | 1.27.4+ | `go.mod` says `go 1.27.4` (the minimum language version) and `toolchain go1.27.5` (the patched release CI, release builds and `govulncheck` use; bump it with each Go security release, in every `go.mod`; `scripts/check-go-toolchain.sh` fails if one lacks it). With `GOTOOLCHAIN=auto` an older local Go downloads that toolchain. Most Go tools are pinned as `tool` directives in `go.mod` and need no separate install |
| golangci-lint | v2.16.0 | Install the release binary (the project recommends against building it as a module tool). CI pins the same version |
| ko | v0.19+ | Only for `make images-local` |
| Docker | Recent, with Compose v2 | 8 GB of memory for the full stack |
| Node.js + pnpm | Current LTS | Only for `web/` |
| make, git | Any recent | |

Run `make setup` once. It builds the pinned lefthook to `.git/concord-tools/lefthook` and installs `scripts/hooks/git-hook.sh` as the pre-commit, commit-msg and pre-push hooks. The pre-push hook refuses a working tree with uncommitted or untracked changes, because preflight would check them instead of the pushed commits. The hooks fail closed: when lefthook cannot run, or `LEFTHOOK=0` is set, they refuse the commit or push. Run `make hooks` again to repair them; preflight fails until the installed hooks are current. Go tools are downloaded on first use of `go tool <name>`.

## 2. First run

What works today:

```bash
git clone <repo> && cd concord
make setup
make generate lint test
go run ./cmd/core        # Mail Core with the in-memory store: public :8080, admin :9090
curl -s localhost:9090/readyz   # {"status":"ok","checks":{"store":"ok"}}
```

The compose stack (see [Local stack](#local-stack)) starts the core, API, MCP, SMTP, PostgreSQL, Valkey, and Mailpit:

```bash
make dev          # build ko images, start the compose stack, wait for /readyz
```

Not in the local stack yet: Unbound, PowerDNS, Grafana and a demo organization with printed credentials.

| URL | What |
| :--- | :--- |
| `http://localhost:8080` | `concord-api` |
| `http://localhost:8081/mcp` | `concord-mcp` |
| `localhost:4650` / `localhost:5870` | `concord-smtp` (465 / 587 equivalents, self-signed certificate) |
| `http://localhost:5173` | Console and webmail (Next.js dev server, started with `pnpm dev` in `web/` on port 5173 so it does not take Grafana's port 3000; see [Running the console](#running-the-console)) |
| `http://localhost:8025` | Mailpit: every outbound message lands here. Nothing leaves your machine |
| `http://localhost:3000` | Grafana with local traces, logs, and metrics (not in the local stack yet) |

Send a first message (planned; `concordctl send` is not implemented yet):

```bash
go run ./cmd/concordctl send --api http://localhost:8080 --key "$DEMO_KEY" \
  --from hello@acme.test --to ana@example.test --subject "Hello" --text "It works"
```

For work on Helm charts, policies, or rollouts, use `tilt up`, which runs the same services in a local kind cluster.

### Running the console

The organization console and webmail are a Next.js static export in [`web/`](../web) ([ADR-007 addenda](./adr/ADR-007-web-ui-react19-vite-pwa-and-mjml.md#addendum-2026-12-16-the-consoles-use-nextjs-as-a-static-export)). Node 24 and pnpm 10 are needed.

```bash
cd web
pnpm install
pnpm dev          # http://localhost:5173 (scripts/dev-server.mjs)
```

The dev server (`web/scripts/dev-server.mjs`) proxies `/console/v1`, `/v1`, `/jmap` and the OAuth paths to `CONCORD_API_URL` (default `http://localhost:8080`), so the browser sees one origin, as it does behind the edge: the session cookie is `__Host-` bound and the API sends no CORS headers. It forwards the browser's `Host` unchanged, because the API accepts the session on `/v1` only on the console host; Next.js rewrites replace `Host`, so they cannot do this. For sign-in and passkeys to work, the API must accept that origin and the core must use it as the relying party. `make dev` sets both; when you run the services yourself, start `concord-api` with `CONCORD_CONSOLE_ORIGIN=http://localhost:5173` and `concord-core` with `CONCORD_CONSOLE_URL=http://localhost:5173` (the core's default). The console origin is also the OAuth issuer of the local MCP server, so the OAuth flow needs `pnpm dev` running. Chrome and Firefox accept the `Secure` session cookie on `localhost` over HTTP. Passkeys need a host name, so use `localhost`, not `127.0.0.1`.

The pages outside the session-protected console are `/login`, `/signup`, `/verify-email`, `/forgot-password`, `/reset-password` and `/accept-invitation`. The core's e-mails link to the last three, the first and the second flow's confirmation, with the token in the URL fragment (`#token=...`), which a browser never sends to a server. The pages read it once from `window.location.hash`, keep it in memory only and remove it from the address bar. A person who opens an invitation link without a session is sent to `/login` or `/signup` with the token in the fragment as `#invitation=...`, kept in memory until sign-in and then handed back to `/accept-invitation`; nothing goes into web storage (ESLint forbids it). A person who signs up from an invitation confirms the address first and opens the invitation e-mail again. A test (`web/tests/identity-links.test.ts`) reads the links in `internal/core/identity` and fails when one of them has no page. Locally, take the links from Mailpit (`http://localhost:8025`).

Checks, all run by `make web-check` and CI's `web` job: `pnpm lint` (ESLint with typescript-eslint strict and jsx-a11y, Prettier), `pnpm typecheck`, `pnpm test` (Vitest and Testing Library), `pnpm build` (static export plus the CSP and Subresource Integrity step), `pnpm size` (entry JavaScript against the ADR-007 budget) and `pnpm e2e` (Playwright against a fake origin in `web/e2e/mock-server.mjs` that serves `out/` with the generated headers and checks every page with axe for WCAG 2.2 AA). `pnpm lighthouse` runs Lighthouse against the same fake origin and needs Chrome (`CHROME_PATH`). The first `pnpm e2e` needs `pnpm exec playwright install chromium`.

`pnpm build` writes `out/` (what the edge serves) and `csp/` (not served, not committed): `content-security-policy.txt` is the header value for the pages, `viewer-content-security-policy.txt` the one for the message viewer, `headers.json` the same headers as data, and `nginx-headers.conf` a server snippet. The inline-script hashes belong to one build, so serve `out/` and its header together. The static server must also send `Content-Type: text/x-component` for the `.txt` files of the export (Next.js reads them as route payloads; any other type makes it reload the page). In the cluster, `internal/consoleserver` (the binaries `cmd/console` for `web/` and `cmd/staff-console` for `web-staff/`) is that server: it sends these headers from `csp/headers.json`, and the images carry the export, see [Console images](#console-images).

The console calls `/v1/*` with its session cookie. `concord-api` accepts that session on `/v1` only on the console host (`CONCORD_CONSOLE_ORIGIN`), with the CSRF token and the organization in `X-Concord-Org` ([API.md](./API.md#the-console-session)), so run the console and the API behind one host in development.

### Running the staff console

The staff console is a second Next.js static export in [`web-staff/`](../web-staff), a separate app so that its code never ships in the customer console and it is never served from the customer origin ([ADR-007 addenda](./adr/ADR-007-web-ui-react19-vite-pwa-and-mjml.md#addendum-2026-12-16-the-consoles-use-nextjs-as-a-static-export)). It talks only to `concord-api --role=admin` under `/admin/v1` ([API.md §6i](./API.md#6i-staff-console-api)). It has no dev server: the Zero Trust proxy is what gives the backend its identity, so locally `pnpm local` plays that proxy. Start the core and `concord-api --role=admin` as described under [Configuration](#3-configuration) (a roster file with your subject, `CONCORD_ADMIN_ORIGIN=http://localhost:5174`), then:

```bash
cd web-staff
pnpm install && pnpm build
CONCORD_ADMIN_API_URL=http://localhost:8080 \
CONCORD_ADMIN_DEV_SUBJECT=ada@corp.test \
CONCORD_ADMIN_INGRESS_TOKEN=<the value the API has> \
pnpm local        # http://localhost:5174
```

`pnpm local` serves `out/` with the generated CSP and forwards `/admin/v1` to the API with the subject and ingress headers (override their names with `CONCORD_ADMIN_SUBJECT_HEADER` and `CONCORD_ADMIN_INGRESS_HEADER`). It listens on loopback only and has no authentication of its own. Open the page and use "Start a staff session". The checks are the customer console's: `make web-staff-check` and CI's `web-staff` job (`pnpm lint`, `typecheck`, `test`, `build`, `size`, `e2e` against `web-staff/e2e/mock-server.mjs`, `lighthouse`), with its own size budget in `web-staff/size-baseline.json`. The unit tests read `internal/staffapi/routes.go` and `internal/staff/role.go`, so a menu or permission changed in the backend fails them until the console follows. Menus the core cannot serve show "not available yet".

### Console images

The two exports are served in the cluster by one Go file server, `internal/consoleserver`, behind two binaries: `cmd/console` (`web/`, the organization console and webmail) and `cmd/staff-console` (`web-staff/`). ko packs each export into its image's `kodata/` directory ([ADR-007 addendum](./adr/ADR-007-web-ui-react19-vite-pwa-and-mjml.md#addendum-2026-12-22-serving-the-static-exports-in-the-cluster)), so the web build must run before ko:

```bash
make console-images-local      # pnpm build in web/ and web-staff/, stage, then ko build of the two images
scripts/stage-console-kodata.sh [--build]   # only the staging: out/ -> cmd/<name>/kodata/site, csp/headers.json -> kodata/headers.json
```

`cmd/console/kodata/` and `cmd/staff-console/kodata/` are build output and not committed. The server reads them from `KO_DATA_PATH` (set in the image), or from `CONCORD_CONSOLE_SITE_DIR` and `CONCORD_CONSOLE_HEADERS_FILE`, so it also runs on a workstation: `CONCORD_CONSOLE_SITE_DIR=web/out CONCORD_CONSOLE_HEADERS_FILE=web/csp/headers.json go run ./cmd/console`. It exits at start, with the reason, when the export has no `index.html` or `404.html`, `headers.json` has no `console` policy, or the message viewer files and their header sets do not match, so an image built without the web step never serves. `scripts/stage-console-kodata.sh --check` is the same check for CI and the release build, before ko runs. The staff console server does not proxy `/admin/v1`; in the cluster the Zero Trust connector routes it, and locally `pnpm local` does.

### Local stack

The compose stack in `deploy/compose/compose.yaml` runs PostgreSQL 18, Valkey 8, Mailpit, NATS with JetStream, Meilisearch, `concord-core` (Postgres store and blobs, Valkey rate limits, local dev keyring, nats dispatch), `concord-worker` (delivers queued messages through the core to Mailpit), `concord-scheduler` (runs scheduled sends), `concord-api`, `concord-mcp` and `concord-smtp`. It is for development only: every secret is a public dev value, all ports bind to `127.0.0.1`, and outbound mail goes to Mailpit, never to the internet.

```bash
make dev        # make images-local + self-signed cert + docker compose up + wait for /readyz
make compose-logs
make compose-down   # stop and delete volumes
```

`make dev` builds the ko images (`ko.local/github.com/meghrazchi/concord/cmd/<service>:latest`, because `make images-local` passes `--preserve-import-paths` to ko; override the prefix with `CONCORD_IMAGE_PREFIX`), starts the stack, and `scripts/wait-healthy.sh` polls each service's admin `/readyz` from the host, because the images have no shell for container healthchecks. The one-shot `migrate` service runs `concord-core migrate up` as the `concord_migrator` role before the core starts, which then serves as `concord_app` (no `BYPASSRLS`).

`make dev` gives the stack 60 s to become ready after it starts (`DEV_READY_TIMEOUT`, default `60s`; override for a slow machine: `make dev DEV_READY_TIMEOUT=120s`). The image builds and image pulls happen before that wait and are not counted. CI starts the stack on cold runners and keeps its own `TIMEOUT=180s` for `make compose-wait`.

| URL / address | What |
| :--- | :--- |
| `http://localhost:8080` | `concord-api` (admin `:9091`) |
| `http://localhost:8081/mcp` | `concord-mcp` (admin `:9092`) |
| `localhost:5870` (STARTTLS), `localhost:4650` (implicit TLS) | `concord-smtp`, stand-ins for 587 and 465 (admin `:9093`) |
| `http://localhost:8082` | `concord-core` ConnectRPC (admin `:9090`) |
| `http://localhost:8025` | Mailpit UI; SMTP on `localhost:1025` |
| `localhost:4222` | NATS (monitoring on `http://localhost:8222`) |
| `http://localhost:8084/kumomta/events` | `concord-worker` KumoMTA log hook (bearer secret `CONCORD_KUMO_HOOK_SECRET`; `make e2e` posts a hard bounce here; admin `:9094`) |
| `localhost:5432` | PostgreSQL (`postgres` / `postgres_dev_only`; roles `concord_migrator`, `concord_app`) |
| `localhost:6379` | Valkey (password `valkey_dev_only`; rate-limit windows under `rl:`) |

**Dev seed.** The core seeds one credential with every scope and a domain that is already active (`CONCORD_DEV_SEED_KEY`, `CONCORD_DEV_SEED_DOMAIN`). Both are dev only. The core is expected to refuse them when `CONCORD_ENV` is not `dev` (this guard belongs to the core module; verify it before relying on it):

```bash
export CONCORD_KEY=concord_live_devseedkey22_devseedsecretdevseedsecretdevseedsecretdevseedsecaaa   # gitleaks:allow
# domain: example.test   (send from any address at that domain)
```

**Send with the REST API:**

```bash
curl -sS http://localhost:8080/v1/send/transactional \
  -H "Authorization: Bearer $CONCORD_KEY" \
  -H "Idempotency-Key: $(uuidgen)" \
  -H "Content-Type: application/json" \
  -d '{"from":"hello@example.test","to":["ana@recipient.test"],"subject":"Hello","text":"It works"}'
# 202 {"message_id":"msg_...","status":"queued","accepted":["ana@recipient.test"],"rejected":[]}
```

**Send over SMTP submission** (the username is `concord_smtp_<keyid12>` and the password is the 52-character secret of an `smtp` key; create one with `POST /v1/credentials`, kind `smtp`). The seed key is a `live` key, so create the SMTP key first:

```bash
SMTP_KEY=$(curl -sS http://localhost:8080/v1/credentials -H "Authorization: Bearer $CONCORD_KEY" \
  -H "Content-Type: application/json" \
  -d '{"name":"local smtp","kind":"smtp","scopes":["send:tx"]}' | jq -r .secret)
swaks --server localhost:5870 --tls \
  --auth-user "$(cut -d_ -f1-3 <<<"$SMTP_KEY")" --auth-password "$(cut -d_ -f4 <<<"$SMTP_KEY")" \
  --from hello@example.test --to ana@recipient.test --header "Subject: Hello" --body "It works" \
  --tls-verify-off   # self-signed dev certificate
```

**Look at the result.** Open `http://localhost:8025`: the relayed message is there with its headers and DKIM signature. `curl -H "Authorization: Bearer $CONCORD_KEY" http://localhost:8080/v1/messages/<message_id>/events` shows the delivery events.

**Connect an MCP client** to the Streamable HTTP endpoint with the same key as a bearer token:

```bash
claude mcp add --transport http concord http://localhost:8081/mcp \
  --header "Authorization: Bearer $CONCORD_KEY"
```

Other clients take `{"url": "http://localhost:8081/mcp", "headers": {"Authorization": "Bearer <key>"}}`. For a stdio client use `CONCORD_MCP_URL=http://localhost:8081/mcp CONCORD_MCP_KEY=$CONCORD_KEY go run ./cmd/concordctl mcp`. The tools you see depend on the key's scopes.

Troubleshooting: `make compose-logs`; `docker compose -f deploy/compose/compose.yaml ps`; a port already in use means another local service holds `5432`, `8025`, `1025` or `8080-8084` (set `CONCORD_PG_PORT` for Postgres). The Helm charts (`deploy/charts`) and Kyverno policies (`deploy/policies`) are checked with `make helm-check` and `make policy-test`; those need `helm`, `kubeconform` and the `kyverno` CLI (v1.16 or newer, `ValidatingPolicy`).

## 3. Configuration

Every service reads its configuration from environment variables with the `CONCORD_` prefix (`internal/platform/config`). Values are validated at startup; a bad value exits with status 2 and an error that names the variable. Nothing is read from files.

| Variable | Default | Meaning |
| :--- | :--- | :--- |
| `CONCORD_ENV` | `dev` | `dev`, `staging`, or `prod` |
| `CONCORD_SERVICE_NAME` | Set by each binary (`concord-core`, `concord-api`, …) | Service name in logs, traces, and metrics |
| `CONCORD_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error` |
| `CONCORD_HTTP_ADDR` | `:8080` | Public listener (HTTP/1.1 and h2c) |
| `CONCORD_ADMIN_ADDR` | `:9090` | Admin listener: `/livez`, `/readyz`, `/metrics`. Must differ from `CONCORD_HTTP_ADDR` |
| `CONCORD_OTLP_ENDPOINT` | empty | OTLP collector. Empty disables trace export; Prometheus metrics on `/metrics` are always on |
| `CONCORD_OTLP_PROTOCOL` | `grpc` | `grpc` (endpoint is `host:port`) or `http/protobuf` (endpoint is an `http(s)://` URL) |
| `CONCORD_OTLP_INSECURE` | `false` | Plaintext OTLP. Rejected when `CONCORD_ENV=prod` |
| `CONCORD_SHUTDOWN_DRAIN_DELAY` | `5s` | After SIGTERM, `/readyz` returns 503 for this long before listeners close (0 to 1m) |
| `CONCORD_SHUTDOWN_TIMEOUT` | `30s` | Budget for draining in-flight requests and flushing telemetry (up to 5m) |

`concord-core` adds its driver selection ([architecture skill](../.claude/skills/architecture/SKILL.md)):

| Variable | Default | Values today |
| :--- | :--- | :--- |
| `CONCORD_STORE_DRIVER` | `memory` | `memory` (not allowed with `CONCORD_ENV=prod`); `postgres` (PostgreSQL 18 with row-level security; needs `CONCORD_DATABASE_URL` and a schema applied by `concord-core migrate`) |
| `CONCORD_RATELIMIT_DRIVER` | `memory` | `memory` (per-instance counters; not allowed with `CONCORD_ENV=prod`); `valkey` (counters shared by every replica, one Lua round trip per check; needs `CONCORD_VALKEY_URL`) |
| `CONCORD_VALKEY_URL` | empty | Server of the `valkey` rate limiter: `valkeys://[user]:password@host:port[/db]` (TLS) or `valkey://` (plaintext). Required with `CONCORD_RATELIMIT_DRIVER=valkey`; never logged. Only the `db` and `skip_verify` query parameters are accepted: one server, no Sentinel or Cluster (ADR-031). With `CONCORD_ENV=prod` it must use TLS and carry a password, and `skip_verify` is refused |
| `CONCORD_VALKEY_POOL_SIZE` | `4` | Pipelined connections per replica (1 to 256, rounded up to a power of two) |
| `CONCORD_VALKEY_TIMEOUT` | `100ms` | Bound on one rate-limit check. A slow or unreachable server fails the check closed (the send is refused as retryable); after 5 consecutive failures the limiter refuses at once for 1 s, then probes |
| `CONCORD_VALKEY_DIAL_TIMEOUT` | `2s` | Bound on connecting. The client connects on first use, so an unreachable server refuses sends and shows as `"ratelimit":"degraded"` on `/readyz` (advisory; readiness stays ok), not a failed startup |
| `CONCORD_INVALIDATION_DRIVER` | `memory` | How a credential or OAuth token revocation reaches the other core replicas' authentication caches. `memory`: this process only (one replica; not allowed with `CONCORD_ENV=prod`). `nats`: publishes opaque IDs on the core NATS subjects `core.credential.invalidate` (API keys) and `core.oauth.invalidate` (OAuth access tokens) and every replica evicts them (needs `CONCORD_NATS_URL`; shares the connection of `nats` dispatch). A replica that is not subscribed serves a cached key for 5 s at most and drops its cache when the subscription returns; a lost message is bounded by the 30 s cache TTL ([runbook](./runbooks/credential-invalidation.md)) |
| `CONCORD_DISPATCH_DRIVER` | empty | Empty: messages stay queued in the outbox. `inline`: an in-process outbox relay DKIM-signs each message and hands it to the transport chosen by `CONCORD_TRANSPORT_DRIVER` (needs `CONCORD_KEYS_DRIVER`). `nats`: the outbox relay publishes each message to JetStream (`CONCORD_TX` or `CONCORD_MKT`, `Nats-Msg-Id` = message ID) and `concord-worker` asks the core to deliver it through `DeliveryService`; the core still DKIM-signs and hands it to the same transport (needs `CONCORD_KEYS_DRIVER`, `CONCORD_NATS_URL` and `CONCORD_WORKER_TOKEN`) |
| `CONCORD_TRANSPORT_DRIVER` | `smtp` | Next hop of the core's delivery path (`inline` or `nats` dispatch). `smtp`: relay over SMTP to `CONCORD_RELAY_ADDR` (Mailpit locally). `kumomta`: inject each recipient through KumoMTA's HTTP API at `CONCORD_KUMOMTA_URL` with a signed VERP return path (needs `CONCORD_VERP_SECRETS`; in production also https, credentials and `CONCORD_WORKER_TOKEN` for result ingestion) |
| `CONCORD_KEYS_DRIVER` | empty | `memory` (ephemeral key encryption key, ciphertexts are unreadable after a restart; not allowed with `CONCORD_ENV=prod`); `local` (AES-256-GCM key encryption keys from `CONCORD_KEYS_LOCAL_KEKS`; development, compose and CI only: not allowed with `CONCORD_ENV=prod`); `transit` (the key encryption key stays in OpenBao Transit; required in prod, [OPERATIONS.md](./OPERATIONS.md#key-encryption-keys-openbao-transit)) |
| `CONCORD_BLOB_DRIVER` | `memory` | `memory` (raw message content kept in process memory; not allowed with `CONCORD_ENV=prod`); `postgres` (table `message_blobs` under tenant row-level security; needs `CONCORD_DATABASE_URL`); `s3` (S3-compatible object storage: SeaweedFS, AWS S3, R2, MinIO; content is encrypted client-side, so it needs `CONCORD_KEYS_DRIVER`, and `CONCORD_S3_BUCKET`) |
| `CONCORD_S3_ENDPOINT` | empty | S3 API base URL of the `s3` blob driver, `http(s)://host[:port]` without credentials or path (the local stack uses `http://seaweedfs:8333`). Empty means AWS S3 in `CONCORD_S3_REGION`. Must be https when `CONCORD_ENV=prod` |
| `CONCORD_S3_REGION` | `us-east-1` | Signing region (R2 uses `auto`; SeaweedFS and MinIO accept any) |
| `CONCORD_S3_BUCKET` | empty | Bucket of the message content. Required with `CONCORD_BLOB_DRIVER=s3`; it must exist (the core never creates buckets; [OPERATIONS.md](./OPERATIONS.md#object-storage-message-content)) |
| `CONCORD_S3_PATH_STYLE` | `false` | Path-style addressing (`endpoint/bucket/key`); SeaweedFS and MinIO need `true` |
| `CONCORD_S3_SSE`, `CONCORD_S3_SSE_KMS_KEY_ID` | empty | Server-side encryption requested on every PUT, on top of the client-side envelope: empty, `AES256` or `aws:kms` (with an optional KMS key ID) |
| `CONCORD_S3_TIMEOUT` | `30s` | Bound on one blob call including its retries; for a read, until the reader is closed |
| `CONCORD_S3_MAX_ATTEMPTS` | `3` | Attempts per request (1 to 10). Connection errors, timeouts, 5xx and throttling are retried with exponential backoff and jitter (at most 2 s apart); when they persist the call fails as unavailable (a send is refused as retryable). 4xx answers such as 403 are configuration errors and are not retried |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | empty | Credentials of the `s3` driver, read through the standard AWS chain (also `AWS_WEB_IDENTITY_TOKEN_FILE` with `AWS_ROLE_ARN` for IRSA, shared files, or instance metadata). Never logged; from a Kubernetes Secret, or none with IRSA. Off AWS, set `AWS_EC2_METADATA_DISABLED=true` so a missing key fails at once instead of probing instance metadata |
| `CONCORD_DATABASE_URL` | empty | PostgreSQL connection string for the `postgres` drivers, connecting as `concord_app`. Required when either postgres driver is selected; never logged. Put the password in a mounted `PGPASSFILE`, not in the URL |
| `CONCORD_MIGRATE_TIMEOUT` | `30m` | Budget of `concord-core migrate up` (at most 24h). The command reads only `CONCORD_DATABASE_URL` (as `concord_migrator`), this variable and the shared base variables ([DEPLOYMENT.md §5](./DEPLOYMENT.md#5-database-migrations)) |
| `CONCORD_DATABASE_MAX_CONNS` | `20` | Pool size of the postgres drivers (1 to 1000) |
| `CONCORD_DATABASE_MIN_CONNS` | `0` | Idle connections kept open (0 to `CONCORD_DATABASE_MAX_CONNS`) |
| `CONCORD_DATABASE_MAX_CONN_LIFETIME` | `30m` | Connections are recycled after this long (plus up to 10% jitter) |
| `CONCORD_DATABASE_MAX_CONN_IDLE_TIME` | `5m` | Idle connections are closed after this long |
| `CONCORD_DATABASE_STATEMENT_TIMEOUT` | `5s` | Bound on every store statement (blob statements use 30s) |
| `CONCORD_DATABASE_CONNECT_TIMEOUT` | `5s` | Bound on dialing the server (a `connect_timeout` in the URL wins) |
| `CONCORD_KEYS_LOCAL_KEKS` | empty | Keyring of the `local` keys driver: `id:base64(32 bytes)`, comma-separated, current key first. Required with `CONCORD_KEYS_DRIVER=local`. With `transit` it is optional and read-only: the legacy keyring that opens ciphertexts sealed before the switch |
| `CONCORD_KEYS_TRANSIT_ADDR` | empty | OpenBao base URL of `CONCORD_KEYS_DRIVER=transit`, for example `https://openbao.platform.svc:8200` (https required with `CONCORD_ENV=prod`) |
| `CONCORD_KEYS_TRANSIT_MOUNT` | `transit` | Path of the Transit engine |
| `CONCORD_KEYS_TRANSIT_KEY_NAME` | empty | Transit key that wraps data keys (`concord-kek`) |
| `CONCORD_KEYS_TRANSIT_AUTH_ROLE` | empty | Kubernetes auth role the core logs in as (`concord-core`); required unless `CONCORD_KEYS_TRANSIT_TOKEN` is set |
| `CONCORD_KEYS_TRANSIT_AUTH_MOUNT` | `kubernetes` | Path of the Kubernetes auth method |
| `CONCORD_KEYS_TRANSIT_JWT_PATH` | `/var/run/secrets/kubernetes.io/serviceaccount/token` | Service account token file; the chart projects one for the `openbao` audience at `/var/run/secrets/openbao/token` |
| `CONCORD_KEYS_TRANSIT_CA_FILE` | empty | Extra PEM bundle of certificate authorities, added to the system roots (the chart already trusts the internal CA) |
| `CONCORD_KEYS_TRANSIT_TOKEN` | empty | A static OpenBao token, for development and tests only; refused with `CONCORD_ENV=prod`. Never logged |
| `CONCORD_KEYS_TRANSIT_TIMEOUT` | `5s` | Bounds one HTTP attempt to OpenBao |
| `CONCORD_KEYS_TRANSIT_MAX_ATTEMPTS` | `3` | Attempts per request, 1 to 10; only network errors and 5xx answers are retried, with exponential backoff |
| `CONCORD_RESOLVER_DRIVER` | `system` | `system` (recursive DNS, optionally through `CONCORD_RESOLVER_SERVER` as `host:port`); `static` (in-memory answers for tests; not allowed with `CONCORD_ENV=prod`) |
| `CONCORD_SCAN_DRIVER` | `noop` | `noop` (no malware scan); `clamd` (needs `CONCORD_CLAMD_ADDR`, for example `tcp://clamav:3310`) |
| `CONCORD_CONTENT_WARN_SCORE`, `CONCORD_CONTENT_REJECT_SCORE`, `CONCORD_CONTENT_REJECT_SCORE_ESTABLISHED` | `3`, `5`, `10` | Content lint thresholds ([DELIVERABILITY.md §3](./DELIVERABILITY.md#3-content-rules-policy-v2)): from the warn score mail is sent with the `content_lint` warning; from the reject score probation mail is refused with `CONTENT_REJECTED`, from the established score verified and enterprise mail too. Must be ordered warn ≤ reject ≤ established; 0 keeps the default |
| `CONCORD_CONTENT_SCORER_DRIVER` | empty | Optional external spam scorer: empty (built-in lint only), `rspamd` (needs `CONCORD_RSPAMD_URL`), or `memory` (scores 0; not allowed with `CONCORD_ENV=prod`) |
| `CONCORD_RSPAMD_URL`, `CONCORD_RSPAMD_TIMEOUT` | empty, `2s` | Rspamd normal worker (for example `http://rspamd:11333`, `/checkv2`) and the bound on one check (100ms to 10s). After 5 consecutive failures the scorer fails fast for 30 s |
| `CONCORD_SPAM_WARN_SCORE`, `CONCORD_SPAM_REJECT_SCORE` | `3`, `5` | External score thresholds (ADR-023): warn, and refuse probation mail with `SPAM_SCORE_TOO_HIGH` |
| `CONCORD_SPAM_SCORE_ALL_TIERS` | `false` | Score every tier's mail, not only probation; established mail is then only warned about, and sent on the lint alone while the scorer is unavailable |
| `CONCORD_RELAY_ADDR` | empty | SMTP relay of the core's delivery path (`host:port`). Required with `CONCORD_DISPATCH_DRIVER=inline` or `nats` and the `smtp` transport |
| `CONCORD_NATS_URL` | empty | NATS servers of `nats` dispatch: comma-separated `nats://` or `tls://` URLs. Never logged. With `CONCORD_ENV=prod` the connection must authenticate (user information in the URL or `CONCORD_NATS_CREDS_FILE`) |
| `CONCORD_NATS_CREDS_FILE` | empty | NATS credentials file (JWT and NKey seed) |
| `CONCORD_NATS_REPLICAS` | `1` | Replicas of the provisioned streams: 1, 3 or 5; at least 3 with `CONCORD_ENV=prod` |
| `CONCORD_NATS_STORAGE` | `file` | `file` or `memory` (not allowed with `CONCORD_ENV=prod`) |
| `CONCORD_NATS_DUPLICATE_WINDOW` | `30m` | `Nats-Msg-Id` de-duplication window. It must exceed the outbox lease plus poll interval (2m05s): the relay replays a published entry only after its lease ends, and the window must still cover that replay |
| `CONCORD_NATS_TX_MAX_AGE`, `CONCORD_NATS_MKT_MAX_AGE` | `72h`, `168h` | How long an entry waits in `CONCORD_TX` and `CONCORD_MKT` |
| `CONCORD_NATS_MAX_BYTES` | `0` | Size cap of each stream (0 is unlimited). A full stream rejects entries and the outbox keeps them |
| `CONCORD_NATS_PUBLISH_TIMEOUT` | `5s` | Bound on one publish and its acknowledgement (up to 1m) |
| `CONCORD_RELAY_TLS` | `starttls` | `starttls`, `tls` (implicit), or `none` (not allowed with `CONCORD_ENV=prod`) |
| `CONCORD_RELAY_USERNAME`, `CONCORD_RELAY_PASSWORD` | empty | Optional relay authentication |
| `CONCORD_RELAY_HELLO_NAME` | host name | EHLO name sent to the relay |
| `CONCORD_KUMOMTA_URL` | empty | KumoMTA HTTP listener of the `kumomta` transport, for example `https://kumomta:8000`. Must be https when `CONCORD_ENV=prod` |
| `CONCORD_KUMOMTA_TOKEN` | empty | Bearer token for the injection API (KumoMTA's `KUMO_INJECT_TOKEN`). Or `CONCORD_KUMOMTA_USERNAME` and `CONCORD_KUMOMTA_PASSWORD` for basic auth, not both. One is required in production; credentials over plain http are refused there |
| `CONCORD_KUMOMTA_TIMEOUT` | `30s` | Bound on one injection request. Only failures that prove KumoMTA did not take the message (refused connection, 429, 503) are retried, up to 3 attempts |
| `CONCORD_VERP_SECRETS` | empty | Keyring of the signed VERP return paths: comma-separated secrets of at least 32 bytes, the signing one first (keep the old one listed for 3 days after a rotation so late bounces still verify). Required by the `kumomta` transport. Set together with `CONCORD_WORKER_TOKEN`, it enables `DeliveryEventService` (KumoMTA delivery results relayed by concord-worker) |
| `CONCORD_WORKER_TOKEN` | empty | Service token `concord-worker` presents to the service-only RPCs, `DeliveryService` and `DeliveryEventService` (at least 32 bytes, compared in constant time). Tenant keys are never accepted there. Required with `CONCORD_DISPATCH_DRIVER=nats`, and with the `kumomta` transport when `CONCORD_ENV=prod`; never logged ([THREAT_MODEL.md](./THREAT_MODEL.md) T26) |
| `CONCORD_WORKLOAD_IDENTITY` | `off` | `off` or `enforce`. `enforce` requires the `Concord-Workload-Token` header on every RPC, verifies it against the cluster's service account signing keys and allows the call only for the workloads the procedure lists in `internal/core/workloadid/allowlist.go`. Compose and local development run `off`; `CONCORD_ENV=prod` refuses `off` ([OPERATIONS.md](./OPERATIONS.md#workload-identity), [ADR-022](./adr/ADR-022-zero-trust-runtime-security.md)) |
| `CONCORD_WORKLOAD_NAMESPACE` | empty | The namespace the adapters run in; required with `enforce`. A service account of another namespace is refused even when its name is on the list |
| `CONCORD_WORKLOAD_TRUST_DOMAIN` | `cluster.local` | The SPIFFE trust domain of the cluster (`spiffe://<trust domain>/ns/<namespace>/sa/<service account>`) |
| `CONCORD_WORKLOAD_ISSUER` | `https://kubernetes.default.svc.cluster.local` | The cluster's service account issuer: the `iss` of the tokens and the issuer its discovery document must announce (`kube-apiserver --service-account-issuer`) |
| `CONCORD_WORKLOAD_API_URL`, `CONCORD_WORKLOAD_API_TOKEN_FILE`, `CONCORD_WORKLOAD_API_CA_FILE` | `https://kubernetes.default.svc`, `/var/run/secrets/concord/kube-api/token`, `/var/run/secrets/concord/kube-api/ca.crt` | Where and how the core reads the signing keys (OIDC discovery and the `jwks_uri` path). https is required with `CONCORD_ENV=prod` |
| `CONCORD_WORKLOAD_TOKEN_FILE` | empty | Every service that calls the core (and `concordctl`): the file with the projected service account token (audience `concord-core`) it sends in `Concord-Workload-Token`; re-read every minute. Empty sends none (dev, compose) |
| `CONCORD_CONSOLE_TOKEN` | empty | Service token the console adapter in `concord-api` presents to the core's `IdentityService` (at least 32 bytes, different from `CONCORD_WORKER_TOKEN`, compared in constant time). Set, the core serves the console identity plane (sign-up, login, sessions, TOTP, passkeys, memberships, invitations) and needs `CONCORD_KEYS_DRIVER` (TOTP secrets are sealed). Empty disables it; never logged ([THREAT_MODEL.md](./THREAT_MODEL.md) T5, T27) |
| `CONCORD_EDGE_TOKEN` | empty | Service token the edge role of `concord-api` presents to the core's `EdgeService` (at least 32 bytes, different from `CONCORD_WORKER_TOKEN` and `CONCORD_CONSOLE_TOKEN`, compared in constant time). Set, the core serves one-click unsubscribe and MTA-STS policies to the edge; it opens no other service. Empty disables it; never logged ([API.md §10](./API.md#10-public-edge-endpoints)) |
| `CONCORD_REPORT_TOKEN_SECRETS` | empty | Keyring of the per-domain report address tokens: comma-separated secrets of at least 32 bytes, the deriving one first ([DNS.md, Report addresses](./DNS.md#report-addresses)). Set, every DNS plan names the domain's own `dmarc+<token>@…` and `tlsrpt+<token>@…` addresses. Empty keeps the shared addresses and ingests no reports |
| `CONCORD_INBOX_TOKEN` | empty | Service token `concord-inbox` presents to the core's `InboxSyncService` (at least 32 bytes, different from `CONCORD_WORKER_TOKEN`, `CONCORD_CONSOLE_TOKEN`, `CONCORD_EDGE_TOKEN` and `CONCORD_REPORTS_TOKEN`, compared in constant time). Empty leaves the sync RPCs unmounted; the tenant `InboxService` is served either way. Never logged ([INBOX.md](./INBOX.md)) |
| `CONCORD_SCHEDULER_TOKEN` | empty | Service token `concord-scheduler` presents to the core's `SchedulerService` (at least 32 bytes, different from every other service token, compared in constant time). Empty leaves `SchedulerService` unmounted, so no scheduled send ever runs; the tenant `ScheduleService` and `/v1/schedules` are served either way. Never logged ([API.md §3a](./API.md#3a-scheduled-sends), [runbook](./runbooks/scheduler.md)) |
| `CONCORD_REPORTS_TOKEN` | empty | Service token the report mailbox and `concordctl deliverability import-report` present to the core's `FeedbackIngestService` (at least 32 bytes, different from `CONCORD_WORKER_TOKEN`, `CONCORD_CONSOLE_TOKEN` and `CONCORD_EDGE_TOKEN`, compared in constant time; needs `CONCORD_REPORT_TOKEN_SECRETS`). Empty disables ingestion; never logged ([DELIVERABILITY.md §4.8](./DELIVERABILITY.md#48-dmarc-and-tls-rpt-reports)) |
| `CONCORD_FEEDBACK_DAILY_QUOTA` | `200` | DMARC and TLS-RPT reports stored per domain and 24 hours; the rest are dropped. 0 keeps the default |
| `CONCORD_FEEDBACK_PURGE` | `true` | Runs the report retention purge in this replica (13 months, hourly; [OPERATIONS.md §6](./OPERATIONS.md#feedback-report-purge)). Every replica may run it |
| `CONCORD_DNSBL_ZONES` | empty | DNS blocklists the watchdog checks every egress IP against, comma-separated: `spamhaus`, `barracuda`, `spamcop` or zone names. Set, the core quarantines listed sending IPs ([DELIVERABILITY.md §4.9](./DELIVERABILITY.md#49-dns-blocklist-watchdog)); empty disables the watchdog. Needs DNS egress through a resolver the lists accept |
| `CONCORD_SPAMHAUS_DQS_KEY` | empty | Spamhaus Data Query Service key (one DNS label). Without it `spamhaus` queries the public mirror, which refuses public and cloud resolvers (those answers count as failed lookups, never as clean); never logged |
| `CONCORD_DNSBL_INTERVAL` | `15m` | Time between two blocklist passes (at least `1m`). 0 keeps the default |
| `CONCORD_UNSUBSCRIBE_SECRETS` | empty | Keyring of the one-click unsubscribe tokens: comma-separated secrets of at least 32 bytes, the sealing one first (keep old ones listed as long as their mail may be read; [OPERATIONS.md](./OPERATIONS.md)). Set together with `CONCORD_UNSUBSCRIBE_BASE_URL`, the core adds DKIM-signed `List-Unsubscribe` and `List-Unsubscribe-Post` headers to marketing mail that has none ([DELIVERABILITY.md §4.7](./DELIVERABILITY.md#46-one-click-unsubscribe-rfc-8058)); never logged |
| `CONCORD_TRACKING_SECRETS` | empty | Keyring of the click and open tracking tokens: comma-separated secrets of at least 32 bytes, the sealing one first (keep old ones listed for the token lifetime; [OPERATIONS.md](./OPERATIONS.md)). Set together with `CONCORD_DNS_TRACKING_HOST` or both are refused. With both set, domains can opt in to tracking ([DELIVERABILITY.md §4.10](./DELIVERABILITY.md#410-click-and-open-tracking-opt-in)); never logged |
| `CONCORD_DNS_TRACKING_HOST` | empty | The target of the optional `links.<domain>` CNAME, for example `track.concord.example` ([DNS.md](./DNS.md#click-and-open-tracking-as-built)); a host name, set only together with `CONCORD_TRACKING_SECRETS`. Empty: the platform offers no tracking |
| `CONCORD_TRACKING_TOKEN_TTL` | `8760h` | How long a tracking link works after the message is delivered; after it, a click is a `404` and an open is not recorded. 0 takes the default |
| `CONCORD_UNSUBSCRIBE_BASE_URL` | empty | Public base URL of the edge's unsubscribe host, for example `https://unsub.concord.example` (no path; https required when `CONCORD_ENV=prod`). Set only together with `CONCORD_UNSUBSCRIBE_SECRETS`; the edge uses the same value |
| `CONCORD_MTA_STS_ENFORCE_AFTER` | `336h` | How long after a domain's first verification its MTA-STS policy stays in mode `testing` before `enforce` ([DNS.md](./DNS.md#mta-sts-as-built)); `0` uses the default |
| `CONCORD_DNS_MX_HOSTS` | `mx1.concord.example,mx2.concord.example` | Inbound MX hosts, in preference order: the MX records of the DNS plan and the `mx` lines of MTA-STS policies |
| `CONCORD_IDENTITY_DATABASE_URL` | empty | Connection string of the identity store, connecting as `concord_identity`, the only role that reaches the platform identity tables (users, sessions, tokens). Required with `CONCORD_STORE_DRIVER=postgres` when `CONCORD_CONSOLE_TOKEN` is set; never logged |
| `CONCORD_IDENTITY_MAIL_ORG_ID`, `CONCORD_IDENTITY_MAIL_FROM` | empty | Platform organization and sender address of identity e-mail (verification, password reset, invitations, notices). The mail goes through the normal send path, so the policy applies and the sender must be on a verified domain of that organization. Required when `CONCORD_ENV=prod` and the console is on; unset in development, the mail is dropped with a warning. The local stack uses the dev seed organization, so the mail lands in Mailpit |
| `CONCORD_CONSOLE_URL` | `http://localhost:5173` (the `pnpm dev` server of [web/](../web), see [Running the console](#running-the-console)) | Base URL of the console in e-mailed links (the token travels in the URL fragment). https required when `CONCORD_ENV=prod`. It is also the passkey relying party: its host name is the relying party ID and its origin the only accepted origin, so it must be the URL the console is served from, with a DNS host name (not an IP address); changing it makes existing passkeys unusable ([API.md §9](./API.md#passkeys-webauthn)) |
| `CONCORD_OAUTH_RESOURCES` | empty | Protected resources the OAuth 2.1 authorization server issues access tokens for, comma-separated canonical URLs such as `https://mcp.concord.example/mcp` (https required when `CONCORD_ENV=prod`). Set, the core serves `OAuthService` to the console's service token and accepts audience-bound access tokens; requires `CONCORD_CONSOLE_TOKEN`. Empty disables OAuth ([MCP_AND_TOOLS.md §6](./MCP_AND_TOOLS.md#6-oauth-21-authorization-as-built)) |
| `CONCORD_OAUTH_ACCESS_TTL`, `CONCORD_OAUTH_REFRESH_TTL`, `CONCORD_OAUTH_GRANT_TTL` | `1h`, `720h`, `2160h` | Lifetime of an access token, of a refresh token, and of a consent with every token of it (no token outlives its grant) |
| `CONCORD_MAX_MESSAGE_BYTES` | `26214400` | Largest accepted message (at least 1024) |
| `CONCORD_IMPORT_SCAN_MAILBOX_PER_MINUTE` | `600` | Malware scans of imported mail (`MailScanService`) one mailbox may start per minute (0 is the default) |
| `CONCORD_IMPORT_SCAN_ORG_PER_MINUTE` | `3000` | The same per organization |
| `CONCORD_ORG_HOURLY_LIMIT`, `CONCORD_MCP_HOURLY_BUDGET`, `CONCORD_PROBATION_DAILY_CAP` | policy defaults | Recipient limits per organization per hour, per MCP key per hour, and per day for organizations on probation (0 keeps the default) |
| `CONCORD_DNS_AUTOCONFIG_HOST`, `CONCORD_DNS_IMAP_HOST`, `CONCORD_DNS_POP3_HOST`, `CONCORD_DNS_SMTP_HOST` | `autoconfig.`, `imap.`, `pop.`, `smtp.concord.example` | The target of the `autoconfig.<domain>` and `autodiscover.<domain>` CNAMEs of inbox domains, the servers mail-client autoconfig names and the targets of the SRV discovery records ([DNS.md](./DNS.md#mail-client-autoconfig-as-built)); each a host name |
| `CONCORD_DNS_SPF_INCLUDE`, `CONCORD_DNS_RETURN_PATH_HOST`, `CONCORD_DNS_DMARC_RUA`, `CONCORD_DNS_TLSRPT_RUA` | platform defaults | Shape the DNS plan given to customer domains. The two report addresses are mailboxes at the report host (production: `mailto:dmarc@dmarc.concord.example`, `mailto:tlsrpt@dmarc.concord.example`) |
| `CONCORD_DNS_OWNERSHIP_ZONE`, `CONCORD_DNS_OWNERSHIP_LOSS_AFTER` | `verify.concord.example`, `72h` | The zone of the CNAME form of the ownership record, `_concord.<domain> CNAME <token>.<zone>` (`deploy/dns` answers `*.<zone>` with address records), and how long an active domain's ownership record may be missing before the domain is paused ([DNS.md](./DNS.md#domain-claiming-as-built)) |
| `CONCORD_WEBHOOK_ALLOW_INSECURE` | `false` | Accept `http://` webhook endpoints and loopback, private, CGNAT and unique-local addresses, so a receiver on `localhost` works in development. Link-local (cloud metadata) and other reserved ranges stay blocked. Rejected when `CONCORD_ENV=prod`. Webhooks are enabled only when `CONCORD_KEYS_DRIVER` is set (signing secrets are sealed) |
| `CONCORD_SSO_ALLOW_INSECURE` | `false` | Let single sign-on reach `http://` identity providers and loopback and private addresses, so a provider on `localhost` works in development. Rejected when `CONCORD_ENV=prod` |
| `CONCORD_DNS_PROVIDERS` | `cloudflare,hetzner` | DNS providers customers may connect for automatic DNS ([DNS.md §2](./DNS.md#provider-api-libdns)), comma-separated: `cloudflare`, `hetzner`, `route53`, `digitalocean`, `azure`, or `memory` (in-process, development only, rejected when `CONCORD_ENV=prod`, cannot be combined). Empty disables provider connections. Needs `CONCORD_KEYS_DRIVER` (credentials are sealed); the core then needs HTTPS egress to the providers' APIs |
| `CONCORD_DNS_PROVIDER_TIMEOUT` | `20s` | Bounds the provider calls of one connect or apply request together (1s to 25s, so an apply fits concord-api's 30 s write timeout) |
| `CONCORD_DNS_VERIFY_MODE` | `recursive` | Where DNS verification and the drift loop look records up: `recursive` (the configured resolver, cached) or `authoritative` (the zone's own nameservers, compared; needs `CONCORD_RESOLVER_DRIVER=system` and DNS egress to public addresses, [DNS.md](./DNS.md#authoritative-verification-as-built)). Staging and prod set `authoritative`; the local stack and dev keep `recursive` because they have no public DNS |
| `CONCORD_DNS_RECONCILE` | `true` | Runs the DNS drift reconciler in this replica ([DNS.md §2](./DNS.md#drift-reconciler)). The local stack sets `false` because the seed domain does not resolve |
| `CONCORD_DNS_RECONCILE_ACTIVE_INTERVAL`, `CONCORD_DNS_RECONCILE_RETRY_MIN`, `CONCORD_DNS_RECONCILE_RETRY_MAX`, `CONCORD_DNS_RECONCILE_PENDING_EXPIRY` | `6h`, `1m`, `1h`, `168h` | Drift-check period of healthy domains; the doubling retry wait of pending and degraded domains; how long a pending domain is polled. 0 keeps the default; `RETRY_MIN` ≤ `RETRY_MAX` ≤ `ACTIVE_INTERVAL` |
| `CONCORD_DNS_RECONCILE_POLL_INTERVAL`, `CONCORD_DNS_RECONCILE_CONCURRENCY` | `30s`, `4` | Idle wait between claims and domains checked at once per replica (1 to 64) |
| `CONCORD_USAGE_AGGREGATOR` | `true` | Runs the usage aggregator in this replica: it rolls the message ledger up into `usage_daily` ([OPERATIONS.md §6](./OPERATIONS.md#usage-metering)). Every replica may run it; each message and event is counted once |
| `CONCORD_BILLING_DRIVER` | empty (off) | Billing driver: empty, `file`, `memory` or `stripe` (`stripe` needs `CONCORD_STRIPE_API_KEY`, `CONCORD_STRIPE_WEBHOOK_SECRET` and a Stripe Price for every plan that is sold) ([OPERATIONS.md §6](./OPERATIONS.md#billing-export-and-reconciliation), [ADR-027](./adr/ADR-027-usage-metering-and-billing-boundary.md)). `memory` is refused in production |
| `CONCORD_STRIPE_API_KEY`, `CONCORD_STRIPE_WEBHOOK_SECRET` | none | Secrets of the `stripe` billing driver: an `sk_` or `rk_` key, and one or more `whsec_` signing secrets separated by commas. Never in plain `env`; OpenBao `concord/shared/stripe` |
| `CONCORD_BILLING_RETURN_URL` | none | Where Stripe sends the browser after Checkout or the Customer Portal (https in production). Without it the hosted pages answer `BILLING_NOT_ENABLED` |
| `CONCORD_BILLING_ACCOUNT_INTERVAL` | `10m` | Wait between payment grace checks of the core (`restricted` after `billing.payment_grace_days`) |
| `CONCORD_CREDITS_INTERVAL` | `5m` | Wait between the credit expiry pass and the credit ledger consistency check (1m to 5m: the alert gauges must be sampled at least every five minutes) |
| `CONCORD_BILLING_FILE_PATH` | none | JSON Lines export of the `file` driver; required with it. One replica must own the file |
| `CONCORD_BILLING_EXPORT_INTERVAL`, `CONCORD_BILLING_EXPORT_GRACE`, `CONCORD_BILLING_EXPORT_LOOKBACK_DAYS`, `CONCORD_BILLING_EXPORT_BATCH` | `1h`, `1h`, `35`, `200` | Wait between passes (at least `1m`), how long after midnight UTC a day stays open for late metering (at most `12h`), the closed days compared with the ledger (1 to 366), and the balances read per page (1 to 1000). 0 keeps the default |
| `CONCORD_USAGE_AGGREGATOR_INTERVAL`, `CONCORD_USAGE_AGGREGATOR_BATCH` | `1m`, `1000` | Idle wait between metering passes (at least `1s`; also the usual lag of `GET /v1/usage`) and the messages and events one pass meters, each (1 to 10000). Passes follow each other at once while a backlog remains. 0 keeps the default |
| `CONCORD_BODY_PURGE` | `true` | Runs the message body purge job in this replica: it deletes bodies past their retention ([OPERATIONS.md §6](./OPERATIONS.md#message-body-purge), [COMPLIANCE.md §3](./COMPLIANCE.md#3-data-retention-schedule)). Every replica may run it |
| `CONCORD_BODY_PURGE_INTERVAL`, `CONCORD_BODY_PURGE_BATCH` | `10m`, `500` | Idle wait between purge passes (at least `1s`) and the bodies one pass purges (1 to 10000). Passes follow each other at once while a backlog remains. 0 keeps the default |
| `CONCORD_DNS_DKIM_ZONE` | empty | Platform zone for CNAME-delegated DKIM, for example `_dk.concord.example` (first label `_dk`). Set: new domains are `delegated` and `CONCORD_DNS_DKIM_PROVIDER` is required. Empty: all domains are `direct` ([DNS.md](./DNS.md#cname-delegated-dkim-as-built)) |
| `CONCORD_DNS_DKIM_PROVIDER`, `CONCORD_DNS_DKIM_PROVIDER_ZONE` | empty, registrable domain of the zone | The provider (one of `CONCORD_DNS_PROVIDERS`) and the provider-side zone that hold the `_dk` records |
| `CONCORD_DNS_DKIM_CREDENTIALS` | empty | JSON object of the provider's credential fields for the `_dk` zone. A secret: never logged or echoed |
| `CONCORD_DKIM_ROTATION` | `true` | Runs the DKIM rotator in this replica ([DNS.md §2](./DNS.md#dkim-rotation-automatic-zero-downtime)). Every replica may run it; each step locks the domain. Needs `CONCORD_KEYS_DRIVER`. When `false`, `POST /v1/domains/{id}/dkim/rotate` answers `503` |
| `CONCORD_DKIM_ROTATION_INTERVAL`, `CONCORD_DKIM_ROTATION_AFTER`, `CONCORD_DKIM_ROTATION_RETIRE_AFTER` | `1h`, `2160h`, `168h` | Wait between rotation passes (`1m` to `24h`); age of an active key set that starts a rotation (at least `168h`, and more than the retire window); how long a retired set stays published before its private keys are erased (at least `24h`). 0 keeps the default |
| `CONCORD_EGRESS_INVENTORY_FILE` | empty | Egress IP inventory and warmup schedule (JSON, shape of `deploy/kumomta/egress-inventory.json`; the Helm value `egressInventory` mounts it). Parsed at startup (a bad file stops the core) and synced into `egress_ips` by the reputation loop; sends to a warming pool fail closed until the first sync ([DELIVERABILITY.md §4.2](./DELIVERABILITY.md#42-automated-warmup-no-operator-spreadsheets)). Empty leaves the stored inventory as it is. Required when `CONCORD_ENV=prod` and `CONCORD_TRANSPORT_DRIVER=kumomta` |
| `CONCORD_REPUTATION_BOUNCE_WARN`, `CONCORD_REPUTATION_BOUNCE_TRIP` | `0.02`, `0.04` | Hard-bounce rates that warn and trip a circuit breaker ([DELIVERABILITY.md §4.7](./DELIVERABILITY.md#47-circuit-breakers-and-the-volume-anomaly-detector)); warn ≤ trip < 1. 0 keeps the default |
| `CONCORD_REPUTATION_COMPLAINT_WARN`, `CONCORD_REPUTATION_COMPLAINT_TRIP` | `0.0005`, `0.0008` | Complaint rates that warn and trip; warn ≤ trip < 1. 0 keeps the default |
| `CONCORD_REPUTATION_MIN_ATTEMPTS`, `CONCORD_REPUTATION_MIN_DELIVERED` | `100`, `1000` | Final outcomes a bounce rate needs and deliveries a complaint rate needs before they are judged (also the warmup's minimum day). 0 keeps the default |
| `CONCORD_REPUTATION_COOLDOWN` | `1h` | First trip's cool-down before half-open; doubles per trip within 7 days, at most `24h` |
| `CONCORD_REPUTATION_HALF_OPEN_HOURLY_LIMIT` | `100` | Recipients per hour a half-open organization or domain stream may send |
| `CONCORD_REPUTATION_ANOMALY_MULTIPLIER`, `CONCORD_REPUTATION_ANOMALY_FLOOR` | `5`, `1000` | Volume anomaly limit per organization and hour: `max(floor, multiplier × 7-day hourly p95)`; the multiplier is at least 1. 0 keeps the default |
| `CONCORD_DEV_SEED_KEY`, `CONCORD_DEV_SEED_DOMAIN` | empty | Development seed (organization `dev`, the given live key, and an active domain). Rejected when `CONCORD_ENV=prod` |

Secret-bearing variables (`AWS_SECRET_ACCESS_KEY`, `CONCORD_DATABASE_URL`, `CONCORD_VALKEY_URL`, `CONCORD_KEYS_LOCAL_KEKS`, `CONCORD_RELAY_PASSWORD`, `CONCORD_NATS_URL`, `CONCORD_KUMOMTA_TOKEN`, `CONCORD_KUMOMTA_PASSWORD`, `CONCORD_VERP_SECRETS`, `CONCORD_WORKER_TOKEN`, `CONCORD_CONSOLE_TOKEN`, `CONCORD_EDGE_TOKEN`, `CONCORD_REPORTS_TOKEN`, `CONCORD_INBOX_TOKEN`, `CONCORD_REPORT_TOKEN_SECRETS`, `CONCORD_SPAMHAUS_DQS_KEY`, `CONCORD_UNSUBSCRIBE_SECRETS`, `CONCORD_TRACKING_SECRETS`, `CONCORD_IDENTITY_DATABASE_URL`, `CONCORD_KUMO_HOOK_SECRET`, `CONCORD_KUMO_HOOK_SECRET_PREVIOUS`) are never logged; outside development they come from Kubernetes Secrets, never from committed values. One-shot commands: `concord-core migrate up` applies the schema as `concord_migrator`; `concord-core bootstrap -slug <slug> [-name <name>] [-domain <domain>]` creates an organization and prints its first live key once. Platform operators also have `concord-core reputation reset -org <id> -scope organization|domain|volume [-stream <stream>] [-domain <id>] [-exempt <duration>]` ([runbooks/breaker-tripped.md](./runbooks/breaker-tripped.md)) `concord-core egress list|sync|render -file egress|shaping` ([runbooks/ip-warmup.md](./runbooks/ip-warmup.md)), and `concord-core egress blocklist` and `egress release -ip <ip>` ([runbooks/ip-blocklisted.md](./runbooks/ip-blocklisted.md)).

`concordctl deliverability <check>` runs the platform deliverability checks of [DELIVERABILITY.md §7](./DELIVERABILITY.md#7-continuous-verification-deliverabilityyml--runtime) (`dnsbl`, `fcrdns`, `audit-dns`, `tls-expiry`, `seed-test`, which fails closed until seed mailboxes exist) and imports saved reports: `CONCORD_CORE_URL=… CONCORD_REPORTS_TOKEN=… go run ./cmd/concordctl deliverability import-report --recipient dmarc+<token>@dmarc.concord.example report.xml.gz`. `dnsbl` reads `SPAMHAUS_DQS_KEY`. Exit codes: 0 passed, 1 problem found or check impossible, 2 usage.

`concord-scheduler` runs due scheduled sends ([API.md §3a](./API.md#3a-scheduled-sends), [scheduler.md](./runbooks/scheduler.md)). It needs `CONCORD_CORE_URL` and `CONCORD_SCHEDULER_TOKEN` (the core's value; at least 32 bytes), has no database, and serves only the admin listener. Replicas need no coordination. It adds:

| Variable | Default | Meaning |
| :--- | :--- | :--- |
| `CONCORD_SCHEDULER_POLL_INTERVAL` | `5s` | Time between two claims of due schedules |
| `CONCORD_SCHEDULER_POLL_JITTER` | `0.2` | Each wait varies by up to this fraction of the interval (0 to 0.9), so replicas do not poll in step |
| `CONCORD_SCHEDULER_CLAIM_BATCH` | `20` | Schedules one claim asks for (at most 200; never more than the free run slots) |
| `CONCORD_SCHEDULER_CONCURRENCY` | `8` | Runs in flight in this replica |
| `CONCORD_SCHEDULER_RUN_TIMEOUT` | `5m` | Bound on one `ExecuteScheduleRun` call; it must exceed the core's 2-minute lease |
| `CONCORD_SCHEDULER_RENEW_INTERVAL` | `30s` | How often a running schedule's lease is extended; well below the lease |
| `CONCORD_SCHEDULER_CALL_TIMEOUT` | `15s` | Bound on a claim or a renewal call |
| `CONCORD_SCHEDULER_SHUTDOWN_GRACE` | `25s` | Time to let runs in flight finish after a termination signal (less than `CONCORD_SHUTDOWN_TIMEOUT`) |

`concord-worker` consumes the delivery queues ([OPERATIONS.md](./OPERATIONS.md#delivery-queue)). It needs `CONCORD_CORE_URL`, `CONCORD_WORKER_TOKEN` (the core's value), `CONCORD_NATS_URL` and optionally `CONCORD_NATS_CREDS_FILE`, and adds:

| Variable | Default | Meaning |
| :--- | :--- | :--- |
| `CONCORD_WORKER_LANES` | `tx,mkt` | Lanes this replica consumes, so transactional and marketing workers can be scaled apart |
| `CONCORD_WORKER_TX_CONCURRENCY`, `CONCORD_WORKER_MKT_CONCURRENCY` | `32`, `16` | Deliveries in flight per lane (separate pools; marketing pauses while every transactional slot is busy with work waiting) |
| `CONCORD_WORKER_ORG_INFLIGHT` | `4` | Fair share: one organization's deliveries in flight per lane in this replica |
| `CONCORD_WORKER_ORG_MAX_ACK_PENDING` | `1000` | One organization's unacknowledged entries per lane across every replica, including delayed redeliveries |
| `CONCORD_WORKER_MAX_DELIVER` | `8` | Attempt from which attempts are final: the core bounces the recipients still pending |
| `CONCORD_WORKER_FINAL_RETRIES` | `24` | Extra tries of a final attempt that ended without an outcome from the core (core down, call failed, worker interrupted or crashed). Only after attempt `MAX_DELIVER + FINAL_RETRIES` is the entry dead-lettered. With the default backoff that is about 25 hours, inside the 72-hour transactional stream age |
| `CONCORD_WORKER_CALL_TIMEOUT` | `60s` | Bound on one `DeliverMessage` call, at most `5m` (the core serves `DeliveryService` with a write deadline beyond that; the queue's ack wait is this plus 30s) |
| `CONCORD_WORKER_BACKOFF_MIN`, `CONCORD_WORKER_BACKOFF_MAX` | `30s`, `1h` | Doubling redelivery delay after a deferral or a core failure |
| `CONCORD_WORKER_TX_DISCOVER_INTERVAL`, `CONCORD_WORKER_MKT_DISCOVER_INTERVAL` | `1s`, `1s` | How often the stream is scanned for organizations with waiting entries (transactional publishes also wake the lane at once) |
| `CONCORD_WORKER_CONSUMER_INACTIVE_THRESHOLD` | `1h` | An organization's consumer is removed by the server after this long unused |
| `CONCORD_KUMO_HOOK_SECRET` | empty | Bearer secret KumoMTA's log hook presents (KumoMTA's `KUMO_HOOK_SECRET`, at least 32 bytes). Set, the public listener serves the log-hook endpoint `POST /kumomta/events` ([DELIVERABILITY.md §4.4](./DELIVERABILITY.md#44-feedback-loops--signals-ingested-automatically)) and relays the records to the core's `DeliveryEventService` with `CONCORD_CORE_URL` and `CONCORD_WORKER_TOKEN`. Empty disables the endpoint |
| `CONCORD_KUMO_HOOK_SECRET_PREVIOUS` | empty | Also accepted during a hook-secret rotation (at least 32 bytes when set; [OPERATIONS.md](./OPERATIONS.md)) |

`concord-api` serves the console endpoints (`/console/v1`, [API.md §9](./API.md#9-console-endpoints)) when `CONCORD_CONSOLE_TOKEN` (the core's value) and `CONCORD_CONSOLE_ORIGIN` are set. `CONCORD_CONSOLE_ORIGIN` is the only origin allowed to make unsafe console requests, for example `https://console.concord.example` (https required when `CONCORD_ENV=prod`; the local stack uses `http://localhost:5173`, where `pnpm dev` serves the console).

`CONCORD_OAUTH_ENABLED=true` (`concord-api`, off by default, needs the console) serves the OAuth 2.1 authorization server of the MCP server on the console origin: `/.well-known/oauth-authorization-server`, `/oauth/register`, `/oauth/authorize`, `/oauth/token`, `/oauth/revoke` and the console's grant list ([MCP_AND_TOOLS.md §6](./MCP_AND_TOOLS.md#6-oauth-21-authorization-as-built)). `CONCORD_MCP_AUTHORIZATION_SERVER` (`concord-mcp`, empty by default) names that issuer, the console origin; set, `/mcp` also accepts OAuth access tokens issued for `<CONCORD_MCP_PUBLIC_URL>/mcp` (the core's `CONCORD_OAUTH_RESOURCES` must list exactly that URL). The local stack enables all three.

`CONCORD_TRUSTED_PROXIES` (`concord-api`, empty by default) lists the addresses or CIDR prefixes of the proxies in front of the API, comma-separated, for example `10.0.0.0/8`. When the TCP peer is one of them, the client address used for per-address rate limits and the identity trail is the right-most `X-Forwarded-For` entry that is not itself a trusted proxy; entries the client wrote further left are ignored. Empty ignores `X-Forwarded-For` entirely (the peer is the client), which is right for the local stack. It is required when `CONCORD_ENV=prod`: behind the ingress every request has the same peer, so every client would share one limit.

`concord-api --role=admin` runs the staff console backend instead of the API ([API.md §6i](./API.md#6i-staff-console-api)); `concord-mcp --role=admin` runs the staff MCP server ([MCP_AND_TOOLS.md](./MCP_AND_TOOLS.md#staff-tools-as-built)). Both read `CONCORD_CORE_URL`, `CONCORD_ADMIN_TOKEN` (the core's `AdminService` token, at least 32 bytes), `CONCORD_ADMIN_ROSTER_FILE` (JSON `{"staff":[{"id":"stf-ada","subject":"ada@corp.test","role":"admin"}]}`; roles `support`, `abuse`, `sre`, `admin`), `CONCORD_ADMIN_INGRESS_TOKEN` (at least 32 bytes, different from the admin token) and optionally `CONCORD_ADMIN_SUBJECT_HEADER` and `CONCORD_ADMIN_INGRESS_HEADER` (default `X-Concord-Staff-Subject`, `X-Concord-Ingress-Token`). The API role also needs `CONCORD_ADMIN_ORIGIN` (the console origin; https when `CONCORD_ENV=prod`), `CONCORD_ADMIN_SESSION_KEY` (at least 32 bytes) and takes `CONCORD_ADMIN_SESSION_TTL` (default 2h, 1m to 12h); the MCP role needs `CONCORD_MCP_PUBLIC_URL` and takes `CONCORD_MCP_ALLOWED_ORIGINS`. Locally, start the core with `CONCORD_ADMIN_TOKEN` set, then run `concord-api --role=admin` with a roster file and `curl` with the headers a Zero Trust proxy would add: `curl -s -X POST -H 'X-Concord-Staff-Subject: ada@corp.test' -H "X-Concord-Ingress-Token: $CONCORD_ADMIN_INGRESS_TOKEN" -H "Origin: $CONCORD_ADMIN_ORIGIN" -c jar localhost:8080/admin/v1/session` returns the CSRF token for later writes (`-b jar`, `X-Concord-CSRF`, `Origin`). `CONCORD_SERVICE_NAME` defaults to `concord-admin` and `concord-mcp-admin`. The local stack does not run them yet; in a cluster set `admin.enabled` in the `concord-api` and `concord-mcp` charts (disabled by default, reachable only from the Zero Trust connector named in `admin.networkPolicy.ingressFrom`).

`concord-api --role=edge` runs the edge role instead of the API ([API.md §10](./API.md#10-public-edge-endpoints)): the public one-click unsubscribe, MTA-STS policy and mail-client autoconfig hosts. It reads `CONCORD_CORE_URL`, `CONCORD_EDGE_TOKEN` (the core's value, required), `CONCORD_UNSUBSCRIBE_BASE_URL` (the core's value; its host serves `/u/{token}`, empty serves MTA-STS only), `CONCORD_TRUSTED_PROXIES` (required when `CONCORD_ENV=prod`), `CONCORD_VALKEY_URL` with `CONCORD_VALKEY_POOL_SIZE`, `_TIMEOUT` and `_DIAL_TIMEOUT` (the core's rules and defaults; required when `CONCORD_ENV=prod`: every replica counts the per-address limit there, under `rl:edge:ip:<hash>`, so a client gets one limit rather than one per replica; when Valkey fails each replica falls back to its own limiter and counts it in `concord_edge_ratelimit_fallback_total`; empty limits per replica only) and the base variables; `CONCORD_SERVICE_NAME` defaults to `concord-edge`. It routes by `Host`, so locally use `curl -H 'Host: mta-sts.acme.test' localhost:8080/.well-known/mta-sts.txt`. The local stack does not run it yet.

Mail search (`internal/search`, [INBOX.md §7](./INBOX.md#7-search)) is configured by the services that index (`concord-inbox`) or search (`concord-core`, which serves `SearchMail` to `concord-api` and the tool transports) through `backend.Config`:

| Variable | Default | Meaning |
| :--- | :--- | :--- |
| `CONCORD_SEARCH_DRIVER` | `memory` | `memory` (per process, so the core never sees what `concord-inbox` indexed; not allowed with `CONCORD_ENV=prod`), `meilisearch`, or `none` (search off: `concord-inbox` indexes nothing and `SearchMail` answers `UNAVAILABLE`; what the Helm charts set until Meilisearch and its keys exist) |
| `CONCORD_SEARCH_URL` | empty | Meilisearch base URL, for example `http://meilisearch:7700`. Required with `meilisearch` |
| `CONCORD_SEARCH_INDEX` | `messages` | Index UID |
| `CONCORD_SEARCH_INDEX_KEY` | empty | `concord-inbox` only (required there with `meilisearch`): an API key limited to the index with `documents.*`, `indexes.create`, `indexes.get`, `settings.*`, `tasks.get` |
| `CONCORD_SEARCH_SEARCH_KEY`, `CONCORD_SEARCH_SEARCH_KEY_UID` | empty | `concord-core` only (required there with `meilisearch`): the value and UID of a key limited to the index with `search`. It only signs per-search tenant tokens and is never sent. The master key is never given to a Concord service |
| `CONCORD_SEARCH_TOKEN_TTL` | `1m` | Tenant token lifetime (1s to 1h) |
| `CONCORD_SEARCH_TIMEOUT`, `CONCORD_SEARCH_TASK_TIMEOUT` | `5s`, `30s` | Bound on one request, and on the wait for an indexing task (a write that outlasts it is retried; writes are idempotent) |
| `CONCORD_SEARCH_BATCH_SIZE`, `CONCORD_SEARCH_BATCH_LATENCY`, `CONCORD_SEARCH_QUEUE_SIZE` | `500`, `250ms`, `4096` | Indexer micro-batches: flushed at this many operations or this long after the first; submissions block beyond the queue size |
| `CONCORD_INBOX_SHARED_MAILBOXES` | `false` | `concord-inbox` (reconcile role): sync the core's shared-mailbox grants into Stalwart's folder sharing over JMAP as the master user. Needs `CONCORD_STALWART_MASTER_USER` and `CONCORD_STALWART_MASTER_SECRET` ([INBOX.md](./INBOX.md#shared-mailboxes)) |
| `CONCORD_INBOX_SHARE_REFRESH` | `1h` | `concord-inbox`: how often every shared mailbox's shares are applied again, so folders created later are shared (1m to 24h) |
| `CONCORD_INBOX_INDEX_QUEUE_SIZE` | `1024` | `concord-inbox`: delivered messages waiting for the indexer. A full queue drops the message from the index (counted in `concord_inbox_search_documents_total{outcome="dropped"}`), never from delivery |
| `CONCORD_INBOX_INDEX_WORKERS` | `4` | `concord-inbox`: concurrent submissions to the indexer (1 to 256) |
| `CONCORD_INBOX_INDEX_TIMEOUT` | `30s` | `concord-inbox`: bound on indexing one message, the indexer's retries included (1s to 5m) |

The local stack runs Meilisearch on `127.0.0.1:7700` with a public dev master key (see `deploy/compose/compose.yaml`); create the two scoped keys with it (`POST /keys`) for a service that uses the `meilisearch` driver.

`make dev KUMO=1` adds `deploy/compose/compose.kumomta.yaml`: KumoMTA (routed to Mailpit, so nothing leaves the machine), the core switched to the `kumomta` transport, and the worker's log hook.

`concord-inbox` applies the core's desired inbox state to Stalwart and serves Stalwart's MTA hook at `POST /v1/inbox/mta-hook` ([inbox-hook.md](./runbooks/inbox-hook.md), [inbox-reconcile.md](./runbooks/inbox-reconcile.md)). `/readyz` fails when the core is unreachable or rejects the inbox token; ClamAV is advisory (`"clamd":"degraded"`), and the hook tempfails messages it cannot scan. Its variables:

| Variable | Default | Meaning |
| :--- | :--- | :--- |
| `CONCORD_CORE_URL` | empty | Mail Core ConnectRPC URL (required; `http://` uses h2c) |
| `CONCORD_INBOX_TOKEN` | empty | Bearer for `InboxSyncService`; the core's `CONCORD_INBOX_TOKEN` (required, at least 32 bytes, never logged) |
| `CONCORD_REPORTS_TOKEN` | empty | Bearer for `FeedbackIngestService`; the core's `CONCORD_REPORTS_TOKEN` (at least 32 bytes). Required when `CONCORD_INBOX_REPORT_DOMAINS` is set |
| `CONCORD_INBOX_SHARD` | `default` | Stalwart shard this instance reconciles (1–32 characters `[a-z0-9-]`) |
| `CONCORD_INBOX_RECONCILE_INTERVAL` | `15s` | Time between reconcile passes |
| `CONCORD_INBOX_RECONCILE_CONCURRENCY` | `8` | Stalwart API calls in flight per pass |
| `CONCORD_INBOX_RECONCILE_MAX_DELETES` | `100` | Deletes allowed per pass; more are held back and alert (`ConcordInboxDeleteLimitReached`) |
| `CONCORD_STALWART_URL`, `CONCORD_STALWART_USER`, `CONCORD_STALWART_SECRET` | empty | Stalwart management API and its admin user and password (URL and secret required; with no user the secret is sent as a Bearer API key; never logged) |
| `CONCORD_INBOX_HOOK_SECRET`, `CONCORD_INBOX_HOOK_SECRET_PREVIOUS` | empty | Secret Stalwart sends on hook calls (required, at least 32 bytes, never logged); the previous one is accepted during rotation |
| `CONCORD_INBOX_REPORT_DOMAINS` | empty | Comma-separated domains whose `dmarc+…@` and `tlsrpt+…@` addresses are forwarded to the core as reports |
| `CONCORD_INBOX_MAX_MESSAGE_BYTES` | `26214400` | Largest message the hook accepts (`552 5.3.4` above); keep equal to Stalwart's `session.data.limits.size` |
| `CONCORD_INBOX_VIRUS_ACTION` | `reject` | `reject` (`554 5.7.1`) or `quarantine` (Stalwart's quarantine; routes are not delivered) |
| `CONCORD_CLAMD_ADDR`, `CONCORD_CLAMD_TIMEOUT` | empty, `30s` | ClamAV daemon (`host:port`, required) and the bound on one scan |
| `CONCORD_INBOX_ROUTE_TIMEOUT` | `10s` | Bound on one inbound-route webhook post |
| `CONCORD_INBOX_ROUTE_ALLOW_PRIVATE` | `false` | Allow route URLs on private addresses and plain http. Development only; refused with `CONCORD_ENV=prod` |
| `CONCORD_INBOX_ATTACHMENTS` | `none` | `none` (route events list attachments without URLs) or `s3` (stored and linked with presigned URLs; needs `CONCORD_INBOX_S3_BUCKET` and the AWS credential chain) |
| `CONCORD_INBOX_S3_ENDPOINT`, `CONCORD_INBOX_S3_REGION`, `CONCORD_INBOX_S3_BUCKET`, `CONCORD_INBOX_S3_PATH_STYLE` | empty, `us-east-1`, empty, `false` | Attachment bucket, as for the core's `CONCORD_S3_*` |

`docker compose -f compose.yaml -f compose.inbox.yaml up` (in `deploy/compose`, after `make images-local`) adds Stalwart 0.11.8 (PostgreSQL database `stalwart`, blobs in SeaweedFS; SMTP on `localhost:2525`, IMAPS on `localhost:9930`, admin on `http://localhost:8084`), ClamAV and `concord-inbox` (admin `:9095`), and sets `CONCORD_INBOX_TOKEN` and `CONCORD_REPORTS_TOKEN` on the core. Stalwart relays outbound mail to `concord-smtp` with the dev seed key. The `stalwart` database is created by `initdb/02-stalwart.sql`, which PostgreSQL runs only on an empty volume: run `make compose-down` first if the stack was started before. Stalwart 0.11 does not call MTA hooks at RCPT, so unknown addresses on a route domain are accepted and then removed at DATA.

## 4. Repository map

The full layout is in [PLAN.md §2](../PLAN.md#2-monorepo-directory-blueprint-concord). The rule that matters most:

- `internal/core/**` is the Mail Core and may be imported only by `cmd/core`. Every other service reaches it through the generated ConnectRPC client in `gen/`. The linter enforces this ([ADR-013](./adr/ADR-013-separated-mail-core-and-api-first-contracts.md)).
- `internal/platform/**` is shared, boundary-safe library code.

## 5. Daily commands

| Task | Command |
| :--- | :--- |
| Regenerate code after editing `.proto` or `.sql` | `make generate` (CI fails if the result differs from what is committed) |
| Format and lint | `make fmt` · `make lint` |
| Unit tests | `make test` |
| Integration tests (containers) | `make test-integration` (no integration tests exist yet) |
| End-to-end tests against the compose stack | `make e2e` |
| Coverage with thresholds | `make cover` |
| Fuzz for 30 s per target | `make fuzz FUZZTIME=30s` |
| Build the developer documentation site | `make docs-site` (output in `dist/docs-site`) |

The pre-commit hook runs formatters and fast linters on changed files; the pre-push hook runs the unit tests.

### Tooling notes

- Run `go tool <name>` for buf, protoc plugins, sqlc, gofumpt, gocovmerge, go-test-coverage, and lefthook. Their versions live in `go.mod`; `ci.yml`'s `BUF_VERSION` must equal the buf version there.
- Some tools are pinned to the newest release that still builds with Go 1.26.0 (the tools module still declares go 1.26.10) and shares a dependency graph with the others (buf v1.72.0, go-test-coverage v2.19.0, lefthook v2.1.8, `github.com/sudorandom/protoc-gen-connect-openapi` v0.25.7). Upgrade them together and run `make generate lint test` afterwards.
- actionlint and gremlins conflict with the module's dependencies, so the Makefile runs them with `go run <pkg>@<version>`. markdownlint runs through `npx`.
- Every external tool is a Makefile variable you can override: `GOLANGCI_LINT`, `ACTIONLINT`, `MARKDOWNLINT`, `SQUAWK`, `KO`, `GREMLINS`. Example: `make lint GOLANGCI_LINT=$(go env GOPATH)/bin/golangci-lint`.
- `make generate` skips sqlc and `make lint` skips squawk until queries and migrations exist. `make mutation` skips packages that do not exist yet.
- `make images-local` and CI pass `./cmd/*` to ko, because ko does not expand `./cmd/...` into several main packages.
- `make images-local` skips the two console images, which need the web builds; `make console-images-local` builds both exports, stages them and builds those two images. `make dev` keeps using `pnpm dev` for the consoles.
- Coverage: `make test` writes `unit.cov`; `go tool go-test-coverage --config=.testcoverage.yml --profile=unit.cov` checks it. Paths in `.testcoverage.yml` are module-relative (`^gen/`, not the full import path).

## 6. Common changes

### Building the developer documentation site

`make docs-site` writes a static site to `dist/docs-site` (git-ignored). Open `dist/docs-site/index.html` in a browser: every link is relative, so no web server is needed (`python3 -m http.server -d dist/docs-site` works too). There is no Node toolchain: the generator is Go, in `internal/devtools/docsite`.

It reads four sources, so a new endpoint, RPC, tool or error reason appears without any docs edit:

| Source | Becomes |
| :--- | :--- |
| `internal/httpapi/openapi.json` | `rest/`: every operation with parameters, bodies, responses, authentication, plus all schemas |
| `proto/` (a `buf build` image, which keeps the comments) | `rpc/`: services, methods, messages, enums |
| the tool registry (`internal/tools`, built in process with no Mail Core) | `tools/`: scope, risk class, input and output schema of every tool |
| `internal/platform/reason` | `errors.html`: reason codes with HTTP, SMTP and Connect status, retry advice, fix |

The guides `docs/API.md`, `MCP_AND_TOOLS.md`, `SMTP.md` and `INTEGRATIONS.md` are rendered from Markdown; add another by listing it in `repositoryGuides` in `internal/devtools/docsite/cli.go`. All text is escaped; a guide cannot inject HTML.

`go test ./internal/devtools/docsite` checks that everything above is on the site, that every internal link and anchor resolves, that two builds are byte-identical, and compares a small fixture site with `testdata/golden/`. After an intended change to the HTML, run `go test ./internal/devtools/docsite -run Golden -update` and review the diff. CI builds the site on pull requests and publishes it from `main` ([CI_CD.md](./CI_CD.md#developer-documentation-site)).

### Add or change a Mail Core RPC

1. Edit `proto/concord/core/v1/*.proto`. Add fields; never renumber or remove (`buf breaking` blocks it).
2. `make generate`.
3. Implement the handler in `internal/core/<package>`; register it in `cmd/core`.
4. Add the caller's SPIFFE identity to the RPC's allow-list: the procedure's entry in `allowList` in `internal/core/workloadid/allowlist.go` names the workloads (service accounts) that call it. `TestEveryProcedureIsListed` fails until it does, and enforce mode refuses the call without it. A workload that is new to the core also goes into `authorizationPolicy.allowedServiceAccounts` of `deploy/charts/concord-core/values.yaml` (the Istio `AuthorizationPolicy`) and gets a `workloadToken` in its chart; `TestAllowListAgreesWithTheIstioAuthorizationPolicy` keeps the two lists equal.
5. If the RPC should be an agent tool, register it in `internal/tools` and refresh the golden schema files (`go test ./internal/tools -update`).

### Add a migration

1. `go run ./cmd/concordctl migrate create <name>` creates a goose file in `internal/core/store/postgres/migrations`.
2. Follow expand/contract: this release adds; a later release removes. Set `lock_timeout`, create indexes `CONCURRENTLY`, and never rewrite a large table in one statement. A concurrent index build runs without `lock_timeout` and first drops an invalid leftover of itself; `migrate up` fails while any index is invalid.
3. New tenant tables need `org_id`, an index on it, and the RLS policy in the same migration.
4. Number it above the highest migration on `develop` when the branch merges, not when it starts. goose refuses to apply a migration numbered below the database's current version, so a branch that lands after another branch's higher-numbered migrations would block the rollout. `scripts/check-migration-order.sh` (preflight and CI) fails such a branch and duplicate versions; renumber the files and rebase.
5. Add queries in `internal/core/store/postgres/queries/*.sql`, then `make generate`.

### Add a pre-send policy gate

Follow the [`deliverability` skill](../.claude/skills/deliverability/SKILL.md): add the gate in `internal/core/policy`, a stable reason code, its SMTP/HTTP/MCP mappings, table-driven tests for pass and fail, and a row in [DELIVERABILITY.md §2](./DELIVERABILITY.md#2-outbound-pre-send-policy-gates-blocking).

### Add a DNS provider

Customer DNS providers are libdns drivers behind `ports.DNSProviders` (ADR-016 addendum 2026-12-06):

1. Add a `Factory` in `internal/core/dnszone/libdnszone` (see `cloudflare.go`, `hetzner.go`): the credential fields (`ports.DNSCredentialField`, with the exact token permissions in the description), `New` building the libdns provider from validated credentials (inject the given `*http.Client` when the library allows it, and never fall back to environment variables or ambient cloud credentials), `Classify` mapping the library's errors to `model.DNSProviderErrorCode` without keeping their text, and a TXT codec when the provider quotes or splits values.
2. Run it through `porttest.RunDNSZoneClientSuite` against an `httptest` fake of the provider's API (see `fakes_test.go`); when the module cannot take an HTTP client (Route 53, DigitalOcean, Azure), run `porttest.RunDNSZoneClientSuiteWithLimits` over a fake libdns provider with the factory's own configuration, declare what the module cannot write (`UnwritableTypes`, `MaxTXTValueLength`) and read the module's source for ambient-credential fallbacks, `log.Fatal` and ID-only deletes first. Add classification and never-echo tests (credentials and provider text must not appear in errors).
3. Add the name to `dnsProviderNames` and `buildDNSProviders` (and to the list in `TestBuildDNSProviders`) in `internal/core/app/dnsproviders.go`, and document it in [DNS.md §2](./DNS.md#provider-api-libdns) and the `CONCORD_DNS_PROVIDERS` row above.
4. Allow the provider's API host in the core's egress policy.

## 7. Debugging

- **Trace a message:** copy the `message_id` into Grafana → Explore → Tempo. The trace covers intake, queue, worker, and KumoMTA.
- **Logs:** `make compose-logs` or Grafana → Loki, filtered by `service` and `trace_id`. Logs never contain subjects, bodies, or full recipient addresses; use IDs.
- **Database:** connect as `concord_app` and `SET app.current_org_id = '<uuid>'` to see what a tenant sees. Without it you see no rows; that is RLS working.
- **Health and metrics:** every service serves `/livez`, `/readyz`, and `/metrics` on `CONCORD_ADMIN_ADDR`. During shutdown `/readyz` reports `draining`.
- **Profiles (planned):** each service will expose `pprof` on the admin port (localhost only); Pyroscope collects them continuously in the cluster.

## 8. Pull requests

- Branch from `develop` and open the pull request against it ([GIT_FLOW.md](./GIT_FLOW.md)); title in Conventional Commits form (`feat(smtp): …`).
- Keep a PR to one logical change. Include tests; coverage thresholds are enforced.
- Architecture or tool changes need an ADR in the same PR.
- CI must be green; one approving review plus CODEOWNERS; the merge queue runs the e2e suite before merging.
