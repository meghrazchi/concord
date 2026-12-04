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
- **Negative / Mitigations:** Bundle growth risk over time; enforced via CI bundle-size budgets (`< 90 KB` gzipped entry chunk).
