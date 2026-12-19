# Code signing policy

Free code signing provided by [SignPath.io](https://about.signpath.io/), certificate by [SignPath Foundation](https://signpath.org/).

> **Status: not active yet.** Quil is applying to SignPath Foundation. Windows releases are unsigned until the application is approved. Until then, check a download against the `checksums.txt` file of its [release](https://github.com/artyomsv/quil/releases).

## What is signed

The three Windows programs that this repository builds: `quil.exe`, `quild.exe` and `quil-activate.exe`.

They are built from a tagged commit by the [release workflow](https://github.com/artyomsv/quil/blob/master/.github/workflows/release.yml) on GitHub-hosted runners. The Windows build also contains Microsoft's [OpenConsole](../THIRD_PARTY_LICENSES.md), which this project does not sign under its own name.

## Roles

| Role | Who |
|---|---|
| Committers and reviewers | [artyomsv](https://github.com/artyomsv) |
| Approvers | [artyomsv](https://github.com/artyomsv) |

A change from anyone else arrives as a pull request and is reviewed by a committer before it is merged. An approver approves each signing request by hand.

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

The release checks and downloads are plain, unauthenticated requests. They carry no identifier and no workspace data. GitHub sees your IP address, as it does for any visitor: see the [GitHub privacy statement](https://docs.github.com/en/site-policy/privacy-policies/github-general-privacy-statement). The settings are in [`config.toml`](configuration.md).

The programs that you run inside a pane make their own connections, under their own privacy policies. This includes AI agents.

## Uninstall

See [Uninstall](installation.md#uninstall).

## Report a problem

If a signed Quil file looks wrong or behaves like malware, open an [issue](https://github.com/artyomsv/quil/issues).
