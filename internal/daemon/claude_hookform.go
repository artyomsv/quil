package daemon

import (
	"context"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/artyomsv/quil/internal/claudehook"
)

// claudeVersionTimeout bounds one `claude --version`. It runs on the spawn
// path, which during a restore runs before the daemon listens, so a hung
// binary must not hold that up for long.
const claudeVersionTimeout = 5 * time.Second

// claudeVersionFn runs `<bin> --version` and returns its output. A seam, so no
// test starts a real claude.
var claudeVersionFn = runClaudeVersion

// claudeLookPathFn resolves the plugin's claude command to a file. A seam for
// the same reason.
var claudeLookPathFn = exec.LookPath

func runClaudeVersion(ctx context.Context, bin string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, "--version")
	// A child that keeps the output pipe open past the deadline must not hold
	// the wait open as well.
	cmd.WaitDelay = time.Second
	// The daemon owns no console on Windows: without this, every probe flashes
	// a console window.
	hideGitWindow(cmd)
	out, err := cmd.Output()
	return string(out), err
}

// claudeBinKey names one claude binary on disk. Size and modification time are
// in the key so an in-place upgrade (the native installer rewrites the file)
// is probed again instead of answering with the old version's result.
//
// An npm install on Windows resolves to a `.cmd` shim that an upgrade does not
// rewrite, so there an upgrade is seen only after a daemon restart. In the
// direction that matters this is safe: an old answer of "no" keeps the shell
// form, which is what that pane got before.
type claudeBinKey struct {
	path string
	size int64
	mod  time.Time
}

// claudeHookForms decides, per claude binary, which hook form a host claude
// pane gets (issue #296). The zero value is ready to use.
type claudeHookForms struct {
	// mu is held across the probe, so concurrent spawns of one binary run
	// `claude --version` once. It is a leaf lock: nothing else is taken under it.
	mu    sync.Mutex
	known map[claudeBinKey]bool
}

// execForm reports whether cmd, the plugin's claude command, reads a hook's
// exec form. Every failure answers false, which keeps the shell form: the
// form every claude-code pane got before the exec form existed.
func (f *claudeHookForms) execForm(cmd string) bool {
	path, err := claudeLookPathFn(cmd)
	if err != nil {
		return false
	}
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	key := claudeBinKey{path: path, size: st.Size(), mod: st.ModTime()}

	f.mu.Lock()
	defer f.mu.Unlock()
	if ok, seen := f.known[key]; seen {
		return ok
	}
	ctx, cancel := context.WithTimeout(context.Background(), claudeVersionTimeout)
	defer cancel()
	out, err := claudeVersionFn(ctx, path)
	ok := err == nil && claudehook.SupportsExecForm(out)
	version := strings.TrimSpace(out)
	if len(version) > 64 {
		version = version[:64]
	}
	if err != nil {
		log.Printf("claude hooks: %s --version failed: %v — using the shell form", path, err)
	} else {
		log.Printf("claude hooks: %s is %q — exec form %v", path, version, ok)
	}
	// The result is remembered even when the probe failed: a binary that
	// cannot answer now would cost every later spawn the whole timeout.
	if f.known == nil {
		f.known = make(map[claudeBinKey]bool)
	}
	f.known[key] = ok
	return ok
}
