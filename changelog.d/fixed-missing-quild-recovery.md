---
headline: Quil recovers when an antivirus removes quild
---
- **Quil recovers when an antivirus removes `quild`.** Windows Defender can flag
  `quild.exe` by mistake and delete it. Quil then failed with a confusing
  `executable file not found in %PATH%`, and a downloaded update refused to install
  because the old `quild` was gone.

  A waiting update now installs anyway. With no update waiting, `quil` says which file
  is missing and offers to download the version you already run, checked against the
  official release. If the file is removed again, Quil stops offering for 24 hours
  instead of fighting the antivirus. See "the antivirus removed `quild.exe`" in the
  troubleshooting guide.
