# Session Archive and Sync

| Field | Value |
|-------|-------|
| Priority | — |
| Effort | Large (five phases, each useful alone) |
| Impact | High |
| Status | Phase 1 done (v1.106.0). Phase 2 in progress (artyomsv/quil#318): set-up behind a preview switch, no session is saved yet |
| Depends on | — |

## Problem

A Claude Code or Codex session is a file on one machine. If that machine dies, the
conversation, the pane that held it and every change nobody pushed die with it.

`quil --remote` does not solve this. It gives access to one machine from many places, and that
machine stays a single point of failure.

There is a smaller problem next to it. A pane that is not needed this week still runs an agent
and uses memory. Closing it frees the memory, but loses the pane's name, its notes and the
reminder of what the session was about.

## Goals

1. Continue a session on another PC, also when the first PC died without warning.
2. Archive a session on demand and restore it later, with or without sync.
3. Keep track of the repository, branch and worktree of each session, and save unpushed work.
4. Show what a session is about before it is restored.
5. Nobody but the user can read the stored data.

## Non-goals

- Live sync of one session that runs on two PCs at the same time.
- Sync of Claude or Codex login files. The user logs in on each PC.
- Restarting programs that the agent had started, such as a dev server.
- A Quil-hosted service. The user brings the storage.

## Decisions

| Topic | Decision |
|---|---|
| Default | Sync and summaries are off until the user turns them on |
| Local history while sync is on | Kept |
| Local history on archive, sync on | The local archive entry stays, as with sync off, so restore works without internet and a lost recovery key does not lose the session |
| Local history on archive, sync off | Moved to a local archive folder, because it is the only copy. On macOS copied, and the original kept: Quil cannot tell there who has it open |
| Storage | S3-compatible object storage |
| Encryption | On the PC, before upload |
| Code | Hidden git snapshot, never a push to the user's remote |
| Ignored files such as `.env` | Opt-in per repository, by name |
| Summary | Cheap model from the session's own provider by default; the user can select another |
| Summary schedule | Daily when the session changed, plus once on archive |
| Settings | `config.toml` and F1 → Settings, through the same settings table |

## User experience

### Turn on sync

`quil sync setup` (and the same steps from F1 → Settings → Sync):

1. Enter the storage endpoint, region, bucket, prefix, access key and secret key.
2. Quil tests the storage: write, read, conditional write, delete.
3. On the first PC, Quil creates a recovery key and shows it once. On another PC, the user
   enters the existing one.

The user must confirm that the recovery key is saved. **Without it nobody can open the data.**

### Archive a pane

**Archive** is in the pane's context menu and the command palette.

1. If the agent is busy, Quil offers to wait or cancel.
2. Quil updates the summary.
3. Quil stops the agent, so that the session file no longer changes.
4. Quil saves the session into the local archive, as in phase 1. With sync on, it also makes the
   final save to the storage and releases the session.
5. Quil verifies the local copy: it reads it back and compares it.
6. Quil removes the pane, then the agent's own session files. The local archive entry stays.

If the local copy fails, nothing is removed. The pane stays and can be resumed. If only the save to
the storage fails, the archive still completes, Quil says that the stored copy is older, and it tries
again later. A failed summary
does not stop an archive.

Archive never removes the worktree by default. It can offer to, through the existing
worktree-removal flow, only after the code snapshot is verified.

### Restore a session

`Ctrl+N` → **Restore session**. One list holds local archives and synced sessions:

```
<title> · <agent> · <repo> · <branch> · <PC name> · <last save> · <state>
```

The selected row shows its summary. Quil then shows the target folder, which the user can change,
and opens the pane with its old name and notes.

If another PC owns the session, Quil says which one and when it last saved. The user can cancel
or select **Take over**.

### Restore a dead PC

**Restore workspace from a PC** recreates its projects, tabs and panes. A session is downloaded
only when its pane is opened.

### Status

The pane shows one of: synced, waiting, failed, or owned by another PC. A failure that lasts is
reported in the notification sidebar. Sync must never fail silently: a backup that stopped a
month ago is worse than none.

## Configuration

What the preview reads today. `quil sync setup` writes it; see
[Configuration](../configuration.md#sync):

```toml
[sync]
enabled = false
endpoint = ""                 # S3-compatible endpoint URL
region = ""
bucket = ""
prefix = "quil"
session_interval = "1m"       # check for changed sessions; no effect until sessions are saved
```

Planned, and unknown to this version:

```toml
[sync]
code_snapshots = true
code_interval = "5m"          # check for changed code
max_file_mb = 25              # larger untracked files are skipped and reported

# One block for each repository that may sync ignored files.
[[sync.secret_files]]
repo = "github.com/example/project"
names = [".env", ".env.*"]

[summary]
enabled = false
provider = "session"          # "session", "claude" or "codex"
claude_model = "haiku"
codex_model = ""              # empty: the Codex default
interval = "24h"
max_per_day = 20              # sessions, most recently used first
```

The defaults are proposals. Measure them in phase 5 before they are fixed.

- In the `sync` group only `session_interval` will be editable, from the version that saves sessions:
  until then the row would change nothing, so it is not shown. `enabled` changes through set-up and
  `quil sync off`, and the storage values need the storage test. The browser's Settings page writes
  to the same table (`internal/config/settings.go`). The scalar `summary` settings are rows there too.
- The secret-file list needs its own small dialog, because the table holds single values only.
- Changes apply without a daemon restart. A hand edit of the TOML file applies at the next start.
- **The recovery key and the storage secret are never in `config.toml`** and never in the settings
  table, because the browser can read that table. They are in an owner-only file under
  `$QUIL_HOME`. An OS keyring can replace the file later.

## Technical approach

All work runs in the daemon that owns the pane. The TUI and the browser only send requests and
show state, so sync continues with no client attached.

### Session files

| Agent | Source | Notes |
|---|---|---|
| Claude Code | `<config dir>/projects/<escaped cwd>/<id>.jsonl` | `claudesessions.TranscriptPathIn` builds the path. A sibling `<id>/` directory, if present, is saved too |
| Codex | The rollout path that the `SessionStart` hook reports | Stored under `sessions/` in the Codex home |
| OpenCode | — | Later; it needs its own export |

- Files are read, never locked. A save ends at the last complete line.
- The files mostly grow at the end, so only the new part is uploaded, as small pieces that are joined later.
  A file that was rewritten is uploaded again.
- An agent can change its session id (`/clear`, `/resume`). The new id is a new session with its own
  entry, and the old one stays.
- Claude groups sessions by folder. Restore writes the file under the escaped form of the **new**
  folder (`claudesessions.EscapeCWD`). It does not rewrite paths inside the conversation; the first
  prompt can tell the agent the new path.

### Storage layout

```
<prefix>/v1/key                       proves that the recovery key is the right one
<prefix>/v1/heads/<entry>             the encrypted manifest of one session
<prefix>/v1/pieces/<entry>/<random>   encrypted pieces, never changed after upload
<prefix>/pcs/<pc>                     phase 4: encrypted list of a PC's projects, tabs and panes
```

- There is one entry for each session, not for each pane. `/clear` starts a new session and so a new
  entry; the old one stays and can be opened. `<entry>` is a keyed hash of the agent and the session
  id, so each PC finds it without a table.
- The manifest holds: agent, session id, title, pane name, notes, summary, repository, branch,
  owner PC, a sequence number that goes up on each write, time, and the pieces with their hashes.
- Pieces are uploaded first and the manifest last. A PC that dies during an upload leaves the
  previous version intact.
- Piece names are random and never used twice. A piece is deleted only after the owner has written a
  manifest that retires it, and after a grace period.
- The 5 newest versions from before a rewritten session file are kept.

### Ownership

There is no lock with a timeout, because a sleeping laptop would lose it and then return.

- The manifest names the owner and its sequence number, and is replaced only with a conditional write
  (`If-Match`). Take-over writes a new owner.
- When the old PC returns, its write is refused. It stops uploads for that session and tells the
  user. Its local file is kept, so nothing written there is lost.
- Setup refuses storage without conditional writes, because without them two PCs can overwrite
  each other.
- A stopped upload does not stop an agent that still runs on the old PC. Quil offers to close that
  pane; it does not close it by itself.

### Encryption

Use a reviewed format, [age](https://age-encryption.org), rather than a design of our own. This is
a new dependency; see [ADR-38](../architecture.md).

- The provider still sees object sizes, times and counts.
- Encryption does not prove that data is current. The provider could return an old version. Each PC
  remembers the highest sequence number it saw and refuses a lower one.
- Restored data is untrusted input: refuse absolute paths, `..`, links and names that are invalid
  on this OS, and write only inside the selected folder.

### Code snapshots

Triggers: the interval, the end of an agent turn, and archive. An unchanged tree does nothing.

1. Read the repository, branch, HEAD and upstream. Strip any credentials from the remote URL
   before it is stored.
2. Copy the index to a temporary file and add the tracked and untracked files there
   (`GIT_INDEX_FILE`). The user's index, branch and stash do not change.
3. Write a tree and a commit from it.
4. Make a git bundle with the commits that the remote does not have, plus that commit.
5. Encrypt and upload.

Notes:

- The new objects stay unreferenced in the user's repository until git cleans them. A separate
  object directory avoids that and is preferred.
- Two panes in one worktree share one snapshot.
- A repository with no remote needs a full bundle. Quil warns about the size.
- "The remote has it" comes from the local tracking refs and can be out of date. If the base commit
  is missing at restore, Quil reports it and keeps the bundle.
- Git filters and hooks from the repository must not run code that the user did not expect. Use the
  same care as `internal/gitworktree/statussafe.go`.
- Not in the first version: submodules, Git LFS content, the difference between staged and
  unstaged changes.

Restore finds an existing clone by its remote, or clones it, then creates a **new worktree**. It
never writes over an existing one.

### Secret files

- Off by default, on per repository, and matched by name. Quil never saves all ignored files:
  that would include dependencies and build output.
- The first upload shows the exact file list and asks for approval. A new match asks again.
- Restore asks before it replaces an existing file.
- Old versions still hold deleted secrets until they expire. The UI must say so and offer
  **Delete old versions**.

### Summaries

Contents: goal, done, open work and next step, decisions, main files. Quil adds the repository and
branch itself, because it knows them.

**Update method**

1. Read the stored bookmark: the last message that was summarized.
2. Take only the newer messages, and cut long tool output.
3. If they do not fit in one request, split them between messages, summarize each part, then join.
4. Store the new summary, the part summaries and the new bookmark.

Details fade when a summary is repeatedly summarized. Quil therefore keeps the part summaries and
rebuilds the main summary from them from time to time. If the bookmark is gone because the file was
rewritten, it starts again from the beginning.

**How it runs**

- It uses the installed CLI and the user's login: `claude -p` or `codex exec`. No API key is needed.
- It must leave no session behind: `--no-session-persistence` for Claude, `--ephemeral` for Codex.
- The conversation is untrusted text and can contain instructions. The run gets no tools
  (`--tools ""`), no MCP servers and no user hooks, and starts in an empty folder. Codex runs in its
  read-only sandbox.
- One run at a time, with a timeout and the daily limit. A run missed while the PC was off happens
  after the next start.

**Privacy:** the default provider already received this conversation. If the user selects a different
one, Quil says that the conversation goes to a new company.

**Failure:** the entry shows its title and last user message instead.

## Phases

| Phase | Contents | Result for the user |
|---|---|---|
| 1 | Local archive, restore list, Claude and Codex | Free memory and find sessions again. **No protection from a dead PC** |
| 2 | S3, encryption, ownership, session sync | Continue a conversation on another PC |
| 3 | Code snapshots and secret files | Unpushed work survives too |
| 4 | Restore a full workspace | Replace a dead PC |
| 5 | Summaries | Know what a session is about |

Phase 1 defines the archive entry and its manifest. Phase 2 keeps the storage in its own package
(`internal/objstore`), and a download becomes a local archive entry, so the restore of phase 1 stays
as it is.

Until phase 3, archive must warn when the worktree has unpushed work, and must not offer to remove it.

## Check before building

Each item can change the design:

1. **Mostly answered.** Does `claude --resume` accept a session file that was moved to a different
   folder and OS? Yes for the folder; see the results below. A move between two real PCs is untested.
2. **Mostly answered.** Does `codex resume <id>` find a copied rollout file, or does it also need
   Codex's local database? The file is enough. A move between two real PCs is untested.
3. Do both accept a session from an older or newer version of the CLI?
4. Do the likely storage providers support conditional writes?
5. How large are real sessions, and how much data does one day create?
6. Does Claude's 30-day cleanup remove a restored old file? If so, set the file time at restore.

### Results, 2026-12-25 (macOS, Claude Code 2.1.358, codex-cli 0.163.0)

Short test sessions, resumed non-interactively (`claude -p --resume`,
`codex exec resume`).

| Case | Result |
|---|---|
| Claude: file moved to another folder's project directory | Resumed, recalled the test word |
| Claude: same, with a new id and every `cwd` changed to `C:\work\app` | Resumed, recalled the test word |
| Claude: file left in the old project directory, resumed by id from a new folder | Also resumed. New messages went to the **old** file |
| Codex: rollout copied under a new id into an empty `CODEX_HOME` | Session found and the new prompt appended to the file. The model call failed (401, no login there) |
| Codex: rollout under a new id, original deleted, every `cwd` changed to `C:\work\app`, resumed from another folder | Resumed, recalled the test word |
| Codex: same, for a session whose word came from a shell command's output | Resumed, recalled the test word |
| Codex: control, `CODEX_HOME` without the file | `no rollout found` |

What this means:

- Do not derive a session's file path from the pane's folder alone. Use the path the hook reports,
  because Claude can continue a session in another folder's directory.
- Still to test: a real Windows file, long sessions, Claude sessions with tool calls, and the
  interactive resume lists.
- Claude also keeps a `memory/` directory for each project folder. Decide if sync includes it.

## Tests

- **Crash safety:** stop at every step of archive and upload; the previous copy must still open and
  the local history must still exist.
- **Ownership:** two daemons, one store, take-over, then the first one returns.
- **Paths:** Windows to macOS and back, long paths, non-ASCII names.
- **Git:** the user's index, branch and stash are identical before and after a snapshot.
- **Hostile data:** changed pieces, an old manifest, `..` in names.
- **Secrets:** no key, storage secret or file content in any log, IPC reply or settings response.

## Not in the first version

- Panes in a Docker or `sbx` sandbox: their session files are in other places.
- Panes on a remote host: that host's own daemon must sync them.
- OpenCode.

## Open questions

1. Is a synced folder (Syncthing, OneDrive) needed as a second storage type? It has no conditional
   writes, so ownership could not be guaranteed.
2. Must a team or company be able to turn sync off for a machine?
3. When does an archived entry expire: never, or after a time that the user selects?

## Documents to update when this ships

`docs/configuration.md`, `docs/features.md`, `docs/security.md`, the list of network connections in
`docs/code-signing.md`, and an ADR in `docs/architecture.md`.
