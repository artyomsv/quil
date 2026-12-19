package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/artyomsv/quil/internal/atomicfile"
	"github.com/artyomsv/quil/internal/binswap"
	"github.com/artyomsv/quil/internal/config"
	"github.com/artyomsv/quil/internal/update"
	versionpkg "github.com/artyomsv/quil/internal/version"
)

// A quild that is not on disk any more. The usual cause is an antivirus false
// alarm: on 2026-12-19 Defender killed a running quild.exe and quarantined the
// file, after which every launch failed with "executable file not found in
// %PATH%" — a PATH error about a file that had been standing beside quil for
// days.

const (
	falseAlarmURL     = "https://www.microsoft.com/wdsi/filesubmission"
	repairMarkerName  = "daemon-repair.json"
	repairRetryAfter  = 24 * time.Hour
	repairSettle      = 2 * time.Second
	repairFetchBudget = 5 * time.Minute
	versionProbeLimit = 5 * time.Second

	// errnoVirusInfected is Windows' ERROR_VIRUS_INFECTED: the operation was
	// refused because the file contains a virus. Spelled as a number so the
	// decision compiles and tests on every platform; callers gate it on goos,
	// since 225 means something else in a Unix errno table.
	errnoVirusInfected = syscall.Errno(225)
)

var (
	errRepairDeclined      = errors.New("quild was not reinstalled")
	errRepairRecentlyTried = errors.New("quil already put quild back less than 24 hours ago, and it is gone again")
	errRepairRemovedAgain  = errors.New("quild was removed again right after the install. Quil will not try again for 24 hours")
)

// daemonBinaryMissing reports whether path names no daemon binary: the bare
// name the finders fall back to, or a path with nothing at it. A stat that
// fails for another reason is not "missing" — the spawn then reports it.
func daemonBinaryMissing(path string) bool {
	if !filepath.IsAbs(path) {
		return true
	}
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// daemonSibling is where this install keeps its daemon: beside quil itself.
func daemonSibling(exe, goos string) string {
	name := daemonName()
	if goos == "windows" {
		name += ".exe"
	}
	return filepath.Join(filepath.Dir(exe), name)
}

// daemonForRestart is the daemon a version-gate restart would start, or the
// path beside quil when that one is gone and only a quild of ANOTHER version is
// left on PATH. Restarting into that one would end every pane for a daemon the
// gate then refuses, so the caller must see quild as missing. A PATH quild of
// this version is a working split install, and one that cannot say its version
// is left to the gate's own check after the restart.
func daemonForRestart() string {
	found := findDaemonBinaryForUpgrade()
	if !versionpkg.IsRelease() || !filepath.IsAbs(found) {
		return found
	}
	exe, err := os.Executable()
	if err != nil {
		return found
	}
	sibling := daemonSibling(exe, runtime.GOOS)
	if !daemonBinaryMissing(sibling) {
		return found
	}
	if v, ok := daemonVersionFn(found); ok && v != versionpkg.Current() {
		log.Printf("restart: %s is v%s, this quil is v%s — not using it", found, v, versionpkg.Current())
		return sibling
	}
	return found
}

// daemonVersionFn is daemonVersionOf; a seam, because a test cannot put a real
// quild on PATH.
var daemonVersionFn = daemonVersionOf

func daemonVersionOf(path string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), versionProbeLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").Output()
	if err != nil {
		log.Printf("restart: ask %s for its version: %v", path, err)
		return "", false
	}
	return parseDaemonVersion(string(out))
}

// parseDaemonVersion reads `quild version` output: "quild v1.2.3".
func parseDaemonVersion(out string) (string, bool) {
	v, ok := strings.CutPrefix(strings.TrimSpace(out), "quild v")
	return v, ok && v != ""
}

// missingDaemonError says the daemon binary is gone. A type, so the version
// gate can tell it from a daemon that would not stop: the two need opposite
// advice.
type missingDaemonError struct{ target string }

func (e missingDaemonError) Error() string { return missingDaemonMessage(e.target, runtime.GOOS) }

// requireDaemonBinary returns the explanation to show when found (a finder's
// answer) names no daemon binary, and nil when it does.
func requireDaemonBinary(found string) error {
	if !daemonBinaryMissing(found) {
		return nil
	}
	target := found
	if !filepath.IsAbs(target) {
		if exe, err := os.Executable(); err == nil {
			target = daemonSibling(exe, runtime.GOOS)
		}
	}
	return missingDaemonError{target: target}
}

func missingDaemonMessage(target, goos string) string {
	name := filepath.Base(target)
	if goos != "windows" {
		return fmt.Sprintf("%s is missing: %s\n"+
			"Quil cannot start without it.\n"+
			"Download Quil again from %s", name, target, releasesURL)
	}
	return fmt.Sprintf("%s is missing: %s\n"+
		"Quil cannot start without it. Your antivirus may have removed it.\n"+
		"  1. Open Windows Security > Virus & threat protection > Protection history.\n"+
		"  2. Look for %s.\n"+
		"  3. Download Quil again from %s", name, target, name, releasesURL)
}

// blockedByAntivirus reports whether Windows refused err's operation because
// an antivirus flagged the file.
func blockedByAntivirus(err error, goos string) bool {
	var errno syscall.Errno
	return goos == "windows" && errors.As(err, &errno) && errno == errnoVirusInfected
}

// takenByAntivirus reports whether a failed copy looks like an antivirus at
// work rather than a disk fault. It can quarantine the download or the copy's
// temp file at any moment, which surfaces as a file that does not exist or, on
// Windows, as access denied — in a folder Run has just proven writable.
func takenByAntivirus(err error, goos string) bool {
	return blockedByAntivirus(err, goos) || errors.Is(err, fs.ErrNotExist) ||
		(goos == "windows" && errors.Is(err, fs.ErrPermission))
}

// describeSpawnError is err's text, or what to do about it when an antivirus
// blocked the daemon from starting.
func describeSpawnError(err error, target, goos string) string {
	if !blockedByAntivirus(err, goos) {
		return err.Error()
	}
	return fmt.Sprintf("your antivirus blocked %s.\n"+
		"Look in Windows Security > Virus & threat protection > Protection history.\n"+
		"Report a false alarm: %s", target, falseAlarmURL)
}

// daemonRepair reinstalls a missing quild once. Every effect is a field so the
// decisions test without a network, a terminal or an antivirus.
type daemonRepair struct {
	Version   string // the RUNNING version, never latest: quil and quild must match
	Target    string
	UpdateDir string
	GOOS      string
	// Fetch puts a verified quild under dir and returns its path.
	Fetch   func(ctx context.Context, dir string) (string, error)
	Confirm func() bool
	// Settle gives an antivirus time to act on the new file.
	Settle func()
	Now    func() time.Time
}

type repairMarker struct {
	Version     string `json:"version"`
	AttemptedAt int64  `json:"attempted_at"` // unix ms
}

func (r daemonRepair) markerPath() string { return filepath.Join(r.UpdateDir, repairMarkerName) }

// recentlyTried reports whether this version was already reinstalled within
// repairRetryAfter. Reinstalling a file an antivirus keeps deleting is a fight
// quil must not start. A timestamp in the future counts as recent: a clock
// moved backwards must not switch the limit off.
func (r daemonRepair) recentlyTried() bool {
	data, err := os.ReadFile(r.markerPath())
	if err != nil {
		return false
	}
	var m repairMarker
	if json.Unmarshal(data, &m) != nil || m.Version != r.Version {
		return false
	}
	return r.Now().Sub(time.UnixMilli(m.AttemptedAt)) < repairRetryAfter
}

// Run asks, downloads and installs. nil means a quild stands at Target.
func (r daemonRepair) Run() error {
	if r.recentlyTried() {
		return errRepairRecentlyTried
	}
	if dir := filepath.Dir(r.Target); !update.InstallWritable(dir) {
		return fmt.Errorf("quil cannot write to %s", dir)
	}
	if !r.Confirm() {
		return errRepairDeclined
	}

	if err := os.MkdirAll(r.UpdateDir, 0o700); err != nil {
		return fmt.Errorf("create update dir: %w", err)
	}
	tmp, err := os.MkdirTemp(r.UpdateDir, "repair-*")
	if err != nil {
		return fmt.Errorf("create download dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	// Fetched before the lock is taken: the lock counts as abandoned after
	// applyLockStale, which a slow download can outlast.
	ctx, cancel := context.WithTimeout(context.Background(), repairFetchBudget)
	defer cancel()
	fetched, err := r.Fetch(ctx, tmp)
	if blockedByAntivirus(err, r.GOOS) {
		log.Printf("repair: the download was blocked: %v", err)
		if markErr := r.mark(); markErr != nil {
			return markErr
		}
		return errRepairRemovedAgain
	}
	if err != nil {
		return fmt.Errorf("download quild v%s: %w", r.Version, err)
	}

	if err := r.install(fetched); err != nil {
		return err
	}
	r.Settle()
	f, err := os.Open(r.Target)
	if err != nil {
		log.Printf("repair: %s is unreadable after the install: %v", r.Target, err)
		return errRepairRemovedAgain
	}
	return f.Close()
}

// mark records the attempt that recentlyTried reads.
func (r daemonRepair) mark() error {
	data, err := json.Marshal(repairMarker{Version: r.Version, AttemptedAt: r.Now().UnixMilli()})
	if err != nil {
		return fmt.Errorf("encode repair marker: %w", err)
	}
	if err := atomicfile.Write(r.markerPath(), data); err != nil {
		return fmt.Errorf("save repair marker: %w", err)
	}
	return nil
}

// install copies fetched to Target under the apply lock.
func (r daemonRepair) install(fetched string) error {
	release, locked := acquireApplyLock(r.UpdateDir)
	if !locked {
		return errors.New("another quil is installing an update right now — run quil again")
	}
	defer release()
	if !daemonBinaryMissing(r.Target) {
		return nil // another quil put it back while this one asked
	}
	// Again, under the lock: another quil may have installed it AND lost it to
	// the antivirus during this one's download.
	if r.recentlyTried() {
		return errRepairRecentlyTried
	}

	// The marker goes first: an antivirus can act, or this process can die,
	// at any point after the copy.
	if err := r.mark(); err != nil {
		return err
	}
	if err := binswap.CopyFile(fetched, r.Target); err != nil {
		if takenByAntivirus(err, r.GOOS) {
			log.Printf("repair: install %s: %v", r.Target, err)
			return errRepairRemovedAgain
		}
		// A full disk is not an antivirus: it must not cost the 24 hours.
		if rmErr := os.Remove(r.markerPath()); rmErr != nil {
			log.Printf("repair: remove marker: %v", rmErr)
		}
		return fmt.Errorf("install %s: %w", r.Target, err)
	}
	log.Printf("repair: reinstalled %s v%s", r.Target, r.Version)
	return nil
}

// fetchRunningDaemon downloads the release of version and extracts its quild.
// One attempt, no retry: a person is watching and can run quil again.
func fetchRunningDaemon(checker *update.Checker, version string) func(context.Context, string) (string, error) {
	return func(ctx context.Context, dir string) (string, error) {
		rel, err := checker.Release(ctx, version)
		if err != nil {
			return "", err
		}
		archive, _, err := update.FindAssets(rel, runtime.GOOS, runtime.GOARCH)
		if err != nil {
			return "", err
		}
		path, err := update.FetchVerified(ctx, nil, rel, archive.Name, update.ChecksumsName, dir)
		if err != nil {
			return "", err
		}
		return update.ExtractBinary(path, "quild", runtime.GOOS, dir)
	}
}

// promptDaemonRepair asks on the terminal. Plain Enter means NO: the antivirus
// may have had a reason.
func promptDaemonRepair(version, target string, in io.Reader, out io.Writer) bool {
	fmt.Fprintf(out, "\n%s is missing. Quil cannot start without it.\n\n"+
		"Download Quil %s again and put quild back? The file is checked against the official release. [y/N] ",
		target, version)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil {
		log.Printf("repair prompt read: %v", err)
		return false
	}
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes"
}

// stdinIsTerminal reports whether a person can answer a prompt. A script with
// an open, silent stdin would otherwise hang on it.
func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// newDaemonRepairFn builds the real repair; a seam so a test can prove a build
// that must never download does not get as far as building one.
var newDaemonRepairFn = func(exe string) daemonRepair {
	version, target := versionpkg.Current(), daemonSibling(exe, runtime.GOOS)
	return daemonRepair{
		Version:   version,
		Target:    target,
		UpdateDir: config.UpdateDir(),
		GOOS:      runtime.GOOS,
		Fetch:     fetchRunningDaemon(&update.Checker{}, version),
		Confirm: func() bool {
			return stdinIsTerminal() && promptDaemonRepair(version, target, os.Stdin, os.Stderr)
		},
		Settle: func() { time.Sleep(repairSettle) },
		Now:    time.Now,
	}
}

// offerDaemonRepair offers to put quild back when a start would find none.
func offerDaemonRepair() { offerDaemonRepairFor(findDaemonBinaryFn()) }

// offerDaemonRepairFor offers to put a missing quild back. It does nothing when
// found, the daemon the caller is about to start, is present. What remains wrong afterwards is reported by the
// caller's own requireDaemonBinary check.
//
// INTERACTIVE CALLERS ONLY: it prompts on stdin. `quil mcp` and `quil --stdio`
// carry a protocol there, and `quil web` may run with nobody watching.
func offerDaemonRepairFor(found string) {
	if remoteMode() || !daemonBinaryMissing(found) {
		return
	}
	// Dev and debug builds carry ldflags a release binary does not.
	if !versionpkg.IsRelease() || !versionpkg.UpdatesEnabled() {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		log.Printf("repair: locate own executable: %v", err)
		return
	}
	err = newDaemonRepairFn(exe).Run()
	switch {
	case err == nil:
		fmt.Fprintln(os.Stderr, "quild is back.")
	case errors.Is(err, errRepairDeclined):
	default:
		log.Printf("repair: %v", err)
		fmt.Fprintf(os.Stderr, "%v\n", err)
		if runtime.GOOS == "windows" &&
			(errors.Is(err, errRepairRemovedAgain) || errors.Is(err, errRepairRecentlyTried)) {
			fmt.Fprintf(os.Stderr, "Report the false alarm: %s\n", falseAlarmURL)
		}
	}
}
