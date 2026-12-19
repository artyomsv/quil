- **Quil has a code signing policy.** `docs/code-signing.md` says what will be
  signed, who approves it, and which network connections Quil makes itself. The
  legal page on quil.cc wrongly said there were none. Signing is not active yet.
- `quil-activate.exe` now carries a product name and version. It and `quild.exe`
  name themselves in their file details; `quild.exe` used to say it was
  `quil.exe`, which a virus scanner can take for a disguise.
- The install guide names the real Windows archive and has full Windows
  uninstall steps. The Linux and macOS steps stop the daemon before they delete
  the program that stops it.
