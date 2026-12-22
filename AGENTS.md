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
  `.codespire.d/`, `changelog.d/`, root `*.md`, `**/*_test.go`, and these root files: `VERSION`,
  `LICENSE`, `NOTICE`, `Makefile`, `package-lock.json`, `.gitignore`, `.gitattributes`, `.editorconfig`,
  `.dockerignore`, `.codespire` (`ROOT_FILES` in `ci.yml`). Everything else counts, also
  `scripts/`, `winres/`, `go.mod` and embedded TOML or shell files.
- `<type>` is `added`, `changed`, `deprecated`, `removed`, `fixed`, `security`, `internal` or `none`.
  `<slug>` starts with an ASCII letter or digit, then has only ASCII letters, digits, `.`, `_` or `-`.
  Make it from the branch name: drop the `fix/` or `feat/` prefix and replace every other character
  that is not allowed with `-`. Then remove each leading character that is not an ASCII letter or
  digit. If nothing is left, or the file is already there, choose another slug, for example
  `cors-config-2`. The name always ends in `.md`. Branch `fix/cors-config` gives
  `changelog.d/fixed-cors-config.md`. A `/` in the slug makes a subdirectory, and CI refuses it.
- The six user-facing types start with exactly three lines: `---`, `headline: <text>`, `---`.
  The headline is at most 64 bytes, one sentence about the outcome, with no `"`, no `\` and no control
  character (a tab is one).
- `internal` and `none` have no headline. The body is bullets for users, with no heading and no `## [` line.
- Nothing a user would notice: add `changelog.d/none-<slug>.md`.
- Never edit `CHANGELOG.md` or `internal/changelog/highlights.txt`. The release writes them.

## 2. Tests

- Every behavior change comes with tests in the suite of the part you change. Go: a `_test.go` file in
  the same package. `web/`: a `*.test.ts` file beside the source, or a spec in `web/e2e/` for behavior
  that needs a browser. A bug fix comes with a test that fails without the fix. Find and
  update the existing tests whose expectation your change alters.
- Guards that a new change often breaks:
  - `cmd/quil/mcp_tools_router_test.go` counts the MCP tools. A new tool changes that number and
    every written count. Run `git grep -nw <old count> -- docs site/src .claude` and change each line
    about the MCP tools (the words differ: "36 tools", "36 total", "36 registered tools"). Leave
    `docs/plans/` and `docs/superpowers/` as they are: they are history. The count is also
    in a heading of `docs/mcp.md` (`## The N tools`), so update each link to
    `#the-N-tools` in `docs/mcp.md` and `site/src/data/`. A stale link fails the CI job `site`.
  - CI runs `go vet`, `go test -race`, the integration tag, and a Windows cross-compile with `go vet`.
    Code behind `//go:build windows` must compile too.
  - `web/`: CI runs `npm run check`, `npm test` and `npm run build`.
- A `.go` file must be gofmt-formatted. Platform code uses `//go:build`, one file per platform.
- Tests set `QUIL_HOME` to a temp dir. Code never hard-codes `~/.quil/`.

## 3. Issues, pull requests, commits

- The pull request title follows Conventional Commits (`fix(tui): …`, `feat(daemon): …`). It
  becomes the squash commit subject, and the release reads the subjects since the last tag. Only `feat`
  (minor), `fix` and `perf` (patch) or a breaking change (major) start a release. With `refactor`,
  `chore`, `docs`, `test`, `ci` or no type, the change waits for a later release. So use `feat` for a
  new feature and `fix` for a bug fix. The rules are in `docs/versioning.md`.
- A breaking change (CLI, IPC protocol, config format) puts `!` before the colon of a `feat`, `fix`,
  `perf` or `refactor` title: `feat(ipc)!: …`. Also start a line of the pull request description with
  `BREAKING CHANGE: <what breaks>`; the description becomes the squash commit body. The release reads
  either one as a major version, so never start a line with those words for another reason.
- Name an issue or pull request as `owner/repo#N` (`artyomsv/quil#123`), never a bare `#N`.
- Never put `close`, `closes`, `fix`, `fixes`, `resolve` or `resolves` before an issue number.
- Do not mention AI, an agent or a model as an author in commits or pull requests.

## 4. Docs travel with the change

A user-visible change updates its doc in the same change: MCP → `docs/mcp.md`, config key →
`docs/configuration.md`, keybinding → `docs/keybindings.md`, plugin field → `docs/plugin-reference.md`,
new feature → `docs/features.md`, ADR → `docs/architecture.md`.
