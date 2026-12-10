# Concord Documentation

Start with the [project README](../README.md) for what Concord is, then use this index.

## Understand the system

| Document | Read it for |
| :--- | :--- |
| [ARCHITECTURE.md](../ARCHITECTURE.md) | Services, the Mail Core boundary, data paths, failure behaviour, sizing |
| [PLAN.md](../PLAN.md) | Technology stack, repository layout, database schema, contracts, roadmap, launch checklist, risks |
| [SECURITY_AND_OBSERVABILITY.md](../SECURITY_AND_OBSERVABILITY.md) | Email protocol security, platform security, telemetry, SLOs |
| [THREAT_MODEL.md](./THREAT_MODEL.md) | Assets, attackers, threats, and the control and test for each |
| [adr/](./adr/README.md) | Why each tool and design was chosen (30 decision records) |
| [GLOSSARY.md](./GLOSSARY.md) | Email and platform terms |
| [BRAND.md](./BRAND.md) | Logo files, colours (`#F59E0B` → `#FDE047`), favicon and PWA icons |

## Use the product

| Document | Read it for |
| :--- | :--- |
| [API.md](./API.md) | REST conventions, sending, webhooks, sandbox |
| [INTEGRATIONS.md](./INTEGRATIONS.md) | Choosing REST, SMTP, MCP, or tool calling; SDK, webhook verification, examples |
| [SMTP.md](./SMTP.md) | SMTP submission settings, headers, reply codes |
| [MCP_AND_TOOLS.md](./MCP_AND_TOOLS.md) | Connecting AI agents, the tool catalog, the safety model |
| [INBOX.md](./INBOX.md) | Mailboxes, inbound pipeline, webmail, search, migration |
| [MAILBOX_IMPORT.md](./MAILBOX_IMPORT.md) | Moving a mailbox from Gmail, Microsoft 365 or any IMAP server with `concordctl mailbox import` |
| [DNS.md](./DNS.md) | Records for platform and customer domains, DKIM rotation |
| [DELIVERABILITY.md](./DELIVERABILITY.md) | How mail stays out of spam, in all three directions |

## Build it

| Document | Read it for |
| :--- | :--- |
| [DEVELOPMENT.md](./DEVELOPMENT.md) | Local setup, daily commands, how to make common changes |
| [TESTING.md](./TESTING.md) | Test layers, coverage policy, linting |
| [CI_CD.md](./CI_CD.md) | Workflows, required checks, releases |
| [GIT_FLOW.md](./GIT_FLOW.md) | Branching model, versioning, changelog, release and hotfix steps |
| [CONTRIBUTING.md](../CONTRIBUTING.md) | Pull request rules |
| [`.claude/skills/`](../.claude/skills/) | Review checklists: scalability, security, observability, deliverability, Go conventions |

## Run it

| Document | Read it for |
| :--- | :--- |
| [DEPLOYMENT.md](./DEPLOYMENT.md) | Environments, Kubernetes layout, rollouts, migrations, secrets |
| [OPERATIONS.md](./OPERATIONS.md) | On-call, incidents, backups and disaster recovery, upgrades, capacity |
| [runbooks/](./runbooks/README.md) | Step-by-step response for each alert, bootstrap record, postmortem template |

## Policies

| Document | Read it for |
| :--- | :--- |
| [COMPLIANCE.md](./COMPLIANCE.md) | Privacy, retention, anti-spam law, abuse desk |
| [SLA.md](./SLA.md) | Availability commitments, credits, support (draft) |
| [legal/](./legal/README.md) | Drafts: Acceptable Use Policy, Privacy Policy, Terms, DPA, sub-processors |
| [SECURITY.md](../SECURITY.md) | How to report a vulnerability |
