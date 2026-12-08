## What & why

<!-- Link the issue / ADR. Title must follow Conventional Commits (feat:, fix:, …).
     Target `develop` (feature/bugfix/chore branches) or `main` (release/X.Y.Z, hotfix/X.Y.Z only). See docs/GIT_FLOW.md. -->

## Checklist

- [ ] Tests added/updated (unit, plus integration or e2e if behavior crosses a boundary)
- [ ] No Mail Core boundary violations (adapters call core via ConnectRPC only)
- [ ] Proto changes are backward compatible (`buf breaking` green) or a new version package is added
- [ ] Migrations are expand/contract and squawk-clean
- [ ] Metrics/traces/logs added for new paths; no PII in logs
- [ ] Security: input validated, authz scope checked, secrets not logged
- [ ] Deliverability impact considered (new send path → passes `internal/core/policy`)
- [ ] Docs/ADR updated if architecture or tooling changed
- [ ] A `changelog.d/` fragment added for user-visible changes (never edit `CHANGELOG.md` directly)
