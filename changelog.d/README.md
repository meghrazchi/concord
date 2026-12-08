# Changelog fragments

Each change adds one file here instead of editing `CHANGELOG.md`, so branches
merged in parallel never conflict on the changelog.

- Name: `<short-topic>.<type>.md`, for example `smtp-proxy-protocol.added.md`.
  `<type>` is one of `added`, `changed`, `deprecated`, `removed`, `fixed`,
  `security` (the Keep a Changelog sections).
- Content: one or more Markdown bullet points (`- ...`), written for the
  people who run or integrate with Concord.
- A change that fits several sections adds one file per section.

The release branch runs `scripts/changelog-release.sh X.Y.Z`, which moves
every fragment into the `[X.Y.Z]` section of `CHANGELOG.md` and deletes the
fragments. `scripts/check-changelog.sh` (preflight and CI) rejects badly named
or empty fragments and new lines under `[Unreleased]` in `CHANGELOG.md`.
