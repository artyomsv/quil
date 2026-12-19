# Troubleshooting

When things go sideways, this is the first place to look.

## Table of contents

- [The daemon won't start](#the-daemon-wont-start)
- [Windows: the antivirus removed `quild.exe`](#windows-the-antivirus-removed-quildexe)
- [Quil hangs, or tabs don't reopen after a restart](#quil-hangs-or-tabs-dont-reopen-after-a-restart)
- [macOS: `zsh: killed quil` after upgrading](#macos-zsh-killed-quil-after-upgrading)
- [macOS Terminal.app: the mouse does nothing in Quil](#macos-terminalapp-the-mouse-does-nothing-in-quil)
- [The TUI shows a blank screen](#the-tui-shows-a-blank-screen)
- [Version mismatch — daemon won't accept the TUI](#version-mismatch--daemon-wont-accept-the-tui)
- [A `--remote` session ends without saying why](#a---remote-session-ends-without-saying-why)
- [MCP — AI client doesn't see Quil](#mcp--ai-client-doesnt-see-quil)
- [`Ctrl+V` doesn't paste on Windows](#ctrlv-doesnt-paste-on-windows)
- [Extra space / garbled text when typing on Windows 10](#extra-space--garbled-text-when-typing-on-windows-10)
- [Pane shows ghost (dimmed border) and never goes live](#pane-shows-ghost-dimmed-border-and-never-goes-live)
- [Claude Code session doesn't resume](#claude-code-session-doesnt-resume)
- [No desktop notifications (Windows)](#no-desktop-notifications-windows)
- [Clicking a toast switches panes but does not bring the window forward](#clicking-a-toast-switches-panes-but-does-not-bring-the-window-forward)
- [Log files — where to look](#log-files--where-to-look)
- [Enable debug logging](#enable-debug-logging)
- [Force-stop the daemon](#force-stop-the-daemon)
- [Checking daemon + session status](#checking-daemon--session-status)
- [Reset everything](#reset-everything)
- [Sandbox panes](#sandbox-panes)

---

## The daemon won't start

Symptoms: `quil` prints `cannot connect to daemon` and exits, or the TUI hangs on attach.

1. **Check the PID file.** If `~/.quil/quild.pid` exists, the daemon may be running (or stale).
   ```bash
   cat ~/.quil/quild.pid
   ps -p $(cat ~/.quil/quild.pid)
   ```
   If `ps` shows no such process, the PID file is stale — see [Force-stop](#force-stop-the-daemon).

2. **Check the socket.** The daemon listens at `~/.quil/quild.sock` (Unix) or a named pipe (Windows). If the socket is missing but the process is alive, the daemon is mid-startup or crashed mid-bind — check the daemon log.

3. **Check `quild` is on `PATH`.** The TUI auto-spawns `quild --background` from the same directory it lives in (or from `PATH`). If `quild` is missing, install it via [Installation](installation.md).

4. **Check the daemon log:**
   ```bash
   tail -100 ~/.quil/quild.log
   ```
   Common errors: socket binding failed (permission), workspace.json deserialize error (corrupted state).

## Windows: the antivirus removed `quild.exe`

Symptoms: all panes close at once, and `quil` then prints `quild.exe is missing`. Versions before this section was written print `exec: "quild": executable file not found in %PATH%` instead.

An antivirus can flag `quild.exe` by mistake and move it to quarantine. Your tabs are safe: they are stored in `%USERPROFILE%\.quil`, not in the program file.

1. **See what was removed.** Open Windows Security → Virus & threat protection → Protection history and look for `quild.exe`.

2. **Run `quil`.** If an update is waiting, accept it: it brings a new `quild.exe`. Otherwise Quil offers to download the version you already run. Answer `y`. Both files are checked against the official release before they are installed.

3. **If the file disappears again,** Quil stops offering for 24 hours, so that it does not fight your antivirus. Report the false alarm to Microsoft at <https://www.microsoft.com/wdsi/filesubmission>.

To check a file yourself, download the Windows zip and `checksums.txt` from the [releases page](https://github.com/artyomsv/quil/releases) and compare the zip's hash with its line in that file:

```powershell
Get-FileHash .\quil_<version>_windows_amd64.zip -Algorithm SHA256
```

If the hashes differ, do not run the file.

## macOS: `zsh: killed quil` after upgrading

Symptoms: after upgrading an existing install, running `quil` (or `quild`) prints `zsh: killed quil` and exits instantly. Reinstalling doesn't help.

This is the macOS kernel killing the binary at exec time, not a Quil crash. Confirm it by checking the newest crash report:

```bash
ls -t ~/Library/Logs/DiagnosticReports/quil-*.ips | head -1 | xargs grep -o '"signal":"[^"]*"\|"indicator":"[^"]*"'
```

If you see `SIGKILL (Code Signature Invalid)` / `Taskgated Invalid Signature`, you've hit it.

**Cause.** macOS caches code-signing information per inode. Older versions of `install.sh` overwrote the existing binaries in place with `cp`, which reuses the inode — the kernel's cached signature for the *old* binary no longer matches the *new* bytes, so every exec is SIGKILLed even though the binary's signature is actually valid (`codesign --verify` passes).

**Fix.** Re-run the installer — current versions install via temp file + `mv`, which gives the destination a fresh inode and clears the stale cache entry:

```bash
curl -sSfL https://raw.githubusercontent.com/artyomsv/quil/master/scripts/install.sh | sh
```

If you're stuck with an old copy of the installer, delete the binaries first so the copy lands on new inodes:

```bash
rm -f ~/.local/bin/quil ~/.local/bin/quild
```

then reinstall.

## macOS Terminal.app: the mouse does nothing in Quil

Symptoms: the mouse wheel scrolls the Terminal.app window, not the pane. Clicks on Quil tabs and panes do nothing.

**Cause.** Terminal.app has a setting, *View → Allow Mouse Reporting*. When it is off, Terminal.app keeps every mouse event and Quil never gets one. The shortcut `Cmd-R` turns it on and off, so it is easy to turn off by accident.

**Fix.** Press `Cmd-R` again, or select *View → Allow Mouse Reporting*. Quil does not need a restart.

## The TUI shows a blank screen

Symptoms: `quil` runs but the screen is empty or scrambled.

1. **Resize the window.** Bubble Tea sometimes needs a SIGWINCH to repaint — drag your terminal corner.
2. **Check terminal emulator support.** Quil requires 256-colour support. Run `tput colors` — should print `256`.
3. **`TERM` env var.** Should be something like `xterm-256color`. If `TERM=dumb`, install ncurses-term and try `TERM=xterm-256color quil`.
4. **Check the client log:** `~/.quil/quil.log`.

## Version mismatch — daemon won't accept the TUI

Symptoms: a dialog says the daemon and TUI versions differ.

The TUI handshakes with the daemon on attach. The two MUST be the same version:

- **TUI is newer than daemon** — the dialog offers "Stop daemon and restart" which gracefully terminates the old daemon and auto-spawns the bundled one.
- **TUI is older than daemon** — the TUI refuses to attach. Update your TUI binary to match.

If the auto-restart fails, do it manually:

```bash
quil restart          # stop (escalating) + fresh daemon + TUI
```

## A `--remote` session ends without saying why

Symptoms: a `quil --remote <host>` session exits back to your shell with no
error on screen. The panes are fine — they are on the server — but nothing says
what happened.

**The explanation is in the client log, not on the terminal.** `ssh` keeps its
error stream open for the whole session, so a message it emits late
(`packet_write_wait: Broken pipe`, `Timeout, server not responding`) would land
in the middle of whatever Quil was drawing. Those messages therefore go to
`quil.log` once the interface starts, and the screen stays clean:

```bash
tail -20 ~/.quil/quil.log        # Linux/macOS
Get-Content "$env:USERPROFILE\.quil\quil.log" -Tail 20   # Windows
```

Errors during *connection setup* — before the interface takes the screen — still
print to the terminal as normal. That is where host-key confirmation and
passphrase prompts appear, so a failure to connect at all is still visible where
you would expect it.

Until automatic reconnect ships, a dropped link ends the session. Re-running the
same `quil --remote <host>` re-attaches, and the panes are where you left them.

## MCP — AI client doesn't see Quil

Symptoms: AI client shows zero MCP tools, or "no server named quil".

1. **Restart the client.** MCP servers are discovered at startup — config changes don't hot-reload.
2. **Check `quil` is on the client's `PATH`.** On macOS, GUI-launched apps don't inherit terminal `PATH`. Use the absolute path in your client config:
   ```json
   "quil": {
     "command": "/Users/you/.local/bin/quil",
     "args": ["mcp"]
   }
   ```
3. **Run the bridge by hand** to see startup errors:
   ```bash
   quil mcp
   ```
   It should print nothing on stdout (that's where JSON-RPC goes) but you'll see daemon-connection errors on stderr.

See [MCP → Troubleshooting](mcp.md#troubleshooting) for more.

## `Ctrl+V` doesn't paste on Windows

Symptoms: pressing `Ctrl+V` in a Quil pane on Windows does nothing.

Windows Terminal captures `Ctrl+V` for its own paste action **before the TUI sees it**. The fix is documented but non-obvious:

- Press **`F8`** instead — it's a paste alias with no key-conflict on Windows.
- Or use **`Ctrl+Alt+V`** — another alias.

You can also tell Windows Terminal to forward `Ctrl+V` by remapping it in `settings.json`, but `F8` is the friction-free path.

## Extra space / garbled text when typing on Windows 10

Symptoms: typing in an AI pane (e.g. Claude Code) on **Windows 10** shows an extra space after the first character — `Hello` renders as `H ello` — that self-corrects when the line wraps or you press Enter.

Cause: the Windows 10 inbox console host (`conhost.exe`) mis-renders some TUIs' incremental input. Quil fixes this automatically by bundling Microsoft's newer **OpenConsole** and hosting panes through it on Windows 10 (see [Architecture → ADR-25](architecture.md#adr-25-bundled-openconsole-conpty-host-on-windows-10)). Windows 11 is unaffected and uses the inbox host.

If you still see it on Windows 10, the bundled host didn't load — check the daemon log (`%USERPROFILE%\.quil\quild.log`) for `conpty:` lines:

- `conpty: Windows build NNNNN (<11); extracting bundled OpenConsole` — expected on Win10; the host is active.
- `conpty: bundled host unavailable (...)` — extraction/load failed and Quil fell back to the inbox host. Ensure `%USERPROFILE%\.quil\conpty\` is writable and not blocked by antivirus, then restart the daemon (`quil daemon restart`).

## Pane shows ghost (dimmed border) and never goes live

Symptoms: a restored pane border stays dimmed with a `restored` label and no fresh output appears.

The pane's underlying process died before producing live output. Check `~/.quil/quild.log` for spawn errors near the pane id. Common causes:

- The plugin binary (`claude`, `opencode`, `codex`, `ssh`, …) isn't on `PATH`
- The CWD no longer exists (e.g., you deleted the project directory)
- The plugin's resume args reference a stale id (e.g., `--session <gone>`)

Close the pane (`Ctrl+W`) and create a fresh one (`Ctrl+N`).

## Claude Code session doesn't resume

Symptoms: on restart, `claude` starts a new conversation instead of resuming the old one.

Quil tracks Claude session-id rotation via a `SessionStart` hook. The hook is the
`quild claude-hook` subcommand — **not** a script file. Quil registers it by writing a
per-pane settings file at every spawn and passing `claude --settings <that file>`. There is
nothing to install, and `~/.quil/claudehook/` is **not** created at daemon start.

1. **Check the hook is registered:**
   ```bash
   ls -la ~/.quil/sessions/
   ```
   A Claude Code pane gets `<pane-id>.settings.json` at every spawn. If it is missing, the
   daemon never spawned a `claude-code` pane for that id — the pane is most likely a plain
   terminal pane in which `claude` was started by hand. Quil only registers the hook for
   `claude-code` typed panes (Ctrl+N → Claude Code) and for plugins with
   `sessions = "claude"`.

2. **Check the hook actually fired:**
   ```bash
   cat ~/.quil/sessions/<pane-id>.id
   ```
   Missing while `<pane-id>.settings.json` exists means Claude never ran the hook command.
   Confirm the spawn line carried the flag:
   ```bash
   grep "spawn: pane" ~/.quil/quild.log
   ```
   A registered pane shows `--settings /…/.quil/sessions/<pane-id>.settings.json` in its
   args, and the daemon logs `claude hooks registered` naming the same file. A pane that
   shows `cmd=/bin/zsh args=[]` (or your own shell) is a **terminal** pane.

   Typing `claude` into a terminal pane normally converts it into a Claude Code pane
   (see [Features → Hand-started agents](features.md#hand-started-agents)). If that did
   not happen, the daemon log says why: look for `running claude as typed —` with the
   reason, or `converting terminal to claude-code`. The common causes are **fish**
   (uncovered entirely), the macOS system **bash 3.2**, your own `claude` shell
   function, and `[agents] hand_started` set to something other than `convert`.

   Two other outcomes are logged instead of `claude hooks registered`:

   | Log line | Meaning |
   |---|---|
   | `claude hooks disabled` | Registration was refused — the reason is on the same line |
   | `… already carry their own --settings` | Your plugin args pass a `--settings` of their own. Which file Claude honours is unverified, so the hook may not be active. Remove yours. |

3. **Check the hook's own breadcrumbs:**
   ```bash
   cat ~/.quil/claudehook/hook.log
   ```
   This file — and the `claudehook/` directory itself — is created lazily, the first time the
   hook has something to report. **On a healthy install it may never exist.** Its absence is
   not a fault.

4. **`QUIL_HOME` characters.** The settings-file writer rejects shell-unsafe characters in
   `$QUIL_HOME`. If you set `QUIL_HOME=/path/with"quote/` the daemon spawns without the hook
   (see the `claude hooks disabled` warning in the daemon log).

> Passing your own `--settings` in the plugin's args conflicts with Quil's. The daemon logs a
> warning when it sees one; which value wins is unverified.

For OpenCode the equivalent files are under `~/.quil/opencodehook/` and `~/.quil/sessions/opencode-<pane-id>.id` — see [Features → OpenCode session-id tracking](features.md#opencode-session-id-tracking).

For Codex they are `~/.quil/codexhook/hook.log` and `~/.quil/sessions/codex-<pane-id>.id`. If a Codex pane shows codex's own "hooks need review" prompt at startup, the trust hash Quil computed no longer matches what your codex version expects — check `~/.quil/quild.log` for the spawn line and file an issue with your `codex --version`. If codex is the npm `.cmd` shim on Windows, Quil logs a warning and spawns without hooks (the inline override cannot survive cmd.exe's re-parse); install the native binary or set `path` in `codex.toml`.

## The session picker lists no sessions

Symptoms: creating a `claude-code` pane, the **Session** field in the setup dialog shows no sessions to resume — even though you know that directory has Claude history.

1. **`CLAUDE_CONFIG_DIR`.** Claude Code stores its transcripts under its config
   directory, `~/.claude` by default. If you set `CLAUDE_CONFIG_DIR` to move that
   directory, Quil reads the relocated path — but it reads the value **the daemon
   was started with**, not the one in your current shell. Restart the daemon after
   changing it:

   ```bash
   quil daemon restart
   ```

   Quil reads this on the daemon's machine, which matters under `--remote`: the
   value that counts is the one set on the host running `quild`, not on your
   laptop.

2. **The directory is per working directory.** Claude keys transcripts off the
   session's own working directory, so a session started elsewhere will not appear
   for the folder you picked. Check what Claude recorded:

   ```bash
   ls "${CLAUDE_CONFIG_DIR:-$HOME/.claude}/projects/"
   ```

3. **Sessions listed but untitled.** A session showing as a bare UUID means Quil
   read the transcript but found no prompt to title it with — harmless, and it
   still resumes. Resuming does not depend on the picker: it uses the transcript
   path Claude reports through the hook, so a pane resumes correctly even when the
   picker cannot list it.

## No desktop notifications (Windows)

Check in this order — the first item is the usual cause, because the config flag is already on by default and registration is the remaining gate.

**1. Register.** Desktop toasts need a Start Menu shortcut and a `quil://` handler, and nothing writes them as a side effect of the config flag:

```bash
quil notify status     # says "Registered: NO" until you do this
quil notify setup
```

**2. Send a canary.** `quil notify test` shows one self-labelled toast from the real binary. This is the only way to exercise the whole path — a `go test` binary cannot, because Windows resolves an unpackaged app's identity by matching the running process to a Start Menu shortcut that points at it.

**3. `quil notify test` reports notifications are turned off.** Open Settings → System → Notifications and check that notifications are enabled for your account and not blocked by group policy. This is the one case Quil refuses to toast, because Windows would silently discard it anyway.

**4. A stale `require_blur = true` in your config.** An earlier build wrote this key, and because `config.Save` persists the whole struct it survives on disk. It gated toasts on the *whole terminal* being unfocused, so nothing fired while you were anywhere inside Quil. The key no longer exists and is ignored, but if you are on an older build, delete the line — this was the single most common cause of "no toasts at all".

**5. You are looking at that pane.** The active pane of the active tab of the active project never toasts while the terminal has focus — you can already see it. Switch to another tab and it fires; that switch is itself a trigger.

**6. The pane is muted.** `Alt+M` suppresses toasts as well as sidebar rows.

**7. The cooldown.** One toast per pane per 5 s, shared across both kinds. This is a floor against a runaway agent, not a batching window — if you are testing with rapid turns you can still outrun it. Tune with `cooldown` in `[notification.desktop]`.

**8. Check the Settings row.** `F1 → Settings → Notifications → Enabled` reports state, not the flag: `on` means registered and working, `on (run notify setup)` means the flag is on but nothing is registered, `unsupported` means you are not on Windows.

## Clicking a toast switches panes but does not bring the window forward

That is the intended behaviour, and it is a limit of Windows rather than a
setting you are missing.

Clicking a notification hands the foreground to the shell's notification host,
and it keeps it — measured on one machine at 5.5 seconds for one click and more
than 10 for the next, released when the user next does something rather than on
any timer. For as long as it holds the foreground, every documented way of
taking it is refused; by the time it lets go, you have moved on, and a window
appearing then interrupts rather than helps. Windows highlights the taskbar
button instead, which is its own way of saying an application wants you.

So a click switches Quil to the right project, tab and pane and focuses that
pane. Switch to the terminal when you are ready and you are already where the
toast was sending you.

If a click seems to do nothing at all, the handler records every one:

```bash
tail -3 ~/.quil/notify-activate.log
```

- `routed pane … to pid …` — the click was delivered
- `no listener for pane … (pid …)` — the toast outlived the Quil that showed it
- `refused malformed activation URI` — something invoked `quil://` with a
  payload Quil will not act on

**If you upgraded from a build before `quil-activate.exe` existed, re-run
`quil notify setup`.** The handler is registered by path, so an existing
registration keeps pointing at the old console-based one until setup rewrites
it — and that one flashes a console window on every click.

To undo everything Quil wrote:

```bash
quil notify setup --remove
```

Dev builds register separately (`quil-dev://`, `Quil (dev).lnk`), so `quil-dev.exe notify setup --remove` will not touch a production registration.

## Borders look broken next to a pane that prints emoji

**Symptom.** A pane border, or the notification sidebar's edge, is drawn one
column off on some rows. The affected rows are the ones where the program in the
pane printed an emoji that your terminal font does not have — codex's
`✨ Update available!` banner is the usual one, and the tell is that the glyph
renders as an empty box or a question mark.

**Cause: your font, not Quil.** An emoji like U+2728 is defined as
double-width, and Quil allots it two columns — its terminal emulator and its
frame measurement agree exactly on that, which is pinned by
`TestPaneRow_EmojiWidthAgreesBetweenEmulatorAndMeasurer`. When the font has no
glyph for it, the terminal substitutes a **single-column** replacement box. The
row is then one column shorter on screen than Quil built it, so everything to the
right of the glyph — the pane's border, and the sidebar composited after it —
shifts left by one. The reverse also happens: a font that falls back to a colour
emoji face draws about two columns for a glyph Unicode calls single-width.

Quil cannot detect this. It knows what Unicode says a glyph measures; it cannot
know what your font will actually draw.

**Fixes, best first.**

1. **Use a font with emoji coverage.** Cascadia Code, JetBrains Mono and the
   Nerd Font variants all cover the glyphs the AI tools print. This is a real
   fix — the artifact stops happening.
2. **`Alt+Shift+L`** forces a full repaint and clears the debris. It comes back
   the next time the pane reprints that line, so it is a hatch rather than a fix.
3. Silence the source. Codex's banner appears once per session; upgrading codex
   stops it until the next release.

The debris persists rather than healing on its own because the terminal's real
state has diverged from what Bubble Tea believes it painted, so its cell diff
sees nothing to rewrite. That is also why an unrelated action — switching tabs,
opening a dialog — often clears it.

## Log files — where to look

| File | What's in it |
|---|---|
| `~/.quil/quil.log` | TUI client log (input handling, dialog state, IPC send/receive) |
| `~/.quil/quild.log` | Daemon log (pane lifecycle, IPC dispatch, snapshot timings, spawn commands) |
| `~/.quil/mcp-logs/<pane-id>.log` | Per-pane MCP interaction log (tool name, timestamp, sanitized detail) |
| `~/.quil/claudehook/hook.log` | Errors and breadcrumbs from the Claude Code hook. Created lazily on first write — absent on a healthy install |
| `~/.quil/opencodehook/hook.log` | Errors / breadcrumbs from the OpenCode JS plugin |
| `~/.quil/codexhook/hook.log` | Errors / breadcrumbs from the Codex hook subcommand |
| `~/.quil/quild.stderr.log` | Daemon panics and SIGQUIT goroutine dumps (anything the Go runtime writes to stderr) |
| `~/.quil/notify-activate.log` | One line per desktop-toast click: which pane it routed to and whether the window could be raised. Written by the short-lived process Windows spawns for the click, which has no other way to report — truncated at 64 KiB |

From inside the TUI: `F1 → View client log` / `View daemon log` / `View MCP logs` opens a read-only viewer with `Alt+Up` / `Alt+Down` for paged navigation.

**Wedge diagnostics:** if the daemon ever stops responding, search `quild.log` for `WATCHDOG` — when no workspace snapshot completes for 2 minutes, the daemon writes a full goroutine stack dump there. Attach that dump to a bug report; it pinpoints the blocked code path exactly.

## Enable debug logging

Two paths:

**Persistent** — edit `~/.quil/config.toml`:

```toml
[logging]
level = "debug"
```

Takes effect on the next launch.

**One-off** — run the `quil-debug` binary built by `./scripts/dev.sh build`:

```bash
./quil-debug
```

Debug builds attach to the production `~/.quil/` daemon and emit verbose logging. Don't use them as your daily driver — they're noisy.

## Profile a running quil or quild

When quil itself is slow or holding more memory than you expect, `QUIL_PPROF`
turns on Go's pprof profiler for one process. Nothing listens unless the
variable is set — no port, no goroutine, no cost.

```bash
QUIL_PPROF=6060 quil          # the TUI
QUIL_PPROF=6061 quild         # the daemon needs its OWN port
```

Start `quild` **before** the TUI when profiling both. The TUI auto-starts the
daemon and passes its environment down, so a daemon inherited from
`QUIL_PPROF=6060 quil` tries the same port and logs `address already in use`.
That is harmless — profiling never stops a daemon starting — but you get no
daemon profile.

Then fetch one:

```bash
./scripts/pprof.sh 6060 heap          # what is holding memory
./scripts/pprof.sh 6060 profile 30    # what is burning CPU, sampled for 30s
./scripts/pprof.sh 6060 goroutine     # goroutines, and anything leaking them
```

`scripts/pprof.sh` saves the profile under `.pprof/` and renders the top
entries. `scripts/pprof-view.sh <profile> <view>` re-examines a saved one
(`top`, `tree`, `traces`, `list <regex>`, `peek <regex>`) without re-sampling —
worth using, because a CPU profile costs 30 seconds and perturbs the process you
are measuring. Both run `go tool pprof` inside Docker, so no local Go toolchain
is needed, but Docker must be running.

The port is checked against the log line the process writes at startup
(`pprof listening on http://127.0.0.1:6060/debug/pprof/`) — grep `quil.log` or
`quild.log` for `pprof` if you lose track of it.

**Loopback only, enforced rather than documented.** A bare port becomes
`127.0.0.1:<port>`; an explicit non-loopback address is refused with an error
instead of being bound, and hostnames are never resolved.

**Not authenticated.** Loopback is a machine boundary, not a user boundary: while
the port is open, any account on that machine can read the profiles. That is
weaker than every other quil interface — the IPC socket is mode `0600` — and no
equivalent restriction exists for a loopback TCP socket. Profiles do not contain
terminal buffer contents (Go's heap profile records allocation call stacks and
sizes, not memory), but `/debug/pprof/cmdline` exposes the full command line,
which for `quil --remote` includes the destination host, and
`/debug/pprof/goroutine?debug=2` exposes stack traces with absolute source
paths. Set `QUIL_PPROF` for the length of an investigation on a machine you
share, not permanently in a shell profile.

## Quil hangs, or tabs don't reopen after a restart

Symptoms: the TUI freezes (no pane output, keys ignored), or after quitting and relaunching, `quil` connects but shows an empty workspace with no tabs.

Both are signatures of a wedged daemon: the process is alive and accepts connections, but its internals are stuck, so it never delivers your workspace to the TUI. Your state is safe — the daemon snapshots `workspace.json` every 30 seconds. Recover with one command:

```bash
quil restart
```

It prints which environment it's operating on (production `~/.quil` or dev `QUIL_HOME`), stops the daemon with bounded escalation — graceful IPC shutdown (final snapshot) → SIGTERM → force-kill, each tier with a timeout so a deadlocked daemon can't stall it — cleans up stale pid/socket files, starts a fresh daemon, and opens the TUI. Your tabs and panes respawn from the last snapshot.

`quil daemon restart` does the same without launching the TUI.

A related single-pane symptom: an AI pane (e.g. Claude Code after a context compaction) stops reacting to keystrokes while everything else works. The process has stopped reading its stdin. The daemon drops the unread keystrokes (you'll see a **"Pane not accepting input"** warning in the notification sidebar, `Alt+N`) instead of freezing — restart that one pane (close with `Ctrl+W` and recreate, or use the MCP `restart_pane` tool) to recover it.

## Force-stop the daemon

`quil daemon stop` uses the same bounded escalation as `quil restart` (graceful IPC → SIGTERM → force-kill) and cleans up the pid/socket files, so it works even against a wedged daemon. Manual fallback, if you ever need it:

```bash
# Read the PID and SIGTERM
kill "$(cat ~/.quil/quild.pid)"

# Force-kill if that didn't work
kill -9 "$(cat ~/.quil/quild.pid)"

# Clean up stale PID file and socket
rm -f ~/.quil/quild.pid ~/.quil/quild.sock
```

The repo also ships kill scripts: `./scripts/kill-daemon.sh` (Unix) and `./scripts/kill-daemon.ps1` (Windows). **These target the PRODUCTION daemon** — don't use them while testing dev builds.

## Checking daemon + session status

`quil status` reports whether the daemon is running and prints a live snapshot
of the workspace:

```
quil status            # human-readable tree
quil status -v         # also show each pane's working directory
quil status --json     # machine-readable, for scripts/CI
```

Exit codes: `0` healthy, `1` daemon not running, `2` daemon running but not
responding (wedged). `quil daemon status` is an alias.

Add `--dev` (or set `QUIL_HOME`) to inspect a dev instance instead of production.

## Reset everything

If state is corrupted beyond recovery:

```bash
# Stop the daemon
quil daemon stop 2>/dev/null || true

# Nuke all state (WARNING: drops workspaces, ghost buffers, plugins, instances, notes, MCP logs)
rm -rf ~/.quil/

# Re-launch — the daemon rebuilds default plugins and an empty workspace
quil
```

Your `~/.quil/plugins/*.toml` files are part of "state" — if you customized them, back up the directory before nuking.

## Sandbox panes

### The "Run in a Docker container" row is missing

Quil asks the machine the *daemon* runs on, not the machine you are typing on.
The row appears only when that machine has Docker running **linux** containers.
Docker Desktop in Windows-containers mode answers a probe and then fails every
linux image, so it counts as unavailable.

Check with `docker info` on the daemon's machine. The answer is cached for 30
seconds, so start Docker and reopen the dialog.

### The pane dies immediately

- `exec: "claude": executable file not found in $PATH` — the image has no agent
  binary. See [Sandbox panes](sandbox-panes.md) for what the image must provide.
- A pull is not a hang. `docker run` streams progress into the pane the first
  time it fetches an image.
- The container's logs survive the pane: `docker logs quil-<pane-id>`.

### Every git command in a repository errors

```
error: object directory …/sandbox/panes/<id>/objects does not exist;
       check .git/objects/info/alternates
```

A sandbox pane's object store was removed while its reference remained. Quil
repairs this at daemon start, unless `$QUIL_HOME` itself was wiped — which also
removes the record of where to look.

Manual fix: delete the offending line from
`<repo>/.git/objects/info/alternates`, or the file if it is the only line.

### A claude pane refuses to start with "hook binary unavailable"

Quil fetches a Linux `quild` matching its own version and mounts it in, so the
container's hooks can write notifications and session records. A claude pane
refuses to run without one: with no session record, its *next* restart fails
with `Session ID … is already in use`.

On a development build there is no published release to fetch from — point
`QUIL_SANDBOX_QUILD` at a locally built linux `quild`.

### Fable is missing from `/model`, or Remote Control says the login expired

That pane is on the **token** sign-in. A `claude setup-token` credential
authenticates as *Claude API*, not as your subscription, so Fable, Remote
Control and claude.ai connectors are not available to it. This is a property of
the credential, not a bug Quil can fix.

Open a new pane and set the **Sign in** row to **Browser**, or set
`[sandbox] auth = "browser"` to make that the default. You then sign in inside
the container, once per pane.

### Every sandbox pane asks me to sign in

Either the mode is `browser` — which signs in once *per pane*, by design — or
the mode is `token` and no token was found.

```bash
quil sandbox status
```

`quild.log` names the reason on the pane that fell through. If the token is
missing, `quil sandbox login` mints and stores one; opening a sandbox pane does
the same thing on its own.

The sign-in runs **where the daemon runs**, so under `quil --remote host` the
browser step happens on `host`.

### A codex pane opens on codex's sign-in menu

Quil copies the host's `~/.codex/auth.json` (or `$CODEX_HOME/auth.json`) into
the pane. A missing host credential is not an error — it just leaves codex
unauthenticated. Run `codex` once on the daemon's machine and sign in there,
then open a new sandbox pane.

Note that option 1 of that menu ("Sign in with ChatGPT") cannot work from a
container: the OAuth callback goes to a `localhost` the host browser cannot
reach.

### The agent says its edits had no effect

File watchers do not see changes across a Docker Desktop bind mount on Windows.
Run them in polling mode (`CHOKIDAR_USEPOLLING=1`, `--watch-poll`).
