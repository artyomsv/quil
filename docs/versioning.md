# Versioning

Quil follows [Semantic Versioning](https://semver.org/) (SemVer).

## Version Format

`MAJOR.MINOR.PATCH` (e.g., `1.69.0`)

| Component | Incremented when |
|-----------|-----------------|
| **MAJOR** | Breaking changes to CLI, IPC protocol, or config format |
| **MINOR** | New features added in a backwards-compatible manner |
| **PATCH** | Backwards-compatible bug fixes |

## Automatic Version Bumps

Version bumps are determined automatically from **Conventional Commit** messages
on push to `master`:

| Commit prefix | Bump | Example |
|--------------|------|---------|
| `fix:`, `perf:` | Patch | `fix: resolve scroll sync issue` |
| `feat:` | Minor | `feat: add tab color cycling` |
| `!` before the colon of `feat`, `fix`, `perf` or `refactor`, with or without a scope (`feat!:`, `feat(ipc)!:`), or footer `BREAKING CHANGE:` | Major | `feat!: redesign IPC protocol` |
| `chore:`, `docs:`, `test:`, `ci:`, `style:`, `refactor:` | No bump | `docs: update README` |

If no bumpable commits are found since the last tag, no release is created.

## Version Sources

- **`VERSION`** file at repo root — single source of truth (e.g. `1.69.0`)
- **`cmd/quil/main.go`** and **`cmd/quild/main.go`** — build-time injection via `-ldflags "-X main.version=..."`
- **`CHANGELOG.md`** — written by the release workflow, never by hand
- **`changelog.d/`** — one fragment per PR, collected into `CHANGELOG.md` on release
- **Git tags** — `v1.69.0` format, created by the release workflow

## Release Process

1. Develop on a feature branch
2. Add a changelog fragment — `changelog.d/<type>-<slug>.md` (see
   [changelog.d/README.md](../changelog.d/README.md)). One file per PR, so two
   PRs open at once never touch the same path and never conflict.
3. Create a PR to `master` — CI runs tests + build, and requires the fragment
4. Merge PR — release workflow automatically:
   - Reads `VERSION`, analyzes commits, determines bump
   - Updates `VERSION`, promotes `changelog.d/*.md` into `CHANGELOG.md`, and
     deletes the consumed fragments
   - Commits `chore(release): vX.Y.Z`
   - Creates git tag `vX.Y.Z`
   - Cross-compiles binaries for five targets — Linux and macOS on amd64 +
     arm64, and Windows on amd64
   - Creates a GitHub Release with the changelog, SHA-256 checksums, and
     `.tar.gz` archives (`.zip` for Windows). The Windows archive also carries
     `quil-activate.exe`, the windowless notification click handler.

## Dry Run Mode

Both CI and Release workflows support manual triggering via `workflow_dispatch`
with a **dry_run** toggle:

- **CI (dry run):** Runs tests and build normally, logs a notice that it's a dry run.
- **Release (dry run):** Computes the version bump, builds binaries, extracts
  changelog — but **skips** the commit, tag, push, and release creation.
  Check the workflow logs to verify everything works correctly.

To trigger: Go to Actions → select workflow → "Run workflow" → check "Dry run".

## Manual Override

To force a specific version, edit the `VERSION` file directly before merging.
The release workflow will use whatever is in `VERSION` as the base for the next bump.
