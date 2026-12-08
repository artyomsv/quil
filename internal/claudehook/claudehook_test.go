package claudehook

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestHookCommand_InvokesNativeSubcommand pins the native hook command shape:
// the running quild binary is double-quoted (so paths with spaces survive the
// shell Claude runs the command in) and followed by the claude-hook
// subcommand.
func TestHookCommand_InvokesNativeSubcommand(t *testing.T) {
	t.Parallel()
	exe := `C:\Program Files\quil\quild.exe`
	cmd := HookCommand(exe)
	if !strings.Contains(cmd, exe) {
		t.Errorf("HookCommand %q missing exe path %q", cmd, exe)
	}
	if !strings.HasSuffix(cmd, " claude-hook") {
		t.Errorf("HookCommand %q must end with the claude-hook subcommand", cmd)
	}
	if !strings.HasPrefix(cmd, `"`) {
		t.Errorf("HookCommand %q must double-quote the exe path for spaces", cmd)
	}
}

func TestBuildSettingsJSON_ContainsExpectedKeys(t *testing.T) {
	t.Parallel()
	js, err := BuildSettingsJSON(Hook{Command: "sh /tmp/hook.sh"})
	if err != nil {
		t.Fatalf("BuildSettingsJSON: %v", err)
	}
	// Wire-format check — Claude expects this exact key chain. A future
	// refactor that renames any of these would break Claude silently; the
	// raw-string assertion catches it before tests round-trip through
	// settingsSchema.
	for _, want := range []string{`"hooks"`, `"SessionStart"`, `"type":"command"`, `"command":"sh /tmp/hook.sh"`} {
		if !strings.Contains(js, want) {
			t.Errorf("BuildSettingsJSON missing %q in output: %s", want, js)
		}
	}
}

// TestBuildSettingsJSON_RegistersAllForwardedEvents pins the multi-event
// registration introduced by Phase C. Every name in forwardedHookEvents
// must appear in the JSON so the same hook script is invoked for the full
// notification tier (not just SessionStart). A future contributor who
// removes a name from the slice without expecting the JSON to shrink will
// see this test fail with the missing name.
func TestBuildSettingsJSON_RegistersAllForwardedEvents(t *testing.T) {
	t.Parallel()
	js, err := BuildSettingsJSON(Hook{Command: "sh /tmp/hook.sh"})
	if err != nil {
		t.Fatalf("BuildSettingsJSON: %v", err)
	}
	for _, name := range forwardedHookEvents {
		if !strings.Contains(js, `"`+name+`"`) {
			t.Errorf("BuildSettingsJSON missing event registration %q in output: %s", name, js)
		}
	}
}

// TestForwardedHookEvents_NoDuplicates guards a silent footgun: the
// BuildSettingsJSON loop overwrites by name in the Hooks map, so a
// duplicate entry would dedupe without warning. This test catches that at
// build time rather than at the first Claude session.
// TestBuildSettingsJSON_PostToolUseHasMatcher pins the tool-name matcher on the
// PostToolUse resume edge. Without the matcher Claude would invoke the hook on
// every tool completion (the noise the default tier deliberately excluded); the
// matcher narrows it to the interactive-prompt tools that re-arm the spinner.
func TestBuildSettingsJSON_PostToolUseHasMatcher(t *testing.T) {
	t.Parallel()
	js, err := BuildSettingsJSON(Hook{Command: "sh /tmp/hook.sh"})
	if err != nil {
		t.Fatalf("BuildSettingsJSON: %v", err)
	}
	// The worktree tools ride the same matcher for the worktree probe; still
	// a named list, never match-all.
	for _, want := range []string{`"PostToolUse"`, `"matcher":"AskUserQuestion|ExitPlanMode|Bash|EnterWorktree|ExitWorktree"`} {
		if !strings.Contains(js, want) {
			t.Errorf("BuildSettingsJSON missing %q in output: %s", want, js)
		}
	}
	// The match-all events must NOT carry a matcher key.
	if strings.Contains(js, `"SessionStart","matcher"`) {
		t.Error("match-all events should not emit a matcher field")
	}
}

// TestBuildSettingsJSON_PreToolUseHasNoMatcher pins the one property that
// makes PreToolUse work as a start edge: it must fire for EVERY tool. A
// resumed turn's first action is whatever the agent decides to run, so any
// tool-name matcher here would reintroduce exactly the blind spot the event
// was added to close. The volume that motivates a matcher elsewhere is
// handled at the producer instead (spoolIsFresh), where dropping a line
// cannot cost the signal.
func TestBuildSettingsJSON_PreToolUseHasNoMatcher(t *testing.T) {
	t.Parallel()
	js, err := BuildSettingsJSON(Hook{Command: "sh /tmp/hook.sh"})
	if err != nil {
		t.Fatalf("BuildSettingsJSON: %v", err)
	}
	var decoded settingsSchema
	if err := json.Unmarshal([]byte(js), &decoded); err != nil {
		t.Fatalf("decode settings JSON: %v", err)
	}
	entries, ok := decoded.Hooks["PreToolUse"]
	if !ok || len(entries) == 0 {
		t.Fatalf("PreToolUse not registered: %s", js)
	}
	if entries[0].Matcher != "" {
		t.Errorf("PreToolUse matcher = %q, want empty (match every tool)", entries[0].Matcher)
	}
}

func TestForwardedHookEvents_NoDuplicates(t *testing.T) {
	t.Parallel()
	seen := make(map[string]bool)
	for _, name := range forwardedHookEvents {
		if seen[name] {
			t.Errorf("duplicate entry in forwardedHookEvents: %q", name)
		}
		seen[name] = true
	}
}

func TestBuildSettingsJSON_EscapesQuotesInCommand(t *testing.T) {
	t.Parallel()
	js, err := BuildSettingsJSON(Hook{Command: `sh "/tmp/with quotes/hook.sh"`})
	if err != nil {
		t.Fatalf("BuildSettingsJSON: %v", err)
	}
	if !strings.Contains(js, `\"/tmp/with quotes/hook.sh\"`) {
		t.Errorf("expected JSON-escaped quotes in: %s", js)
	}
}

func TestReadPersistedSessionID_Missing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, _, err := ReadPersistedSessionID(dir, "pane-missing")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want ErrNotExist", err)
	}
}

func TestReadPersistedSessionID_Present(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionsDir := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(sessionsDir, 0700); err != nil {
		t.Fatal(err)
	}
	want := "11111111-2222-3333-4444-555555555555"
	if err := os.WriteFile(filepath.Join(sessionsDir, "pane-abc.id"), []byte(want+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, mtime, err := ReadPersistedSessionID(dir, "pane-abc")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if mtime.IsZero() {
		t.Error("mtime is zero")
	}
}

func TestReadPersistedSessionID_TrimsWhitespaceAndCRLF(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionsDir := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(sessionsDir, 0700); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"lf", "abc123\n", "abc123"},
		{"crlf (windows hook)", "abc123\r\n", "abc123"},
		{"leading and trailing spaces", "  abc123  \n", "abc123"},
		{"crlf with spaces", "  abc123  \r\n", "abc123"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := filepath.Join(sessionsDir, "pane-"+tt.name+".id")
			if err := os.WriteFile(f, []byte(tt.content), 0600); err != nil {
				t.Fatal(err)
			}
			got, _, err := ReadPersistedSessionID(dir, "pane-"+tt.name)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReadPersistedSessionID_EmptyArgs(t *testing.T) {
	t.Parallel()
	if _, _, err := ReadPersistedSessionID("", "pane"); err == nil {
		t.Error("expected error for empty quilDir")
	}
	if _, _, err := ReadPersistedSessionID("/tmp", ""); err == nil {
		t.Error("expected error for empty paneID")
	}
}

func TestReadPersistedSessionID_RejectsPathTraversal(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{
		"../../etc/passwd",
		"..",
		"a/b",
		`a\b`,
		"pane..id",
	} {
		if _, _, err := ReadPersistedSessionID("/tmp", bad); err == nil {
			t.Errorf("ReadPersistedSessionID(_, %q) returned nil, expected rejection", bad)
		}
	}
}

func TestReadPersistedSessionID_CapsLargeFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionsDir := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(sessionsDir, 0700); err != nil {
		t.Fatal(err)
	}
	// 10 KiB of garbage — Read should cap at 256 bytes via LimitReader.
	junk := strings.Repeat("x", 10*1024)
	if err := os.WriteFile(filepath.Join(sessionsDir, "pane-big.id"), []byte(junk), 0600); err != nil {
		t.Fatal(err)
	}
	got, _, err := ReadPersistedSessionID(dir, "pane-big")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > 256 {
		t.Errorf("ReadPersistedSessionID returned %d bytes, expected <= 256", len(got))
	}
}

// TestWriteSettingsFile pins the path shape and the round-trip. The path is
// what reaches argv, so it is asserted exactly rather than by suffix.
func TestWriteSettingsFile(t *testing.T) {
	t.Parallel()
	quilDir := t.TempDir()

	path, err := WriteSettingsFile(quilDir, "pane-abc123", `{"hooks":{}}`)
	if err != nil {
		t.Fatalf("WriteSettingsFile: %v", err)
	}
	want := filepath.Join(quilDir, "sessions", "pane-abc123.settings.json")
	if path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(body) != `{"hooks":{}}` {
		t.Errorf("body = %q, want %q", body, `{"hooks":{}}`)
	}
}

// TestWriteSettingsFile_EmptyJSONWritesNothing: an empty settings body means
// there is nothing to register, so the caller must be able to skip the
// --settings argument entirely rather than pass an empty path to claude.
func TestWriteSettingsFile_EmptyJSONWritesNothing(t *testing.T) {
	t.Parallel()
	quilDir := t.TempDir()

	path, err := WriteSettingsFile(quilDir, "pane-abc123", "")
	if err != nil {
		t.Fatalf("WriteSettingsFile: %v", err)
	}
	if path != "" {
		t.Errorf(`path = %q, want "" so the caller can skip --settings`, path)
	}
	if _, err := os.Stat(filepath.Join(quilDir, "sessions")); !os.IsNotExist(err) {
		t.Error("sessions dir created for an empty write")
	}
}

// TestWriteSettingsFile_RejectsTraversalPaneID keeps the package invariant that
// a pane id is a filename component, not a path.
func TestWriteSettingsFile_RejectsTraversalPaneID(t *testing.T) {
	t.Parallel()
	quilDir := t.TempDir()

	for _, bad := range []string{"", "../escape", `a\b`, "a/b", "pane\x00id"} {
		if _, err := WriteSettingsFile(quilDir, bad, `{"hooks":{}}`); err == nil {
			t.Errorf("paneID %q accepted, want rejected", bad)
		}
	}
}

// The file indirection exists so the --settings argument carries nothing a
// second parser re-interprets. Go quotes an argv token only for space/tab/quote,
// so a metacharacter in a space-free path reaches cmd.exe unquoted and splits
// the command line exactly as the inline JSON used to.
func TestWriteSettingsFile_RejectsShellMetacharsInQuilDir(t *testing.T) {
	t.Parallel()

	// Rooted at t.TempDir() rather than a literal absolute path: if the guard is
	// ever removed — deliberately, while mutation-testing it — MkdirAll then
	// creates these for real, and a literal path would land them in the package
	// directory as untracked repo litter. Ask me how I know.
	root := t.TempDir()
	for _, name := range []string{"R&D", "a^b", "a%b", `q"x`, "a|b", "a<b", "a>b"} {
		bad := filepath.Join(root, name)
		if _, err := WriteSettingsFile(bad, "pane-abc123", `{"hooks":{}}`); err == nil {
			t.Errorf("quilDir %q accepted, want rejected", bad)
		}
		// Refusing must also mean creating nothing — the guard runs before
		// MkdirAll, and a future reordering that wrote first and checked after
		// would leave directories behind on every refused spawn.
		if _, err := os.Stat(bad); !os.IsNotExist(err) {
			t.Errorf("quilDir %q was created despite being refused", bad)
		}
	}

	// The paneID half: validatePaneID rejects separators and control chars but
	// not these, so guarding only the directory would leave the composed path —
	// the thing that actually becomes the argv token — unguarded.
	if _, err := WriteSettingsFile(t.TempDir(), "pane-a&b", `{"hooks":{}}`); err == nil {
		t.Error("paneID carrying a shell metacharacter accepted, want rejected")
	}
}

// The common Windows path has a space, which Go quotes, so parentheses inside
// it are inert. Rejecting them would break a default install.
func TestWriteSettingsFile_AcceptsOrdinaryPaths(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if _, err := WriteSettingsFile(dir, "pane-abc123", `{"hooks":{}}`); err != nil {
		t.Errorf("ordinary temp dir rejected: %v", err)
	}
	if !pathIsArgvSafe(`C:\Program Files (x86)\quil\.quil`) {
		t.Error("a path with parens and a space must stay acceptable")
	}
}

// The settings file is 0600 in a 0700 dir. That is the property that makes the
// file indirection no worse than the argv it replaced — argv is world-readable
// via /proc/<pid>/cmdline on Linux, so a widened mode here would be a real
// downgrade rather than a cosmetic one. Nothing else pins it.
//
// Unix-only: Windows has no POSIX mode bits, and os.Stat there reports 0666/0444
// from the read-only attribute, so the assertion would be meaningless where the
// repo also runs its test binaries natively.
func TestWriteSettingsFile_IsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits are not meaningful on Windows")
	}
	t.Parallel()
	quilDir := t.TempDir()

	path, err := WriteSettingsFile(quilDir, "pane-abc123", `{"hooks":{}}`)
	if err != nil {
		t.Fatalf("WriteSettingsFile: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("settings file mode = %04o, want 0600", got)
	}
	di, err := os.Stat(filepath.Join(quilDir, "sessions"))
	if err != nil {
		t.Fatalf("stat sessions dir: %v", err)
	}
	if got := di.Mode().Perm(); got != 0o700 {
		t.Errorf("sessions dir mode = %04o, want 0700", got)
	}
}

// TestSupportsExecForm_Boundary pins the version gate for the exec form. A
// Claude below 2.1.139 ignores `args` and would run quild with no subcommand,
// so only a parsed version at or past it may say yes.
func TestSupportsExecForm_Boundary(t *testing.T) {
	t.Parallel()
	tests := []struct {
		out  string
		want bool
	}{
		{"2.1.339 (Claude Code)", true},
		{"2.1.139 (Claude Code)", true},
		{"2.1.138 (Claude Code)", false},
		{"2.1.120 (Claude Code)", false},
		{"2.2.0 (Claude Code)", true},
		{"3.0.0", true},
		{"1.9.999 (Claude Code)", false},
		{"  2.1.140 (Claude Code)\r\n", true},
		{"", false},
		{"Claude Code 2.1.339", false},
		{"2.1 (Claude Code)", false},
		{"2.1.x (Claude Code)", false},
		{"2.1.-1 (Claude Code)", false},
	}
	for _, tt := range tests {
		if got := SupportsExecForm(tt.out); got != tt.want {
			t.Errorf("SupportsExecForm(%q) = %v, want %v", tt.out, got, tt.want)
		}
	}
}

// settingsEntries decodes every registered hook entry of a settings JSON.
func settingsEntries(t *testing.T, js string) map[string]hookEntry {
	t.Helper()
	var s settingsSchema
	if err := json.Unmarshal([]byte(js), &s); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	out := make(map[string]hookEntry)
	for name, ms := range s.Hooks {
		if len(ms) != 1 || len(ms[0].Hooks) != 1 {
			t.Fatalf("%s: want one matcher with one hook, got %+v", name, ms)
		}
		out[name] = ms[0].Hooks[0]
	}
	return out
}

// TestBuildSettingsJSON_ExecFormOnEveryEvent: issue #296. Under PowerShell the
// shell form never starts quild, so the exec form must reach EVERY entry,
// matched ones included — one event left on the shell form is one more
// PreToolUse-style block.
func TestBuildSettingsJSON_ExecFormOnEveryEvent(t *testing.T) {
	t.Parallel()
	exe := `C:\Users\a b\.local\bin\quild.exe`
	js, err := BuildSettingsJSON(ExecHook(exe))
	if err != nil {
		t.Fatalf("BuildSettingsJSON: %v", err)
	}
	entries := settingsEntries(t, js)
	if want := len(forwardedHookEvents) + len(matchedHookEvents); len(entries) != want {
		t.Fatalf("got %d events, want %d", len(entries), want)
	}
	for name, e := range entries {
		if e.Command != exe {
			t.Errorf("%s: command = %q, want the bare exe path %q", name, e.Command, exe)
		}
		if len(e.Args) != 1 || e.Args[0] != "claude-hook" {
			t.Errorf("%s: args = %q, want [claude-hook]", name, e.Args)
		}
	}
}

// TestBuildSettingsJSON_ShellFormWritesNoArgs: an older Claude gets exactly the
// settings it got before the exec form existed, with no `args` key at all.
func TestBuildSettingsJSON_ShellFormWritesNoArgs(t *testing.T) {
	t.Parallel()
	js, err := BuildSettingsJSON(ShellHook("/opt/quil/quild"))
	if err != nil {
		t.Fatalf("BuildSettingsJSON: %v", err)
	}
	if strings.Contains(js, `"args"`) {
		t.Errorf("shell form wrote an args key: %s", js)
	}
	for name, e := range settingsEntries(t, js) {
		if e.Command != `"/opt/quil/quild" claude-hook` {
			t.Errorf("%s: command = %q", name, e.Command)
		}
	}
}
