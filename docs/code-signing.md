# Code signing policy

**Windows releases of Quil are not signed.** Windows may warn you before it runs `quil.exe`, and an antivirus program may report a false alarm.

## Check a download

Each [release](https://github.com/artyomsv/quil/releases) has a `checksums.txt` file with the SHA-256 hash of every archive. Quil's self-update and `scripts/install.sh` check these hashes themselves. To check a Windows download by hand, in PowerShell:

```powershell
Get-FileHash .\quil_<version>_windows_amd64.zip -Algorithm SHA256
```

The hash must be the same as the line for that file in `checksums.txt`.

All three Windows programs, `quil.exe`, `quild.exe` and `quil-activate.exe`, are built from a tagged commit by the [release workflow](https://github.com/artyomsv/quil/blob/master/.github/workflows/release.yml) on GitHub-hosted runners.

## If your antivirus removes a Quil file

See [the antivirus removed `quild.exe`](troubleshooting.md#windows-the-antivirus-removed-quildexe). Please also report the false alarm to the antivirus vendor. For Microsoft Defender, use the [file submission page](https://www.microsoft.com/wdsi/filesubmission).

## Who changes the code

| Role | Who |
|---|---|
| Committers and reviewers | [artyomsv](https://github.com/artyomsv) |

A change from anyone else arrives as a pull request and is reviewed by a committer before it is merged.

## Privacy

Quil has no telemetry and no usage reporting. Your workspace, pane contents and logs are stored on the machine that runs the daemon.

Quil makes these network connections itself:

| Connection | When | How to turn it off |
|---|---|---|
| `api.github.com`: what is the newest Quil release? | Once a day, on by default, and when you ask for it in the F1 menu | `[update] check = false` stops the daily one |
| GitHub: download a new Quil release | After that check finds one, on by default | `[update] auto = false` |
| GitHub: the Linux `quild` that runs the hooks inside a sandbox | When a sandbox pane needs it and this Quil version has no copy yet | Do not use [sandbox panes](sandbox-panes.md), or set `QUIL_SANDBOX_QUILD` to a Linux `quild` you have |
| GitHub, through your own `gh` login: the pull request of a pane's branch | While a pane is in a GitHub checkout and `gh` is installed, on by default | `[daemon] pr_status = false` |
| GitHub: download Quil again, or download it for a remote machine | When you agree to repair a missing `quild`, or set up a remote host | Do not agree to it |
| GitHub: the newest release of a pane's tool, and its download | When that tool reports a problem that an update can fix; the download only when you ask for it | Set `offer_update = false` in the [plugin's file](plugin-reference.md) |
| Hosts that you configure (`--remote`, `--connect`, `[[destinations]]`) | When you add or use them | Remove them |
| The S3-compatible storage at the address that you enter: a storage test with small test objects, and the object that checks your recovery key | Only when you run `quil sync setup`, a preview command that is off unless `QUIL_SYNC_PREVIEW=1`. This version tests the storage and sends no sessions | Do not run the set-up. A proxy is used only when you set `HTTPS_PROXY`, and never for an `http://` address |

The release checks and downloads are plain, unauthenticated requests. They carry no identifier and no workspace data. GitHub sees your IP address, as it does for any visitor: see the [GitHub privacy statement](https://docs.github.com/en/site-policy/privacy-policies/github-general-privacy-statement). The settings are in [`config.toml`](configuration.md).

The programs that you run inside a pane make their own connections, under their own privacy policies. This includes AI agents.

## Uninstall

See [Uninstall](installation.md#uninstall).

## Report a problem

If a signed Quil file looks wrong or behaves like malware, open an [issue](https://github.com/artyomsv/quil/issues).
