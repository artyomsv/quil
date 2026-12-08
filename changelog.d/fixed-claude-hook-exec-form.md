---
headline: Claude panes work on Windows without Git for Windows
---
- **Claude Code panes work on Windows without Git for Windows.** Without Git Bash,
  Claude Code runs hook commands through PowerShell, which could not run the hook
  Quil registered (`"<quild>" claude-hook`). The session-start hook failed and every
  tool call was blocked. Quil now registers the hook in exec form, which Claude
  Code starts directly with no shell, when the installed Claude Code is 2.1.139 or
  newer. Older versions keep the previous form. Sandbox panes are unchanged.
