# ADR-007: Lightweight Mobile-First React 19 (Vite PWA) + Tailwind CSS + MJML

- **Status:** Accepted
- **Date:** 2026-12-04

## Context

Concord needs a single unified web application serving both **mobile/desktop Webmail Inbox** users and **B2B Admin Console** users (DNS setup, RBAC, visual email template builder, campaign scheduling, analytics) while staying fast (`< 85 KB` initial JS) and mobile-compatible without running a separate Node.js SSR server cluster.

## Decision

Build `web/` as a **React 19 + Vite + TypeScript + Tailwind CSS Progressive Web App (PWA)** compiled to static assets, paired with **MJML + Sandboxed Liquid** for responsive email template compilation:

- Route-level code splitting ensures mobile Webmail Inbox users download `< 85 KB` gzipped JS and never load the heavy drag-and-drop template studio unless navigating to `/console/templates/edit`.
- Uses React's rich ecosystem for the visual drag-and-drop MJML block editor while keeping deployment 100% static (Cloudflare CDN or embedded in `concord-api`).

## Alternatives Considered

- **Next.js SSR:** Adds an extra Node.js runtime tier to secure, scale, and monitor with minimal benefit for an authenticated app shell.
- **Go `templ` + HTMX:** Ultra-tiny initial payload, but significantly harder to build an ergonomic visual drag-and-drop email builder and offline-capable mobile webmail client.

## Consequences

- **Positive:** Zero Node.js production servers; installable offline-capable mobile PWA; rich drag-and-drop template authoring outputting battle-tested responsive MJML HTML for Outlook, Gmail, and Apple Mail.
- **Negative / Mitigations:** Bundle growth risk over time; enforced via CI bundle-size budgets (`< 90 KB` gzipped entry chunk; raised to 150 KB by the [2026-12-16 addendum](#addendum-2026-12-16-the-consoles-use-nextjs-as-a-static-export)).

## Addendum (2026-12-15): how templates are compiled and rendered

The decision above names MJML and sandboxed Liquid; PLAN.md named `mrml`. What is built (`internal/core/template`, `TemplateService`):

- **MJML engine: [`Boostport/mjml-go`](https://github.com/Boostport/mjml-go) (Apache-2.0).** It runs the reference MJML 4 compiler as WebAssembly inside [wazero](https://wazero.io), a pure-Go runtime: no cgo, no Node.js, nothing to install in the image. `mrml` has no maintained pure-Go distribution (it is Rust: it would need cgo or a WASM build of our own), and a hand-rolled compiler would drift from the MJML that editors and Outlook tests target. The cost is a start-up compile of the module (a second or two), so only `cmd/core` links `internal/core/template/mjmlwasm`; the rest of the code sees the `ports.MJMLCompiler` port and tests use a fake. The compiler call cannot be interrupted, so the adapter runs it under a timeout (5 s), a concurrency limit (4), a source size limit (256 KiB), a nesting limit and a refusal of `<mj-include>` (no file access). The licence is permissive and passes the CI licence policy. If `mrml` gains a maintained WASM or Go build, the port lets us swap it without touching the domain.
- **Liquid: [`osteele/liquid`](https://github.com/osteele/liquid) (MIT), per-render engine.** Tags `include` and `render` are removed, so templates cannot read files or other templates. A static pass over the library's own tokenizer allows only known tags and ranges with literal bounds, caps loop nesting at 2 and collections at 500 items, and derives the required variables. At run time a guard wraps every standard filter to charge a filter-call budget, check the deadline and cap the size of string and array results (so `append`, `split` and `join` cannot double a value without bound); the writer caps the output at 1 MiB; a render timeout of 2 s applies. HTML parts are auto-escaped (`safe` opts out; `escape` is then a no-op to avoid double escaping). Variables are plain JSON, at most 16 KiB, with identifier-like names.
- **After rendering,** `<script>` and `javascript:`, `vbscript:` and non-image `data:` links are refused and the subject is reduced to one line, so a variable cannot inject a header or active content.
- **Lint reuses the policy.** Previews score the rendered draft with `policy.Engine.LintContent` (built into a MIME by `message.DraftMIME`); there is no second scorer. Findings are warnings.
- **Sends go through the normal path.** `SendMessage` renders the published version (`template.Service.RenderForSend`) before composing the message, so every policy gate, quota and audit applies unchanged; the idempotency hash covers the slug and variables.

The visual drag-and-drop editor of the web console is not built; this addendum covers the server side only.

## Addendum (2026-12-16): the organization console's menus

**Built (2026-12-16, `web/`) as far as the API goes; the rest is design.** The menus, the role table and the settings pages below are implemented (`web/src/lib/menu.ts`, tested against this table). Pages for areas without an API (senders, the audit log, credits, SSO, the IP allowlist, DMARC reports) show "not available yet". The staff console is a separate app (`web-staff/`, see the addendum below). This is the decision for the console's menus. They follow the categories of common email admin consoles (Google Workspace, Microsoft 365, Mailgun):

| Menu | What it holds |
| :--- | :--- |
| Overview | Sending status, usage and open problems. |
| Domains | Domains, DNS records and provider connections. |
| Senders | Sender addresses and identities. |
| Users and mailboxes | Hosted mailboxes, aliases and shared mailboxes. |
| Team and roles | Members and their roles. |
| API keys and SMTP | API keys, SMTP credentials and mailbox app passwords. |
| Webhooks | Endpoints, signing secrets and delivery history. |
| Templates | Templates and versions. |
| Contacts and audiences | Contacts, audiences, segments and imports. |
| Campaigns | Campaigns and schedules. |
| Deliverability | Suppressions, reputation and DMARC reports. |
| Security | MFA, passkeys, SSO, sessions and the IP allowlist. |
| Compliance and privacy | Retention, export, erasure and the audit log, which includes staff access and staff overrides ([ADR-026](./ADR-026-platform-admin-plane-and-abuse-desk.md)). |
| Billing and usage | The plan, usage, the credit balance and its read-only ledger ([ADR-027 addendum](./ADR-027-usage-metering-and-billing-boundary.md#addendum-2026-12-16-credits-and-gift-credits)), and the Stripe customer portal. |
| Integrations | DNS providers and MCP or agent access. |

**Menus by role.** Each menu is shown according to the member's role scopes. `●` means the menu is shown with write access where the page has any, `○` read only, and an empty cell means hidden.

| Menu | owner | admin | developer | marketer | mailbox_user |
| :--- | :---: | :---: | :---: | :---: | :---: |
| Overview | ● | ● | ● | ● | |
| Domains | ● | ● | ● | | |
| Senders | ● | ● | ● | | |
| Users and mailboxes | ● | ● | | | |
| Team and roles | ● | ● | | | |
| API keys and SMTP | ● | ● | ● | | |
| Webhooks | ● | ● | ● | | |
| Templates | ● | ● | ● | ● | |
| Contacts and audiences | ● | ● | | ● | |
| Campaigns | ● | ● | | ● | |
| Deliverability | ● | ● | ○ | ○ | |
| Security | ● | ● | | | ● (own account) |
| Compliance and privacy | ● | ● | | | |
| Billing and usage | ● | ● | | | |
| Integrations | ● | ● | ● | | |
| Own mailbox | | | | | ● |

The `owner` sees every menu. The `admin` sees every menu and can do everything except delete the organization, which only the `owner` can do. The `mailbox_user` sees only their own mailbox and their own security settings.

**Hiding a menu is convenience.** The Mail Core enforces the scopes on every call, so a hidden menu is not a protection and a visible one grants nothing.

**Settings pages render from the catalog** ([ADR-032](./ADR-032-settings-catalog-defaults-and-layered-overrides.md)): a page lists the settings of its category with their effective value, source, range and whether the member may change it. A new setting appears without UI work. A value set by a staff override is shown as such, read-only.

## Addendum (2026-12-16): the consoles use Next.js as a static export

**Built (2026-12-16); the console session calls the `/v1` API on the console host ([API.md](../API.md#the-console-session)).** `web/` is a Next.js 16 static export (`next build --webpack`, no middleware, server actions, API routes, ISR or image optimizer). CSP with script hashes and Trusted Types, Subresource Integrity, the sandboxed message viewer, the service worker for static assets only, axe in CI and Lighthouse are in place. The staff console is built the same way as a second app, `web-staff/` (2026-12-17): its own static export, so its code never ships in the customer bundle and it can be served from its own origin behind Zero Trust, with the same CSP, Trusted Types and Subresource Integrity, its own CI job (`web-staff`) and its own size budget and baseline (`web-staff/size-baseline.json`, 150 KB gzipped for the largest page, measured about 149 KB; Lighthouse performance 100). This addendum **replaces Vite as the build tool** of the Decision above. The React 19, Tailwind, PWA and MJML parts stand.

**Decision.** The organization console with webmail and the staff console ([ADR-026](./ADR-026-platform-admin-plane-and-abuse-desk.md)) are built with Next.js (App Router) and React 19 with `output: 'export'`. The build produces plain files that the edge serves. Every data call goes to the Go API. There is no Node server in production.

- **Not available, so not used:** middleware, server actions, server-side rendering, API routes, ISR and the image optimization server. Images use a build-time step or are unoptimized.
- **Security.**
  - Passkey MFA for sign-in.
  - Sessions in `HttpOnly`, `Secure`, `SameSite=Strict` cookies; no tokens in `localStorage` or `sessionStorage`.
  - A strict CSP with script hashes produced at build time, no `unsafe-inline` and no `unsafe-eval`.
  - Trusted Types.
  - No third-party scripts, and Subresource Integrity where possible.
  - The staff console is on its own origin behind Zero Trust.
- **Performance.** Route-based code splitting and the PWA service worker stay. The exit criteria: entry under **150 KB gzipped** and Lighthouse at least 95, measured on the first page. This replaces the 90 KB of the Decision above (recorded 2026-12-16): React 19 and the Next.js client alone are about 130 KB gzipped, so 90 KB cannot be met with Next.js. The console measured about 146 KB. CI fails over 150 KB and on growth past the recorded baseline (`web/size-baseline.json`), so the number cannot rise unnoticed below the budget. axe WCAG 2.2 AA in CI is unchanged.

**Rejected: Next.js with a Node server.** It adds a server that holds sessions and a larger attack surface. The 2025 middleware authorization bypass and the React Server Components remote code execution affected that mode. A static export has neither.

**Consequences.** Whatever needs a server (session checks, redirects by role) is done by the Go API and by the client. The console's menus and settings pages already follow that ([addendum above](#addendum-2026-12-16-the-organization-consoles-menus)).

## Addendum (2026-12-22): serving the static exports in the cluster

**Decision.** A small Go file server serves each export, built with ko like every other service: the same base image, SBOM, cosign signature and Kyverno admission. The export is baked into the image through ko's data directory (`kodata/`, found at run time through `KO_DATA_PATH`), so an image is exactly one build of the console and its header file. There is one implementation, `internal/consoleserver`, and two thin binaries: `cmd/console` (organization console and webmail, `web/`) and `cmd/staff-console` (staff console, `web-staff/`), each with its chart and its image. The API stays a separate service.

- **Routing.** On the console host the ingress sends `/console/v1`, `/v1`, `/jmap`, `/oauth` and `/.well-known/oauth-authorization-server` to concord-api (`ingress.consolePaths` of its chart) and every other path to `concord-console`; Traefik prefers the longer prefix. The staff console has no ingress: only the Zero Trust connector reaches `concord-staff-console` (its NetworkPolicy admits that connector and nothing else, as for `concord-api --role=admin`), and the connector sends `/admin/v1` to the admin workload and everything else to the file server.
- **What the server guarantees.** It reads the whole export into memory at start and serves only the files in it (no traversal, no directory listing, no dotfiles). It sends the headers of the build's `csp/headers.json` exactly (the viewer's own set on the message viewer), `text/x-component` for the `.txt` route payloads, immutable caching for `/_next/static/`, revalidation for everything else, gzip when the client accepts it, and a relative `308` to the trailing-slash route that keeps the URL fragment of e-mailed links. It refuses to start on an incomplete export, so a build that skipped the web step fails loudly and never ships an empty console.

**Rejected: embedding the exports in concord-api.** Every console change would redeploy the API (canary, analysis, the whole release path of the service that carries the send intake), and the Go build would depend on the Node build. Separate images keep the API's release independent of the interface.

**Rejected: nginx.** It is a second server type to patch, scan and sign outside the Go toolchain, with its own base image and configuration language, for a job that is a few hundred lines of Go that are unit-tested here.

**Consequences.** CI and the release build the exports once (`scripts/stage-console-kodata.sh`) before ko runs, and a console change is a new image of one of the two file servers only. Headers and the page hashes of one build always travel together, because they live in one image.
