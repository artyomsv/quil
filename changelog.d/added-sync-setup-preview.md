---
headline: Preview: set up encrypted session sync (saves nothing yet)
---
- **Preview: the set-up for encrypted session sync.** `quil sync setup` tests
  an S3-compatible storage that you bring, creates your recovery key and keeps
  the settings. **No session is saved yet**: this version only prepares the
  storage. The command is off unless you set `QUIL_SYNC_PREVIEW=1`.
  Run it in a normal terminal: it shows a secret key and refuses to run in a Quil pane.

  `quil sync status` shows what is set up, and `quil sync off` turns it off and
  keeps the keys. Keep a copy of the recovery key outside this PC: nobody can
  replace a lost one.
- **Two saves of `config.toml` at the same moment both count.** The daemon, the
  TUI and the browser's Settings page now take turns. Before, the later save
  could undo the earlier one.
