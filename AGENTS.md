# Rules for a build agent

These are the rules a change must meet so that its pull request is green in CI. The full
conventions are in `.claude/CLAUDE.md`, `CONTRIBUTING.md`, `.codespire` (the reviewer's rules) and
the package rules in `.claude/rules/`. Read the rule file for the package you change.

You cannot run the build or the tests here: there is no Go toolchain. CI runs them
(`.github/workflows/ci.yml`). So write the tests and the fragment with care.

## 1. Changelog fragment (CI job `changelog`)

- A change to any file that can reach the shipped binaries adds one NEW file
  `changelog.d/<type>-<slug>.md`. The rules are in `changelog.d/README.md`; read it first.
- Exempt (no fragment): `site/`, `docs/`, `tools/`, `techdebt/`, `marketing/`, `.github/`, `.claude/`,
  `.codespire.d/`, `changelog.d/`, root `*.md`, `**/*_test.go`. Everything else counts, also
  `scripts/`, `winres/`, `go.mod` and embedded TOML or shell files.
- `<type>` is `added`, `changed`, `deprecated`, `removed`, `fixed`, `security`, `internal` or `none`.
  `<slug>` starts with a letter or digit. Use the branch name.
- The six user-facing types start with exactly three lines: `---`, `headline: <text>`, `---`.
  The headline is at most 64 bytes, one sentence about the outcome, with no `"` and no `\`.
- `internal` and `none` have no headline. The body is bullets for users, with no heading and no `## [` line.
- Nothing a user would notice: add `changelog.d/none-<slug>.md`.
- Never edit `CHANGELOG.md` or `internal/changelog/highlights.txt`. The release writes them.

## 2. Tests

- Every change comes with tests in the same package (`_test.go`). A bug fix comes with a test that
  fails without the fix. Find and update the existing tests whose expectation your change alters.
- Guards that a new change often breaks:
  - `cmd/quil/mcp_tools_router_test.go` counts the MCP tools. A new tool changes that number and the
    count in `docs/mcp.md` and `.claude/CLAUDE.md`.
  - CI runs `go vet`, `go test -race`, the integration tag, and a Windows cross-compile with `go vet`.
    Code behind `//go:build windows` must compile too.
  - `web/`: CI runs `npm run check`, `npm test` and `npm run build`.
- A `.go` file must be gofmt-formatted. Platform code uses `//go:build`, one file per platform.
- Tests set `QUIL_HOME` to a temp dir. Code never hard-codes `~/.quil/`.

## 3. Issues, pull requests, commits

- The pull request title follows Conventional Commits (`fix(tui): …`, `feat(daemon): …`). The release
  reads it; a title without a type skips the release.
- Name an issue or pull request as `owner/repo#N` (`artyomsv/quil#123`), never a bare `#N`.
- Never put `close`, `closes`, `fix`, `fixes`, `resolve` or `resolves` before an issue number.
- Do not mention AI, an agent or a model as an author in commits or pull requests.

## 4. Docs travel with the change

A user-visible change updates its doc in the same change: MCP → `docs/mcp.md`, config key →
`docs/configuration.md`, keybinding → `docs/keybindings.md`, plugin field → `docs/plugin-reference.md`,
new feature → `docs/features.md`, ADR → `docs/architecture.md`.
