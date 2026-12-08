package daemon

import (
	"context"
	"log"
	"os"
	"os/exec"
	"runtime"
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
	// An npm install on Windows resolves to claude.cmd, a batch script, which
	// the plugin-fix launches already route through cmd.exe; the same helper
	// does it here. `--version` holds nothing cmd.exe would re-parse.
	argv, err := fixLaunchArgv([]string{bin, "--version"}, runtime.GOOS, os.Getenv)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// A child that keeps the output pipe open past the deadline must not hold
	// the wait open as well.
	cmd.WaitDelay = time.Second
	// The daemon owns no console on Windows: without this, every probe flashes
	// a console window.
	hideGitWindow(cmd)
	out, err := cmd.Output()
	return string(out), err
}

// claudeLocateTimeout bounds the PATH lookup and stat of the claude binary.
// A var so a test can shorten it.
var claudeLocateTimeout = transcriptProbeTimeout

// locateClaude resolves cmd and stats the file, within claudeLocateTimeout and
// through the daemon-wide blocking-FS budget. Both calls run before the cache
// can answer, and a binary on a dead network mount would otherwise park this
// pane's spawn — or the pre-listen restore loop — in a syscall that never
// returns. A call that does not answer in time is "not found": the shell form,
// and nothing cached, so a later spawn asks again.
func locateClaude(cmd string) (claudeBinKey, bool) {
	if !claimBlockingFSCall() {
		return claudeBinKey{}, false
	}
	type located struct {
		key claudeBinKey
		ok  bool
	}
	ch := make(chan located, 1)
	// Read the seam here, not in the worker: an abandoned worker can outlive
	// its caller, and a test restoring the var would then race its read.
	lookPath := claudeLookPathFn
	go func() {
		defer releaseBlockingFSCall()
		path, err := lookPath(cmd)
		if err != nil {
			ch <- located{}
			return
		}
		st, err := os.Stat(path)
		if err != nil {
			ch <- located{}
			return
		}
		ch <- located{key: claudeBinKey{path: path, size: st.Size(), mod: st.ModTime()}, ok: true}
	}()
	timer := time.NewTimer(claudeLocateTimeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.key, r.ok
	case <-timer.C:
		log.Printf("claude hooks: locating %q took longer than %s — using the shell form", cmd, claudeLocateTimeout)
		return claudeBinKey{}, false
	}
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
	key, found := locateClaude(cmd)
	if !found {
		return false
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if ok, seen := f.known[key]; seen {
		return ok
	}
	ctx, cancel := context.WithTimeout(context.Background(), claudeVersionTimeout)
	defer cancel()
	out, err := claudeVersionFn(ctx, key.path)
	ok := err == nil && claudehook.SupportsExecForm(out)
	version := strings.TrimSpace(out)
	if len(version) > 64 {
		version = version[:64]
	}
	if err != nil {
		log.Printf("claude hooks: %s --version failed: %v — using the shell form", key.path, err)
	} else {
		log.Printf("claude hooks: %s is %q — exec form %v", key.path, version, ok)
	}
	// The result is remembered even when the probe failed: a binary that
	// cannot answer now would cost every later spawn the whole timeout.
	if f.known == nil {
		f.known = make(map[claudeBinKey]bool)
	}
	f.known[key] = ok
	return ok
}
