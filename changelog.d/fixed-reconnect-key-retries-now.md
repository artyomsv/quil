---
headline: The r key reconnects a remote host at once
---
- **`r` reconnects a disconnected remote host now, not after the next retry.**
  After a laptop wake or a VPN reconnect, pressing `r` on a host whose
  reconnect had stopped only restarted the retry timer, so the host could stay
  down for up to five more minutes. `r` now connects at once, and it also works
  while Quil is still waiting between retries — the banner says
  `r retries now`. One press is one connection attempt: if it fails, the
  normal retries continue from where they were, so a broken key is not retried
  faster than before. Pressing `r` while a connection attempt is already
  running says so instead of starting a second one. Typing `r` into the
  command palette, a rename or any other dialog no longer triggers a reconnect.
