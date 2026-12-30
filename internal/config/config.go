package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/artyomsv/quil/internal/atomicfile"
)

type Config struct {
	Daemon       DaemonConfig       `toml:"daemon"`
	GhostBuffer  GhostBufferConfig  `toml:"ghost_buffer"`
	Logging      LoggingConfig      `toml:"logging"`
	UI           UIConfig           `toml:"ui"`
	Keybindings  KeybindingsConfig  `toml:"keybindings"`
	MCP          MCPConfig          `toml:"mcp"`
	Notification NotificationConfig `toml:"notification"`
	Overlay      OverlayConfig      `toml:"overlay"`
	Update       UpdateConfig       `toml:"update"`
	Remote       RemoteConfig       `toml:"remote"`
	Reconnect    ReconnectConfig    `toml:"reconnect"`
	Sandbox      SandboxConfig      `toml:"sandbox"`
	Agents       AgentsConfig       `toml:"agents"`
	Sync         SyncConfig         `toml:"sync"`
	// Listener is the daemon's token-authenticated TCP listener.
	Listener ListenerConfig `toml:"listener"`
	// Destinations are the ADDITIONAL daemons this client attaches to beside
	// the local one, each contributing its projects to the same sidebar. A
	// slice rather than a map because order is meaningful — it is the order the
	// projects appear in — and TOML spells a list of tables as [[destinations]].
	//
	// `quil --remote <host>` ignores this list entirely: that mode is "drive
	// THAT machine", and quietly attaching the configured extras to it would
	// make one flag mean two different things.
	Destinations []Destination `toml:"destinations"`
}

// SyncConfig is session sync's own section. The keys are not here: the
// browser's Settings page reads this file, so they are in SyncDir
// (internal/syncsecret). Only the daemon writes it, at set-up and off.
type SyncConfig struct {
	Enabled bool `toml:"enabled"`
	// Endpoint is the S3-compatible storage's URL.
	Endpoint string `toml:"endpoint"`
	// Region "" asks the server.
	Region string `toml:"region"`
	Bucket string `toml:"bucket"`
	// Prefix is the folder in the bucket, without slashes at its ends.
	Prefix string `toml:"prefix"`
	// SessionInterval is how often changed sessions are looked for.
	SessionInterval string `toml:"session_interval"`
}

const (
	// DefaultSyncPrefix is the folder used when none is named.
	DefaultSyncPrefix = "quil"
	// MinSyncSessionInterval keeps the check from running all the time.
	MinSyncSessionInterval = 30 * time.Second
)

// ListenerConfig configures the loopback TCP listener.
type ListenerConfig struct {
	// TCP is the listen address: a bare port, or a loopback host:port
	// ("127.0.0.1", "::1" or "localhost"). "" — the zero value — is OFF, so
	// Save writing the whole struct can never turn it on. Any other host,
	// and ":port", are refused at daemon start with no TCP listener; the
	// unix socket is unaffected. Other machines reach it with `ssh -L`.
	TCP string `toml:"tcp"`
}

// SandboxConfig controls AI panes that run inside a Docker container.
type SandboxConfig struct {
	// Auth selects how a sandbox pane authenticates Claude Code. Read it
	// through ResolveAuth, never directly — "" is both "unset" and the
	// migration path for every config written before "browser" existed.
	//
	// "" or "browser" (default) — the user signs in inside the container,
	// once per pane, into that pane's own config directory. Anthropic
	// documents the paste-the-code path for a callback that cannot reach a
	// container. The pane gets the user's full subscription.
	//
	// "token" — the daemon forwards CLAUDE_CODE_OAUTH_TOKEN from its OWN
	// environment, by name, so the value never enters argv or any log. A pane
	// with no token signs in for the user by running `claude setup-token`.
	// Faster to set up, but see below before choosing it.
	//
	// THE TOKEN FLOW IS NOT CONTAINED BY THE PANE, which is why it is not the
	// default. `claude setup-token` mints a credential the daemon saves to the
	// user's persistent environment (HKCU\Environment on Windows), because Quil
	// deliberately keeps no copy of its own. Every process started afterwards
	// inherits it — including the daemon, and so every ORDINARY Claude pane it
	// spawns. Claude Code prefers that token over an interactive login, so a
	// subscriber who ticked the sandbox box once found every pane, sandbox or
	// not, authenticating as "Claude API" with a smaller /model list, and their
	// usage moved off the subscription they were paying for. A default that can
	// do that is wrong whatever the sign-in cost of the alternative — so the
	// token flow is now reachable only by naming it.
	//
	// It briefly meant browser once before, for an unrelated reason, and moved
	// to token because "" was then indistinguishable from "unset": nothing
	// could ASK for the fallback, so every pane re-prompted with nothing
	// explaining why. That no longer holds — "browser" is a value a config can
	// name — so the fallback being the zero value costs nothing irreversible.
	//
	// Quil never reads, copies, stores or refreshes a credential in either
	// mode. Copying ~/.claude/.credentials.json is deliberately NOT
	// implemented — see docs/sandbox-panes.md.
	//
	// This is a DEFAULT. The Ctrl+N dialog pre-selects from it (with
	// SharedClaudeConfig, through the TUI's defaultSandboxSignIn) and sends the
	// choice it shows, so the client's value is what reaches a remote daemon.
	// The daemon reads its own copy only for a create that names no mode (MCP,
	// older clients). Editable in F1 → Settings → Sandbox, which writes this
	// and SharedClaudeConfig together so it never writes token + shared.
	Auth string `toml:"auth"`

	// SharedClaudeConfig makes "Shared" the default Claude config directory
	// choice: ONE directory for every pane that picked Shared, so the user
	// signs in once instead of once per pane.
	//
	// It merges those panes into one trust domain, and the cost is real: that
	// directory holds user-scope settings (hooks), .claude.json (MCP
	// servers), every transcript and the prompt history, so any Shared pane
	// can then plant a hook or an MCP server that every OTHER Shared pane's
	// claude executes inside its own container. Off by default for that
	// reason. It is the alternative to `auth = "token"` for signing in once
	// instead of once per pane, and the trade to weigh against it: one shared
	// trust domain here, or a credential every later Claude inherits there.
	//
	// The choice is PER PANE (ipc.SandboxSpec.ClaudeConfig, persisted on the
	// pane): this is only the default the dialog pre-selects, and what the
	// daemon uses for a pane that recorded no choice. A non-Claude agent never
	// gets the shared directory (daemon sharesClaudeConfig).
	SharedClaudeConfig bool `toml:"shared_claude_config"`

	// DefaultImage pre-fills the setup dialog's image field until a sandbox
	// pane has been created on that destination; after that the client's
	// per-destination memory (SandboxImagePath) pre-fills instead.
	//
	// Ships empty and there is no built-in fallback. Quil publishes no image:
	// running Claude Code inside a vendor's own image triggers the Commercial
	// Terms conditions for "preinstalling or running Claude Code in your
	// products or services", while a user-supplied image means Quil
	// pre-installs nothing and that section never applies.
	DefaultImage string `toml:"default_image"`

	// Backend is the sandbox backend the setup dialog pre-selects: "docker"
	// (the default, an image Quil runs with `docker run`) or "sbx" (a Docker
	// Sandboxes microVM declared by the project's .quil-sandbox.toml). Read it
	// through ResolveBackend. Only a default: each pane records its own choice.
	Backend string `toml:"backend"`
}

// The sandbox backends a pane can name. "" on the wire and on disk means
// docker, which is what every pane created before sbx existed carries.
const (
	SandboxBackendDocker = "docker"
	SandboxBackendSbx    = "sbx"
)

// ResolveBackend maps the configured Backend onto a known backend. Anything but
// the exact string "sbx" is docker, the long-standing behaviour.
func (c SandboxConfig) ResolveBackend() string {
	if c.Backend == SandboxBackendSbx {
		return SandboxBackendSbx
	}
	return SandboxBackendDocker
}

// SandboxAuthMode is the sign-in path the daemon acts on, after the configured
// string has been resolved. Consumers switch on this, never on the raw value.
type SandboxAuthMode string

const (
	// SandboxAuthToken forwards CLAUDE_CODE_OAUTH_TOKEN from the daemon's own
	// environment, by name.
	SandboxAuthToken SandboxAuthMode = "token"
	// SandboxAuthBrowser signs in inside the container, once per pane.
	SandboxAuthBrowser SandboxAuthMode = "browser"
)

// The two values a pane's Claude config directory choice can name. "" is not
// among them: it means "follow [sandbox] shared_claude_config".
const (
	SandboxClaudeConfigOwn    = "own"
	SandboxClaudeConfigShared = "shared"
)

// ResolveAuth maps the configured Auth string onto the mode to act on, and
// reports back any value it did not recognise so the caller can say so.
//
// "" resolves to the BROWSER flow, and that is the whole migration: Load starts
// from Default() and lets the decoder overwrite only the keys a file names, so
// every config.toml already on disk names `auth = ""` explicitly. Changing
// Default() alone would therefore reach no existing install — the same
// property unfocused_dim_enabled documents. Making the zero value mean the
// intended default is the only change that reaches everyone.
//
// Only the exact string "token" selects the token flow, and the asymmetry is
// deliberate: that mode persists a credential into the user's environment where
// every later process inherits it (see Auth above), so it must be something a
// user NAMED, never something they landed on. Everything else — "", a typo,
// wrong case, stray whitespace — resolves to browser, which uses no stored
// credential at all and therefore cannot move anyone's usage anywhere.
//
// An unrecognised value is reported rather than refused: it is a typo in a
// sign-in preference, not an isolation property, and it now fails toward the
// safe mode. The caller logs it.
func (c SandboxConfig) ResolveAuth() (mode SandboxAuthMode, unrecognised string) {
	switch c.Auth {
	case "", string(SandboxAuthBrowser):
		return SandboxAuthBrowser, ""
	case string(SandboxAuthToken):
		return SandboxAuthToken, ""
	default:
		return SandboxAuthBrowser, c.Auth
	}
}

// DefaultSignIn is the sandbox sign-in choice this config selects: "token"
// whenever ResolveAuth says token (a token pane does not share), else "shared"
// or "browser". The TUI dialog, its F1 page and the web dialog all pre-select
// it, so the three cannot disagree.
func (c SandboxConfig) DefaultSignIn() string {
	if mode, _ := c.ResolveAuth(); mode == SandboxAuthToken {
		return "token"
	}
	if c.SharedClaudeConfig {
		return "shared"
	}
	return "browser"
}

// Destination names one remote daemon to attach at launch.
type Destination struct {
	// Name labels the host in launch diagnostics. Optional; Dest is used when
	// it is empty. It exists because Dest is an ssh destination — often
	// `user@10.0.0.4` or an ssh_config alias — and the message a user reads
	// when a host is unreachable at launch should be able to say "gpu box".
	Name string `toml:"name"`
	// Dest is passed to ssh VERBATIM, exactly like --remote: an ssh_config Host
	// alias keeps its HostName/Port/User/ProxyJump, which is the whole reason
	// the transport does not parse it. It is also the routing key — the key a
	// project's Dest, its reconnect state and its link banner all carry.
	Dest string `toml:"dest"`
	// Paused stops automatic reconnects to this host: it is not dialled at
	// launch and its link is not redialled when it drops, until the user
	// resumes it (the sidebar menu, or r). Written by the TUI through Mutate,
	// and only while the host is down — a pause set on a healthy host stays
	// in memory until the link drops — and a successful reconnect clears it,
	// so a host that is up is never left paused for the next launch. The
	// --remote host is never written: its pause lasts one session.
	Paused bool `toml:"paused,omitempty"`
}

// Label returns the name to show for a destination, falling back to the ssh
// destination itself.
func (d Destination) Label() string {
	if d.Name != "" {
		return d.Name
	}
	return d.Dest
}

// RemoteConfig holds per-destination settings for `quil --remote`, keyed by the
// destination string exactly as the user types it — an ssh_config Host alias,
// a hostname, or user@host.
type RemoteConfig struct {
	Hosts map[string]RemoteHost `toml:"hosts"`
}

// RemoteHost pins how to reach quil on one remote destination.
type RemoteHost struct {
	// Binary is the absolute path to quil on that host, as resolved by
	// `quil remote setup`. It is used verbatim as the ssh remote command,
	// which is what makes attaching work when the non-interactive PATH cannot
	// see the install directory — the normal case for ~/.local/bin on Debian
	// and Ubuntu, where ~/.bashrc returns before reaching any PATH line.
	Binary string `toml:"binary"`

	// Shell is the host's default ssh shell as `quil remote setup` found it:
	// "" (POSIX — every record made before Windows support), "cmd" or
	// "powershell". It decides how Binary is quoted in the remote command.
	Shell string `toml:"shell,omitempty"`
}

// SetRemoteHost records where quil lives on dest and how to quote it there.
func (c *Config) SetRemoteHost(dest, binary, shell string) {
	if c.Remote.Hosts == nil {
		c.Remote.Hosts = make(map[string]RemoteHost)
	}
	c.Remote.Hosts[dest] = RemoteHost{Binary: binary, Shell: shell}
}

// SetRemoteBinary records where quil lives on dest, preserving any Shell
// already recorded for it, creating the map on first use so callers need not
// care whether the config predates this section.
func (c *Config) SetRemoteBinary(dest, binary string) {
	c.SetRemoteHost(dest, binary, c.Remote.Hosts[dest].Shell)
}

// RemoteBinary returns the recorded quil path for dest, or "" when none has
// been recorded — in which case the caller falls back to a bare `quil`, which
// works only if the remote's non-interactive PATH can see it.
func (c *Config) RemoteBinary(dest string) string {
	return c.Remote.Hosts[dest].Binary
}

// RemoteShell is dest's recorded shell, "" (POSIX) when none is recorded.
func (c Config) RemoteShell(dest string) string { return c.Remote.Hosts[dest].Shell }

// ClearRemoteBinary forgets the recorded quil path for dest.
//
// Called only when the host probe has ANSWERED and reported no quil at all: the
// record is then known-false, and keeping it means the next launch runs the
// same missing path and fails identically. A probe that errored is not
// evidence — see healRemoteRecord in cmd/quil.
//
// Deleting from a nil map is a no-op in Go, so a config predating the [remote]
// section needs no special case. That matters here rather than being a
// curiosity: this runs on the failure path, where a panic would replace a
// diagnosable error with a crash.
func (c *Config) ClearRemoteBinary(dest string) {
	delete(c.Remote.Hosts, dest)
}

// Bounds of [reconnect] max_delay. The default is the plateau the ladder in
// internal/tui/reconnect.go used before the key existed. The floor is the
// ladder's early cap (30 s), so a configured plateau never sits below the
// fast rungs; the ceiling keeps a typo from leaving a host unretried for a day.
const (
	DefaultReconnectMaxDelay = 5 * time.Minute
	MinReconnectMaxDelay     = 30 * time.Second
	MaxReconnectMaxDelay     = time.Hour
)

// ReconnectConfig tunes the TUI's reconnect ladder ([reconnect]). Read once at
// TUI launch through Resolve, never field by field.
type ReconnectConfig struct {
	// MaxDelay is the plateau the backoff settles at after the first fast
	// attempts, as a Go duration ("5m", "90s"). Applies to every ladder the
	// TUI runs; the local daemon's parks after a few attempts long before the
	// plateau matters.
	MaxDelay string `toml:"max_delay"`
	// MaxAttempts stops the automatic attempts to a REMOTE host after this
	// many consecutive failures: the link parks, and r dials it again. 0 (the
	// default) never gives up. The local daemon keeps its own short bound
	// (cmd/quil/redial_local.go). Not capped: any positive count is a
	// meaningful limit.
	MaxAttempts int `toml:"max_attempts"`
}

// Resolve returns the plateau and the attempt limit the ladder uses, with one
// line per value it had to correct. A bad value never fails the launch: an
// unparseable or non-positive delay falls back to the default, an
// out-of-range one is clamped, and a negative limit reads as 0. An empty
// max_delay is the default without a complaint.
func (c ReconnectConfig) Resolve() (maxDelay time.Duration, maxAttempts int, problems []string) {
	maxDelay = DefaultReconnectMaxDelay
	if s := strings.TrimSpace(c.MaxDelay); s != "" {
		d, err := time.ParseDuration(s)
		switch {
		case err != nil || d <= 0:
			problems = append(problems, fmt.Sprintf("reconnect.max_delay %q is not a positive duration; using %v", c.MaxDelay, DefaultReconnectMaxDelay))
		case d < MinReconnectMaxDelay:
			maxDelay = MinReconnectMaxDelay
			problems = append(problems, fmt.Sprintf("reconnect.max_delay %v is below %v; using %v", d, MinReconnectMaxDelay, MinReconnectMaxDelay))
		case d > MaxReconnectMaxDelay:
			maxDelay = MaxReconnectMaxDelay
			problems = append(problems, fmt.Sprintf("reconnect.max_delay %v is above %v; using %v", d, MaxReconnectMaxDelay, MaxReconnectMaxDelay))
		default:
			maxDelay = d
		}
	}
	maxAttempts = c.MaxAttempts
	if maxAttempts < 0 {
		problems = append(problems, fmt.Sprintf("reconnect.max_attempts %d is negative; using 0 (never give up)", c.MaxAttempts))
		maxAttempts = 0
	}
	return maxDelay, maxAttempts, problems
}

type NotificationConfig struct {
	SidebarWidth int                     `toml:"sidebar_width"` // default 30
	MaxEvents    int                     `toml:"max_events"`    // default 200
	Hooks        HookNotificationsConfig `toml:"hooks"`
	Desktop      DesktopConfig           `toml:"desktop"`
	Events       EventGroupsConfig       `toml:"events"`
}

// EventGroupsConfig selects which notification groups the TUI sidebar shows.
//
// Consumed ONLY by the client. The daemon event queue and the three MCP
// notification tools stay unfiltered by design: an agent polling for "has this
// pane gone quiet" wants output_idle and a human does not, so one queue with a
// client-side filter serves both without either reader losing. Hiding a group
// is a display preference, never a subscription change.
//
// Plain bools rather than pointers: Load starts from Default() and decodes over
// it, so an absent key already means "the default" and there is no third state
// to express. That is what keeps a config.toml written before this feature from
// blanking the sidebar on upgrade.
//
// GROUPS, not event types. Event types are internal strings that change
// whenever an upstream tool adds a hook (hook.claude.*, hook.codex.*), so a
// config keyed on them would rot; a new type joins an existing group instead.
// The type -> group table lives at internal/tui/notification_class.go, and an
// unrecognised type is treated as System — which defaults on, so a newer daemon
// paired with an older client shows its new events rather than dropping them.
type EventGroupsConfig struct {
	AgentTurn     bool `toml:"agent_turn"`     // Working on… / Reply ready
	AgentBlocked  bool `toml:"agent_blocked"`  // permission prompts, waiting for you, bell
	AgentSubagent bool `toml:"agent_subagent"` // subagent + task start/stop
	AgentSession  bool `toml:"agent_session"`  // session end, compaction
	Process       bool `toml:"process"`        // process exited / failed
	Pane          bool `toml:"pane"`           // closed, pinned, marked for deletion
	MCP           bool `toml:"mcp"`            // an agent drove a pane
	System        bool `toml:"system"`         // input blocked, worktree ready, unknown types
	Commands      bool `toml:"commands"`       // every shell command (OSC 133)
	Idle          bool `toml:"idle"`           // output idle
}

// DesktopConfig controls operating-system toasts raised from the project
// sidebar's attention model.
//
// Enabled defaults TRUE, and that does not make registration implicit: Windows
// toasts need a Start Menu shortcut and an HKCU class key, both outside
// QUIL_HOME, and nothing writes them as a side effect of a config flag. The
// flag says "I want these"; `quil notify setup` is still the gate.
//
// The consequence is that enabled-but-unregistered is the DEFAULT state on a
// fresh Windows install rather than an edge case, which is why the Settings
// row reports registration state instead of this bool.
type DesktopConfig struct {
	Enabled bool `toml:"enabled"`
	Blocked bool `toml:"blocked"` // a pane parked waiting on the user
	Done    bool `toml:"done"`    // a turn finished while the user was away

	// Cooldown is per PANE and shared by both kinds — a floor against a
	// pathological loop, NOT a batching window.
	//
	// It was 30 s and that was wrong. Three mechanisms already prevent
	// duplicates: a toast only fires on a state CHANGE, a pane that already has
	// a toast showing cannot get a second one, and the pane you are looking at
	// never toasts at all. So the only thing a long cooldown suppresses is a
	// genuinely new event after you have already dealt with the previous one.
	//
	// Measured in real use: four completed turns 12-23 s apart produced one
	// toast, because every later turn landed inside the window. That reads as
	// the feature being unreliable, which is worse than the duplication it was
	// guarding against.
	Cooldown string `toml:"cooldown"`

	// There is deliberately NO require_blur key.
	//
	// An earlier version had one, gating toasts on the whole terminal being
	// unfocused. It was removed rather than re-defaulted because it was a
	// silent footgun: config.Save writes the entire struct, so anyone who ran
	// that build has `require_blur = true` on disk, and Load would keep
	// honouring it — disabling the feature completely with no error, no log
	// and no clue. A key whose wrong value is invisible is worse than no key.
	//
	// Its original purpose is also gone. It existed as a fallback for
	// terminals with no focus reporting (DEC 1004), where termFocused would
	// stay true forever and suppress everything. Under the per-pane rule that
	// case is already fine: only the pane you are actually looking at is
	// suppressed, so such a terminal still toasts for every other pane.
	//
	// BurntSushi/toml ignores unknown keys, so a config carrying the old line
	// loads cleanly and the value simply stops meaning anything.
}

// DefaultDesktopCooldown is deliberately SHORT: it exists only to stop a
// runaway agent from storming, not to batch notifications. See Cooldown.
const DefaultDesktopCooldown = 5 * time.Second

// CooldownDuration parses Cooldown, falling back to the default for an empty,
// malformed or non-positive value. A garbage value must not disable the rate
// limit — that would turn a typo into a toast storm.
func (d DesktopConfig) CooldownDuration() time.Duration {
	v, err := time.ParseDuration(d.Cooldown)
	if err != nil || v <= 0 {
		return DefaultDesktopCooldown
	}
	return v
}

// OverlayConfig bounds how long an overlay pane (the Alt+G lazygit pane) may
// stay alive while hidden, and how many may live at once.
//
// An overlay is only HIDDEN when its tab is closed out of, never destroyed, so
// before these bounds existed one lazygit process survived per tab that had
// ever opened one — measured at 116 MB each, and they outlived every TUI
// restart because the daemon keeps them.
type OverlayConfig struct {
	// IdleTimeoutMinutes destroys an overlay hidden for at least this long.
	// 0 disables idle eviction.
	IdleTimeoutMinutes int `toml:"idle_timeout_minutes"`
	// MaxLive caps live overlays across ALL tabs; opening one past the cap
	// evicts the least recently shown. 0 disables the cap.
	MaxLive int `toml:"max_live"`
}

// UpdateConfig controls the auto-update pipeline. Check gates the daily
// GitHub release check (one unauthenticated GET to api.github.com); Auto
// gates background download + staging of a newer release. auto = false
// degrades to notify-only. Dev builds (version.IsRelease() == false) skip
// the pipeline regardless of these settings.
type UpdateConfig struct {
	Check bool `toml:"check"`
	Auto  bool `toml:"auto"`
}

// HookNotificationsConfig controls which hook-driven events get spool-emitted
// per source. Tier values are "default" / "verbose" / "off". Daemon passes
// the resolved value to the hook scripts via the QUIL_HOOK_MODE env var at
// pane spawn so the script can branch on it (default → forward the v1 tier
// plus the throttled PreToolUse heartbeat the work indicator needs for turns
// no user prompt began; verbose → reserved for the full per-tool-call
// PreToolUse/PostToolUse stream; off → no spool writes at all). Unset =
// "default" downstream.
type HookNotificationsConfig struct {
	Claude   string `toml:"claude"`
	OpenCode string `toml:"opencode"`
	Codex    string `toml:"codex"`
}

type MCPConfig struct {
	HighlightDuration string `toml:"highlight_duration"` // e.g., "10s"
	LogDir            string `toml:"log_dir"`            // empty = ~/.quil/mcp-logs/
}

type DaemonConfig struct {
	SnapshotInterval  string `toml:"snapshot_interval"`
	AutoStart         bool   `toml:"auto_start"`
	WarmShellPoolSize int    `toml:"warm_shell_pool_size"` // 0 disables pooling.
	// MasterGraceMinutes is how long a size master whose link dropped keeps
	// its slot while another client is attached. Read it through MasterGrace,
	// which clamps it.
	MasterGraceMinutes int `toml:"master_grace_minutes"`
	// PRStatus lets the daemon run `gh pr view` for each pane's branch so the
	// sidebar can show the pull request number and status. Off, gh is never
	// run. Read at daemon start.
	PRStatus bool `toml:"pr_status"`
}

// MaxMasterGraceMinutes bounds master_grace_minutes. A longer grace would
// freeze every PTY size behind a client that is not coming back.
const MaxMasterGraceMinutes = 60

// MasterGrace is MasterGraceMinutes clamped to 0–MaxMasterGraceMinutes, as a
// duration. Zero means no grace: a lost master is replaced at once.
func (c DaemonConfig) MasterGrace() time.Duration {
	m := min(max(c.MasterGraceMinutes, 0), MaxMasterGraceMinutes)
	return time.Duration(m) * time.Minute
}

type GhostBufferConfig struct {
	MaxLines int  `toml:"max_lines"`
	Dimmed   bool `toml:"dimmed"`
}

type LoggingConfig struct {
	Level string `toml:"level"`

	// MaxSizeMB and MaxFiles drive log rotation via logger.RotatingWriter.
	// When the active quild.log / quil.log would exceed MaxSizeMB it is
	// rotated to a timestamped archive (stem-YYYYMMDD-HHMMSS.log) and a
	// fresh base file is opened. The newest MaxFiles archives are kept;
	// older ones are pruned by modification time. Implemented natively in
	// internal/logger/rotate.go — no external dependency.
	MaxSizeMB int `toml:"max_size_mb"`
	MaxFiles  int `toml:"max_files"`
}

type UIConfig struct {
	TabDock          string `toml:"tab_dock"`
	Theme            string `toml:"theme"`
	MouseScrollLines int    `toml:"mouse_scroll_lines"`
	PageScrollLines  int    `toml:"page_scroll_lines"`
	// LogViewerPageLines controls the cursor jump distance for Alt+Up /
	// Alt+Down inside the F1 → log viewer. 0 falls back to the default 40.
	LogViewerPageLines int  `toml:"log_viewer_page_lines"`
	ShowDisclaimer     bool `toml:"show_disclaimer"`
	// CopyOnSelect copies a mouse selection to the clipboard as soon as it
	// is made, as most terminals do: on drag release in panes, the notes
	// editor and the read-only viewer, and on double- or triple-click in
	// panes and the notes editor. Off by default so the established gesture
	// (select, then right-click or Enter) is not changed under anyone. With
	// it on, right-click on a pane drops a selection it already copied and
	// opens the context menu; any other selection it still copies.
	CopyOnSelect bool `toml:"copy_on_select"`
	// SidebarOpen/SidebarWidth control the project sidebar (a reserved left
	// column listing projects and the active project's panes). These are
	// screen properties, not session ones — client config, never
	// workspace.json — so a workspace saved with the sidebar open doesn't
	// fight a narrower terminal on restore.
	SidebarOpen  bool `toml:"sidebar_open"`
	SidebarWidth int  `toml:"sidebar_width"`
	// ScrollbackLines is the per-pane VT scrollback depth. 0 (unset) selects the
	// ADAPTIVE default, which spends a workspace-wide line budget across the
	// panes that exist: ten or fewer are unchanged at the historical depth, more
	// get proportionally less, and a floor keeps every pane usable. A non-zero
	// value here always wins and is never adapted.
	//
	// This multiplies by pane count — every pane holds its own emulator whether
	// visible or not — so it is the knob for a workspace with dozens of panes on
	// a memory-tight machine. Measured: 37 panes at the old flat 10 000 lines put
	// the TUI at 1.13 GB resident. internal/tui owns the policy
	// (adaptiveScrollbackLines) and the constants; config cannot import tui.
	ScrollbackLines int `toml:"scrollback_lines"`
	// UnfocusedDimEnabled is the dim's off switch, kept SEPARATE from the level
	// below rather than folded into it as `0 = off`. That was the original
	// shape, and it cost the user their setting: with one key, switching the
	// dim off has to write 0 over the level, so switching it back on can only
	// restore the DEFAULT — a customised 0.35 is destroyed by an off/on round
	// trip through the Settings dialog or the command palette. With two keys
	// the level is preserved across the switch, which is the whole point of
	// exposing an off switch in the UI at all.
	//
	// Absent from a config.toml written before this key existed, so it MUST
	// default to true: Load starts from Default() and lets the decoder
	// overwrite only the keys the file names, which is what stops the upgrade
	// from silently switching the dim off for every install that has ever
	// saved a config. A legacy `unfocused_dim = 0` still reads as off, through
	// the level arm of UnfocusedDimAmount. Pinned by
	// TestLoad_AbsentEnabledKeyKeepsTheDimOn and
	// TestLoad_LegacyZeroStillDisablesTheDim.
	UnfocusedDimEnabled bool `toml:"unfocused_dim_enabled"`
	// UnfocusedDim is how far the frame fades toward the terminal background
	// while the terminal window does not have OS focus, so typing into a window
	// that only looks focused is visibly wrong before the first keystroke
	// lands. See UnfocusedDimLevel for the accepted range.
	//
	// It needs no terminal-capability key because the mechanism is
	// self-gating: the dim only ever applies after a DEC 1004 blur, which a
	// terminal without focus reporting never sends.
	UnfocusedDim float64 `toml:"unfocused_dim"`
}

// DefaultUnfocusedDim is the share of the way toward the terminal background
// an unfocused frame travels. Chosen to read as unmistakably muted at a glance
// while leaving a parked agent's output legible — the point is to notice the
// window is not focused, not to stop being able to read it.
const DefaultUnfocusedDim = 0.6

// MaxUnfocusedDim is short of 1.0 deliberately: a full blend renders the frame
// as an empty rectangle, which is indistinguishable from a crashed TUI.
const MaxUnfocusedDim = 0.9

// UnfocusedDimLevel clamps UnfocusedDim into the usable range, IGNORING the
// on/off switch. A negative value (which would brighten toward the foreground)
// and anything past MaxUnfocusedDim both read as "off by one keystroke" typos
// rather than intent, so they are clamped rather than honoured or rejected.
//
// NaN is named explicitly because it defeats an ordinary clamp: TOML accepts
// the literal `nan`, and NaN compares false against BOTH bounds, so it would
// fall through the default arm and reach the blend, where uint8(NaN) is
// undefined. The frame happens to survive that today only because the caller
// also gates on `amount > 0` — but a value this function exists to make safe
// must not depend on a downstream check a refactor could drop.
//
// Ignoring the switch is what the Settings dialog and the command palette need:
// both show the level the dim WOULD use while reporting it as off, and the
// dialog's own rule is that it never displays a number the renderer would not
// use. Consulting the switch here would make a switched-off dim report a level
// of 0 and destroy the setting on the next edit. Use UnfocusedDimAmount to
// decide whether to blend at all.
func (u UIConfig) UnfocusedDimLevel() float64 {
	switch {
	case math.IsNaN(u.UnfocusedDim), u.UnfocusedDim <= 0:
		return 0
	case u.UnfocusedDim > MaxUnfocusedDim:
		return MaxUnfocusedDim
	default:
		return u.UnfocusedDim
	}
}

// UnfocusedDimAmount is what the renderer blends with: the clamped level, or 0
// when the dim is switched off. Zero means "do not dim", however it arose —
// the switch being off, a legacy `unfocused_dim = 0`, or a value the clamp
// rejected — so callers need only the one `> 0` test they already make.
func (u UIConfig) UnfocusedDimAmount() float64 {
	if !u.UnfocusedDimEnabled {
		return 0
	}
	return u.UnfocusedDimLevel()
}

type KeybindingsConfig struct {
	Quit            string `toml:"quit"`
	NewTab          string `toml:"new_tab"`
	ClosePane       string `toml:"close_pane"`
	CloseTab        string `toml:"close_tab"`
	SplitHorizontal string `toml:"split_horizontal"`
	SplitVertical   string `toml:"split_vertical"`
	// Linear pane cycling. Empty string = unbound (the default) — users
	// now navigate spatially via PaneLeft/Right/Up/Down. Keeping the fields
	// for backward compat so existing configs that set e.g. next_pane = "tab"
	// continue to work (though that would re-intercept Tab from the PTY).
	NextPane string `toml:"next_pane"`
	PrevPane string `toml:"prev_pane"`
	// Spatial pane navigation — focus the neighbor in a given direction.
	// Defaults are Alt+Arrow. Tab and Shift+Tab are deliberately NOT used
	// so shell completion and Claude Code mode cycling reach the PTY
	// unmolested. Plain Alt+H / Alt+V are also free for the PTY (claude-code
	// uses Alt+V to paste an image); splits live on Alt+Shift+H / Alt+Shift+V
	// instead. Vim users can rebind to "alt+h"/"alt+l"/"alt+k"/"alt+j" in
	// config.toml if they want the classic hjkl motion.
	PaneLeft  string `toml:"pane_left"`
	PaneRight string `toml:"pane_right"`
	PaneUp    string `toml:"pane_up"`
	PaneDown  string `toml:"pane_down"`

	RenameTab          string `toml:"rename_tab"`
	RenamePane         string `toml:"rename_pane"`
	CycleTabColor      string `toml:"cycle_tab_color"`
	ScrollPageUp       string `toml:"scroll_page_up"`
	ScrollPageDown     string `toml:"scroll_page_down"`
	Paste              string `toml:"paste"`
	JSONTransform      string `toml:"json_transform"`
	QuickActions       string `toml:"quick_actions"`
	FocusPane          string `toml:"focus_pane"`
	NotificationToggle string `toml:"notification_toggle"`
	NotificationFocus  string `toml:"notification_focus"`
	// MutePane toggles notification mute on the active pane (idle/bell/exit
	// events stop firing). Useful for `npm test --watch` and other chatty
	// processes that would otherwise flood the sidebar.
	MutePane string `toml:"mute_pane"`
	// RestartPane kills and respawns the active pane's process in place
	// (same pane, same plugin resume strategy — AI panes resume their
	// session via the recorded session id). Recovery for a child that
	// stopped reading stdin ("Pane not accepting input").
	RestartPane string `toml:"restart_pane"`
	GoBack      string `toml:"go_back"`
	NotesToggle string `toml:"notes_toggle"`
	// Redraw forces a full screen repaint (tea.ClearScreen). Recovery key
	// for rendering artifacts left behind by cell-diff drift — width
	// disagreements between Quil and the host terminal (most common on
	// Windows) scramble characters until something repaints everything.
	Redraw string `toml:"redraw"`
	// ToggleEager flips the active pane's eager-restore flag. Eager panes
	// respawn immediately on daemon restart (vs the default lazy deferral) and
	// show a ● marker on their tab.
	ToggleEager string `toml:"toggle_eager"`
	// CommandHistory opens the per-pane input-history modal (list of submitted
	// prompts; Enter opens one full-text read-only). Only meaningful for panes
	// whose plugin sets record_history (claude-code).
	CommandHistory string `toml:"command_history"`
	// ToggleLazygit opens/hides the per-tab lazygit overlay for the git
	// repo resolved from the active pane's CWD.
	ToggleLazygit string `toml:"toggle_lazygit"`
	// ToggleHunk opens/hides the per-tab hunk overlay for the git repo
	// resolved from the active pane's CWD. A tab has ONE overlay slot, so
	// this and ToggleLazygit replace each other rather than stacking.
	//
	// Defaults to alt+d ("diff"), NOT the more obvious alt+h: Alt+H is left
	// unbound at the global level on purpose so it reaches the PTY (see the
	// PaneLeft comment above), and it is also what vim-style setups rebind to
	// pane-left. Users who want it anyway can set toggle_hunk = "alt+h".
	ToggleHunk string `toml:"toggle_hunk"`
	// ToggleWrap switches the active wide-canvas pane's preview between
	// left-edge crop (default) and soft-wrap. Only meaningful for panes
	// whose plugin sets [display] wide_canvas; no-op elsewhere.
	ToggleWrap string `toml:"toggle_wrap"`
	// CommandPalette opens the fuzzy command palette — a modal, centered
	// launcher for every action plus jump-to-tab/pane. Default is alt+shift+p:
	// ctrl+shift+p is intercepted by many terminals' own command palette
	// (Windows Terminal, VS Code's terminal) before it reaches Quil, so it is
	// deliberately NOT a default. Add it back in config.toml if your terminal
	// leaves it free (e.g. `command_palette = "ctrl+shift+p,alt+shift+p"`).
	CommandPalette string `toml:"command_palette"`
	// SidebarToggle collapses / expands the PROJECT sidebar (the reserved
	// left column, not the notification overlay on the right — that one is
	// NotificationToggle). Unlike the overlay this reserves real layout
	// width, so toggling it resizes every pane's PTY.
	SidebarToggle string `toml:"sidebar_toggle"`
	// ProjectPicker opens the fuzzy project picker, ProjectToggle bounces
	// between the two most recent projects, AttentionQueue opens the
	// cross-project list of panes blocked on the user, and NewProject opens
	// the create-project dialog.
	//
	// The whole group deliberately avoids alt+w / alt+a / alt+shift+p
	// (CloseTab, QuickActions, CommandPalette). alt+p and alt+o are plain
	// Alt-letter keys because no AI tool binds them; the rest take the
	// Alt+Shift layer for the same reason the split keys do.
	ProjectPicker string `toml:"project_picker"`
	ProjectToggle string `toml:"project_toggle"`
	// ProjectNext/ProjectPrev cycle through the project list in order, where
	// ProjectToggle bounces between the last two. Bound to alt+shift+arrows
	// so they read as the project-level echo of alt+arrows' pane navigation.
	// Deliberately NOT alt+[ / alt+] : those send ESC [ and ESC ], and ESC [
	// is the CSI introducer, so the terminal cannot tell the keypress from
	// the start of an escape sequence. Same reason alt+O (SS3) is avoided,
	// and alt+b/f/d are left to readline's word operations.
	ProjectNext    string `toml:"project_next"`
	ProjectPrev    string `toml:"project_prev"`
	AttentionQueue string `toml:"attention_queue"`
	NewProject     string `toml:"new_project"`
	DestroyProject string `toml:"destroy_project"`
}

func Default() Config {
	return Config{
		Sync: SyncConfig{Prefix: DefaultSyncPrefix, SessionInterval: "1m"},
		Daemon: DaemonConfig{
			SnapshotInterval:   "30s",
			AutoStart:          true,
			WarmShellPoolSize:  1,
			MasterGraceMinutes: 3,
			PRStatus:           true,
		},
		GhostBuffer: GhostBufferConfig{
			MaxLines: 500,
			Dimmed:   true,
		},
		Agents: AgentsConfig{
			HandStarted: HandStartedConvert,
		},
		Logging: LoggingConfig{
			Level:     "info",
			MaxSizeMB: 5,
			MaxFiles:  10,
		},
		UI: UIConfig{
			TabDock:             "top",
			Theme:               "default",
			MouseScrollLines:    3,
			PageScrollLines:     0,  // 0 = half-page (dynamic) — used by terminal pane scrollback
			LogViewerPageLines:  40, // Alt+Up / Alt+Down jump in F1 → log viewer
			ShowDisclaimer:      true,
			SidebarOpen:         false, // closed by default — existing installs keep their pane geometry unchanged
			SidebarWidth:        22,    // internal/tui.defaultSidebarWidth — config can't import tui, kept in sync by TestUIDefault_SidebarWidthMatchesTUIDefault
			UnfocusedDimEnabled: true,  // absent from every pre-existing config.toml; see the field comment
			UnfocusedDim:        DefaultUnfocusedDim,
		},
		MCP: MCPConfig{
			HighlightDuration: "10s",
		},
		Notification: NotificationConfig{
			SidebarWidth: 30,
			MaxEvents:    200,
			Desktop: DesktopConfig{
				Enabled:  true,
				Blocked:  true,
				Done:     true,
				Cooldown: "5s",
			},
			Hooks: HookNotificationsConfig{
				Claude:   "default",
				OpenCode: "default",
				Codex:    "default",
			},
			// Commands and Idle default OFF. Both describe machine state
			// rather than news: output_idle fires for every quiet pane every
			// 30 s for as long as the pane exists, and command_complete fires
			// on every shell command. Because eventQueue.Push aggregates by
			// (PaneID, Title) and re-PREPENDS the merged entry, a repeat
			// carrying a constant title jumps back to position 1 each time it
			// fires — so left on, these two permanently occupy the handful of
			// rows the sidebar can draw and push real events below the fold.
			// Measured on a production workspace: eight of twelve visible
			// cards were "Output idle", with repeat counts past 2400.
			//
			// MCP consumers still receive them; only this client's sidebar
			// hides them.
			Events: EventGroupsConfig{
				AgentTurn:     true,
				AgentBlocked:  true,
				AgentSubagent: true,
				AgentSession:  true,
				Process:       true,
				Pane:          true,
				MCP:           true,
				System:        true,
				Commands:      false,
				Idle:          false,
			},
		},
		Overlay: OverlayConfig{
			IdleTimeoutMinutes: 5,
			MaxLive:            5,
		},
		Reconnect: ReconnectConfig{
			MaxDelay:    "5m",
			MaxAttempts: 0, // never give up
		},
		Update: UpdateConfig{
			Check: true,
			Auto:  true,
		},
		Keybindings: KeybindingsConfig{
			Quit:      "ctrl+q",
			NewTab:    "ctrl+t",
			ClosePane: "ctrl+w",
			CloseTab:  "alt+w",
			// alt+shift+h / alt+shift+v — mnemonic preserved ("h for horizontal,
			// v for vertical"), extra Shift dodges claude-code's Alt-letter
			// bindings (Alt+V pastes an image in claude-code).
			SplitHorizontal: "alt+shift+h",
			SplitVertical:   "alt+shift+v",
			NextPane:        "", // unbound — use directional PaneLeft/Right/Up/Down
			PrevPane:        "", // unbound — use directional PaneLeft/Right/Up/Down
			PaneLeft:        "alt+left",
			PaneRight:       "alt+right",
			PaneUp:          "alt+up",
			PaneDown:        "alt+down",
			RenameTab:       "f2",
			// macOS often eats F2 and may not forward Option as Meta; the
			// second binding is the reliable fallback.
			RenamePane:     "alt+f2,alt+shift+r",
			CycleTabColor:  "alt+c",
			ScrollPageUp:   "alt+pgup",
			ScrollPageDown: "alt+pgdown",
			Paste:          "ctrl+v",
			JSONTransform:  "ctrl+j",
			// alt+a (NOT the historical ctrl+a placeholder): ctrl+a is
			// readline beginning-of-line in every shell and the common tmux
			// prefix — stealing it from the PTY would be a regression. The
			// Alt layer matches the other pane-level shortcuts.
			QuickActions:       "alt+a",
			FocusPane:          "ctrl+e",
			NotificationToggle: "alt+n",
			NotificationFocus:  "f3",
			MutePane:           "alt+m",
			RestartPane:        "alt+r",
			GoBack:             "alt+backspace",
			NotesToggle:        "alt+e",
			// Mnemonic: Ctrl+L clears/redraws a shell; the Alt+Shift layer
			// keeps plain Ctrl+L flowing to the PTY.
			Redraw:         "alt+shift+l",
			ToggleEager:    "alt+shift+e",
			CommandHistory: "alt+shift+i",
			ToggleLazygit:  "alt+g",
			ToggleHunk:     "alt+d",
			// Mnemonic: W for wrap; the Alt+Shift layer dodges AI-tool
			// Alt-letter bindings (same reasoning as the split keys).
			ToggleWrap: "alt+shift+w",
			// alt+shift+p only: ctrl+shift+p is grabbed by many terminals' own
			// command palette before Quil sees it (Windows Terminal, VS Code).
			CommandPalette: "alt+shift+p",
			SidebarToggle:  "alt+shift+s",
			ProjectPicker:  "alt+p",
			ProjectToggle:  "alt+o",
			ProjectNext:    "alt+shift+right",
			ProjectPrev:    "alt+shift+left",
			AttentionQueue: "alt+shift+a",
			NewProject:     "alt+shift+n",
			DestroyProject: "alt+shift+x",
		},
	}
}

func Load(path string) (Config, error) {
	cfg := Default()
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return cfg, err
	}
	// Legacy quick_actions migration: ctrl+a was the M1 placeholder value —
	// it was never wired to any handler, so it was inert on every config
	// that predates this release. But Save serializes the WHOLE
	// KeybindingsConfig struct (not just fields the user touched), so any
	// config.toml that was ever saved by an old build round-trips
	// quick_actions = "ctrl+a" back onto disk. Left alone, Load would
	// resurrect that dead value and the new context-menu binding would
	// hijack ctrl+a — readline beginning-of-line — out from under every
	// shell pane. Safe to force-migrate because no legitimate "ctrl+a
	// opens the menu" customization can exist on disk; the binding did
	// nothing until this release.
	//
	// This patch is in-memory only — Load never writes to disk, so the
	// legacy value persists on disk until an unrelated Save. The migration
	// (and its log line) therefore re-fires on every launch, deliberately:
	// a startup write from every process that loads config (TUI, daemon,
	// MCP bridge) would race the same file.
	if cfg.Keybindings.QuickActions == "ctrl+a" {
		cfg.Keybindings.QuickActions = "alt+a"
		log.Printf("config: migrated quick_actions ctrl+a -> alt+a (legacy placeholder; ctrl+a stays with the shell)")
	}
	return cfg, nil
}

// Save writes the config to disk atomically (write .tmp then rename).
// Mutate applies fn to the config ON DISK — load, change, save — and is the
// only correct way to write one section of a config another writer also owns.
//
// Save serialises the WHOLE struct, so saving a Config that was loaded at
// launch silently reverts every key written since. That is not hypothetical
// here: a remote install records the absolute path it installed to under
// [remote.hosts.<dest>], and the very next thing the TUI does is record the new
// destination — which, done from the launch-time snapshot, erased the path that
// makes attaching work at all. The symptom was a host that installed
// successfully and then offered to install again on the next launch, forever.
//
// A missing file is not an error: Load returns the defaults for one, which is
// exactly what a first write should be based on.
func Mutate(path string, fn func(*Config)) error {
	cfg, err := Load(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("load config: %w", err)
	}
	fn(&cfg)
	return Save(path, cfg)
}

func Save(path string, cfg Config) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	// Through internal/atomicfile: a unique temp name, because the TUI and
	// quil web are two processes that both save this file.
	if err := atomicfile.Write(path, buf.Bytes()); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

func QuilDir() string {
	if dir := os.Getenv("QUIL_HOME"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".quil")
}

// DefaultQuilDir returns the production default data dir (~/.quil),
// ignoring QUIL_HOME. Used by dev builds to detect an inherited
// production-pointing QUIL_HOME.
func DefaultQuilDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".quil")
}

// IsDefaultQuilDir reports whether dir resolves to the production default
// data dir. Case-insensitive on Windows.
func IsDefaultQuilDir(dir string) bool {
	def := DefaultQuilDir()
	if def == "" || dir == "" {
		return false
	}
	a, b := filepath.Clean(dir), filepath.Clean(def)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func ConfigPath() string {
	return filepath.Join(QuilDir(), "config.toml")
}

// PasteDir returns the directory where Quil writes clipboard images that
// are pasted into a pane. Used by the image-paste proxy that works around
// Claude Code's broken Windows clipboard reader (see
// anthropics/claude-code#32791) — Quil reads the image, saves a PNG here,
// and pastes the absolute path into the PTY.
func PasteDir() string {
	return filepath.Join(QuilDir(), "paste")
}

func SocketPath() string {
	return filepath.Join(QuilDir(), "quild.sock")
}

func PidPath() string {
	return filepath.Join(QuilDir(), "quild.pid")
}

func WorkspacePath() string {
	return filepath.Join(QuilDir(), "workspace.json")
}

func BufferDir() string {
	return filepath.Join(QuilDir(), "buffers")
}

func PluginsDir() string {
	return filepath.Join(QuilDir(), "plugins")
}

func WindowStatePath() string {
	return filepath.Join(QuilDir(), "window.json")
}

func InstancesPath() string {
	return filepath.Join(QuilDir(), "instances.json")
}

// ProjectGroupsPath is the client file holding the sidebar's project groups.
// For a destination whose daemon owns groups (phase 3b), this file is a
// CACHE of that daemon's own membership, plus the group order and collapsed
// state, which stay a client preference no daemon holds; for any other
// destination the file is still the only record, exactly as before, which is
// what lets one group mix projects from several hosts. Several TUIs on one
// machine share it; the last write wins.
func ProjectGroupsPath() string {
	return filepath.Join(QuilDir(), "project-groups.json")
}

// AgentWorktreesPath is the daemon's record of worktrees and branches that
// appeared while agents ran, with the per-repository baselines it compares
// against. Daemon-owned; written through internal/atomicfile.
func AgentWorktreesPath() string {
	return filepath.Join(QuilDir(), "agent-worktrees.json")
}

// RecentCWDsPath returns the file storing the last-used working directories
// offered as a quick pick in the pane setup dialog. TUI-owned, single writer
// — the daemon never reads or writes it directly. For a destination whose
// daemon owns the recent list itself (phase 3b), the client reads this file
// only once, to hand its contents to that daemon on import, and stops
// writing to it: the quick pick then comes from the daemon's own frame.
//
// dest scopes the file to one remote destination. Empty — the local case —
// keeps the historical name exactly, so existing installs need no migration.
// Without the scoping, one flat list mixed laptop and server directories: after
// a remote session the local picker offered paths that exist only on the server,
// and vice versa.
func RecentCWDsPath(dest string) string {
	if dest == "" {
		return filepath.Join(QuilDir(), "recent-cwds.json")
	}
	return filepath.Join(QuilDir(), "recent-cwds-"+destFileKey(dest)+".json")
}

// SandboxImagePath is where the client remembers the last sandbox image used
// on one destination, so the Ctrl+N dialog pre-fills it. TUI-owned, single
// writer. Keyed like RecentCWDsPath and for the same reasons: an image built on
// one host's docker may not exist on another's, and the destination reaches a
// filename.
func SandboxImagePath(dest string) string {
	if dest == "" {
		return filepath.Join(QuilDir(), "sandbox-image.json")
	}
	return filepath.Join(QuilDir(), "sandbox-image-"+destFileKey(dest)+".json")
}

// destFileKey turns an ssh destination into a safe, stable filename component.
//
// The destination is user input that reaches a path, so every character outside
// [A-Za-z0-9_-] is replaced rather than escaped — "../../etc/passwd" and
// "host:22" must both produce an ordinary basename. '.' is deliberately NOT in
// the passthrough set even though it is filename-safe on its own: a destination
// with consecutive dots ("../../etc/passwd") would otherwise survive as
// "..-..-etc-passwd", which still contains ".." and reads as a traversal
// marker even though it can't actually traverse (no separators reach the
// basename). Collapsing alone is not enough to keep distinct destinations
// distinct either: "a/b" and "a-b" would then share a file, so a short digest
// of the ORIGINAL string is appended and is what actually does that job. The
// readable half is kept only so the file can be recognised by eye.
func destFileKey(dest string) string {
	const maxReadable = 32
	var b strings.Builder
	for _, r := range dest {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9',
			r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
		if b.Len() >= maxReadable {
			break
		}
	}
	sum := sha256.Sum256([]byte(dest))
	return b.String() + "-" + hex.EncodeToString(sum[:4])
}

// RemoteProjectsPath is where the client remembers one destination's project
// list, so a host unreachable at launch can still be shown by name.
//
// Keyed like RecentCWDsPath, and for the same two reasons: the destination is
// user input that reaches a filename, and two destinations that collapse to the
// same readable component must not share a file.
func RemoteProjectsPath(dest string) string {
	if dest == "" {
		return filepath.Join(QuilDir(), "remote-projects.json")
	}
	return filepath.Join(QuilDir(), "remote-projects-"+destFileKey(dest)+".json")
}

func MCPLogDir(cfg MCPConfig) string {
	if cfg.LogDir != "" {
		return cfg.LogDir
	}
	return filepath.Join(QuilDir(), "mcp-logs")
}

// NotesDir returns the directory where per-pane notes are stored.
func NotesDir() string {
	return filepath.Join(QuilDir(), "notes")
}

// NotesConflictsDir holds note text the daemon refused (a stale save answered
// with a conflict after the editor closed, or a save unanswered at quit).
// Client-side only: the text is the user's, and losing it silently is the one
// outcome this exists to prevent.
func NotesConflictsDir() string {
	return filepath.Join(QuilDir(), "notes-conflicts")
}

// SharedImportPath is the client marker recording which data kinds were
// imported into which daemon.
func SharedImportPath() string {
	return filepath.Join(QuilDir(), "shared-import.json")
}

// DestFileKey is destFileKey with the local daemon spelled "local", for
// files that name a destination in a component.
func DestFileKey(dest string) string {
	if dest == "" {
		return "local"
	}
	return destFileKey(dest)
}

// EventsDir returns the directory where Claude / opencode hooks append
// per-pane JSONL event spool files (<paneID>.jsonl). The daemon's
// hookEventsWatcher polls these files on a 200 ms ticker, parses new
// lines, and feeds them through hookevents.Ingester → eventQueue → IPC
// fan-out. Truncated at daemon start (no replay of stale events); files
// for destroyed panes are unlinked.
func EventsDir() string {
	return filepath.Join(QuilDir(), "events")
}

// SessionsDir returns the directory where the Claude Code SessionStart hook
// writes per-pane session id files (<paneID>.id). Read on daemon restore
// by resumeTemplateFor so panes reattach to the latest session id after
// /clear, compaction, or /resume rotations.
func SessionsDir() string {
	return filepath.Join(QuilDir(), "sessions")
}

// SyncDir holds session sync's own files, among them its secrets.
func SyncDir() string {
	return filepath.Join(QuilDir(), "sync")
}

// ArchiveDir holds the archived agent sessions, one directory per entry
// (internal/archive). For a session archived there it is the only copy.
func ArchiveDir() string {
	return filepath.Join(QuilDir(), "archive")
}

// UpdateDir returns the root directory of the auto-update pipeline:
// staged binaries, the daemon-owned state.json, and the TUI-owned
// notified.json all live under it.
func UpdateDir() string {
	return filepath.Join(QuilDir(), "update")
}

// UpdateStagingRoot returns the directory that holds one subdirectory per
// staged release version.
func UpdateStagingRoot() string {
	return filepath.Join(UpdateDir(), "staged")
}

// UpdateStagingDir returns the directory a given release version is staged
// into. The stager writes manifest.json into it LAST — its presence is the
// atomic "staging complete" marker.
func UpdateStagingDir(version string) string {
	return filepath.Join(UpdateStagingRoot(), version)
}

// UpdateStatePath is the daemon-owned check/stage status file. The TUI
// never writes it (single-writer-per-file rule).
func UpdateStatePath() string {
	return filepath.Join(UpdateDir(), "state.json")
}

// UpdateNotifiedPath is the TUI-owned once-per-version startup-dialog
// marker. The daemon never writes it.
func UpdateNotifiedPath() string {
	return filepath.Join(UpdateDir(), "notified.json")
}

// LastRunPath is the TUI-owned marker recording the version that last ran on
// this machine, which is what the post-upgrade What's New dialog compares
// against. Distinct from UpdateNotifiedPath, which records a version the user
// was TOLD ABOUT: conflating them would let dismissing an update offer suppress
// the what's-new for a version that was never installed.
func LastRunPath() string {
	return filepath.Join(UpdateDir(), "lastrun.json")
}

// Hand-started agent policy. What Quil does when an agent binary Quil knows how
// to spawn is started by hand from a terminal pane's shell.
const (
	// HandStartedConvert opens the pane as the matching AI pane instead,
	// carrying the arguments the user typed. The default: the user asked for
	// that agent, and a pane that tracks its session is what they meant.
	HandStartedConvert = "convert"
	// HandStartedAdopt runs the binary as typed and records the session so the
	// pane resumes it after a restart. No process is touched.
	HandStartedAdopt = "adopt"
	// HandStartedNotify runs it as typed and says the session is untracked.
	HandStartedNotify = "notify"
	// HandStartedOff runs it as typed and says nothing. Nothing is armed in the
	// shell either, so there is no marker and no per-invocation pause.
	HandStartedOff = "off"
)

// AgentsConfig governs agents started outside a typed pane.
type AgentsConfig struct {
	// HandStarted is one of the four constants above. An unrecognised value is
	// treated as the default rather than refused: this is a hand-edited file,
	// and a typo here must not stop the daemon starting.
	HandStarted string `toml:"hand_started"`
}

// HandStartedPolicy normalises the configured value, answering the default for
// anything unrecognised or unset.
func (a AgentsConfig) HandStartedPolicy() string {
	switch a.HandStarted {
	case HandStartedAdopt, HandStartedNotify, HandStartedOff:
		return a.HandStarted
	default:
		return HandStartedConvert
	}
}
