---
headline: Pause reconnecting to a remote host you know is off
---
- **Pause automatic reconnects for one remote host.** Every reconnect to a
  remote host is a full ssh login, so a host that is switched off cost a login
  attempt every few minutes for as long as Quil ran, and with a key agent that
  confirms each use (`ssh-add -c`) a prompt on the desktop every time.
  Right-click the host's project in the sidebar and choose
  **Pause reconnecting**: Quil stops trying that host until you choose
  **Resume reconnecting**, choose **Reconnect now**, or press `r` on it. The
  other hosts are not affected. A paused host shows `‖` beside its projects in
  the sidebar, its name is dimmed, and the banner says
  `paused — r reconnects`. Typing is never blocked on a paused host.

  The pause is remembered in `config.toml` (`paused = true` on the host's
  `[[destinations]]` entry), so a paused host is not dialled at the next launch
  either. It ends by itself when the host connects again.
