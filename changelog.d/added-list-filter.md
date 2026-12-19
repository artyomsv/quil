---
headline: Press / in any long list to filter it as you type
---
- **Press `/` in a long list to filter it.** The list narrows as you type to the rows
  that contain your text, ignoring case, with the rows that start with it first. It
  works the same in the directory browser (new pane, new project, new from template),
  the recent-folder and git-repo pick lists, the session picker, kube contexts, input
  history, F1 → Shortcuts, Processes, Settings and its Notifications page, Plugins, the
  `Ctrl+N` lists, *Worktrees from agents* and the notification sidebar.

  `Enter` acts on the highlighted row and clears the filter. `Esc` clears it; with no
  filter, `Esc` backs out as before. `Shift+Enter` keeps the narrowed list and gives the
  list its letter keys back. When nothing matches, the list says so and `Enter` does
  nothing.

  In the directory browser, `/` after some text goes into the highlighted folder and
  keeps filtering there — from a home directory, `rep/qu` reaches `~/repos/quil` without
  scrolling past everything else in it.

- **A paste into one of these lists no longer reaches the pane behind it.** With a
  filter being typed, the paste goes into the filter.

- **The Processes list keeps its cursor on the same process when a report arrives.** It
  was kept by row number, so a process starting or exiting above the cursor moved the
  highlight to a different row.
