---
headline: Pause or reconnect every remote host at once
---
- **Pause or reconnect all remote hosts at once.** Two new commands in the
  command palette, under **Remote hosts**: **Pause reconnecting to all remote
  hosts** stops every automatic reconnect for the rest of the session (the
  status bar shows `[remotes paused]` while it is on), and running it again
  resumes them, dialling every host that is down straight away.
  **Reconnect all remote hosts now** dials every down host at once instead of
  pressing `r` on each. Hosts you paused one by one stay paused in both cases.

  The session-wide pause is not saved: the next launch starts with it off,
  and it never changes a host's own `paused` setting in `config.toml`. Both
  commands can be bound to a key as `remote.pause_all` and
  `remote.reconnect_all` in `bindings.toml`; neither has a default key.
