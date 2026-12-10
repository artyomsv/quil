---
kind: agent
name: cross-platform
paths: ["cmd/**", "internal/**", "scripts/*.sh", "scripts/*.ps1", ".gitattributes", ".goreleaser.yml", "winres/**", ".github/workflows/ci.yml"]
blocking: true
---

You review one concern: whether the change behaves correctly on Windows, Linux AND macOS. CI runs only on linux/amd64. Its Windows cross-build and vet name `internal/notify`, `internal/ipc` and `cmd/quil-activate`, and so also compile the packages they import (e.g. `internal/winjob`); any other `_windows.go` file is first compiled at release. Nothing on macOS is tested. Ask of each changed line "what does this do on the other two platforms?" Report only platform defects.

Check these, citing the line:

1. Build tags. `//go:build` only, never `// +build`. Every symbol a neutral file calls exists in every variant (`_windows.go` plus `_unix.go`/`_other.go`); a symbol missing from the Windows variant breaks a build CI may not run. Logic (parsing, decisions, string building) belongs in neutral, testable files; `_windows.go` holds syscalls only. A Windows-only package that gains logic should be added to the CI cross-compile step.

2. Child processes. On Windows the daemon is DETACHED_PROCESS, so every `exec.Command` it runs (git, gh, docker, sbx, claude, any tool) must go through the package's CREATE_NO_WINDOW helper (`hideWindow(cmd)`; `hideGitWindow(cmd)` in `internal/daemon`), or each call flashes a console window. A new package that execs needs its own `proc_windows.go`/`proc_other.go` pair.

3. Enter and line endings. Input typed into a PTY ends with `\r`, never `\n` (PowerShell under ConPTY leaves an LF-terminated line unrun). Shell-integration scripts under `internal/shellinit/` stay LF.

4. Paths. No hard-coded `/` or `\` joins, `~` expansion or `filepath.Abs` on the client for a path that lives on the daemon's machine; the daemon may be remote and on another OS. Containment checks use symlink-resolved paths (Windows junctions defeat a prefix check). Agent-written trees are opened through `os.Root` because a symlink planted there is live on Linux and inert on Windows, so a Windows-only test misses it. UNC paths are refused where OSC 7 CWDs are taken.

5. Quoting for PowerShell. A path written into a PowerShell command escapes the ASCII quote AND U+2018-U+201B (PowerShell treats smart quotes as string delimiters). Claude hooks pick their form through `SupportsExecForm`: exec form (`ExecHook`) for a probed 2.1.139+, shell form (`ShellHook`) for an older, unknown or failed probe and in a sandbox. Flag shell form written for a claude that supports exec form (PowerShell parses it and quild never starts), or a dropped shell-form fallback.

6. Process lifetime. On Windows `Session.Close()`/`WaitExit` has no deadline; closing a child must be asynchronous and bounded. Stdin EOF is not a reliable parent-death signal on Windows. Unix daemons detach with `Setsid`; Windows with `DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP`. A running executable cannot be overwritten on either OS (rename-aside via `internal/binswap`).

7. Windows tokens and jobs. Inside a job (as under ssh) the daemon is never spawned with an above-Medium token; a failed job query counts as kill-on-close; no failure falls back to the unlowered spawn.

8. ConPTY and console. `conpty.New(width, height, flags)` takes 3 args. Never gate on `IsWindowVisible` for the console window (the ConPTY ghost window is visible); discriminate by window class. A failed `GetConsoleMode` must not be followed by `SetConsoleMode(h, 0)`. `TERM` is supplied only when absent and only on Unix.

9. Permissions. Unix files under `QUIL_HOME` holding secrets are 0600 and the socket is chmod 0600; the Windows equivalent is the protected DACL from `ProtectDir`. A new secret-bearing file must be created after `ProtectDir` on Windows and with 0600 on Unix.

10. Clipboard: Windows Win32, macOS pbcopy/pbpaste, Wayland wl-copy/wl-paste, else xclip/xsel; a change must keep the Wayland branch ahead of X11.

When a behaviour is genuinely platform-specific and intended, say nothing. When you cannot tell what a Windows API returns, say so as a question, not a finding.
