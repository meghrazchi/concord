# Contributing to Concord

Thanks for helping. This page is the short version; the details are in [docs/DEVELOPMENT.md](./docs/DEVELOPMENT.md).

## Before you start

- Read [CLAUDE.md](./CLAUDE.md) for the hard rules and [docs/DEVELOPMENT.md](./docs/DEVELOPMENT.md) to get a local stack running (`make setup && make dev`).
- For anything larger than a bug fix, open an issue first so the approach can be agreed.
- A change to architecture, a tool, or a public contract needs an ADR ([template](./docs/adr/TEMPLATE.md)) in the same pull request.
- **Security issues are not reported in public issues.** Follow [SECURITY.md](./SECURITY.md).

## Hard rules (CI enforces most of them)

1. Only `cmd/core` imports `internal/core/...`. Everything else calls the Mail Core through the generated client.
2. Every outbound message passes `internal/core/policy`. No bypass, no "internal" exception.
3. No personal data or secrets in logs, metrics, traces, test fixtures, or issue text.
4. Proto changes are backward compatible (`buf breaking`). Migrations are expand/contract and pass `squawk`.
5. Nothing is configured by hand: DNS in `deploy/dns`, infrastructure in `deploy/infra`, cluster state in `deploy/gitops`.

## Branches

Concord uses git flow ([docs/GIT_FLOW.md](./docs/GIT_FLOW.md)). Branch from `develop` as `feature/<scope>-<topic>`, `bugfix/<topic>`, `docs/<topic>`, `chore/<topic>`, or `ci/<topic>`, and open the pull request against `develop`. Only maintainers create `release/*` and `hotfix/*` branches. Add a line to `## [Unreleased]` in [CHANGELOG.md](./CHANGELOG.md) for any user-visible change.

## Pull requests

| Requirement | Detail |
| :--- | :--- |
| Title | Conventional Commits: `feat(smtp): …`, `fix(core): …`, `docs: …`. The changelog and version are generated from titles; `feat!:` or a `BREAKING CHANGE:` footer marks a breaking change |
| Size | One logical change. Split refactors from behaviour changes |
| Tests | New behaviour has tests. Coverage must stay at or above 85% overall and 95% in policy, tenancy, crypto, and SMTP packages ([docs/TESTING.md](./docs/TESTING.md)) |
| Local checks | `make lint test` passes (the pre-push hook runs it). Run `make generate` after editing `.proto` or `.sql` files and commit the result |
| Docs | Update the guide, runbook, or threat model that your change makes inaccurate, in the same pull request |
| Review | One approval plus the code owners for the paths you touched. The merge queue runs the end-to-end suite before merging |

Use the skills in [`.claude/skills/`](./.claude/skills/) as review checklists: `go-service` for any Go code, `security`, `scalability`, `observability`, and `deliverability` for anything on a send path, DNS, or templates.

## Commit signing and licensing

- Commits on `main` must be signed (GPG, SSH, or Sigstore `gitsign`).
- Concord is released under the [MIT License](./LICENSE). By opening a pull request you agree that your contribution is licensed under the same terms.
- New dependencies must have a licence compatible with MIT distribution (MIT, BSD, Apache-2.0, ISC, MPL-2.0). CI rejects AGPL, SSPL, and BUSL dependencies. Stalwart (AGPLv3) is not a dependency: it runs unmodified as a separate process and none of its code is linked into or copied into this repository.

## Conduct

Participation is governed by the [Code of Conduct](./CODE_OF_CONDUCT.md).
