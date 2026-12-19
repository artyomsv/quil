package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/artyomsv/quil/internal/update"
	versionpkg "github.com/artyomsv/quil/internal/version"
	"github.com/artyomsv/quil/internal/winjob"
)

// stubDaemonBinary puts an executable-looking daemon alone on PATH, so both
// finders resolve it. Its content is not a program: a test that really spawns
// it gets a start error.
func stubDaemonBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := daemonSibling(filepath.Join(dir, "quil"), runtime.GOOS)
	if err := os.WriteFile(path, []byte("not a program"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return path
}

func noDaemonBinary(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
}

func TestDaemonBinaryMissing(t *testing.T) {
	dir := t.TempDir()
	present := filepath.Join(dir, "quild")
	if err := os.WriteFile(present, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, path string
		want       bool
	}{
		{"bare fallback name", "quild", true},
		{"nothing at path", filepath.Join(dir, "gone"), true},
		{"present", present, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := daemonBinaryMissing(tt.path); got != tt.want {
				t.Errorf("daemonBinaryMissing(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

func TestMissingDaemonMessage_PerOS(t *testing.T) {
	win := missingDaemonMessage("/x/quild.exe", "windows")
	for _, want := range []string{"quild.exe is missing: /x/quild.exe", "Protection history", "antivirus", releasesURL} {
		if !strings.Contains(win, want) {
			t.Errorf("windows message lacks %q:\n%s", want, win)
		}
	}
	linux := missingDaemonMessage("/x/quild", "linux")
	if strings.Contains(linux, "antivirus") || !strings.Contains(linux, releasesURL) {
		t.Errorf("linux message = %q", linux)
	}
}

func TestDescribeSpawnError_VirusErrno(t *testing.T) {
	err := fmt.Errorf("start quild: %w", &os.PathError{Op: "fork/exec", Path: "quild", Err: syscall.Errno(225)})
	if got := describeSpawnError(err, "quild.exe", "windows"); !strings.Contains(got, "antivirus") {
		t.Errorf("windows = %q, want the antivirus named", got)
	}
	if got := describeSpawnError(err, "quild", "linux"); got != err.Error() {
		t.Errorf("linux = %q, want the plain error", got)
	}
	if got := describeSpawnError(errors.New("boom"), "quild.exe", "windows"); got != "boom" {
		t.Errorf("other error = %q, want boom", got)
	}
}

func TestStartDaemon_MissingBinary_ExitsBeforeSpawn(t *testing.T) {
	t.Setenv("QUIL_HOME", shortHome(t))
	noDaemonBinary(t)
	prev, prevExit := startDepsFn, exitFn
	t.Cleanup(func() { startDepsFn, exitFn = prev, prevExit })
	startDepsFn = func(string, string, string) winjob.StartDeps {
		t.Error("reached the spawn with no daemon binary")
		return winjob.StartDeps{
			InJob:       func() (winjob.JobInfo, error) { return winjob.JobInfo{}, nil },
			SpawnNormal: func() (int, error) { return 1, nil },
		}
	}
	var codes []int
	exitFn = func(c int) { codes = append(codes, c) }
	if pid := startDaemon(true); pid != -1 {
		t.Errorf("pid = %d, want -1", pid)
	}
	if len(codes) != 1 || codes[0] != 1 {
		t.Errorf("exit codes = %v, want [1]", codes)
	}
}

// The old daemon is healthy: stopping it when there is nothing to start in its
// place would cost the user every pane.
func TestRestartDaemonForUpgrade_MissingBinary_LeavesOldDaemonRunning(t *testing.T) {
	quilHome(t)
	stubStopSpawn(t,
		func(bool) (bool, error) { t.Error("stopped the running daemon"); return true, nil },
		func() (int, error) { t.Error("spawned"); return 0, errors.New("no") },
	)
	noDaemonBinary(t)
	_, err := restartDaemonForUpgrade()
	// The type is what keeps the version gate from advising "quil daemon stop".
	if missing := (missingDaemonError{}); !errors.As(err, &missing) {
		t.Fatalf("err = %v, want a missingDaemonError", err)
	}
}

// The listener stands in for the daemon that still runs: a stop would connect.
func TestRestartDaemonCmd_MissingBinary_LeavesOldDaemonRunning(t *testing.T) {
	ln, err := net.Listen("unix", quilHome(t))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	noDaemonBinary(t)
	prev := exitFn
	t.Cleanup(func() { exitFn = prev })
	var codes []int
	exitFn = func(c int) { codes = append(codes, c) }

	restartDaemonCmd()

	if len(codes) != 1 || codes[0] != 1 {
		t.Errorf("exit codes = %v, want [1]", codes)
	}
	if err := ln.(*net.UnixListener).SetDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if conn, err := ln.Accept(); err == nil {
		conn.Close()
		t.Error("the running daemon was contacted, want it left alone")
	}
}

type repairFixture struct {
	daemonRepair
	fetches, confirms int
}

func newRepairFixture(t *testing.T) *repairFixture {
	t.Helper()
	fx := &repairFixture{}
	now := time.UnixMilli(1_000_000_000_000)
	fx.daemonRepair = daemonRepair{
		Version:   "1.2.3",
		Target:    filepath.Join(t.TempDir(), "quild.exe"),
		UpdateDir: filepath.Join(t.TempDir(), "update"),
		GOOS:      "windows",
		Fetch: func(_ context.Context, dir string) (string, error) {
			fx.fetches++
			p := filepath.Join(dir, "quild.exe")
			return p, os.WriteFile(p, []byte("fresh-quild"), 0o755)
		},
		Confirm: func() bool { fx.confirms++; return true },
		Settle:  func() {},
		Now:     func() time.Time { return now },
	}
	return fx
}

func (fx *repairFixture) writeMarker(t *testing.T, version string, age time.Duration) {
	t.Helper()
	data, err := json.Marshal(repairMarker{Version: version, AttemptedAt: fx.Now().Add(-age).UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fx.UpdateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fx.markerPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("%s exists (stat err %v), want absent", path, err)
	}
}

func TestDaemonRepair_Accepted_InstallsAndMarks(t *testing.T) {
	fx := newRepairFixture(t)
	if err := fx.Run(); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got, err := os.ReadFile(fx.Target); err != nil || string(got) != "fresh-quild" {
		t.Errorf("target = %q (err %v), want fresh-quild", got, err)
	}
	if !fx.recentlyTried() {
		t.Error("no marker after an install: the next loss would start a loop")
	}
	entries, err := os.ReadDir(fx.UpdateDir)
	if err != nil || len(entries) != 1 {
		t.Errorf("update dir = %v (err %v), want only the marker", entries, err)
	}
}

func TestDaemonRepair_Declined_FetchesNothing(t *testing.T) {
	fx := newRepairFixture(t)
	fx.Confirm = func() bool { return false }
	if err := fx.Run(); !errors.Is(err, errRepairDeclined) {
		t.Fatalf("Run = %v, want errRepairDeclined", err)
	}
	if fx.fetches != 0 {
		t.Errorf("fetches = %d, want 0", fx.fetches)
	}
	assertAbsent(t, fx.markerPath())
}

func TestDaemonRepair_Marker(t *testing.T) {
	tests := []struct {
		name    string
		version string
		age     time.Duration
		refused bool
	}{
		{"one hour old", "1.2.3", time.Hour, true},
		{"in the future", "1.2.3", -time.Hour, true},
		{"25 hours old", "1.2.3", 25 * time.Hour, false},
		{"other version", "1.2.2", time.Hour, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fx := newRepairFixture(t)
			fx.writeMarker(t, tt.version, tt.age)
			err := fx.Run()
			if got := errors.Is(err, errRepairRecentlyTried); got != tt.refused {
				t.Errorf("Run = %v, refused want %v", err, tt.refused)
			}
			if asked := fx.confirms > 0; asked == tt.refused {
				t.Errorf("asked = %v, want %v", asked, !tt.refused)
			}
		})
	}
}

func TestDaemonRepair_FetchFails_LeavesNoFileNoMarker(t *testing.T) {
	fx := newRepairFixture(t)
	offline := errors.New("offline")
	fx.Fetch = func(context.Context, string) (string, error) { return "", offline }
	if err := fx.Run(); !errors.Is(err, offline) {
		t.Fatalf("Run = %v, want the fetch error", err)
	}
	assertAbsent(t, fx.Target)
	assertAbsent(t, fx.markerPath())
}

// An antivirus can act at every step, and each one must stop the offers.
func TestDaemonRepair_AntivirusDuringInstall_StopsOffering(t *testing.T) {
	tests := []struct {
		name  string
		fetch func(context.Context, string) (string, error)
	}{
		{"download blocked", func(context.Context, string) (string, error) {
			return "", fmt.Errorf("extract: %w", syscall.Errno(225))
		}},
		{"download quarantined before the copy", func(_ context.Context, dir string) (string, error) {
			return filepath.Join(dir, "gone.exe"), nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fx := newRepairFixture(t)
			fx.Fetch = tt.fetch
			if err := fx.Run(); !errors.Is(err, errRepairRemovedAgain) {
				t.Fatalf("Run = %v, want errRepairRemovedAgain", err)
			}
			assertAbsent(t, fx.Target)
			if err := fx.Run(); !errors.Is(err, errRepairRecentlyTried) {
				t.Errorf("second Run = %v, want errRepairRecentlyTried", err)
			}
		})
	}
}

// An ordinary fault must not cost the 24 hours. A directory as the source
// opens and then fails to read.
func TestDaemonRepair_CopyFaults_LeavesNoMarker(t *testing.T) {
	fx := newRepairFixture(t)
	fx.Fetch = func(_ context.Context, dir string) (string, error) { return dir, nil }
	if err := fx.Run(); err == nil || errors.Is(err, errRepairRemovedAgain) {
		t.Fatalf("Run = %v, want a plain install error", err)
	}
	assertAbsent(t, fx.Target)
	assertAbsent(t, fx.markerPath())
}

func TestTakenByAntivirus(t *testing.T) {
	tests := []struct {
		name, goos string
		err        error
		want       bool
	}{
		{"virus errno", "windows", syscall.Errno(225), true},
		{"file vanished", "windows", fs.ErrNotExist, true},
		{"access denied on windows", "windows", fs.ErrPermission, true},
		{"access denied elsewhere", "linux", fs.ErrPermission, false},
		{"disk fault", "windows", errors.New("no space left"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := takenByAntivirus(fmt.Errorf("copy: %w", tt.err), tt.goos); got != tt.want {
				t.Errorf("takenByAntivirus = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDaemonRepair_RemovedAfterInstall_ReportsAndStops(t *testing.T) {
	fx := newRepairFixture(t)
	fx.Settle = func() { os.Remove(fx.Target) }
	if err := fx.Run(); !errors.Is(err, errRepairRemovedAgain) {
		t.Fatalf("Run = %v, want errRepairRemovedAgain", err)
	}
	if err := fx.Run(); !errors.Is(err, errRepairRecentlyTried) {
		t.Fatalf("second Run = %v, want errRepairRecentlyTried", err)
	}
	if fx.fetches != 1 {
		t.Errorf("fetches = %d, want 1", fx.fetches)
	}
}

func TestDaemonRepair_FolderNotWritable_DoesNotAsk(t *testing.T) {
	fx := newRepairFixture(t)
	fx.Target = filepath.Join(t.TempDir(), "no-such-folder", "quild.exe")
	if err := fx.Run(); err == nil {
		t.Fatal("Run = nil, want an error")
	}
	if fx.confirms != 0 {
		t.Error("asked although the folder cannot be written")
	}
}

func TestDaemonRepair_RestoredMeanwhile_KeepsThatFile(t *testing.T) {
	fx := newRepairFixture(t)
	fetch := fx.Fetch
	fx.Fetch = func(ctx context.Context, dir string) (string, error) {
		if err := os.WriteFile(fx.Target, []byte("other-quil"), 0o755); err != nil {
			t.Fatal(err)
		}
		return fetch(ctx, dir)
	}
	if err := fx.Run(); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got, _ := os.ReadFile(fx.Target); string(got) != "other-quil" {
		t.Errorf("target = %q, want the file another quil installed", got)
	}
}

func TestPromptDaemonRepair_OnlyYesAccepts(t *testing.T) {
	for in, want := range map[string]bool{"y\n": true, "YES\r\n": true, "\n": false, "n\n": false, "": false} {
		if got := promptDaemonRepair("1.2.3", "quild", strings.NewReader(in), io.Discard); got != want {
			t.Errorf("answer %q = %v, want %v", in, got, want)
		}
	}
}

func TestOfferDaemonRepair_Gates(t *testing.T) {
	tests := []struct {
		name    string
		release string
		updates bool
		present bool
		want    bool
	}{
		{"release build, missing", "1.2.3", true, false, true},
		{"release build, present", "1.2.3", true, true, false},
		{"updates off (dev or debug build)", "1.2.3", false, false, false},
		{"not a release", "dev", true, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prevVersion, prevUpdates, prevFn := versionpkg.Current(), versionpkg.UpdatesEnabled(), newDaemonRepairFn
			t.Cleanup(func() {
				versionpkg.SetCurrent(prevVersion)
				versionpkg.SetUpdatesEnabled(prevUpdates)
				newDaemonRepairFn = prevFn
			})
			versionpkg.SetCurrent(tt.release)
			versionpkg.SetUpdatesEnabled(tt.updates)
			if tt.present {
				stubDaemonBinary(t)
			} else {
				noDaemonBinary(t)
			}
			fx := newRepairFixture(t)
			newDaemonRepairFn = func(string) daemonRepair { return fx.daemonRepair }
			offerDaemonRepair()
			if got := fx.confirms > 0; got != tt.want {
				t.Errorf("offered = %v, want %v", got, tt.want)
			}
		})
	}
}

// The offer prompts on stdin, which is a protocol stream in `quil mcp` and
// `quil --stdio` and may have nobody behind it in `quil web`.
func TestRepairOffer_OnlyInteractiveCallers(t *testing.T) {
	for file, want := range map[string]int{
		"main.go": 2, "daemonctl.go": 1, "version_gate.go": 1, "mcp.go": 0, "stdio.go": 0, "web.go": 0,
	} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(string(src), "offerDaemonRepair"); got != want {
			t.Errorf("%s calls offerDaemonRepair %d times, want %d", file, got, want)
		}
	}
}

// Two launches can both be downloading when the antivirus takes the first
// one's file: the second must see that attempt and not repeat it.
func TestDaemonRepair_OtherQuilTriedMeanwhile_DoesNotInstall(t *testing.T) {
	fx := newRepairFixture(t)
	fetch := fx.Fetch
	fx.Fetch = func(ctx context.Context, dir string) (string, error) {
		fx.writeMarker(t, fx.Version, time.Second)
		return fetch(ctx, dir)
	}
	if err := fx.Run(); !errors.Is(err, errRepairRecentlyTried) {
		t.Fatalf("Run = %v, want errRepairRecentlyTried", err)
	}
	assertAbsent(t, fx.Target)
}

// releaseArchive packs one quild the way this platform's release does.
func releaseArchive(t *testing.T, content string) []byte {
	t.Helper()
	name := update.BinaryNames(runtime.GOOS)[1]
	var buf bytes.Buffer
	var w io.Writer
	var closers []io.Closer
	if runtime.GOOS == "windows" {
		zw := zip.NewWriter(&buf)
		entry, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w, closers = entry, []io.Closer{zw}
	} else {
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		w, closers = tw, []io.Closer{tw, gz}
	}
	if _, err := io.WriteString(w, content); err != nil {
		t.Fatal(err)
	}
	for _, c := range closers {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func TestFetchRunningDaemon(t *testing.T) {
	archive := releaseArchive(t, "released-quild")
	name := update.AssetName("1.2.3", runtime.GOOS, runtime.GOARCH)
	good := fmt.Sprintf("%x", sha256.Sum256(archive))
	tests := []struct {
		name, sum string
		wantErr   error
	}{
		{"checksum matches", good, nil},
		{"checksum differs", strings.Repeat("0", 64), update.ErrChecksumMismatch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mux := http.NewServeMux()
			srv := httptest.NewServer(mux)
			defer srv.Close()
			// Only the running version's tag is served: asking for latest is a 404.
			mux.HandleFunc("/repos/artyomsv/quil/releases/tags/v1.2.3", func(w http.ResponseWriter, _ *http.Request) {
				json.NewEncoder(w).Encode(update.Release{TagName: "v1.2.3", Assets: []update.Asset{
					{Name: name, DownloadURL: srv.URL + "/archive"},
					{Name: update.ChecksumsName, DownloadURL: srv.URL + "/sums"},
				}})
			})
			mux.HandleFunc("/archive", func(w http.ResponseWriter, _ *http.Request) { w.Write(archive) })
			mux.HandleFunc("/sums", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, "%s  %s\n", tt.sum, name) })

			path, err := fetchRunningDaemon(&update.Checker{BaseURL: srv.URL}, "1.2.3")(context.Background(), t.TempDir())
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil {
				assertContent(t, path, "released-quild")
			}
		})
	}
}

// The generic restart advice is "quil daemon stop", which here would end every
// pane and still leave nothing to start. An older quild elsewhere on PATH is no
// better: the gate would stop the daemon, start that one, and refuse it.
func TestGateVersionCheck_MissingBinary_SaysKeepTheOldDaemon(t *testing.T) {
	for _, olderOnPath := range []bool{false, true} {
		t.Run(fmt.Sprintf("older quild on PATH %v", olderOnPath), func(t *testing.T) {
			quilHome(t)
			asReleaseBuild(t, "2.0.0")
			t.Setenv("QUIL_UPDATE_RESTART", "1") // consent already given: no prompt
			stubStopSpawn(t,
				func(bool) (bool, error) { t.Error("stopped the old daemon"); return true, nil },
				func() (int, error) { t.Error("spawned"); return 0, errors.New("no") },
			)
			if !olderOnPath {
				noDaemonBinary(t) // stubStopSpawn put one on PATH
			}
			prevExit, prevFn, prevVersion, prevUpdates := exitFn, newDaemonRepairFn, daemonVersionFn, versionpkg.UpdatesEnabled()
			t.Cleanup(func() {
				exitFn, newDaemonRepairFn, daemonVersionFn = prevExit, prevFn, prevVersion
				versionpkg.SetUpdatesEnabled(prevUpdates)
			})
			versionpkg.SetUpdatesEnabled(true)
			daemonVersionFn = func(string) (string, bool) { return "1.0.0", true }
			var codes []int
			exitFn = func(c int) { codes = append(codes, c) }
			fx := newRepairFixture(t)
			offers := 0
			fx.Confirm = func() bool { offers++; return false }
			newDaemonRepairFn = func(string) daemonRepair { return fx.daemonRepair }

			out := captureStderr(t, func() { gateVersionCheck(fakeDaemonAnswering(t, "1.0.0")) })

			if offers != 1 {
				t.Errorf("reinstall offered %d times, want 1", offers)
			}
			if len(codes) != 1 || codes[0] != 1 {
				t.Errorf("exit codes = %v, want [1]", codes)
			}
			if !strings.Contains(out, "Do not stop it") || strings.Contains(out, "quil daemon stop") {
				t.Errorf("stderr gives the wrong advice:\n%s", out)
			}
		})
	}
}

func TestDaemonForRestart_OnlyOnPath(t *testing.T) {
	tests := []struct {
		name, release, version string
		known, usePath         bool
	}{
		{"same version: a split install", "2.0.0", "2.0.0", true, true},
		{"other version", "2.0.0", "1.0.0", true, false},
		{"version unknown", "2.0.0", "", false, true},
		{"not a release build", "dev", "1.0.0", true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			asReleaseBuild(t, tt.release)
			onPath := stubDaemonBinary(t)
			prev := daemonVersionFn
			t.Cleanup(func() { daemonVersionFn = prev })
			daemonVersionFn = func(string) (string, bool) { return tt.version, tt.known }
			got := daemonForRestart()
			if (got == onPath) != tt.usePath {
				t.Errorf("daemonForRestart = %q, use PATH's %q: want %v", got, onPath, tt.usePath)
			}
			if !tt.usePath && !daemonBinaryMissing(got) {
				t.Errorf("%q must read as missing", got)
			}
		})
	}
}

func TestParseDaemonVersion(t *testing.T) {
	tests := []struct {
		out, want string
		ok        bool
	}{
		{"quild v1.2.3\r\n", "1.2.3", true},
		{"quild v", "", false},
		{"something else", "", false},
	}
	for _, tt := range tests {
		if got, ok := parseDaemonVersion(tt.out); ok != tt.ok || (ok && got != tt.want) {
			t.Errorf("parseDaemonVersion(%q) = %q, %v; want %q, %v", tt.out, got, ok, tt.want, tt.ok)
		}
	}
}
