---
paths: ["changelog.d/**", ".github/workflows/**", "scripts/promote-changelog.sh", ".goreleaser.yml", "internal/changelog/**", "scripts/install.sh"]
---

# Changelog fragments, release and CI

## Fragments
- A fragment is written for a user: what changed for them, and for a fix what was wrong before. It does not describe internals (that is `internal-*`).
- A user-facing change is never filed as `none-*`.
- The `headline:` states the outcome, not the mechanism ("Option+Shift shortcuts work again on macOS", not "fix chord parsing").
- No `## [` heading inside a fragment.

## Workflows
- The changelog gate in `ci.yml` and the payload gate in `release.yml` use the same denylist; a change to one changes the other in the same PR.
- The fragment-name grammar lives only in `scripts/promote-changelog.sh`; workflows call it (`--filter-names`, `--validate`, `--check`), never re-implement it.
- The release commit names every generated file explicitly (`CHANGELOG.md`, `VERSION`, `internal/changelog/highlights.txt`), and stages `changelog.d` with a path-scoped `git add -A -- changelog.d`. A new generated file must be added to that list.
- `uses:` references in `ci.yml`, `release.yml` and `codeql.yml` are pinned to a full commit SHA with a version comment.
- A new `actions/checkout` that does not need to push sets `persist-credentials: false`.
- Windows-only sources that CI must still type-check are added to the "cross-compile and vet Windows-only sources" step.
- Release notes are extracted by a sed range ending at the next `## [`; do not change `CHANGELOG.md`'s `## [Unreleased]` anchor.
