---
description: Modal dialogs, command palette, setup dialog, session picker, input history, notes, and editors. Load when touching any TUI dialog, palette, or text-editor surface.
paths:
  - "**/internal/tui/dialog*.go"
  - "**/internal/tui/palette*.go"
  - "**/internal/tui/sessions.go"
  - "**/internal/tui/history.go"
  - "**/internal/tui/ctxmenu.go"
  - "**/internal/tui/editor*.go"
  - "**/internal/tui/notes.go"
  - "**/internal/tui/whatsnew*.go"
  - "**/internal/tui/migration.go"
  - "**/internal/tui/viewer_mouse.go"
  - "**/internal/panehistory/**"
  - "**/internal/tui/processes.go"
  - "**/internal/proctree/**"
---

# TUI Dialogs

Extracted verbatim from `.claude/CLAUDE.md`. Loaded only when the files above are in play.

## Dialog system

### Dialog system

`internal/tui/dialog.go` — modal dialogs with `dialogScreen` iota (`dialogAbout`, `dialogSettings`, `dialogShortcuts`, `dialogConfirm`, `dialogCreatePane`, `dialogCreatePaneSetup`, `dialogPluginError`, `dialogInstanceForm`, `dialogPlugins`, `dialogTOMLEditor`, `dialogLogViewer`, `dialogDisclaimer`, `dialogPluginMigration`, `dialogProcesses`, `dialogGitRepoPick`, `dialogWhatsNew`). F1 opens About dialog with 10 items: Settings, Shortcuts, Plugins, Processes, View client log, View daemon log, View MCP logs, Update (`aboutUpdateIndex`, dynamic label), What's New (`aboutWhatsNewIndex`, opens the post-upgrade highlights for the newest release), Stop daemon (the last is a destructive action at `aboutStopDaemonIndex`, routed through the shutdown confirm). Ctrl+N opens typed pane creation dialog (category → plugin → instance → setup → split). `dialogCreatePaneSetup` (between plugin/instance and split) renders the directory browser + runtime toggle checkboxes for plugins that opt in via `prompts_cwd` / `[[command.toggles]]`. CWD browser pre-fills from `lastSelectedCWD` (remembers previous choice within the TUI session), then active pane OSC 7 CWD, then home dir; candidates are tried in order — stale directories are skipped and the memory is cleared.

**The dialog serves TWO targets** (`Model.createPaneTarget`): `paneTargetSplit` (Ctrl+N, into the active tab) and `paneTargetNewTab` (Ctrl+T, as a new tab's first pane). Steps 0–2 plus the setup dialog are identical; only the LAST step differs, and `advanceFromPluginChoice` is the single place that decides — a split still asks H/V/Replace, a new tab has no pane to be relative to so those three rows cannot mean anything and it submits instead. It replaced FOUR scattered `createPaneStep = 3` assignments that all had to agree. `handleCreatePaneSplit` branches for the new-tab case AFTER its teardown block and BEFORE everything else: `m.dialogCursor` is read below it to pick the split direction and holds whatever the last list left there (the placement step never ran), the active-tab/active-pane requirements describe a pane to split FROM (skipping them is also what keeps Ctrl+T working in the pre-first-broadcast window, when there is no tab yet), and `pendingSplit`/`worktreeCreates`/`worktreeReplaced`/the give-up tick are all keyed by a tab id that does not exist until the daemon answers — nothing is detached and no leaf is reserved, so there is nothing to unwind and nothing to time out.

**`createPaneTarget` is reset in `openCreatePaneDialogFor`, never on a close path**, and it is a PARAMETER rather than a field somebody sets afterwards. Three exits never reach the teardown: the step-0 Esc, the instance-delete detour into `dialogConfirm`, and `handleCreatePaneSplit`'s early refusals. A target surviving one of those makes the next plain Ctrl+N create a TAB instead of a split — the fourth recurrence of the stale-dialog-state class this file documents three of. **The sandbox row is reset in `enterSetupOrSplit` BEFORE the no-setup branch** (the fifth recurrence, CB-14185, 2026-10-22): a plugin with no setup dialog (terminal) never shows the row, but `handleCreatePaneSplit` reads `sandboxSpec()` all the same, so a reset that sat after the `needsSetup` early return let an sbx attach chosen for the previous claude pane ride onto a plain shell tab, refused at spawn with "is not in a writable folder of sbx sandbox". `TestNewTab_NoSetupPluginDoesNotInheritTheLastSandboxChoice` pins it for both targets.

**`Model.createPaneDest` pins the destination at OPEN, and the submit uses `sendForDestStrict`.** `Model.createPanePinned` says a pin was taken, because `""` alone is ambiguous: it is the LOCAL daemon when pinned, and a startup window (the router picks) when not. Read both through `createPanePin`, never `createPaneDest != ""` — in a session with a remote, that test re-aims the gate, the send and the worktree key at the remote once the active project moves there. The old `createTab` sent UNSTAMPED (`m.client.Send`), which was safe only because the keypress and the send were the same instant; a dialog sits open for as long as the user takes, and MCP `set_active_pane` moves the active project with no keyboard involved. Every value in the form describes the open-time daemon's disk — the browse and git-discovery listings were answered by it — so submitting against a different one hands, at worst, a `WorktreeSpec.RepoRoot` describing machine A to machine B's `git worktree add`. Strict because `Router.Send` drops an unroutable message and returns nil, so the loose form cannot report a tab that was never created; the failure arrives as `createTabFailedMsg`, whose arm must NOT re-arm `listenForMessages` (it is a send result, not an IPC response).

**Esc CANCELS on the step-0 (dialog-CLOSING) branch — it creates nothing.** It used to send a bare `create_tab` there, so that `Ctrl+T` `Esc` stayed the two-keystroke path to the shell tab the key produced before the picker existed. That inverted the meaning Esc has in every other dialog, and the step-0 footer had rendered `Esc cancel` the whole time (`dialog.go`, the render arm) — the screen made a promise the handler broke, which is why this reads as a bug report rather than a preference. The shortcut survives as `Ctrl+T` `Enter` `Enter`, and it is behaviourally IDENTICAL rather than merely similar: `handleCreateTab` substitutes an empty spec for a nil one and both run through the same `resolveRequestedCWD`/`firstPaneType`, so there is no CWD or plugin drift. **That promise is one rename away from being false and is therefore PINNED BY A TEST** (`TestNewTab_EnterEnterCreatesAPlainTerminalTab`): `terminal` is first in `plugin.CategoryOrder()`, but the category holds TWO plugins — `terminal` and `terminal-wide` — ordered by display name, and "Terminal" wins only by being a PREFIX of "Terminal (keeps content on squeeze)". Rename the wide variant to anything sorting earlier, or drop in a user TOML with `category = "terminal"`, and five documents would still promise a plain shell while the keystrokes opened the wide canvas. `createTerminalTab` went with the branch; `sendCreateTab(nil)` is still the wire's "daemon picks", but no TUI path sends one. Esc deeper in is back-navigation and always has been; making every Esc create a tab would remove the only way back a step and make one key mean two things depending on how far in you are. `setupDiscoveryBase` follows the same target split — a split discovers from the active pane's OSC 7 CWD (that pane IS the context), a new tab from the active project's `RootDir`, which is what the daemon's `projectCWD` roots it at anyway. The reachability refusal moved from the keypress into `handleNewTab` (dialog-open time), carrying BOTH carve-outs with it — a nil `m.cur()` and `onlyOfflineProjects()` are the pre-first-broadcast window, not an unreachable host.

**Recent-locations quick pick**: for `prompts_cwd` plugins with no git-discovered repos, `enterSetupOrSplit` offers the last 5 committed CWDs (`Model.recentCWDs`, persisted TUI-owned to `config.RecentCWDsPath(dest)` — `recent-cwds.json` for the empty dest, per-destination otherwise (see `remote-dialogs.md`); the dest comes from `createPaneDialogDest()`, which also decides which machine's plugin availability the dialog shows — via `LoadRecentCWDs`/`SaveRecentCWDs`, pushed in `handleCreatePaneSplit` via pure `pushRecentCWD` — dedup, cap `recentCWDMax=5`, Windows-case-insensitive) as `Model.recentCandidates`, filtered by `existingDirs` (drops deleted folders). This reuses the git repo pick-list UI: `activeCWDPick()` returns `(repoCandidates` else `recentCandidates`, isRecent)`; render + `handleSetupPickKey` (renamed from `handleSetupRepoKey`) are source-agnostic. Enter on a row submits; "Browse…" clears both pick lists and drops to `initSetupBrowser()`. Git discovery keeps priority.

**Committed-value marker (`setupRowIdleMark`)**: the cursor caret (`"  > "` + `dialogSelected`) is drawn only on the FOCUSED field's cursor row, so the dialog used to show nothing at all for the chosen directory in two states — the field blurred (Tab moved on), and the field focused with the cursor parked on the trailing "Browse…" row, which `syncSelection` deliberately never commits. Both now mark the committed row with `setupRowIdleMark` (`"  ▸ "`) + bold `dialogSelectedIdle`. Guards: the mark is exactly `setupRowIndent` cells so `leftTruncPath`'s budget is unchanged (`TestSetupRowIdleMark_MatchesRowIndent` — U+25B8 is East-Asian-Ambiguous, so the test pins what lipgloss MEASURES, same exposure as the pre-existing `"● "` kube current-context marker); the glyph is `▸` not `•` because the kube current context renders `"● "` and `"  • ● prod"` puts two near-identical dots side by side.

**Bold is never the load-bearing signal** — `dialogValStyle` and `dialogNormal` are the same declaration and `dialogSelectedIdle` differs from both by SGR `1` alone, so a terminal that drops bold sees only the mark; that is why browser mode's standalone path line takes the mark too (not just the bold) and why the tests assert on ANSI-STRIPPED output keyed to the prefix.

**The CWD case is not `!focused`-gated** (case order alone lets the caret win when the cursor is already on the committed row) and matches on `cwdBrowseDir` — the value `submitSetupDialog` reads — NOT `cwdBrowseCursor`, which is exactly what makes the Browse… state work; in pick mode `cwdBrowseDir` is only ever assigned by copying an element out of the same slice being rendered, so `==` is exact by construction and never reaches `pathEqual`'s Windows case-folding (and duplicate rows are unreachable: `gitdiscover.Candidates` dedupes via `seen` and is structurally incapable of them, `recentCandidates` comes from `pushRecentCWD`'s `pathEqual` dedupe).

**The kube case IS `!focused`-gated** even though case order makes it redundant — `renderRow` closes over `focused`, so without the explicit guard a future reorder would silently mark the focused row with nothing failing (`TestRenderSetup_KubeFocused_NoIdleMark` is the reorder canary); kube needs no value indirection because row 0 ("Default context") is itself a real choice, so `kubeCursor` IS the committed value. Collapsing the field to a one-line summary (the `renderSetupSessionField` pattern) is deliberately NOT used here — that works only because the session picker is the LAST field, and collapsing the FIRST field moves every row below it on each Tab (`TestRenderSetup_PickFocusChange_HeightStable` pins the invariant). Instance form rendered from plugin `FormFields`. TOML editor renders full-screen (bypasses dialog box). `dialogLogViewer` reuses the same full-screen `TextEditor` but with `ReadOnly=true` and `HighlightPlain` so users can scroll/copy log content without overwriting it. `Alt+Up`/`Alt+Down` jump the cursor by `cfg.UI.LogViewerPageLines` lines (default 40). `openLogViewer(label, path)` and `openMCPLogsViewer()` build the read-only buffer; `readLogTail` caps each file at 256 KB and trims to a clean line boundary. Confirm dialog used for pane/tab close (Ctrl+W / Alt+W) and instance deletion

### Plugin dialog (`dialogPluginError`, `internal/tui/pluginfix.go`)

The one dialog that opens with no keypress: a `plugin_error` frame matched against a pane's output, or the plugin's update notice. **It is never opened at the arrival site.** `notePluginDialog` files the frame in `Model.pluginDialogs` (by pane id, merging a second frame for the same pane — fixes appended by name, update set, the first ERROR's title and message kept so the error reads first whichever frame the daemon sent first) and `openHeldPluginDialog` runs from `Update`'s named-return choke point, the same defer the tab-scroll anchor uses: it opens the lowest-id held dialog whose pane is on the active tab of the active project (the `overlayOnScreen` test, one FindLeaf on that tab — never a workspace walk; a pane the Model could not place at arrival, `unplaced`, counts as on screen when its dest is in `knownDests`, and is dropped otherwise) when nothing owns the keyboard (`keyboardOwned`: an open dialog, a rename, the context menu, the focused notes editor, a pane/tab/split drag). **Letters are inert for `pluginLetterGrace` (750 ms) after the open** — the dialog opens under fingers typing at the pane, so the `l` of `ls` must not be Log in; arrows, Tab, Enter on the safe focus and Esc are live at once (`m.clock()` is the injectable time). Requests go through `sendForDestStrict`; a send that cannot leave keeps the dialog open with the reason in the box (`d.notice`). `disconnectDest` and the `linkLostMsg` arm drop a destination's dialogs (`dropPluginDialogsFor`). A choke point rather than a call at each site because a dialog closing, a tab switch, a project switch and a broadcast that moves the active tab each make a held dialog eligible, and each is a site the next path forgets. It used to replace whatever dialog was open (`move_pane_test.go`'s "replacing dialog" tests now stage that replacement by hand). Buttons in order: fixes…, `Update`, `Not now` (update notice only), `Close` (always — a read-only viewer needs a visible way out); they wrap onto further rows at the inner width (`pluginDialogInnerWidth`, measured with `lipgloss.Width`; body lines are clamped to that minus the two-cell indent). **Focus starts on Close**, so the universal commit key only ever closes — a fix needs arrows + Enter or its letter (first ASCII letter of its label not taken; `u`/`n`/`c` are reserved for the fixed three whether or not they are present, so a merge never re-letters a fix), and `Update` asks `Replace <target>? y/n` — or `Update with <manager>? y/n` when the frame's `Update.Manager` is set, since a managed binary is upgraded by its manager and nothing is replaced by Quil — and takes only `y`. Every button's gate is read through ONE function, `pluginButtonDisabledReason` ("" = live, else the reason the renderer prints beside it, one line per reason naming its buttons): `Update` is greyed with `updateDisabledReason` when `!destCanAdmin(dest)` (`plugin_update_req` is admin-class); `Not now` stays, or a standard-token user meets the dialog every start; fixes and `Not now` are greyed with `actDisabledReason` on a read-only connection; and ALL THREE are greyed with `overlayDisabledReason` when the pane is a tab's `overlayPane` (`paneIsOverlay`), because the daemon's `pluginFixTarget` refuses every fix request for an overlay and a button offered then refused is worse than one that says why. Requests are ID-bearing and go to the FRAME's dest (`PluginErrorMsg.Dest` = `msg.Origin`); the dialog closes when the request leaves, so a `plugin_fix_resp`/`plugin_update_resp` refusal lands in the status bar where it can be read. `reconcilePluginDialogs` runs on every `workspace_state`: a pane whose `FixLabel` is set (any client's press) loses its dialog on this client too, and a pane no longer listed takes its held dialog with it. `PaneModel.FixLabel` renders as `running fix: <label> (Ctrl+C stops)` in the top border's name slot (`fixBorderLabel`: the hint is dropped first and the label cut second when the pane is too narrow, because `buildTopBorderCut` drops an over-wide right label outright and the marker must never vanish while a fix holds the pane) and is in `paneRenderKey`. **The two blank gaps around a fix get the boot indicator** (`markPaneBoot`, pluginfix.go): "Running <label>…" from the button press (and from the broadcast's `FixLabel` edge, for every client) and "Starting <plugin>…" when `FixLabel` turns empty with `PaneState.Exited` false (a failed fix has `Exited` true and keeps its output; a refused request clears the press's mark via the response id in `pluginBootReqs`). The mark is the ordinary `preparing` + spinner chain with `PaneModel.bootLabel` as its text and `bootAwaitRun` set, which holds `restoreSettled` false until the first frame of the run it waits for arrives (`acceptOutputGeneration`: generation `bootAwaitGen` = the broadcast's `PaneState.RunGen`, or any newer one for a press, which precedes the spawn) — the old child's non-blank screen must not settle a mark for the next one; the 30 s safety cap still bounds it. **The daemon spawns, flushes 2 ms later and only then broadcasts**, so an edge can land after its run already painted: `markPaneBoot` settles rather than marks when `outputGeneration >= RunGen`, or a working pane would wear "Starting Stripe…" for the whole cap. `bootOwnsPreparing` keeps a mark from ending a fresh pane's own boot; `fixBootSeen`/`pluginBootReqs` are pruned with their panes (`pruneFixBootFor`). **The first state from a destination — attach, and again after a reattach (`armReattachReset` clears `fixBootSeeded`) — is a snapshot, never an edge**: it seeds `fixBootSeen` and settles any mark still up, because an edge that happened during the outage has no gap left and its run painted before `outputGeneration` was zeroed.

### Welcome dialog (`dialogDisclaimer`)

`dialogDisclaimer` shown on startup when `ui.show_disclaimer = true` (default). Title is `Welcome to Quil v<version>`; the "early beta" paragraph was removed in 2026-10 and the identifier kept so the config key and tests need no rename. Random tip from `disclaimerTips` slice. Two buttons: OK (close) and "Don't show again" (sets `cfg.UI.ShowDisclaimer = false`, persisted via `config.Save()` on TUI exit). `configChanged` flag on Model signals `main.go` to write config

## Command palette

### Command palette (M11)

`command_palette` (default `alt+shift+p` ONLY — `ctrl+shift+p` is intercepted by many terminals' own palette (Windows Terminal, VS Code) before Quil sees it, so it is opt-in) opens a modal, centered, keyboard-first fuzzy-find launcher (`internal/tui/palette.go`) — a `dialogScreen` (`dialogCommandPalette`), NOT a compositor overlay like the context menu (it needs no mouse anchoring and inherits input routing + `lipgloss.Place` centering from the dialog system). State is `Model.palette paletteState` (query/cursor/commands/filtered; zero value = empty, `m.dialog` is the sole open/closed authority — no `open` bool, mirrors `ctxMenu`). `buildPaletteCommands` rebuilds the registry on every open, GROUPED under dim section headers (`paletteCommand.header`) in fixed order, NAVIGATION FIRST — **Go to pane** (one row per pane across all tabs, labelled `<tab>.<pane> · <type>[· name]` + short CWD detail so same-name/same-dir panes are distinct), **Tabs** (switch-to first, then new/close/rename/cycle-color, then move-left/move-right, then the six `Layout:` rows acting on the active tab — `palActTabLayout`, arg = the action id resolved through `layoutKindFor`, greyed together when `tabArrangeable` fails), **Pane** (actions on the active pane), **Projects** (new/rename/remove, previous, attention queue, then move-up/move-down, then the sidebar toggle), **System** (settings/plugins/memory/about/logs/redraw). The four reorder rows are GREYED at the ends of their list rather than hidden — the row stays where the eye expects it and the disabled state says why, the same choice Ctrl+N makes for an unavailable plugin. Per-active-pane gates (`Input history` needs `record_history`, `Open lazygit` needs the binary) and toggle labels (mute/eager) reflect current state. Fuzzy match is a hand-rolled greedy subsequence scorer (`fuzzyScore`/`commandScore`) — case-insensitive, rewards consecutive runs + start/separator boundaries. `filterPalette` has TWO modes: empty query = browse (all rows incl. headers, registry order); non-empty = search (headers dropped, matches stable-sorted by score). `paletteCommand.selectable()` (= `!header && enabled`) gates cursor movement (`firstSelectable`/`nextSelectable` skip headers + disabled rows, no wrap) and Enter. `executePaletteCommand` is a THIRD dispatcher (alongside the key switch and context menu) that routes each `paletteAction` into the SAME existing handler methods — pane-scoped actions act on the active pane; `palActGoToPane`/`palActSwitchTab` change the active tab/pane (go-to clears the old tab's active-pane `.Active` flag BEFORE `switchTab` moves `m.activeTab` — load-bearing ordering). Reuses four handlers extracted from `handleKey` for this: `openCloseTabConfirm`/`beginTabRename`/`openCreatePaneDialog`/`forceRedraw`. Input: `msg.Text` typing gated by `isPrintableText` (drops control chars incl. tab); paste (`tea.PasteMsg`) folded into the query via `sanitizePaletteQuery` (dedicated `dialogCommandPalette` branch — else it would leak into the hidden pane's PTY); `ctrl+p`/`ctrl+n` alias up/down. No-op in notes mode (explicit `openCommandPalette` guard — `notesKeyExempt` governs only the editor-focused path). `renderCommandPalette` returns box CONTENT (renderDialog sets `width = paletteWidth`, clamps to `m.width-2`); `paletteInnerWidth` is `boxW-6` (2 border + 4 padding — lipgloss draws the border INSIDE `.Width`, so a full-width row of `boxW-4` soft-wraps its right-aligned shortcut onto the next line), and rows/headers/hints all clamp via cell-aware `truncateToWidth`/`lastCellsToWidth` so wide-glyph names and long queries never wrap the border.

**Content search is UNIFIED into the palette** — there is NO `/` prefix or separate mode. Whenever the query is non-empty, `afterPaletteQueryChange` refilters the commands AND fires a debounced content search over every pane's buffered scrollback (all tabs, incl. background + muted), via IPC pair `MsgPaneSearchReq`/`MsgPaneSearchResp`. Daemon side (`internal/daemon/search.go`): `scanPaneMatches` counts per-line matches + captures the last (most-recent) match as a preview excerpt; `Daemon.searchPanes` scans all panes' loaded `OutputBuf`, never spawns a dormant pane; `paneSearchResponse` (the testable split of `handlePaneSearchReq`) MUST echo `req.Query` VERBATIM — the query is untrimmed and daemon-side normalization would make a whitespace-bearing query look permanently stale. TUI side (`internal/tui/palette_search.go`): 150ms debounce (`paletteSearchDebounce`) coalesces keystrokes; `applyPaneSearch` drops stale responses by comparing the daemon's echoed query to the current `m.palette.query`, and stores each hit AS a `palActGoToPane` `paletteCommand` (label via `paneNavLabel`/`formatPaneNav`, `N×`[` capped`] detail from the PER-HIT `PaneSearchHit.Truncated`, `excerpt` for the preview line). `paletteDisplay()` (palette.go) assembles the ONE list the cursor walks: filtered commands, then — for a non-empty query — a dim `Found in panes` header + the hit rows (or a single dim status row: `Searching…` / `Search timed out — is the daemon running?` / `No matches in any pane`; the payload-level `Truncated` renders as a trailing "some panes hit the cap" note). Because hits are `palActGoToPane` rows, cursor nav (`nextSelectable`/`clampPaletteCursor`), Enter dispatch (`executePaletteCommand` → shared `goToPane`), and row rendering (`renderPaletteLine` + the `excerpt` second line) all reuse the command machinery — no separate content view. `paletteSearchTimeout` (3 s `tea.Tick`, a LOCAL timer that must never re-arm `listenForMessages`; both it and the debounce compare on `m.palette.query`) turns a never-answered request — wedged daemon, or a new TUI against a daemon whose `handleMessage` has no case for `pane_search_req` and silently drops it — into the diagnosable timed-out row instead of an endless `Searching…`. Deferred to Phase 2: per-plugin/instance quick-create, `:` command mode, MRU ordering.

## Pane context menu

### Pane context menu

right-click on a pane (no selection active) or `quick_actions` (default `alt+a`; the M1 `ctrl+a` placeholder was rebound — ctrl+a is readline home) opens a per-pane action popup (`internal/tui/ctxmenu.go`) — a compositor overlay via `overlayAt` (compose.go), NOT a dialogScreen. Targets the pane under the cursor (blue `ctxTargetHighlight` border), dispatches into the existing keybinding handler methods (extracted: `openClosePaneConfirm`/`openRestartPaneConfirm`/`beginPaneRename`/`toggleFocusForActiveTab`/`openHistoryForActivePane`), disabled rows greyed (history without `record_history`, lazygit without binary). "Mark attention" SENDS `MsgUpdatePane{PinnedAttention}` — the pin is daemon-owned and persisted (see `projects.md`), so the row must not write `PaneModel.pinnedAttention` itself: `syncPaneMeta` overwrites it on every broadcast, and a local flip would be reverted within 5 s by the git ticker alone. It survives focus (`ackFocusedPane` never clears it; `tabPinnedAttention` colors the tab label, including the active tab) and renders PURPLE 141 — deliberately not `unseen`'s green, which it used to share, because only `unseen` clears itself when you look at the pane. **`ackFocusedPane` clears `unseen` and nothing else**: `blockedSince`/`blockedReason` also survive focus (it runs on every message, including the 100 ms spinner tick, so clearing there destroyed the mark before it could be seen — see `hooks-and-sessions.md`), and `paneRow` suppresses the blocked glyph for the focused pane instead. That is what keeps **"Clear attention"** the only non-agent route to a clear, and therefore the only way to dismiss a stuck `▲` on a pane you are not going to focus; it drops all FOUR marks together, because clearing one leaves the row looking half-worked. Three of them are client-owned and cleared in place; the pin is sent, UNCONDITIONALLY and never gated on the local value — that value reports only what the last broadcast said, so a Mark followed by a Clear before the round trip returned would send nothing and then let the Mark's own broadcast restore the ◆ after the user cleared it. Menu state is `Model.ctxMenu` (zero value = closed), vanished-target close guarded at the top of `Update`, closed on window resize. Right-click with a selection still copies (split-by-selection). Layout: title row = target pane's `paneDisplayName` (width capped by `ctxMenuTitleCap`, truncated at render) + blank separator + items with a blank row at group boundaries only (`ctxMenuItem.gapAfter`: view actions | pane settings | destructive; `ctxMenuState.spaced` auto-falls back to compact when the box exceeds the content height — geometry lives in the `gapsBefore`/`itemContentRow`/`itemAtContentRow` trio). The focus row's label is stateful (Enter/Exit focus mode). Hover-to-highlight works because `View()` switches `v.MouseMode` to `tea.MouseModeAllMotion` while the menu is open (cell-motion never delivers buttonless hover) — and whenever the project sidebar is painted, for its own row hover — and back to cell-motion otherwise.

**A menu row REFUSES when its target is no longer in the ACTIVE tab.** Eight of the ten items dispatch through `activeTabModel().ActivePaneModel()` (shared with the keybinding and palette paths), which is why every entry point focuses the pane before opening the menu — but that establishes the property at OPEN time and says nothing about EXECUTE time: MCP `set_active_pane` (`setActivePaneMsg` → `jumpToPane`) moves the active project AND tab, and the vanished-target guard at the top of `Update` closes only a menu whose target is GONE, not one whose active tab moved — so Rename seeded the on-screen pane's name, Mute toggled it, and Restart/Close armed a confirm for it. Keyboard and mouse cannot reach that state; MCP is the one producer that can. `executeCtxMenuItem` therefore tests `proj != m.cur() || tabIdx != m.activeTabIdx()` BEFORE the `ActivePane`/`Active` sync, so a refused execute leaves nothing half-applied on a background tab, and it refuses ALL ten rows — including the two attention items that resolve `paneID` directly and could still have acted correctly, because "two of ten rows work after the tab moved" is a rule nobody can hold and the remedy is a second right-click. A future entry point that opens this menu on a pane outside the active tab without focusing it first will find every row inert: focus first, rather than widening the guard.

**Move to tab… sits directly after Rename pane, in the pane-settings group,
and is GREYED rather than hidden.** `buildCtxMenuItems` sets its `enabled` from
`len(movePaneCandidates(pane.ID)) > 0` — the pane menu's own convention: four
other rows already grey out this way (Input history, Open lazygit, Open hunk,
Clear attention), unlike the tab menu's Move to project…, which hides.
Hiding this one instead would make it the only row, among the other twelve,
whose PRESENCE on screen depends on pane state rather than its `enabled` flag
alone — every one of the twelve stays put and only its label or gate changes.
It stays above the destructive separator with the rest of its group, because
moving deletes nothing, and there is deliberately no replace variant — a move
has nothing to replace. Choosing it (`ctxActMovePane`) closes the menu and
opens the tab picker (`openMovePanePicker`, `tabpicker.go`) — see "Tab picker
(move pane)" below.

## Tab context menu

### Tab context menu

`ctxMenuState` carries a THIRD target discriminator, `tabID`, beside `paneID` and `projectID` — the same struct, the same render/hit-test machinery, keyed by whichever of the three is set (never more than one). Two entry points: right-click a tab in the tab bar (`hitTestTab` at `msg.Y == 0`, checked before `paneRectAt` and after the two selection-copy branches — a selection still wins) and right-click a tab heading in the sidebar's PANES section (`sidebarRowTab`, `sidebarHit`). Both call `openTabCtxMenu` without focusing or switching: unlike the pane row's right-click, OPENING needs no active-tab contract satisfied up front. Rename is the one item that still touches the active tab, and only at EXECUTE time — see "Right-click never switches tabs; Rename does" below.

**Right-click never switches tabs; Rename does.** The menu opens on whichever tab the cursor landed on, active or not, and the active tab is unchanged until an item is actually chosen. `executeTabCtxMenuItem`'s `ctxActRenameTab` branch calls `switchTab` first (only when the target isn't already active — a pointer receiver, sequenced on its own statement, never mixed into the return expression) and then `beginTabRename`, so Rename edits the tab you clicked rather than seeding the currently-active one.

**The colour list re-populates the same menu in place.** `ctxActTabColorList` calls `openTabColorList`, which replaces `items` with `buildTabColorItems(tab.Color)` — one row per `tabColors` entry, painted in that colour (`renderCtxMenu`: an enabled, non-cursor row with `item.color != ""` renders in that foreground instead of `ctxMenuItemStyle`; the cursor row's reverse video shows it as a background instead), the current colour marked with a leading `✓ ` (a `"  "` two-cell blank on every other row, so `innerWidth` — measured on the label before styling — stays honest). Esc closes the whole menu; there is no "back" item. Choosing a colour (`ctxActSetTabColor`) is the same optimistic-local-write-plus-send shape `cycleTabColor` already uses: `tab.Color = item.color` locally, then `updateTab(tab.ID, tab.Name, item.color)`, which sets `ClearColor` when the colour is empty — exactly what choosing Default needs.

**The uniform refusal is the same one the pane menu makes.** `executeTabCtxMenuItem` tests `proj := m.projectOf(tabID); proj == nil || proj != m.cur()` before anything else: every entry point shows only the active project's tabs, and MCP `switch_project` is the one producer that can move the active project underneath an open menu with no keyboard or mouse event involved. The tab's index is resolved with an explicit loop over `proj.tabs`, never `indexOfTab`, which answers 0 on a miss — indistinguishable from "the first tab", the one target a refusal must never silently redirect to.

**The prologue needs its own arm, for the reason the project menu already has one.** A tab menu's `paneID` is empty, so testing `findPaneAndTab(m.ctxMenu.paneID)` alone would close it on the very next message — any spinner tick, PTY chunk or resize. The tab arm checks `m.projectOf(tabID) == nil` instead, sitting between the project arm and the pane else-arm; there are now three kinds, each checked against its own target.

**`openTabCtxMenu` refuses to open — without mutating anything — while notes mode, an inline rename, a pane rename, or a dialog owns input**, the same gate `openCtxMenu`'s pane menu path assumes at its entry points. Notes mode and an inline rename would be stranded behind a menu they cannot see; Rename switching tabs out from under the notes editor would leave it bound to a pane that just left the screen (`switchProject`'s own notes comment covers the same hazard). The usual narrow-terminal bail applies too: `openTabCtxMenu` and `openTabColorList` both return without mutating state when even the compact box cannot fit inside the content area, rather than leave an invisible menu that still owns every keystroke.

**Move to project… is the LAST row, shown only when there is somewhere to
move to.** `buildTabCtxMenuItems` appends it only when
`moveTabCandidates(tab.ID)` is non-empty — same-Dest, `projectActionable`
projects other than the tab's own. It is HIDDEN, not greyed, on a
single-project workspace: Rename and Set color… always have something to do,
so this is the only row that can run out of candidates, and hiding is the
right answer for a row nobody can ever act on. Choosing it (`ctxActMoveTab`)
closes the menu and opens the fuzzy project picker (Alt+P) in MOVE mode
(`openMoveTabPicker`) rather than a sibling dialog — see `projects.md`'s "The
project picker's move mode" for the picker half, including why the scope has
to live inside `filterProjects` rather than being fixed at open time.

**Layout… re-populates the menu in place, like Set color….** `buildTabCtxMenuItems` puts it after Set color… and before Move to project… (which stays LAST), GREYED — never hidden — when `tabArrangeable` fails (fewer than two panes, or `tabLayoutBusy`: a worktree create/replace, a template not laid out, a `PreparingWorktree` leaf, or this client's own `pendingSplit`). `ctxActTabLayoutList` calls `openTabLayoutList`, which swaps in one `ctxActTabLayout` row per `layoutPresets` entry (the arrangement rides on `ctxMenuItem.layout`) and CLOSES the menu when the six-row box cannot fit — at `minTermHeight` the four-row tab menu fits and the list does not. Choosing a row calls `arrangeTab` on THAT tab without switching to it; `applyTabArrangement` re-checks everything, so a tab that turned busy while the list was open is refused with a flash rather than trusted from the open-time grey. `layoutPresets` (`arrange_apply.go`) is the single table the menu, the palette rows and the `tab.layout_*` late-tier arm all read.

## Tab picker (move pane)

### Tab picker (move pane)

The pane context menu's **Move to tab…** row opens a SIBLING of the fuzzy
project picker (`internal/tui/tabpicker.go`), not a mode of it. The project
picker's move mode (`projects.md`'s "The project picker's move mode") reuses
that dialog because moving a TAB is still choosing a PROJECT — the row type is
unchanged. Moving a PANE is choosing a TAB, across every project on the host,
which is a different row type, a different scope function, and a different
close condition, so a third `*ProjectModel`-typed mode was rejected in favor of
a second small dialog that shares everything actually shareable: `fuzzyScore`,
`dialogInnerWidth`, `lastCellsToWidth`/`truncateToWidth`, `sanitizeRemoteText`,
and the `dialog*` styles.

**The scope lives in `filterTabPick`, via `movePaneCandidates`, and it has
to.** Exactly like the project picker's move mode, `model.go`'s broadcast
refresh recomputes `m.tabPick.filtered` from `filterTabPick` on every
`workspace_state` while the picker is open — a scope captured only at OPEN
time would be widened back to every reachable tab by the next broadcast (the
git ticker alone delivers one every 5 s). `movePaneCandidates` (`ctxmenu.go`,
beside `moveTabCandidates`) is the pure helper both the menu row's `enabled`
gate and the picker's scope call: same-Dest, `projectActionable` projects,
excluding the pane's own tab and any tab `tabInFlight` — a worktree create or
replace targeting it, a template layout not yet applied, or a leaf still
carrying `PreparingWorktree` (the new-tab worktree placeholder). The pane
itself must not be preparing and its own tab must not be in flight either, or
there is nowhere for it to safely leave from.

**The rows are IDs, never pointers.** `tabPickRow{tabID, label}` — a broadcast
can rebuild every tab under an open picker, and a `*TabModel` captured before
that rebuild can point at a discarded tree. `label` is the RAW `"project /
tab"` string and is sanitized only at render, the render-only rule every other
daemon-sourced string in this package follows.

**It closes when the PANE leaves its SOURCE tab, not when a named tab
vanishes.** `tabPickState.srcTabID` is captured at open; `tabPickSourceIntact`
re-resolves the pane via `findPaneAndTab` and compares its current tab against
that snapshot. This is a stricter and different condition than the project
picker's move-mode vanish-close (which asks only whether the TAB it names
still exists) — a pane can leave its tab by MOVING, not just by the tab being
destroyed, and either way the picker is now offering to move a pane out of a
tab it is no longer in. Gated on `m.dialog == dialogTabPick`, for the same
reason the project picker's own gate is: a dialog that REPLACED this one
without going through `closeTabPicker` (a `PluginErrorMsg`, say) must not be
dismissed by a broadcast mistaking it for the picker it no longer is.

**Enter re-checks BOTH the source and the target before sending, and sends
nothing on either failure.** The source check is `tabPickSourceIntact`, shared
with the broadcast refresh's vanish-close. The target check re-derives
`movePaneCandidates(paneID)` rather than trusting the filtered snapshot the
cursor is pointing at — a target can go ineligible between open and Enter
with no broadcast required for THIS client to know, since `worktreeCreates`/
`worktreeReplaced` are THIS client's own in-flight state, armed by its own
dialog interactions elsewhere, not something a broadcast populates. The
realistic trigger is therefore this client starting its OWN worktree create or
replace in the target tab meanwhile, its host going offline, or the target tab
itself being destroyed — not another client's worktree add, which reaches this
check only indirectly, via the `PreparingWorktree` leaf a broadcast DOES carry.
Either failure closes the picker and sends nothing; never
switches tabs or projects, and never mutates the layout tree — the daemon's
`move_pane` broadcast is what places the pane (see `tui-rendering.md`'s "Panes
moved between tabs").

**`sendMovePane` follows `sendMoveTab`'s exact shape**: the destination is
resolved on the Update goroutine via `destOfPane`, never inside the returned
closure, and the send is `sendForDestStrict` — `Router.Send` silently drops a
message for a dest with no connection, which would report a move that never
happened as having succeeded for a user-confirmed action. `movePaneFailedMsg`
is the send-result twin of `moveTabFailedMsg`: a send result, not an IPC
response, so its `Update` arm must not re-arm `listenForMessages`.

## Claude resume picker

### Claude resume picker (setup dialog "Session" field)

`[command] sessions = "claude"` plugin opt-in (`claude-code.toml` schema_version 9; `""`/`"claude"` valid, unknown fails plugin load, and `sessions` without `prompts_cwd` ALSO fails — the listing is scoped to the selected directory, so the pair is rejected rather than rendering a field that can never list anything) inserts a `"session"` field in `setupFieldKind`/`setupFieldCount`. Field order is CWD → kube → toggles → worktree → session → Continue: session sits after the worktree field (a `prompts_cwd` picker over the directory's existing git worktrees, added ahead of it in the same ordering) because the session listing is scoped to whichever directory the worktree choice settles on, not just the browsed CWD; session is LAST because it is the only field that expands, so focusing it cannot shift the fixed-height rows above. IPC pair `MsgClaudeSessionsReq{CWD}`/`MsgClaudeSessionsResp{CWD,Sessions,Truncated,Error}` (`internal/daemon/claudesessions.go`): `handleClaudeSessionsReq` runs on a WORKER GOROUTINE (file I/O — same rule `MsgStageUpdateReq` follows) behind a `sessionScanning` single-flight atomic (also `updateStaging`'s precedent — one scan is up to 200×64 KiB of reads, so an unguarded handler lets a looping client stack fd-holding goroutines until the daemon starves; the rejection still echoes the CWD or the TUI drops it as stale). `claudeSessionsResponse` is the pure decode→scan→annotate→echo split; it scans `EvalSymlinks(req.CWD)` because `handleCreatePane` resolves before spawning and claude keys its project dir off the RESOLVED path (scanning the raw value lists an empty directory whenever the user browsed through a symlink), but `CWD` echoes VERBATIM — that contract is the TUI's staleness check, not a statement about what was read. `liveClaudeSessionIDs` marks sessions held by a live pane: captures `(paneID, type, session_id, running)` under `PluginMu`, releases, THEN reads hook id files off-lock (`readHookSessionIDFn` wins over `PluginState`, which is only refreshed at shutdown and reports a pre-rotation id); only panes with a live PTY count, or an exited pane would hold its transcript hostage forever. Spawn path: `CreatePanePayload.ResumeSessionID` → `d.applyResumeSessionID`, which rejects on TWO grounds, each degrading to a fresh session — a non-canonical-UUID shape (it reaches argv; logged by LENGTH only, and the loose `^[0-9a-fA-F-]{32,64}$` used elsewhere would admit all-dash/leading-dash flag-shaped tokens) and a session a live pane already holds.

**That second check is where the "already open" guarantee actually lives** — the TUI greys those rows out, but that is presentation: any IPC client can send the id directly, and even the TUI fetches its listing at T0 and commits at T1. The occupancy test and the write it gates run under `Daemon.resumeClaimMu` as ONE atomic step, and consult `claimedClaudeSessionIDs` (= live panes PLUS panes that have claimed a session but have no PTY yet) rather than `liveClaudeSessionIDs` (running only, which is what the picker DISPLAYS). Both halves are required: `handleCreatePane` runs on the requesting conn's dispatch goroutine, so two clients racing on one session would otherwise both see it free — neither has spawned, so neither is visible to the other — and both would spawn `--resume` on one transcript. `handleReplacePane` therefore claims only AFTER `ReplacePane` publishes the pane, or its claim is invisible to the racing caller. Exited panes never count (their transcript is free). Then → `PluginState["resume_session_id"]` → `resolveSpawnArgs(p, pane, restoring, resumeID)` emits `--resume <id>` INSTEAD of the preassign_id `StartArgs` (`--session-id <new>` + `--resume <existing>` are contradictory), after `InstanceArgs` so toggles still compose. `resumeID` is a PARAMETER, captured by `spawnPane` under `PluginMu`, never read from the map inside `resolveSpawnArgs` — a concurrent map read/write is a fatal runtime throw and the scraper + `refreshPluginStateFromHooks` are live writers. `spawnPane` seeds `session_id` from it rather than minting a UUID, and — because `handleRestartPaneReq` also spawns with `restoring=false` — prefers a hook-recorded id over a stale creation-time pick, retiring the key so Alt+R reattaches to the CURRENT conversation rather than the one chosen days ago. `refreshPluginStateFromHooks` deletes the key once the hook confirms the pane's own session, so it can only ever cover the first-boot gap. `claudeResumeTemplate` falls back to it ahead of `--continue` (a restart before the SessionStart hook fires would otherwise attach to the most-recent session in the CWD, i.e. the one NOT chosen). TUI (`internal/tui/sessions.go`): field is collapsed to one line until focused, `ensureSessionScan` fires on first focus per CWD (a fresh pane costs zero session I/O) and RETRIES after a timeout/failure (only `scanning`/`ready` are treated as settled — the timeout message invites the retry it would otherwise refuse), 3 s local timeout tick (must NOT re-arm `listenForMessages`; the `claudeSessionsRespMsg` branch MUST). `sessionVisibleRows()` shrinks the list on a short terminal because `renderDialog`'s `lipgloss.Place` does not clip and a fixed second full-height list pushes `[Continue]` off-screen. Row width comes from `setupTextWidth()` = `setupDialogWidth() - setupBoxChrome` (6 = 2 border + `Padding(1,2)`'s 4), the single budget every setup-dialog line derives from — lipgloss draws the border INSIDE `.Width` (same accounting as `paletteInnerWidth`), so the older `width-4` reading left every row two cells past the wrap limit and reflow dropped each row's last word onto its own line at column 0. `TestSetupBoxChrome_MatchesLipglossWrapLimit` pins the constant two-sidedly against lipgloss's actual behaviour (too small wraps; too large truncates rows early, which no screenshot reveals). Blocked rows truncate the TITLE and keep the `[open in …]` marker — appending it and truncating the whole row dropped the marker off exactly the long rows that needed it. In-use rows are rendered but Enter is refused — the cursor still lands on them so the footer explains why (Ctrl+N greyed-plugin precedent, not the palette's skip). Changing the CWD clears the choice in BOTH `ensureSessionScan` and `submitSetupDialog` — the submit-time guard is the load-bearing one, since the user can move the browser and press Continue without ever re-focusing the field.

**Detail panel (`i`)**: second IPC pair `MsgClaudeSessionDetailReq{CWD,SessionID}`/`MsgClaudeSessionDetailResp` → `claudesessions.ReadDetail` (worker goroutine, own `sessionDetailReading` single-flight — sharing `sessionScanning` would fail the panel exactly when a listing is in flight, which is when it opens). The session id is a FILENAME COMPONENT, so it is validated against `resumeSessionIDRe` at the handler and re-checked for separators in `ReadDetail`. Reads stream the whole transcript (the last prompt is only knowable at the end) but reject each line by byte-compare before any unmarshal — 88 MB in ~1 s. Only `promptSource=="typed"` entries count: claude records a tool RESULT as a `type:"user"` entry, and an assistant-entry count was tried and dropped (11638 against 87 prompts, because each tool call is its own entry — and confirming those entries was what made the scan 20× slower). TUI state is `Model.sessionDetail sessionDetailPanel` (zero value = closed, the `ctxMenu`/`palette` shape); the panel REPLACES the list in the same field (no overlay plumbing) and is height-capped to `sessionVisibleRows()+1` so opening it cannot grow the dialog. Responses are matched on BOTH echoed keys (id + CWD) because the cursor keeps moving while a read is in flight; `↑`/`↓` re-request for the newly highlighted row. Esc is intercepted in `handleCreatePaneSetupKey` BEFORE the dialog-wide Esc branch, or the first Esc would abandon pane creation

## Input history

### Input history (AI panes)

`internal/panehistory/` — per-pane store of submitted user prompts at `~/.quil/history/<paneID>.jsonl` (one JSON `Entry{v,ts_ms,session_id,text}` per line; `Append` skips empty/whitespace and caps text at 64 KiB rune-safe with `…[truncated]`; `Read` uses `bufio.Reader` (no line-length cap) and skips malformed/partial lines; `Compact` ring-trims to `MaxEntries`=200 via temp+rename; `PreviewLine` flattens one entry to a SINGLE display line — every whitespace run collapses to one space and C0/DEL/C1 are dropped, because the row is drawn inside a fixed-width bordered modal and a prompt is free text a user can paste an ANSI escape into; U+009B is the C1 CSI introducer, which no `r < 0x20` filter catches. Ranging a Go string turns an invalid byte into `utf8.RuneError`, so the output is always valid UTF-8 for lipgloss to measure).

**Synthetic-turn filter**: Claude Code fires `UserPromptSubmit` for machine-injected turns too — a finished background Task resumes the loop by submitting a `<task-notification>…</task-notification>` block, and a subagent reporting to its parent arrives as `<agent-message from="…">…</agent-message>`; both would otherwise pollute history (the second was the one users actually saw filling the list). `IsSyntheticPrompt` (trimmed text must BOTH open with SOME known tag — each open tag omits the closing `>` so an attribute still matches — AND close with SOME known end tag, so a real prompt merely quoting a tag is preserved) gates all three paths.

**The two ends are matched INDEPENDENTLY, not as a pair**: with parallel subagents one turn carries a `<task-notification>` and an `<agent-message>` concatenated, and a pair-wise test matches neither (the first tag's open hits but not its close, the second's close hits but not its open) — letting exactly the noisiest machine turns through. No real prompt both starts with one of these tags and ends with one. The filter runs on: `Append` skips recording it, `Read` filters it (via `readRaw`+`filterSynthetic`, so pre-existing junk never displays and the `MsgPaneHistoryEntryReq` fetch can't resolve it), and `Compact` drops it when it rewrites. `Compact` rewrites ONLY when the number of REAL (post-filter) entries exceeds `keepLast` — gating on the raw line count would let historical junk push a few-real-prompt pane over the cap and trigger a needless rewrite that races the hook's cross-process `O_APPEND` (losing a concurrently-appended prompt). Because `Append` no longer records synthetic turns, on-disk junk is a finite non-growing residue, purged only as a side effect of a genuine over-cap trim of real entries. Source is hooks only — the Claude `UserPromptSubmit` hook (`claudehook/runhook.go`) appends the full prompt when `QUIL_RECORD_HISTORY=1`, set at spawn for plugins with `[command] record_history = true` (claude-code; **OpenCode is a follow-up** — its `chat.message` handler doesn't yet extract message text). Entries are keyed by `ts_ms` (the stateless hook can't compute a seq). Daemon serves two IPC pairs: `MsgPaneHistoryReq`→previews (newest-first, opportunistic `Compact` on read) and `MsgPaneHistoryEntryReq`→full text by `ts_ms` (`Found=false` if compacted away). History survives daemon restart (NOT truncated like the event spool) but is unlinked in `cleanupPaneArtifacts` on pane destroy. TUI: `internal/tui/history.go` mirrors the memory-dialog pattern — `dialogCommandHistory` modal (opened via `command_history` keybinding, default `alt+shift+i`; in `notesKeyExempt`) lists the active pane's previews; `Enter` fetches full text and opens it in the existing read-only log-viewer editor via `openReadonlyText(label, content)`. Every `historyListMsg`/`historyEntryMsg` Update branch MUST re-arm `m.listenForMessages()` (like `memoryReportMsg`) or the IPC listen loop dies. Unsupported pane → empty state. `internal/panehistory` is stdlib-only so the hot-path hook subprocess can import it.

**List geometry**: box is `historyDialogWidth`=100 and rows budget `inner - historyRowPrefix` where `inner = dialogInnerWidth(m.width, historyDialogWidth)`; the shipped version budgeted `boxW-4`, so every row sat two cells past lipgloss's wrap limit and reflowed onto a second line. `dialogInnerWidth(termW, boxW)` (dialog.go) is now the ONE place renderDialog's terminal clamp and the `dialogBoxChrome`=6 subtraction live — `paletteInnerWidth`, `historyInnerWidth` and `setupTextWidth` all derive from it, because a copy that drifts reintroduces exactly that reflow silently while the other copies' tests stay green. Every status line (`Loading…`, the timeout message, the unsupported/empty messages) truncates to `inner` too: at `minTermWidth`=40 the box clamps to 38 and inner to 32, shorter than the unsupported message, and a reflowed line eats one of the chrome rows the height budget assumes. `historyMinRows` is **1, not a friendlier number** — `lipgloss.Place` does not clip, so any floor above the height actually available manufactures the overflow it looks like it prevents (a 3-row floor forced a 10-row box onto 6-9-row terminals, each of which had room for a shorter one). `historyWindow(total, cursor, scroll, visible)` is pure and is called by BOTH `syncHistoryScroll` (after every cursor move) and `renderCommandHistory`, because render must not depend on Update having run — a `WindowSizeMsg` can change the row budget between them. It re-derives the origin from the cursor and clamps to `total-visible` AFTER, in that order: a stored scroll can outlive the list it was computed for and would otherwise draw blank rows under the final entry.

**The entry viewer is the one read-only buffer that opts into `SoftWrap`** (`openReadonlyText`, which also opens at the top rather than the log viewer's end-of-buffer): a prompt is frequently one very long logical line, and with hard truncation everything past the right edge is unreachable — including unreachable to the selection the user opened it to copy, since there is no horizontal scroll. `SoftWrap` must be set BEFORE the position, since it makes `ScrollTop` a VISUAL row index. Mouse selection in that viewer lives in `internal/tui/viewer_mouse.go` + `logViewerPosAt` (model.go, beside `notesEditorPosAt`); `viewerOwnsMouse()` is checked FIRST in every mouse branch of `Update` because `View()` paints the full-screen viewer over panes, sidebar and lazygit overlay alike, so input priority has to match paint priority. Immediately after it sits `modalSwallowsMouse()` (= `m.dialog != dialogNone`), which fixed a **pre-existing bug affecting every dialog**: `View()` renders ONLY the dialog while one is open, yet the four mouse branches had no dialog guard, so a left-press inside a modal armed `hitTestSplitBorder` and the release ran `finishSplitDrag` — moving a split ratio, resizing two PTYs and persisting the layout to the daemon with no visible feedback; a press at row 0 reached `hitTestTab` and switched tabs behind the modal. Order is load-bearing: the viewer IS a dialog, so a blanket swallow ahead of `viewerOwnsMouse` would take back its drag-selection. `newLogViewerEditor` has a POINTER receiver purely so it can `clearDragState()` — terminals routinely drop the release when the button comes up outside the window, and nothing on the close path resets `viewerMouseDown`, so the next viewer's first hover resumed the previous drag from a document position in a different buffer.

**`historyReqTimeout`** (3 s, `historyTimeoutMsg` → `applyHistoryTimeout`, `r` to retry) bounds the list request: `loading` was otherwise cleared only by `applyHistoryList`, so a response that never arrives — dropped, or rejected by `DecodePayload`, which `listenForMessages` answers with a bare `listenContinueMsg` — left the modal on `Loading…` forever. It is a LOCAL timer and its Update arm must NOT re-arm `listenForMessages` (same rule as `paletteSearchTimeout`/`sessionScanTimeout`). `scrollViewer` measures its bottom stop against `visualLayout`, not `len(Lines)` — with wrapping, one prompt is a single logical line spanning many screen rows. The selection primitives (`clampPos`/`setCursorAt`/`beginSelectionAt`/`extendSelectionAt`) sit on `TextEditor`; `NotesEditor`'s exported `SetCursor`/`BeginSelection`/`ExtendSelection` delegate to them.

**Sanitization is on BOTH sides of the socket, following the `claudesessions` precedent** — a recorded prompt is free text the user pasted into, and neither the list row nor the full-screen viewer passes through the VT emulator that makes pane output safe (a full-screen editor is not a pane), so an OSC 52 in a prompt would set the system clipboard on re-read. Daemon side: `PreviewLine` drops Cc **and Cf** (bidi overrides/isolates and ZWSP are printable to `IsControl` and invisible to `IsSpace`, so they defeat both the control filter and the whitespace collapse — and the row is what the user reads before pressing Enter). Client side: `applyHistoryList` re-runs `claudesessions.SanitizeTitle` on every arriving `Preview` and the `historyEntryMsg` arm runs `SanitizePrompt` on the full text, because under `--remote` the daemon is on a host the user may not control and the version handshake proves the binaries match, not that the peer is honest; `truncateToWidth` is ANSI-aware, so an escape measures zero cells and survives truncation intact. `SanitizePrompt` (not `SanitizeTitle`) for the viewer: line breaks are most of a prompt's readability, and its tab→space mapping is needed anyway since the editor does not expand tabs and a literal one drifts the columns its selection math assumes

## Settings persistence

### Settings dialog persistence

every Settings setter (snapshot interval, ghost dimmed, ghost buffer lines, mouse scroll lines, page scroll lines, log level, show disclaimer) flips `m.configChanged = true` so edits survive `cmd/quil/main.go`'s `if m.ConfigChanged()` check on TUI exit. Earlier versions only flagged the disclaimer field, silently dropping every other Settings edit. Log-level changes apply on the next launch (no live re-init); the file handle owned by `main.go` isn't re-plumbed into the Model.

**An About row whose sub-dialog is drawn at a width OTHER than `dialogWidth` must return `tea.ClearScreen`.** Both boxes are centred by `lipgloss.Place`, so the narrower one's border sits INSIDE the wider one and the wider one's own edges land on cells Bubble Tea v2's diff considers unchanged — the old border stays painted until something else forces a full frame, which in the report was the user clicking away and back. That is Shortcuts (`shortcutsDialogWidth` 100), Processes (`processesDialogWidth` 92) and What's New (`whatsNewWidth`, up to `whatsNewMaxWidth`); Settings and Plugins render at `dialogWidth` and need nothing. The palette's `palActShortcuts` row and the `system.shortcuts` key already cleared, which is why the same dialog looked correct when reached any other way. `TestAboutMenu_OpeningAWiderDialogClearsTheScreen` is table-driven over the rows and refuses to pass vacuously if a listed dialog's width ever equals `dialogWidth`. The EXIT path needs it too and only What's New already had one (`whatsnew.go`), so the debris was entry-only there.

**The Shortcuts list marks its cursor row** (`> ` replacing the indent, plus `dialogSelected` on the description). `shortcutsCursor` moved and `historyWindow` kept it on screen, but nothing drew it — so the only visible effect of an arrow key was the whole list sliding once the cursor reached the window's edge. The marker REPLACES `shortcutsRowIndent` rather than prefixing it, via `padOrTrunc` and not `truncateToWidth`: that helper cuts but never PADS, so it would hold the key column in line only while `"> "` happens to be exactly the indent width. The cursor is reset on the way IN as well as on Esc — Esc is not the only exit, and any other left a stale cursor for the next open.

**Stop daemon** is NOT a Settings row — it lives on the F1 → About (root) menu as item index `aboutStopDaemonIndex` (9, last), alongside Settings/Shortcuts/Plugins/Processes/log viewers (handled in `handleAboutKey`). Selecting it transitions to `dialogConfirm` with `confirmKind = confirmKindShutdown`.

**`y` (not Enter) is required to accept** — Enter is the universal commit/toggle key, so reserving it from the shutdown confirm prevents finger-memory misclicks from killing the daemon and every pane child. The Enter/`y` handler sends `MsgShutdown` **synchronously** via `m.client.Send` (not via `tea.Batch` which gives no ordering guarantee and would race `main.go`'s `defer client.Close()`), then returns `tea.Quit`. Final snapshot is written in the daemon's stop defers and panes respawn on next launch. Esc on the shutdown confirm returns to the About menu with the cursor restored to `aboutStopDaemonIndex`. The TUI's Model.client field is the local `tuiClient` interface (Send + Receive) so tests can inject a `fakeSender` — `*ipc.Client` satisfies it implicitly

## Editors and notes

### TOML editor

`internal/tui/editor.go` — full-screen multi-line text editor with rune-aware cursor, TOML syntax highlighting (comments grey, sections orange, keys blue, strings green), TOML validation on save, text selection and clipboard support. Accessible via F1 → Plugins → select plugin. `TextEditor.Highlight` field selects the highlighter (`"toml"` default, `"plain"` for notes). `TextEditor.SoftWrap` (opt-in, default false) makes long logical lines wrap onto the next visual row instead of hard-truncating with a `~`. When on, `ScrollTop` is a visual-row index and all per-keypress math goes through `visualLayout(contentW) []visualRow` (character wrap, not word wrap). Helpers: `cursorVisualRow` maps the cursor's `(CursorRow, CursorCol)` to a visual-row index (cursor on a wrap boundary attributes to the continuation row, except at end-of-logical-line); `visualToLogical(layout, vrow, vcol)` is the inverse used by mouse-click translation in `model.go:notesEditorPosAt`; `verticalMove(dir)` walks visual rows; `contentWForLayout()` is the single source of truth for `ViewWidth - gutter - 1` (floor 10). Only `NotesEditor` opts in — the TOML editor and F1 log viewer keep truncation. Soft-wrap selection rendering intersects `Sel.ColRange` with each visual row's `[Start, End)` window, so shift-arrow selections remain contiguous across wrap boundaries

### Pane notes

`internal/tui/notes.go` — `NotesEditor` wraps `TextEditor` in plain-text mode (`HighlightPlain`). Intercepts `Ctrl+S` (calls `persist.SaveNotes`, bypassing TOML validation) and `Esc` (clears selection first, exits on second press). Public selection API: `SetCursor`, `BeginSelection`, `ExtendSelection`, `HasSelection`, `ExtractSelection`, `ClearSelection`. 30s debounce via `notesTick` Bubble Tea timer — `MaybeAutoSave()` checks `time.Since(lastEditAt)` on each tick. Storage: `internal/persist/notes.go` at `~/.quil/notes/<pane-id>.md` with atomic `os.CreateTemp`+rename, `Lstat` symlink rejection, and Windows reserved-name validation. Model state: `notesMode`, `notesEditor`, `notesPaneFocused`, `notesEnteredFocus`, `notesMouseDown`, `notesAnchorRow/Col`. Layout math (sidebar + notes panel widths) lives in a single helper `notesPanelWidth()` shared by `View()` and `notesEditorBox()`.

**Auto-enters focus mode** so the bound pane fills the available area on the left; the editor takes ~40% on the right.

**Tab/Shift+Tab cycles keyboard focus** between editor (default) and the bound pane — editor focused = bright blue border + keys to editor; pane focused = dim grey border + keys to PTY. Mouse: click in editor positions cursor + focuses editor; click+drag selects (anchor resolved once at click time, stored in `notesAnchorRow/Col` so scroll cannot drift it); right-click copies selection (notes selection takes priority over pane selection); click in pane area focuses the pane. Key routing: `Alt+E` exits, `Ctrl+Q` quits with flush, `Tab`/`Shift+Tab` cycle focus, structural keys (`Ctrl+W`/`Alt+W`/`Alt+Shift+H`/`Alt+Shift+V`, plus directional `Alt+Arrow` pane-nav) flush + fall through, `notesKeyExempt` allow-list of global shortcuts (rename/dialogs/F1/`Alt+1..9`/etc.) bypass the editor when editor-focused.

**Single canonical teardown** in `exitNotesModeInPlace` (pointer receiver) — `exitNotesMode`, `applyWorkspaceState` reconciliation, and `switchTab` all delegate to it. The reconciliation also re-syncs `tab.ActivePane = bound` if the daemon promoted a different pane, so the editor stays next to its target. `main.go` calls `model.FlushNotes()` on TUI exit as a safety net

**Remote notes (`sharednotes.go`, phase 3b).** For a pane on a `shared_data` destination `openNotesEditorFor` builds a `NewRemoteNotesEditor` instead of the local-file one and sends `note_get`; the editor is read-only and its footer shows `Loading…` until the answer, or `could not load: …` on a failed or timed-out (8 s) one. Once loaded, the footer names every other reachable state: `saving…` while a `note_set` is in flight, and on a conflict `Changed by another client — Ctrl+R reload, Ctrl+S overwrite`, then `Ctrl+R again to discard your edits · Ctrl+S overwrite` once reload is armed. A conflict is raised whenever a frame's `note_rev` is newer than the editor's own AND the editor is dirty or mid-save; the same newer rev on a CLEAN editor reloads silently instead — but never while this editor's own save is unanswered, since a frame built before that save's answer can still arrive after it. Only a CONFIRMED `Ctrl+R` (a second press) may discard typed text; every other reload path leaves it alone or marks a conflict. An answer carrying a LOWER revision than the editor holds is dropped (revisions only grow on one daemon run, and the daemon answers each note request on its own worker, so an overwrite's answer can overtake the reload sent before it) — except the confirmed reload that may still discard: a daemon that crashed inside its snapshot debounce restores a LOWER rev, and the user asked for its text whatever the number. That reload may discard only while the buffer equals the snapshot taken at the confirmation, no save is in flight, and no save was answered since; "answered since" is a client-side counter (`noteSavesTaken` against `noteLoadSnapSave`), never the editor's rev, because the restarted daemon can answer the overwrite with the very rev the editor held. A confirmed reload that is dropped flashes why; a silent one is dropped silently. Remote note text has control, escape, C1 and bidi runes removed when it is LOADED (`sanitizeRemoteNote`), not only when drawn, so a later save stores the cleaned text on the daemon.

**A save outlives the editor it came from.** `Model.pendingNoteSaves`, keyed by request id, records every unanswered `note_set` — dest, pane id, text, base rev — so closing the editor (`Alt+E`, switching tabs, quitting) does not lose track of whether the daemon accepted it. `applyNoteSetResp` hands the result to the editor when it is still open and is the request that sent it; otherwise, or on a refusal, the text goes to `writeNotesConflict` under `~/.quil/notes-conflicts/<dest>-<pane-id>-<UTC timestamp>.md` and a flash says so. The same settlement runs when the destination's link drops or reattaches (`settleNoteSavesFor` — an open editor gets its save abandoned and stays dirty for the retry; a closed one's text goes to `notes-conflicts`) and from `requestQuit`, every `app.quit` arm's single exit: it flushes the open editor, quits at once with nothing pending, else waits up to 2 s (`noteQuitWait`) for pending saves before writing whatever is still unanswered to `notes-conflicts` and quitting anyway — a second quit while waiting stops waiting immediately. Text is never dropped silently; it is either saved, or it is in that directory.

### Editor selection

`internal/tui/editor_selection.go` — `EditorSel`/`EditorPos` types (rune-based, independent from terminal `Selection`). Shift+Arrow char select, Ctrl+Shift+Arrow word jump, Ctrl+Alt+Shift+Arrow 3-word jump, Shift+Home/End line select, Ctrl+A select all. Enter copies selection, Ctrl+X cuts, Ctrl+V pastes (async via `editorPasteMsg`). Selection rendering via reverse video `\x1b[7m]`, cursor within selection uses `\x1b[7;4m]` (reverse+underline). Typing with selection replaces selected text


## Processes dialog

### F1 → Processes (replaces F1 → Memory)

`internal/tui/processes.go` + `internal/proctree/` + `internal/daemon/procreport.go`.
Row 3 of the About menu was RELABELLED, not added: the menu is index-addressed
and `aboutUpdateIndex`/`aboutWhatsNewIndex`/`aboutStopDaemonIndex` are named
constants below it, so inserting a row would have moved all three including the
destructive shutdown-confirm routing.

**Nothing here infers process identity.** The previous attempt (`ab3ac99`,
removed from PR #177 before merge) scanned the CLIENT's process table and
matched image paths: on Windows `Cmdline` came from
`QueryFullProcessImageNameW` so the `mcp` token never matched, on Unix orphans
reparent to PID 1 so the liveness check never fired, and `IsBridge` substring-
matched `"quil"` against a whole path — which this repo's own directory
satisfies. All of it was also the wrong MACHINE under `--remote`. The daemon
spawned the PTY children, so it passes their PIDs to `proctree.Build` as roots;
quil's own processes self-report over the socket (`MsgClientHello`). There is no
classification left to be wrong.

**Depth 1 is the pane's own child and is never killable** — that is
restart-pane. `K` (uppercase; lowercase `k` is cursor-up, and binding a
destructive action to a navigation key is how a user kills a process while
scrolling) acts only on `Depth >= 2`, and the daemon re-derives the tree and
re-checks before signalling anything. The client's request is a proposal.

**`CPUPct` is negative for unknown, never 0**, all the way from `proctree` to
`formatCPU`'s em dash. A first sample, a newly-appeared process, a recycled PID
and an unsupported platform all mean "no answer"; `0%` reads as idle, which is
the wrong claim in a dialog for finding something that spins. Darwin's figure is
a kernel decaying average rather than a delta over our window
(`CPUSampled=false`), and the dialog footnotes that — a column that looks
uniform while meaning different things per platform is exactly the
confidently-wrong answer this feature exists to remove.

**`WithTrees` gates two things at once**: whether trees are on the wire, and
whether the daemon's collector runs at all. The status bar polls the SAME
message every 5 s for the life of the session and must never set it — trees for
forty panes are tens of kilobytes per report, and that frame on the 64-slot
must-deliver queue is the documented force-disconnect shape. The collector's
gate is a decaying deadline these requests renew, NOT a close message: a client
that crashes mid-dialog never sends one, and a renewed deadline cannot leak
because every lost message stops it.

**The single-flight MUST keep its timeout.** Collector renewals ride the same
requests, so an unbounded suppression would freeze refresh and starve the gate
together on one lost response.

`applyResourceReport` updates the status-bar total unconditionally but touches
dialog state only under `m.dialog == dialogProcesses` — the removed version
wrote `dialogCursor` unguarded, so a late scan moved the About cursor. Rows are
sized against `dialogInnerWidth`, not a literal: the removed version emitted
89-cell rows into an 86-cell budget and every row wrapped.

**The row list SCROLLS, and that is not optional.** `renderDialog` places the
box with `lipgloss.Place`, which does not clip — this file documents that in
several other places. A 33-tab workspace produces ~42 rows before anything is
expanded, so an unwindowed list draws past the bottom of the terminal and the
footer is simply gone, while the cursor still moves into rows nobody can see.
`procWindow` is the same pure shape as `historyWindow` and is called by BOTH
`syncProcScroll` and the renderer, because render must not depend on Update
having run.

**Every column is bounded in CELLS, and the assembled row is clamped again.**
`padCell`/`padCellRight` exist because `fmt`'s `%-*s` pads to a RUNE count while
`truncateToWidth` measures cells: 构建 is 2 runes and 4 cells, and
`sanitizeRemoteText` preserves printable non-ASCII byte-identically, so a remote
host's process names reach this path unchanged. The NUMERIC columns are bounded
too — PID, CPU and RSS all come off the wire, and a PID of `math.MaxInt64` is 19
characters into a 7-cell column. The final `truncateToWidth(line, inner)` in
`procLine` is a guarantee independent of the column arithmetic, which cannot
satisfy a narrow terminal on its own (`nameW` has a floor, so below ~48 cells
the fixed columns already overflow).

**`clampDepth` is a crash guard, not tidiness.** `ProcNode.Depth` is a plain int
decoded off the socket and the indent is `strings.Repeat("  ", depth+2)`, which
PANICS on a negative count — so a daemon answering `"depth": -3` kills the TUI
the moment the user expands a pane. Verified empirically.

**Nothing that blocks runs on the IPC dispatch goroutine.** `handleConn`
processes one connection's messages sequentially, so a parked handler stops that
client's keystrokes to every pane. Both the collector's first `collect()` and
the whole kill path (enumerate → verify → sweep) run on worker goroutines,
following `handleClaudeSessionsReq`'s precedent, each behind a single-flight.
The graceful pass is NOT cheap on Darwin: verifying identity forks `ps` per
process, so a subtree kill is one fork per node.

**A treeless response must not replace a tree-bearing one.** The status bar and
the dialog share `MsgResourceReportReq`, so a status-bar poll can be in flight
when the dialog opens; the response echoes `WithTrees` so the client can tell
them apart. Inferring it from a populated field instead would mistake an empty
tree for a treeless answer.

**quil's own processes report their OWN cpu and rss** (`MsgClientStat`,
`ClientStatPayload`, `QuilProcInfo.CPUPct/RSSBytes/StatAgeMS`). The QUIL section
carried no resource columns at all, so the dialog could show a pane's `claude`
burning CPU while saying nothing about the TUI that was burning more than any of
them — measured on one workspace: TUI 703 MB / 11.5% of a core against the
daemon's 65 MB / 1.0%. This is the same self-report rule the hello already
follows, for the same two reasons: the daemon cannot see a remote client's
process table at all, and a process measuring ITSELF needs none of `Sampler`'s
PID-reuse machinery, since it cannot be recycled while doing the measuring
(`proctree.SelfSampler`). The push is started inside `sendClientHello` rather
than at its four call sites, so a new durable dial cannot acquire a
reports-identity-but-never-stats bug.

**`MsgClientStat` is in `handleMessage`'s high-frequency log skip list, and that
is not optional.** Every durable client pushes one every `statPushInterval` for
its whole life, so a TUI plus ~30 bridges emits several lines a second forever —
enough to churn `quild.log` through its rotation and bury the lifecycle lines it
exists for. It is also the FIRST float any process can hand the daemon and have
retained, which is why `sanitizeClientStat` converts a non-finite reading to
unknown at the handler: `encoding/json` refuses NaN and ±Inf, and the value is
copied into every tree-bearing response, so a retained one would fail that
response for EVERY client and park the dialog on "Loading…" — the same denial
`handleClientHello` truncates its strings to prevent, reached through a number.
**The guard is belt-and-braces, not the only line of defence, and the comment
must not claim otherwise**: JSON has no literal for NaN or infinity, so
`json.Unmarshal` already rejects them and `handleClientStat` drops the message
before the guard runs. It is the CODEC that makes the hazard unreachable, so the
guard is what survives a future codec that does not.

**The stat push uses `SendDroppable`, never `Send`, and that is a correctness
requirement rather than a preference.** `ipc.Client.Send` is not a plain enqueue
— when the must-deliver queue stays full past `clientSendTimeout` it CLOSES the
connection. The TUI survives that (it redials, and the close feeds the redial
ladder), but the MCP bridge dials once in `connectToDaemon` and has no redial
anywhere, so a background push that closed its conn would fail every later tool
call for the life of that process, silently and between calls — a diagnostic
row's message taking down the link it rode in on. `SendDroppable` routes to the
droppable queue, which drops one frame and returns nil, while still reporting
`ErrSendOverflow` for a conn that is genuinely gone — so the loop can still tell
"lost one" from "stop pushing". A dropped stat ages out and renders unknown,
which this feature already treats as the honest answer.

**Aggregates are computed ONCE per response, in `applyResourceReport`, never in
`procRows`.** The tab and Total rows used to hardcode `UnknownCPU` because
walking every pane's subtree on render makes cost scale with the workspace
rather than the viewport — `procRows` re-runs on every keystroke while the
dialog is open. Doing the walk when the 5 s response arrives (`computePaneCPU` →
`processesState.paneCPU`) removes the objection without removing the number, and
is also why a COLLAPSED pane can now show its subtotal; `paneRowCPU` and
`procTreeCPU` were deleted as dead once the totals were precomputed.

**The QUIL section carries its own total, and the workspace one is labelled
`All panes`.** Quil's own processes are what this section exists to account for,
so "what is quil costing me" must not require adding a TUI, a daemon and thirty
bridges by hand — and the two sums have to be visibly separate, because the
workspace figure covers panes and deliberately excludes quil's own processes. A
bare `Total` under a second section of numbers reads as the dialog's total. The
quil total is suppressed entirely when nothing reported: a column of em dashes
summing to an em dash is noise.

**The stale marker is `△` (U+25B3), and the codepoint is constrained rather
than aesthetic.** It renders inside a FIXED-WIDTH column, so it is bound by the
rule `sidebar.go` states for its own glyph vocabulary: no emoji presentation
available. This column shipped with `⚠` (U+26A0) — the exact glyph that file
names as "the single emoji-capable glyph in this set, and the only one that
misbehaved" — and it reproduced there too: the terminal font-falls-back to a
colour emoji face, draws about two cells and advances one, so the space between
the marker and the word vanished. `U+FE0E` is not the fix (tried and rejected in
`sidebar.go`, since it depends on the terminal honouring a variation selector).
The OUTLINE triangle specifically: the filled `▲` is the sidebar's "blocked,
needs you" glyph, and a stale binary is not that.
`TestProcStaleFlag_UsesNoEmojiCapableCodepoint` pins it.

**A partial sum renders `~7%`, not `7%`** (`cpuAggregate`,
`formatCPUAggregate`). Summing only the known values while some children are
unsampled produces a real number that is nonetheless an understatement, and the
two facts have to reach the screen together — a bare figure repeats, one level
up, exactly the overclaim `formatCPU`'s em dash exists to prevent. An entirely
unsampled set stays unknown rather than partial: there is no number to qualify,
so the marker never appears beside an em dash. Same rule one field over:
`formatQuilMem` treats a zero RSS as unknown, because a live process cannot
occupy zero bytes.

## F1 → Settings → Notifications

`dialogNotifySettings` (`internal/tui/dialog_notifysettings.go`) holds three
desktop-toast toggles and ten sidebar event groups. Reached from a
`settingsField` carrying `submenu: true` — a flag rather than a label
comparison at the call site, for the reason `relayout` is one: the row that
needs the behaviour declares it, so renaming a label cannot silently break it.

The screen is WINDOWED (`notifyVisibleRows` + the shared `historyWindow`),
because its own 15 content rows still needed a 26-row terminal and 24 is an
ordinary size. `notifyScroll` is reset on the way IN as well as on Esc — Esc is
not the only exit, and any other left a stale origin for the next open.

It is a separate screen because `renderSettingsDialog` paints every row
unwindowed and unscrolled. Thirteen more rows in the top-level list would push
the box off the bottom of an ordinary terminal.

**The new screen is subject to the same limit it was created to dodge, and hit
it once already.** `renderDialog` clamps WIDTH to the terminal and never height,
and `lipgloss.Place` does not clip — the rule this file states for the history
list, the processes list and the session picker. A first version gave every
toggle its own hint line and rendered 35 content rows, which draws straight off
the bottom of a 30-row terminal with no scroll and no window to recover it. The
hint is therefore INLINE, budgeted against what the row has already spent
(`inner - lipgloss.Width(row) - 2`) rather than against a fixed value column —
`on (run notify setup)` is 21 cells where `on` is 2, so a fixed column either
truncates the value or wastes the line. `TestRenderNotifySettingsDialog_
FitsASmallTerminal` pins the row budget; adding rows means shortening something
else, not letting it grow.

Its rows are a different type from `settingsField`: `notifyToggle` has no edit
mode and its `set` takes no value, because every row is a plain on/off switch.
Heading rows are inert and the cursor steps over them in BOTH directions, so
`Enter` can never land on one — and the opening cursor is `firstNotifyRow`, not
0, for the same reason.

**Every sidebar-event setter re-projects the config onto the live filter**
(`m.notifications.SetGroups(groupFilterFrom(m.cfg.Notification.Events))`). A
visible control that did nothing until relaunch reads as a broken dialog — the
same rule the `Sidebar width` row states. The toast toggles apply live for free,
since `raiseAttentionToast` reads `m.cfg` on every edge.

The desktop-toast row reports registration STATE, not the flag, and does NOT
perform registration: writing a Start Menu shortcut and an HKCU key as a side
effect of a config toggle is the auto-register behaviour the notify design
rejected. It names `quil notify setup` instead.

## Worktrees from agents (`agentwt_dialog.go`)

`dialogAgentWorktrees`, opened from the palette (System → "Worktrees from
agents…"; no key binding), lists the daemon's agent-worktree record
(`agent_worktrees_req`) for `m.activeDest()`, pinned at open in
`agentWT.dest`. Rows are worktrees and branches, the active project's
repository first; gone entries hide until `g`. **Wording is "appeared while
<pane> ran", never "made by"** — the record cannot know who made it (see
`projects.md`). `Enter` reuses the CLOSE confirm (`confirmKindAgentWT`), so the
file list, local branch row and `y` gate are the same code (local-only: the
remote branch delete and its F1 switch were removed); a
BRANCH entry starts with `confirmRemoveWorktree` set, the cursor on the local
row, and no worktree row (`agentWTBranchEntry`). Its facts arrive as
`agent_worktree_facts_req` and are landed through `applyWorktreeStatus` with
the confirm's generation. Accept sends `agent_worktree_act_req` by entry ID
(never a path) and returns to the list; Esc returns to the list. `f` forgets
with no confirm — it touches only the record. Requests capture `m.client`
and the dest on the Update goroutine (the `requestWorktreeStatus` rule). The
list's height is a line budget (terminal minus chrome and seven fixed lines),
because each row can bring a repository header.

## Archived sessions (`archive_dialog.go`)

`dialogArchive` lists `archive_list_req` for `rightsDest()`, pinned at open.
Restore and delete share one `actGen`; a pane archive has its own
`archivePaneGen`, because its confirm closes at once and the answer is a flash.
An `error` reply for any of the four requests becomes `archiveRefusedMsg`
(an older daemon answers `unknown_type`), so no request ends in silence.
`folder_missing` turns the dialog into a folder field through the shared
`dialogEdit`/`dialogInput`, and the filter scope is "" while it is open.
`d` arms a delete that only `y` completes, and no key acts while the list
loads: its row is not on the screen. The pages are fetched one after another, so
the filter covers all of them. `archiveTarget` holds the confirmed pane as
destination + id + name. A restore records `pendingTabCreateToken`, as a new tab
does, and `archiveTabs` drops it by generation when the restore fails, also after
the dialog closed. The pane-menu row is LEFT OUT, not
greyed, where it does not apply or under `ctxArchiveMinHeight`: one more row
stops the menu from opening on a 19-row terminal.

## List filter (`listfilter.go`, `listfilter_scope.go`, `dirbrowse.go`)

`/` narrows every long list (artyomsv/quil#300). Three things a change here must keep.

- **ONE `listFilter` on `Model`, owned by a scope computed live** (`listFilterScope()`). Only one list has the keyboard, so there is one filter, not one per dialog. Nothing resets it by hand: `Update`'s deferred choke point calls `syncListFilterScope()`, which drops the filter whenever the scope string changed — a closed dialog, Tab to another field, a create-pane step. A new list is a new scope constant plus an arm in `listFilterScope`; never a reset call at each exit. Renders and handlers ask `filterQueryFor(scope)` / `filterActiveFor(scope)`, which compare against the LIVE scope, so two lists in one dialog are never both narrowed and a handler-level test (which does not run the defer) still reads the right answer.
- **A flat list keeps its cursor as a SOURCE index.** The filter produces a view (`filterIndices` → `[]int` of source rows, prefix matches first) and navigation goes through `moveInView` / `edgeInView` / `snapToView`. Commit code is therefore unchanged — `entries[cursor]` is still the row on screen — and the one new guard is "refuse when `posInView(view, cursor) < 0`" (nothing matched). Converting a cursor to a view position and back at each use is the off-by-one this shape exists to avoid. Lists whose rows are DERIVED (Processes, agent worktrees, the notification sidebar) instead push the query into the row builder and re-find the cursor by identity (`procRowKey`, entry id, event id).
- **A filtered render pads back to the unfiltered height** (`writeFilterPad`, or the inline pad loops) and puts the filter line on an existing hint or footer row. `renderDialog` centres the box and does not clip, so a box that changes height leaves the old frame's rows painted. Processes is the exception: it already resizes on expand.

While typing, every printable key is text — which is the safety property, not a convenience: `K` (kill), `f` (forget, no confirm), `d` (dismiss) cannot fire from a typed query. `Shift+Enter` leaves typing with the list still narrowed; a terminal that reports it as `Enter` loses only that. Destructive keys that reach rows the filter hides are refused while a query is set (`D` in the sidebar). Synthetic rows (`..`, `Browse…`, `Default context`, `New session`, the Plugins buttons) are hidden while the query is non-empty. A paste goes into the query through `pasteIntoListFilter`, at the top of `Update`'s `tea.PasteMsg` arm, whenever `listFilterScope() != ""` — typing or not; it starts the filter itself. Anything it returns false for falls through to `sendClipboardToPane` and is typed into the pane behind the dialog, so a paste the list cannot use (empty, list still loading: `listFilterReady`, checked while typing too) is dropped, not handed back. The one exception is `sidebarYieldsKeys`: an overlay, a pane rename or the notes editor takes the keys while the sidebar still reads as focused.

The directory browser's three dialogs (setup, project form, template) share `handleDirBrowseKey` and `renderDirBrowseListing`, parameterised by `dirBrowseOps`. A separator typed after some text descends into the highlighted match and keeps typing; the daemon's `Child` stays a single segment, so `a/b/c` is three requests, each waiting for its listing (`dirBrowseTypeAhead`). A pasted path is a jump only when `isRootedPath`; a relative one goes through the same walk, because the daemon would resolve it against its own working directory. `..` is never looked up by name: `../`, and Backspace on an empty query, call `ops.up`. A paste is dropped while a listing is pending or the setup dialog still looks for its opening folder (`setupFolderScanning`), a path over `pastedPathCap` is refused rather than cut, and a failed or timed-out level drops the rest of the query (`dropBrowseAhead`). The daemon frees its browse slot before it answers (`runBrowseScan`), or the next level would be refused. `/` is a fixed key like `j`/`k`, not a `keymap` action.

Tests: `listfilter_test.go` (the core, the scope reset through `Update`, the paste), `listfilter_lists_test.go` (one section per list), `listfilter_followups_test.go` (paste without `/`, going up, relative paths, page keys).
