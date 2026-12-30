# Configuration

Quil reads `~/.quil/config.toml` (or `$QUIL_HOME/config.toml` when `QUIL_HOME` is set) at startup. Every section is optional — missing keys use the defaults shown below. Edit and save; some settings live-apply on next launch.

## Table of contents

- [File location](#file-location)
- [`[daemon]`](#daemon)
- [`[ghost_buffer]`](#ghost_buffer)
- [`[logging]`](#logging)
- [`[ui]`](#ui)
- [`[mcp]`](#mcp)
- [`[notification]`](#notification)
- [`[overlay]`](#overlay)
- [`[reconnect]`](#reconnect)
- [`[update]`](#update)
- [`[[destinations]]`](#destinations)
- [`[listener]`](#listener)
- [`[sync]`](#sync) — preview
- [`[keybindings]`](#keybindings) — legacy, migrated to `bindings.toml`
- [`bindings.toml`](#bindingstoml)
- [Per-plugin instances](#per-plugin-instances)
- [How edits get persisted](#how-edits-get-persisted)

## File location

| Variable | Resolves to | Notes |
|---|---|---|
| (default) | `~/.quil/config.toml` | Standard install |
| `$QUIL_HOME=/path/to/dir` | `$QUIL_HOME/config.toml` | Dev mode and `quil-dev` builds |

The file is created with `0600` permissions on first save and only your user can read it.

## Full default config

```toml
[daemon]
snapshot_interval = "30s"
auto_start = true
warm_shell_pool_size = 1
pr_status = true

[ghost_buffer]
max_lines = 500
dimmed = true

[logging]
level = "info"            # debug, info, warn, error
max_size_mb = 5           # rotate quild.log / quil.log when file exceeds this size (MB)
max_files = 10            # number of timestamped rotation archives to keep

[ui]
tab_dock = "top"
theme = "default"           # reserved — no presets ship; Quil follows your terminal (OSC 10/11)
mouse_scroll_lines = 3
page_scroll_lines = 0           # 0 = half-page (dynamic) — terminal pane scrollback
log_viewer_page_lines = 40      # Alt+Up/Alt+Down jump in F1 → log viewer
scrollback_lines = 0            # per-pane scrollback depth; 0 = adaptive to pane count
show_disclaimer = true          # welcome dialog on startup
copy_on_select = false          # copy a mouse selection as soon as it is made
sidebar_open = false            # project sidebar starts collapsed
sidebar_width = 22              # project sidebar width — reserves layout width; NOT [notification]'s
unfocused_dim_enabled = true    # fade the frame while the window is unfocused
unfocused_dim = 0.6             # how far it fades — 0.01 to 0.9

[mcp]
highlight_duration = "10s"      # border flash duration when AI touches a pane

[notification]
sidebar_width = 30              # notification OVERLAY width (draws over panes) — not [ui]'s
max_events = 200                # ring-buffer cap (per daemon, both sidebar and MCP)

[notification.hooks]
claude = "default"              # "default" | "verbose" | "off"
opencode = "default"            # same
codex = "default"               # same

[notification.desktop]
enabled = true                  # OS toasts; Windows only, needs `quil notify setup`
blocked = true                  # toast when a pane parks waiting on you
done = true                     # toast when a turn finishes while you are away
cooldown = "5s"                 # per-pane floor against a runaway loop

[notification.events]
agent_turn = true               # "Working on…" / "Reply ready"
agent_blocked = true            # permission prompts, "waiting for your input", bell
agent_subagent = true           # subagent and task start/stop
agent_session = true            # session end, compaction
process = true                  # a process exited or failed
pane = true                     # a pane was closed, pinned, or marked for deletion
mcp = true                      # an MCP agent drove a pane
system = true                   # input blocked, worktree ready, unrecognised events
commands = false                # every shell command (OSC 133)
idle = false                    # a pane went quiet

[overlay]
idle_timeout_minutes = 5        # destroy a hidden lazygit overlay after this long; 0 disables
max_live = 5                    # cap live overlays across all tabs; 0 disables

[reconnect]
max_delay = "5m"                # longest wait between automatic reconnects (30s–1h)
max_attempts = 0                # stop retrying a remote host after N failures; 0 = never

[update]
check = true                    # Daily check for new releases
auto = true                     # Download and stage in background

[listener]
tcp = ""                        # off; e.g. "127.0.0.1:7878" — loopback only

[sync]                          # preview; written by `quil sync setup`
enabled = false
endpoint = ""
region = ""
bucket = ""
prefix = "quil"
session_interval = "1m"         # no effect yet: no session is saved

# Extra daemons to attach beside the local one. Optional and omitted by
# default; one table per host. See [[destinations]] below.
# [[destinations]]
# name = "gpu box"
# dest = "gpu01"

[keybindings]
quit = "ctrl+q"
new_tab = "ctrl+t"
close_pane = "ctrl+w"
close_tab = "alt+w"
split_horizontal = "alt+shift+h"
split_vertical = "alt+shift+v"
pane_left = "alt+left"
pane_right = "alt+right"
pane_up = "alt+up"
pane_down = "alt+down"
next_pane = ""                  # unbound by default — use directional Alt+Arrow
prev_pane = ""
rename_tab = "f2"
rename_pane = "alt+f2,alt+shift+r"   # macOS users: alt+shift+r is the reliable form
cycle_tab_color = "alt+c"
scroll_page_up = "alt+pgup"
scroll_page_down = "alt+pgdown"
paste = "ctrl+v"
focus_pane = "ctrl+e"
notification_toggle = "alt+n"   # show / focus / hide the notification sidebar
notification_focus = "f3"       # jump focus to the sidebar (alt path when alt+n misbehaves)
mute_pane = "alt+m"             # toggle notification mute for the active pane
restart_pane = "alt+r"          # kill + respawn the active pane's process (AI sessions resume)
toggle_eager = "alt+shift+e"    # toggle eager restore; eager panes respawn on restart, others load lazily
go_back = "alt+backspace"       # pane history back (after jumping via sidebar Enter)
notes_toggle = "alt+e"          # toggle pane notes editor
toggle_lazygit = "alt+g"        # toggle lazygit overlay for the repo at the active pane's CWD
toggle_hunk = "alt+d"           # toggle hunk diff-review overlay for the same repo
toggle_wrap = "alt+shift+w"     # AI-pane preview: switch left-edge crop (default) <-> soft-wrap
redraw = "alt+shift+l"          # force full screen repaint (clears rendering artifacts)
new_project = "alt+shift+n"
project_picker = "alt+p"        # fuzzy-find and switch project
project_toggle = "alt+o"        # bounce between the two most recent projects
attention_queue = "alt+shift+a" # oldest pane waiting on you, across every project
sidebar_toggle = "alt+shift+s"  # collapse/expand the PROJECT sidebar (not the notification one)
```

## `[daemon]`

| Key | Type | Default | What it does |
|---|---|---|---|
| `snapshot_interval` | duration | `"30s"` | Periodic safety-net write of `workspace.json` + ghost buffers. Event-driven snapshots (pane create/destroy, etc.) still fire 500 ms after the trigger. |
| `auto_start` | bool | `true` | The TUI auto-starts `quild --background` when it can't find an existing daemon. Set `false` if you manage `quild` yourself (systemd, launchd, etc.) — the TUI will error instead of auto-spawning. |
| `warm_shell_pool_size` | int | `1` | Number of pre-spawned shells kept in a pool for faster Ctrl+N; capped at `8`, and `0` or negative values disable pooling. |
| `master_grace_minutes` | int | `3` | With two or more Quil windows attached to this daemon (see [Multi-client sync](features.md#multi-client-sync)), how long the size master's slot is kept after its *connection* drops (not a normal quit) before another attached window takes over. Clamped to `0`–`60`; `0` means no grace — the next window is elected immediately. Only matters while another window is still attached; a lone window relaunching always takes over at once. |
| `pr_status` | bool | `true` | Show each pane's pull request number and status on a row under its sidebar git row (see [Project sidebar](features.md#project-sidebar)). The daemon runs `gh pr view` for the pane's branch once when the branch changes and then every 2 minutes, backing off to every 30 minutes while GitHub does not answer. Needs `gh` installed and logged in on the machine the daemon runs on; without it there is simply no PR row. A checkout with no GitHub remote (only GitLab, Bitbucket, Codeberg, Azure DevOps, Gitea or sourcehut, or no remote) is never asked about; the remotes are re-read every ten minutes. `false`: `gh` is never run. Read at daemon start. |

## `[ghost_buffer]`

The "ghost buffer" is the rendered preview Quil shows immediately on reconnect, before the actual shell has caught up.

| Key | Type | Default | What it does |
|---|---|---|---|
| `max_lines` | int | `500` | Lines per pane retained in the on-disk ghost buffer (`~/.quil/buffers/<pane-id>.buf`). Larger = better restore fidelity, more disk. |
| `dimmed` | bool | `true` | While the pane is showing ghost (not yet receiving live output), render the border muted with a `restored` label. First live output clears the flag. |

**Lazy restore:** On daemon restart only the active tab's panes spawn immediately. Panes in other tabs are deferred — their workspace model and ghost buffer history are available at once, but the child process is not started until the tab is first opened. Mark a pane as "eager" (`Alt+Shift+E`, config key `toggle_eager`) to force it to spawn immediately regardless of which tab is active. Eager panes are marked with `●` on the tab label.

## `[logging]`

| Key | Type | Default | What it does |
|---|---|---|---|
| `level` | string | `"info"` | One of `debug`, `info`, `warn`, `error`. `debug` traces clipboard pipeline, per-key handlers, image-paste decoding, MCP IPC. Apply-on-next-launch only. |
| `max_size_mb` | int | `5` | Per-file rotation threshold. When `quil.log` or `quild.log` would exceed this size the file is rotated to a timestamped archive (`stem-YYYYMMDD-HHMMSS.log`) and a fresh base file is opened. |
| `max_files` | int | `10` | How many timestamped rotation archives to keep per log file. Older archives are pruned by modification time. |

## `[ui]`

| Key | Type | Default | What it does |
|---|---|---|---|
| `tab_dock` | string | `"top"` | Where the tab bar sits. (Currently only `top` is implemented.) |
| `theme` | string | `"default"` | Reserved for future theming; nothing reads it today. Quil ships no colour presets on purpose — it asks the terminal for its real foreground and background (OSC 10/11) and renders against those, so it inherits your terminal theme instead of competing with it. |
| `mouse_scroll_lines` | int | `3` | Lines per mouse-wheel notch in pane scrollback. |
| `page_scroll_lines` | int | `0` | Lines per `Alt+PgUp` / `Alt+PgDown`. `0` = half the pane height (dynamic). |
| `log_viewer_page_lines` | int | `40` | `Alt+Up` / `Alt+Down` jump distance in the F1 log viewer. |
| `scrollback_lines` | int | `0` (adaptive) | Lines of scrollback each pane keeps. **Multiplies by pane count** — every pane holds its own terminal emulator whether or not you are looking at it, so a 37-pane workspace at the default measured ~1.1 GB of client memory. Lower it if you run many panes on a memory-tight machine. `0` (unset) selects the **adaptive default**: a workspace-wide budget of 100 000 lines spread across your panes, so ten panes or fewer are unchanged at 10 000 each, 41 panes get about 2 400, and 2 000 is the floor — bounding memory should not make a pane useless. An adapted depth is written to the log once, naming this setting as the override. A value you set yourself always wins and is never adapted; values above `1000000` are clamped, since the setting that exists to *reduce* memory should not be able to exhaust it through a typo. Depth is fixed when a pane is **created** — the terminal emulator cannot release scrollback it has already retained — so a change takes effect on the next launch. Editable without touching this file: **F1 → Settings → Scrollback lines**. |
| `show_disclaimer` | bool | `true` | Display the welcome dialog with a tip on startup. The `Don't show again` button flips this to `false`. |
| `copy_on_select` | bool | `false` | Copy a mouse selection to the clipboard as soon as it is made, as most terminals do: on releasing a drag in panes, the notes editor and the read-only viewer, and on a double- or triple-click in panes and the notes editor. A click whose pointer never leaves the cell it was pressed in is still a click, and copies nothing. Keyboard selections (`Shift+Arrow`) still copy with `Enter`. With it on, right-click on a pane drops a selection it already copied and opens the context menu; any other selection (a keyboard one, or one in notes mode) right-click still copies, and in the notes editor and the viewer, which have no menu, right-click copies as before. Off by default so the select-then-right-click-or-`Enter` gesture is unchanged. Editable without touching this file: **F1 → Settings → Copy on select**, which applies immediately. |
| `sidebar_open` | bool | `false` | Whether the **project** sidebar starts expanded. Closed by default so existing installs keep their pane geometry unchanged. `Alt+Shift+S` flips it, and the setting persists. |
| `sidebar_width` | int | `22` | Width of the **project** sidebar. Unlike the notification sidebar this reserves real layout width — panes are narrower by exactly this many columns while it is open, and toggling it resizes every pane's PTY. Clamped against the terminal width, so an oversized value cannot push the pane area off screen. Editable without touching this file: **F1 → Settings → Sidebar width** (the one Settings row that applies immediately rather than on next launch), or **drag the sidebar's right edge** with the mouse. Both persist here. A drag will not take the strip below 12 columns — collapsing it entirely is what `Alt+Shift+S` is for, and a strip dragged to nothing would leave no edge to grab it back by. |
| `unfocused_dim_enabled` | bool | `true` | Whether the frame fades at all while the terminal **window** does not have focus. This is the off switch; `unfocused_dim` below is how far it fades. They are separate keys so that switching the effect off **preserves** your level — turn it back on and you return to the level you chose, not the default. Editable without touching this file: **F1 → Settings → Unfocused dim**, or the command palette (`Alt+Shift+P`, search "dim"). Both apply immediately — no restart. A config file written before this key existed keeps dimming, since an absent key falls back to the default `true`. |
| `unfocused_dim` | float | `0.6` | How far the whole frame fades toward the terminal background while the window is unfocused — panes, tab bar, sidebar, borders and status bar alike. It exists so that typing into a window that only *looks* focused is visible before the first keystroke lands. `0` disables it, which is what a config predating `unfocused_dim_enabled` used to say; values above `0.9` are clamped, because a full blend renders an empty rectangle that is indistinguishable from a crashed TUI, and a negative value (which would blend the wrong way) is treated as `0`. Only the colours change — the text, the layout and every cell width are identical, so nothing shifts when focus comes and goes. Quil asks your terminal for its real default foreground and background (OSC 10/11) and fades toward those, so the result follows your theme rather than assuming black. **The 16 ANSI and 256 palette colours are the exception**: there is no way to query them, so they are resolved against the standard xterm values, and on a heavily-themed terminal a palette colour will shift slightly in hue on blur rather than only fading. A terminal that does not implement focus reporting (DEC 1004) never dims at all, since it never reports losing focus. Editable without touching this file: **F1 → Settings → Unfocused dim level** (any value from `0.01` to `0.9` — the dialog refuses anything it could not display back to you at two decimals, since a level it renders as `0.00` is one you could never re-enter), or the command palette's three presets — subtle `0.30`, normal `0.60`, strong `0.85`. Both apply immediately — no restart. |

> **Two different `sidebar_width` keys.** This one (`[ui]`, default `22`) is the
> project sidebar on the **left**, which reserves layout width. The one in
> [`[notification]`](#notification) (default `30`) is the notification overlay on
> the **right**, which draws over the pane area and resizes nothing. They are
> independent settings in different sections.

## `[mcp]`

| Key | Type | Default | What it does |
|---|---|---|---|
| `highlight_duration` | duration | `"10s"` | When the AI interacts with a pane via MCP, its border flashes orange for this duration. `"0s"` disables. See [MCP visual indicator](mcp.md#visual-mcp-activity-indicator). |

## `[notification]`

| Key | Type | Default | What it does |
|---|---|---|---|
| `sidebar_width` | int | `30` | Width of the notification sidebar overlay (`Alt+N`). Distinct from [`[ui] sidebar_width`](#ui), which sizes the project sidebar on the left. The sidebar draws over the right edge of the pane area — panes keep their size (no PTY resize) and the covered columns reappear when it closes. Values below ~25 truncate event titles and excerpts heavily. |
| `max_events` | int | `200` | Ring-buffer cap for the daemon's notification queue. The sidebar and MCP `get_notifications` both read from this queue. Each event is bounded to ≤ 4 KiB `Message` + ≤ 1 KiB per `Data` value (`_quil_truncated` flag set when truncated). |

### `[notification.hooks]`

Hook-driven notifications surface structured events from Claude Code, OpenCode and Codex (permission asks, retries, "reply ready", file edits, …) instead of guessing from the PTY byte stream. The daemon writes the resolved tier to the hook script's environment via `QUIL_HOOK_MODE` at pane spawn so the script can branch on it.

| Key | Type | Default | What it does |
|---|---|---|---|
| `claude` | string | `"default"` | Tier for Claude Code panes. `"default"` forwards SessionEnd, UserPromptSubmit, Notification, PermissionRequest, Stop, StopFailure, PreCompact, PostCompact, SubagentStart/Stop, TaskCreated/TaskCompleted, plus a throttled PreToolUse heartbeat — at most one event per pane per 15 s of silence, used only to keep the work indicator honest on turns no user prompt began, and never shown as a card. `"verbose"` is reserved for the full per-tool-call PreToolUse/PostToolUse stream (one card per tool call — useful for debugging, noisy in normal use). `"off"` disables hook event forwarding entirely; Quil falls back to the legacy PTY-byte idle heuristic. |
| `opencode` | string | `"default"` | Tier for OpenCode panes. `"default"` forwards session.idle/error/compacted, session.status retry only, file.edited batched 1 s, permission.ask, experimental.session.compacting. `"verbose"` adds tool.execute.before/after. `"off"` disables hook event forwarding. |
| `codex` | string | `"default"` | Tier for Codex panes. `"default"` forwards SessionEnd, UserPromptSubmit, PermissionRequest, Stop, PreCompact/PostCompact, SubagentStart/Stop and the same throttled PreToolUse heartbeat Claude has. `"verbose"` is currently identical to `"default"`. `"off"` disables hook event forwarding; session-id tracking stays on so restore still works. |

The hook events flow through a JSONL spool (`~/.quil/events/<paneID>.jsonl`) that the daemon polls every 200 ms. Truncated on daemon start (no replay of stale events); deleted on pane destroy.

### `[notification.desktop]`

Operating-system toasts raised from the same attention states the project sidebar marks. **Windows only** — macOS and Linux have no transport that supports click-to-route, so nothing is faked there and the Settings row reads `unsupported`.

| Key | Type | Default | What it does |
|---|---|---|---|
| `enabled` | bool | `true` | Master switch. Defaults **on**, and that does not make registration implicit: a toast still needs the Start Menu shortcut and `quil://` handler that `quil notify setup` writes. The flag says "I want these"; setup is the gate. |
| `blocked` | bool | `true` | Toast when a pane parks waiting on you — the ▲ state in the project sidebar. |
| `done` | bool | `true` | Toast when a turn finishes while you were away — the ✓ state. Never fires for the pane you are looking at. |
| `cooldown` | duration | `"5s"` | Per-pane floor against a runaway agent, NOT a batching window. Duplicates are already prevented three other ways — a toast fires only on a state change, a pane showing a toast cannot get a second, and the pane on screen never toasts — so a long cooldown only suppresses genuinely new events you have already dealt with. A malformed or non-positive value falls back to the default rather than disabling the limit. |

**When a toast fires:** whenever the pane needing attention is one you are *not* looking at. The only pane that never toasts is the active pane of the active tab of the active project while the terminal has focus. Another tab, another project, or another application all qualify — which is the point, since Quil exists to run agents in workspaces you are not currently watching.

There is no `require_blur` key. An earlier build had one gating toasts on the whole terminal being unfocused; it made the feature silent for exactly its main case, and because `config.Save` writes the whole struct it persisted to disk where it disabled toasts with no error and no log. If your `config.toml` still carries the line it is now ignored and can be deleted.

All three are editable at **F1 → Settings → Notifications**, which applies immediately — no restart. `enabled` reports registration *state* rather than the flag, so it reads `on (run notify setup)` on a machine where the flag is on but nothing is registered. `blocked` and `done` used to be reachable only by editing this file.

**Setup is explicit and reversible.** `quil notify setup` writes exactly two things, both user-scope with no admin rights, and prints them:

- `%APPDATA%\Microsoft\Windows\Start Menu\Programs\Quil.lnk` — carries the AppUserModelID Windows requires before it will display a toast from an unpackaged executable, and supplies the toast's name and icon.
- `HKCU\Software\Classes\quil` — the `quil://` protocol handler that makes a toast clickable.

`quil notify setup --remove` deletes both. `quil notify status` reports what is registered and what the config says; `quil notify test` sends one self-labelled canary toast.

Dev builds use a separate namespace throughout (`quil-dev://`, AUMID `artyomsv.quil.dev`, `Quil (dev).lnk`) so a dev instance can never overwrite a production registration — these artifacts live outside `QUIL_HOME` and are the one thing dev isolation does not get for free.

`quil notify setup` displays a verification toast and reports whether it actually appeared, so success is observed rather than assumed.

**Clicking a toast can only move your cursor.** The `quil://` handler parses the URI, validates the pane id, and writes it to a per-PID named pipe that the running TUI reads — there is deliberately no path from a registered URI to spawning a pane, sending input, or running a command, because a registered scheme is invokable by any local process. Inline toast action buttons are refused for that reason rather than merely deferred.

### `[notification.events]`

Selects which kinds of event the sidebar shows. Every key is a boolean, and all
of them are editable at **F1 → Settings → Notifications**, which applies each
change immediately.

| Key | Default | What it covers |
|---|---|---|
| `agent_turn` | `true` | `Working on: …`, `Reply ready`, a turn killed by an API error, OpenCode's session idle/error |
| `agent_blocked` | `true` | Permission prompts, "Claude is waiting for your input", the terminal bell |
| `agent_subagent` | `true` | Subagent and task start/stop. Its own group because a run with five parallel subagents produces ten cards |
| `agent_session` | `true` | Session end, compaction start and finish |
| `process` | `true` | A process exited or failed |
| `pane` | `true` | A pane was closed, pinned for attention, or marked for deletion |
| `mcp` | `true` | An MCP agent typed into or restarted a pane. One card per pane per 30 s |
| `system` | `true` | Input blocked, worktree ready — **and every event type this build does not recognise** |
| `commands` | `false` | Every shell command you run (needs shell integration) |
| `idle` | `false` | A pane went quiet |

**Why `commands` and `idle` default off.** Both describe machine state rather
than news. `idle` fires for every quiet pane every 30 seconds for as long as the
pane exists; `commands` fires on every shell command. The event queue merges
repeats and moves the merged card back to the top, so left on, these two
permanently occupy the handful of rows the sidebar can draw and push real events
below the fold. A production workspace showed eight of twelve visible cards as
`Output idle`, with repeat counts past 2400.

**Hiding a group does not stop the event.** MCP agents reading
`get_notifications` and `watch_notifications` still receive everything — an
agent polling for "has this pane gone quiet" wants exactly the events a human
does not. The filter is a display preference on your client alone.

**Unrecognised types are shown, not hidden.** They are treated as `system`, so a
newer daemon paired with an older client surfaces its new events rather than
dropping them silently. That matters because one client attaches to remote
daemons whose version it does not control.

Press `a` in the focused sidebar to reveal everything for a moment without
changing any of these.

## `[overlay]`

Bounds the overlay pane — the Alt+G lazygit, Alt+D hunk and Alt+Shift+F yazi views share one slot per tab. Pressing the same key again (or switching away and back) only *hides* it — the process keeps running; only quitting the tool itself (`q`) or one of these two limits reclaims it.

| Key | Type | Default | What it does |
|---|---|---|---|
| `idle_timeout_minutes` | int | `5` | Destroy an overlay that has been hidden for at least this long. `0` disables idle eviction — a hidden overlay then runs until the tool quits on its own or its tab is destroyed. Clamped to at most `525600` (one year); a negative value reads as `0`. |
| `max_live` | int | `5` | Cap on overlays live across all tabs at once. Opening one past the cap evicts the least recently **shown** overlay (not the oldest one created) to make room. `0` disables the cap. |

Both keys are also editable at **F1 → Settings**, which pushes the change to the running daemon immediately — no restart needed.

"Hidden" means no attached client has the overlay on screen. With two clients on one daemon, an overlay one of them is displaying is not reclaimed because the other switched tabs.

The daemon seeds both values from its **own** config at startup, so a daemon with no client attached still reclaims overlays on its own terms. A connected client then pushes its values to every daemon it is attached to, which overrides that daemon's `[overlay]` section for as long as the client is attached — so against a remote daemon it is the client's settings that govern, and if several clients disagree the last one to push wins.

## `[reconnect]`

How the TUI retries a daemon whose connection dropped. Every retry to a remote
host is a full ssh login, so these two keys trade "back as soon as possible"
against "not too many logins".

```toml
[reconnect]
max_delay = "10m"     # wait up to 10 minutes between attempts
max_attempts = 30     # and stop after 30 failures in a row
```

| Key | Default | Description |
|-----|---------|-------------|
| `max_delay` | `"5m"` | The longest wait between two automatic attempts. A Go duration such as `"90s"`, `"5m"` or `"1h"`, from `30s` to `1h`. The wait starts at half a second and doubles with each attempt (at most 30 s for the first four attempts) until it reaches this value; from then on every wait is this value, with up to half of it taken off at random. With the default it is reached at about the eleventh attempt, with `"45s"` at the eighth. Applies to every reconnect the TUI runs. |
| `max_attempts` | `0` | After this many failed attempts in a row, Quil stops retrying that **remote** host. `0` never stops. |

When `max_attempts` is reached the host's link **parks**: the project row shows
`⚡`, the banner reads `stopped, r retries` followed by
`gave up after N attempts — last error: …`, and nothing is dialled until you
act. Typing into the client is not blocked. Press `r` on the host (or use
**Reconnect now** in its context menu) to dial it once; if that dial also
fails, the link parks again at once, because the limit is still reached. A
successful reconnect resets the count. A link that drops again less than 30
seconds after it came back continues its count rather than starting over.

Notes:

- A value Quil cannot use does not stop the TUI from starting. An unreadable
  `max_delay` falls back to `5m`, one outside `30s`–`1h` is clamped to the
  nearest bound, and a negative `max_attempts` reads as `0`. Each correction is
  written to `quil.log`.
- Both are read when the TUI starts; restart the TUI after changing them. They
  are also editable in F1 → Settings and on the browser's Settings page.
- The **local** daemon keeps its own fixed limit: its connection parks after 4
  failed attempts, whatever `max_attempts` says.
- The MCP bridge (`quil mcp`) has its own retry for remote hosts (one attempt
  per 30 s, when a tool needs the host) and does not read this table.
- Resuming a host after a pause of 10 minutes or more (see
  [`paused`](#destinations)) restarts its retries from the fast curve, so a
  host you just switched back on is not left waiting at the `max_delay`
  plateau. A shorter pause keeps its place.

## `[update]`

Automatic update checking and staging.

| Key | Default | Description |
|-----|---------|-------------|
| `check` | `true` | Daily check for new releases (one unauthenticated GET to `api.github.com`). Set `false` to disable the daily background check. F1 → About → "Check for updates" / "Update now" still contacts GitHub on demand regardless of this setting. |
| `auto` | `true` | Download and stage new releases in the background once a check finds one. The update applies at the next `quil` launch after a single `[Y/n]` confirmation. Set `false` for notify-only (the daily check still runs; nothing downloads until you trigger it from About). |

A pending update shows as `↑ v<version>` in the status bar (`ready` once
staged), in F1 → About, and once per version as a startup dialog. Dev and
debug builds never self-update (the pipeline is compiled out via a build-time
flag, since a self-update would strip the dev/debug ldflags baked into those
binaries) — see `./scripts/dev.sh build`. Installs in non-writable locations
(package managers) also never self-update; those show the release page URL
instead.

## `[[destinations]]`

Extra daemons to attach at launch, alongside the local one. Each destination's
projects appear in the same sidebar as the local ones, and each keeps its own
tabs, panes and agent state.

```toml
[[destinations]]
name = "gpu box"
dest = "gpu01"

[[destinations]]
name = "prod"
dest = "prod-jump"        # an ~/.ssh/config Host alias works too
```

| Key | Default | Description |
|-----|---------|-------------|
| `dest` | — | Required. Passed to `ssh` **verbatim**, so an `~/.ssh/config` `Host` alias keeps its `HostName`, `Port`, `User` and `ProxyJump`. This is also the routing key Quil uses internally, so it must be unique. |
| `name` | the `dest` | Label shown in launch warnings and in the reconnect banner. Useful when `dest` is a bare IP. |
| `paused` | `false` | Written by the sidebar's **Pause reconnecting** / **Resume reconnecting**. A paused host is not dialled at launch and is not redialled when its connection drops; its projects show offline until you resume it or press `r` on it. A successful reconnect clears it. It is written only while the host is down: pausing a connected host takes effect for this session and is saved if the connection then drops. The host you started with `--remote` is paused for the session only. Resuming after a pause of 10 minutes or more restarts the host's retries from the fast curve (see [`[reconnect]`](#reconnect)). |

Each host needs `quil` installed and reachable over ssh — run
`quil remote setup <dest>` once per host; it records the absolute path under
`[remote.hosts.<dest>]` so attaching works even when the non-interactive `PATH`
cannot see the install directory.

Notes:

- Hosts are dialled **in parallel and non-interactively**, so a host that is
  switched off delays startup by one connect timeout at most and never blocks on
  an ssh prompt. Accept a new host's key with one manual `ssh <dest>` (or
  `quil remote setup <dest>`) before adding it here.
- A host that is unreachable at launch is reported on stderr and skipped —
  the client still starts with everything else. Relaunch once the host is back.
- A host whose daemon version does not match this client is skipped with an
  explanation in `quil.log`; run `quil remote setup <dest>` to upgrade it.
- `quil --remote <host>` **ignores this list**. That mode means "drive that one
  machine", so it attaches to that host alone and to no local daemon.

## `[listener]`

| Key | Default | Meaning |
|---|---|---|
| `tcp` | `""` (off) | Token-authenticated TCP listener. A bare port (`"7878"`) or a loopback `host:port` (`127.0.0.1`, `[::1]`, `localhost`). Any other host, and `":7878"`, are refused: the daemon logs why and starts the unix socket only. Requires the audit log and token store to open. Reach it from another machine with `ssh -L`. Read at daemon start — restart the daemon after changing it. See [Security](security.md). |

## `[sync]`

**Preview.** The storage for encrypted session sync. This version sets the storage up and
tests it; **it saves no sessions yet**, also with `enabled = true`. The command that writes
this section is off unless `QUIL_SYNC_PREVIEW=1` is set.

Run `quil sync setup` in a normal terminal window. It shows your recovery key, so it refuses to
run in a Quil pane: what a pane shows is sent to all connected clients and saved on disk. Quil
cannot see this when you use ssh in a pane to reach another computer and run the command there,
so do not do that. `quil sync status` and `quil sync off` run anywhere.

When a disk does not confirm the change (some network disks), `quil sync setup` and `quil sync off`
say so and exit with 1. The change is made all the same, but a power cut could undo it, so check
with `quil sync status` after one. After such a set-up, keep the recovery key.

| Key | Default | Meaning |
|---|---|---|
| `enabled` | `false` | Whether sync is set up and on. `quil sync setup` turns it on, `quil sync off` turns it off. |
| `endpoint` | `""` | Address of the S3-compatible storage, such as `https://s3.example.com`. `http://` is accepted only for an address on this computer or in a private network, and set-up asks first. |
| `region` | `""` | Region of the bucket. Empty: Quil asks the storage. |
| `bucket` | `""` | The bucket. It must exist. |
| `prefix` | `"quil"` | The folder in the bucket. |
| `session_interval` | `"1m"` | How often Quil will look for changed sessions, `30s` or more. It has no effect yet, so it is not in the settings lists either. |

Do not enter these values by hand. `quil sync setup` tests the storage first and saves the
address together with its keys. After a change by hand the keys no longer belong to the
address, and `quil sync status` tells you to run the set-up again. The recovery key and the
storage keys are never in this file: they are in `$QUIL_HOME/sync/`, readable only by you.

## `[keybindings]`

> **This table is legacy.** Keybindings now live in `~/.quil/bindings.toml`, keyed by
> action ID. On first launch after upgrading, this table is migrated there — only
> settings that differ from the shipped defaults are carried across — and it is no
> longer read afterwards. It is still written to `config.toml` for one release so that
> rolling back to an older Quil finds your keys. See [`bindings.toml`](#bindingstoml)
> below and [Keybindings](keybindings.md#customizing-keybindings).

Every binding accepts a Bubble Tea key string. Common forms:

- Single key — `enter`, `tab`, `escape`, `space`, `f1` … `f12`
- Modified — `ctrl+a`, `alt+left`, `shift+tab`, `ctrl+shift+up`, `alt+shift+v`
- Multiple bindings — comma-separate them in the same field, e.g. `rename_pane = "alt+f2,alt+shift+r"`. Quil tries each binding for a match. Useful when a default binding is unreliable on a specific platform (macOS in particular intercepts most F-keys unless "Use F1, F2, etc. keys as standard function keys" is enabled).
- Empty string — explicitly unbind (e.g., `next_pane = ""`)

Multiple modifiers stack with `+` (no spaces). Mouse buttons are not bindable here — mouse events route through Bubble Tea's mouse subsystem.

### Spelling rules

Quil normalizes what you write before matching it, so several spellings of the same chord are equivalent:

- **Modifier names fold and reorder.** `Ctrl+Shift+A`, `shift+ctrl+a` and `ctrl+shift+a` are one chord. Quil echoes it back as `ctrl+shift+a` in F1 → Shortcuts.
- **Named keys fold and alias.** `escape`/`esc`, `pageup`/`pgup`, `pagedown`/`pgdown`/`pgdn`, `return`/`enter` are interchangeable, in any case. `meta` and `hyper` are accepted as spellings of `super` (Cmd on macOS, Win on Windows).
- **A single-character key keeps its case.** `alt+m` and `alt+M` are *different* chords, because on macOS with Option-as-Meta they are different key presses (`Option+M` vs `Option+Shift+M`). Write the case you mean.
- **Control characters are rejected.** A binding containing an escape sequence fails to parse; that one action falls back to its default and F1 shows an `unreadable binding` warning. Your other bindings are unaffected.
- **Space separates a multi-step sequence** (`"ctrl+b c"`) — press `Ctrl+B`, then `c`. Sequences dispatch, and the status bar shows the keys typed so far while one is pending. See [Keybindings → Key sequences](keybindings.md#key-sequences).

### When two bindings collide

Quil resolves every binding at startup and reports anything it could not honour as a warning row at the top of **F1 → Shortcuts**, and in the client log. A duplicate key, a key that another action resolves first, a collision with a built-in key (`F1`, `Ctrl+N`, `Alt+1`…`Alt+9`, the paste aliases, the text-selection chords), an unparseable spec, or an unknown action name each produce one, naming the key, the winner, and what will not fire.

A bad line never costs you the rest of your keymap: only the affected action falls back to its default.

### Bindable actions

| Key | Default | Purpose |
|---|---|---|
| `quit` | `ctrl+q` | Quit the TUI |
| `new_tab` | `ctrl+t` | Open a new tab |
| `close_tab` | `alt+w` | Close active tab (with confirm) |
| `close_pane` | `ctrl+w` | Close active pane (with confirm) |
| `split_horizontal` | `alt+shift+h` | Split side-by-side |
| `split_vertical` | `alt+shift+v` | Split top/bottom |
| `pane_left` / `right` / `up` / `down` | `alt+arrow` | Spatial pane navigation |
| `next_pane` / `prev_pane` | *(unbound)* | Linear pane cycling — bind to `tab` / `shift+tab` if preferred (you'll lose PTY tab-completion) |
| `rename_tab` | `f2` | Inline rename for the active tab |
| `rename_pane` | `alt+f2,alt+shift+r` | Inline rename for the active pane. The second binding is a macOS-friendly fallback since `f2` is often eaten by the OS and `option` is not always configured as Meta. |
| `cycle_tab_color` | `alt+c` | Cycle through 8 tab colours |
| `scroll_page_up` / `scroll_page_down` | `alt+pgup` / `alt+pgdown` | Pane scrollback |
| `paste` | `ctrl+v` | Paste from clipboard (text or image) |
| `quick_actions` | `alt+a` | Open the pane context menu for the active pane (same menu as right-click) |
| `command_history` | `alt+shift+i` | Open the active pane's input-history modal (submitted prompts; only meaningful for panes whose plugin records history, e.g. claude-code) |
| `focus_pane` | `ctrl+e` | Toggle focus mode |
| `notification_toggle` | `alt+n` | Cycle the notification sidebar: hidden → visible → visible+focused → hidden |
| `notification_focus` | `f3` | Jump focus to the sidebar (alt path when `alt+n` is intercepted by the terminal) |
| `mute_pane` | `alt+m` | Toggle notification mute on the active pane. Muted panes show `[muted]` on their border and never fire idle / bell / process-exit / hook events. Persisted in `workspace.json` so mute survives daemon restart. |
| `restart_pane` | `alt+r` | Restart the active pane's process in place (confirm dialog). Kills the child and respawns it with the plugin's resume strategy — AI panes resume their recorded session. Recovery for a process that stopped reading input. |
| `toggle_eager` | `alt+shift+e` | Toggle eager restore on the active pane. Eager panes respawn immediately on daemon restart; other panes load lazily (process started only when the tab is first opened). Tabs with an eager pane show `●` in the tab bar. Persisted in `workspace.json`. |
| `go_back` | `alt+backspace` | Pane history back — return to the pane you were on before the sidebar's `Enter` jump |
| `notes_toggle` | `alt+e` | Open / close the per-pane notes editor |
| `toggle_lazygit` | `alt+g` | Toggle lazygit overlay for the git repo resolved from the active pane's current directory. Only shown when the `lazygit` binary is installed. |
| `toggle_hunk` | `alt+d` | Toggle hunk (diff review) overlay for the same repo. Shares the tab's single overlay slot with lazygit — pressing this while lazygit is up swaps the tools rather than stacking them. Only shown when the `hunk` binary is installed. `alt+d` rather than the more obvious `alt+h` because plain `Alt+H` is deliberately left unbound so it reaches the running program, and because vim-style setups rebind it to pane-left; set `toggle_hunk = "alt+h"` if you want it anyway. |
| *(no field)* | `alt+shift+f`, `alt+F` | Toggle the yazi (file manager) overlay on the active pane's directory. Same shared slot. It arrived after `bindings.toml`, so it has no `[keybindings]` field: rebind it with `"pane.toggle_yazi" = "…"` in `~/.quil/bindings.toml`. |
| `toggle_wrap` | `alt+shift+w` | Switch the active AI pane's preview between left-edge crop (default) and soft-wrap. Only meaningful for `wide_canvas` panes rendered smaller than the window; per-pane, not persisted. |
| `redraw` | `alt+shift+l` | Force a full screen repaint — clears rendering artifacts (scrambled or misplaced characters) without restarting the TUI |
| `new_project` | `alt+shift+n` | Open the create-project dialog |
| `project_picker` | `alt+p` | Fuzzy-find and switch project |
| `project_toggle` | `alt+o` | Bounce between the two most recent projects |
| `attention_queue` | `alt+shift+a` | Jump to the oldest pane waiting on you, across every project |
| `sidebar_toggle` | `alt+shift+s` | Collapse / expand the **project** sidebar. Not the notification overlay — that is `notification_toggle`. This one reserves real layout width, so toggling it resizes every pane's PTY. |

## Per-plugin instances

Quil persists plugin "instance" presets (saved hostnames for SSH, named claude-code workdirs, etc.) in `~/.quil/instances.json`. This file is **not** edited by hand — use the `Ctrl+N` setup dialog. Hand-editing risks deserialization errors; back it up first.

## Recent working directories

When a pane plugin asks for a working directory (`prompts_cwd`, e.g. Claude Code), the setup dialog offers your **last 5 used folders** as a one-keystroke quick pick, so switching between projects doesn't mean re-navigating the directory tree each time. Select a recent folder and press Enter to open there, or choose **Browse…** to open the full directory browser. Folders that no longer exist are skipped automatically. The list is stored in `~/.quil/recent-cwds.json` (managed by Quil — no hand-editing) and survives daemon/TUI restart. Git-repo discovery (`discover = "git"`, e.g. lazygit) takes priority over the recent list when it finds repos near the active pane.

## Remote project cache

Quil records the last project list seen on each remote destination in `~/.quil/remote-projects-<host>.json` (plus a bare `remote-projects.json` for the local daemon), so a host that is unreachable at launch can still be shown by name in the sidebar instead of vanishing. This file is managed by Quil — no hand-editing. A stale copy is harmless: it self-heals on the next successful broadcast from that host, and is removed automatically when the host is disconnected.

## Project groups

The sidebar's project groups (see [Features → Project groups](features.md#project-groups)) are stored in `~/.quil/project-groups.json`: each group's name, whether it is collapsed, and its projects. The file belongs to this machine, not to a daemon — no daemon reads it, which is what lets one group hold local and remote projects. It is managed by Quil — no hand-editing. Two Quil windows on one machine share it and the last change wins. A file Quil cannot read or parse is moved aside to `project-groups.json.bak` (or the next free `.bak.N`) and the sidebar starts with no groups, so nothing overwrites it.

## How edits get persisted

- **Edits via the F1 → Settings dialog** auto-save on TUI exit. The setter for each row flips `m.configChanged = true`; `main.go` writes the file atomically via temp + rename.
- **Edits to `~/.quil/config.toml` while the TUI is open** are picked up on next launch — there is intentionally no live reload (would require re-plumbing the file handle owned by `main.go`).
- **Atomic write** — Quil writes to a temporary file beside it (`config.toml.<number>.tmp`), then renames that over the target. A crash mid-write leaves the previous config intact.
- **One save at a time** — every Quil process takes a lock (`config.toml.lock`) while it reads, changes and writes the file, so two saves at the same moment both count. No Quil process writes the file without it: a save that does not get the lock in time (2 seconds, 5 when a window closes) changes nothing and says so. The empty lock file stays; the system frees the lock when a process ends. On a disk without file locks (some network folders) Quil uses numbered folders instead, `config.toml.lock.1` and so on; when one of them blocks a save although no Quil runs, the message names the folder to delete. An editor of your own does not take the lock.

## `bindings.toml`

Keybindings live in their own file, `~/.quil/bindings.toml` (or `$QUIL_HOME/bindings.toml`), rather than in `config.toml`.

**Every value here applies on next launch only.** The file is read once at startup; there is no in-app editor for it and no hot reload, so a change made while Quil is running has no effect until you restart. `F1` → Shortcuts renders the keymap that is currently live, so it is the quickest check that an edit took.

The reason is mechanical: `config.toml` is rewritten in full whenever any setting changes, so a keymap resolved into it would be frozen as literal strings the first time you edited an unrelated option — and no future preset or default change could ever reach you again.

```toml
# Which shipped keymap to start from: "default" or "tmux".
preset = "default"

# The chord that ${prefix} expands to in a preset's bindings.
# Only meaningful for presets that use it; "tmux" supplies "ctrl+b" itself.
prefix = ""

# How long a partially-typed key sequence waits for its next key.
# "0" means wait indefinitely, which is what tmux does and the default here.
sequence_timeout = "0"

# Per-action overrides, keyed by action ID. These beat the preset.
[bindings]
"pane.rename" = "alt+shift+r"
"project.picker" = ""            # explicitly unbound
```

| Field | Default | Meaning |
|---|---|---|
| `preset` | `"default"` | Name of the shipped keymap to start from. `default` is Quil's own; `tmux` is a tmux-compatible layout. |
| `prefix` | `""` | The chord `${prefix}` expands to. A preset may supply its own, which this overrides. Must be exactly one chord — no comma, no space. |
| `sequence_timeout` | `"0"` | How long a pending key sequence waits. `"0"` = no timeout. Any Go duration otherwise, e.g. `"500ms"`. |
| `[bindings]` | — | Action ID → key spec. Highest-priority layer. |

**Layering.** Bindings resolve in three layers, lowest first: Quil's shipped defaults, then the selected preset, then your `[bindings]` table. Each layer *replaces* the one below per action — it does not merge alternatives. An action nobody mentions keeps the default; `""` explicitly unbinds.

Action IDs are listed in **F1 → Shortcuts** alongside their current keys. Key spec syntax — sequences, alternatives, `${prefix}` — is documented in [Keybindings](keybindings.md#key-sequences).

## `[sandbox]`

Controls AI panes that run inside a Docker container. Full guide:
[Sandbox panes](sandbox-panes.md).

```toml
[sandbox]
# "" or "browser" (default) — sign in inside the container, once per pane. The
#                pane gets your full subscription and nothing is written outside
#                it.
# "token"      — forward CLAUDE_CODE_OAUTH_TOKEN from the daemon's own
#                environment. A pane with no token signs in for you: it runs
#                `claude setup-token`, saves the result to your user environment
#                and starts the container. No per-pane sign-in, but read the
#                warning below first.
#
# WARNING — "token" reaches further than the pane. The credential is saved to
# your OS user environment (HKCU\Environment on Windows), because Quil keeps no
# copy of its own. Every process started afterwards inherits it, including the
# daemon and so every ORDINARY Claude pane it spawns. Claude Code prefers that
# token over an interactive login, so a subscriber who picks "token" once will
# see every pane — sandbox or not — authenticate as "Claude API" with a smaller
# /model list (no Fable), no Remote Control and no claude.ai connectors. To undo
# it, delete CLAUDE_CODE_OAUTH_TOKEN from your user environment and restart the
# daemon.
#
# Each pane can override this in the create dialog; this is only the default.
# Also editable in F1 → Settings → Sandbox. The dialog sends the choice it
# shows, so this client's value applies to remote projects too; the daemon
# reads it only for panes created without a choice (MCP, older clients).
# Quil never reads, copies, stores or refreshes a Claude credential in either
# mode, and the token never reaches a command line or a log.
auth = ""

# true makes "Shared" the dialog's default sign-in: one Claude config directory
# for every Shared pane, so you sign in once. It also merges those panes into
# ONE trust domain: that directory holds hooks and MCP server definitions, so
# any Shared pane can write something every other Shared pane's claude runs.
# Browser panes, and Codex/OpenCode containers, never get it. Each pane keeps
# the choice it was made with.
shared_claude_config = false

# Pre-fills the dialog's image field until you create a sandbox pane on a host;
# after that the dialog remembers the last image used on that host. Ships empty
# and has no built-in fallback — Quil publishes no image.
default_image = ""

# The backend the dialog's sandbox row starts on: "docker" (default) or "sbx"
# (a Docker Sandboxes microVM declared by the project's .quil-sandbox.toml).
# See docs/sandbox-panes.md, "The sbx backend".
backend = "docker"
```

## Workspace templates (`templates.toml`)

`$QUIL_HOME/templates.toml` holds named tab templates with one to eight ordered
panes, a layout keyword, and optional prompts. Pane fields cover plugin type,
name, model, named toggles, relative directory, prompt, mute, main anchor and
Quil MCP registration. Missing files use embedded defaults; invalid files
produce a named error rather than silently falling back.

F1 → Settings → Templates opens the local file in the TOML editor. Ctrl+S
validates the entire file, preserves comments and prompt formatting, writes
atomically and requests a local daemon reload. Templates are also re-read on
every creation. Existing panes retain their frozen arguments and saved layouts.
Remote daemons use their own templates file. See
[Workspace templates](workspace-templates.md) for the complete format and examples.

## `[agents]`

What Quil does when an agent it can spawn — `claude`, `codex`, `opencode` — is
started by hand from a terminal pane's shell.

```toml
[agents]
hand_started = "convert"
```

| Value | Behaviour |
|---|---|
| `convert` *(default)* | Open the pane as that agent instead, with your arguments |
| `adopt` | Run it as typed; track the Claude session so the pane resumes it after a restart |
| `notify` | Run it as typed; say that the session is untracked |
| `off` | Run it as typed, say nothing, and arm nothing in the shell |

An unrecognised value is treated as `convert` rather than refused — this is a
hand-edited file, and a typo in it must not stop the daemon starting.

`command claude` bypasses the interception for one invocation, whatever the
setting. See [Features → Hand-started agents](features.md#hand-started-agents)
for the cases that are never intercepted, including fish.
