---
headline: Archive a Claude or Codex pane and open it again later
---
- **Archive a session.** *Archive pane…* (right-click menu, `Alt+A`, or the
  command palette) stops the agent of a Claude Code or Codex pane, closes the
  pane and keeps its session. Quil deletes the agent's own session file only
  after it has read the stored copy back and compared it. On macOS it always
  keeps that file.
- **Open it again.** *Archived sessions…* in the command palette, or `a` in the
  `Ctrl+N` dialog, lists what is kept: title, agent, folder, branch and age.
  `Enter` opens the session in a new tab with its name, note and input history.
  If the folder is gone, Quil asks for another one. `d` then `y` deletes a
  session for good.
- The archive is on this machine only and holds no code. It does not protect
  you from a dead disk.
