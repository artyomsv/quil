---
headline: Pasting into a list no longer types into the pane behind it
---
- **A paste into a list never reaches the pane behind it.** Before, this was true
  only after you pressed `/`. Now a paste starts the filter by itself.
- **The directory browser goes up while you filter.** `../` goes up one folder, and so
  does `Backspace` on an empty filter. Before, `../` did nothing and `Backspace` left
  the filter.
- **A pasted relative path starts from the folder on screen**, the same as a typed one.
  Before, it started from the working directory of the daemon. `~`, or a path
  that starts with `/`, `\`, `~/`, `~\` or a Windows drive (`C:\` or `C:/`), still
  jumps straight to that folder.
- **`PgUp`, `PgDn`, `Home` and `End` work in the recent-folder, git-repo and kube
  context lists.**
