---
headline: Choose how long remote reconnects wait, and when they stop
---
- **Remote reconnects can be tuned in a new `[reconnect]` table.** `max_delay`
  (default `"5m"`, from `30s` to `1h`) is the longest wait between two automatic
  attempts, and `max_attempts` (default `0`, never) stops retrying a remote host
  after that many failures in a row: the host shows `⚡` and the banner says it
  gave up, until you press `r`. Both are also in F1 → Settings and the browser's
  Settings page, and take effect at the next start. A value Quil cannot use is
  corrected with a note in `quil.log` rather than stopping the start.

  Resuming a host after a pause of 10 minutes or more now restarts its retries
  from the fast first attempts, instead of waiting out the long delay first.
