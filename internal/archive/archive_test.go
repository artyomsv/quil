package archive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const testID = "pane-0000aaaa"

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// session writes a transcript with a sidecar directory and returns its path.
func session(t *testing.T) string {
	t.Helper()
	tr := filepath.Join(t.TempDir(), "proj", "TEST-session.jsonl")
	write(t, tr, "line one\nline two\n")
	write(t, filepath.Join(filepath.Dir(tr), "TEST-session", "subagents", "a.jsonl"), "sub\n")
	return tr
}

// at is the place of path, with its grandparent as the agent's own directory.
func at(path string) Place {
	root := filepath.Dir(filepath.Dir(path))
	rel, _ := filepath.Rel(root, path)
	return Place{Root: root, Rel: rel}
}

func put(t *testing.T, s *Store, tr string) (Entry, []Source) {
	t.Helper()
	srcs, err := Sources(at(tr))
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.Put(context.Background(), Entry{ID: testID, Transcript: tr, Archived: time.Now(), Pane: json.RawMessage(`{}`)}, srcs)
	if err != nil {
		t.Fatal(err)
	}
	return e, srcs
}

// canCheck lets a test about something else delete originals on a system that
// cannot tell who has a file open.
func canCheck(t *testing.T) {
	t.Helper()
	if _, err := openElsewhere(context.Background(), nil); errors.Is(err, errors.ErrUnsupported) {
		prev := openElsewhereFn
		t.Cleanup(func() { openElsewhereFn = prev })
		openElsewhereFn = func(context.Context, []string) (bool, error) { return false, nil }
	}
}

func TestPutRemoveExtract_RoundTrip(t *testing.T) {
	canCheck(t)
	tr := session(t)
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	e, srcs := put(t, s, tr)
	if len(e.Files) != 2 {
		t.Fatalf("files = %+v, want the transcript and one sidecar file", e.Files)
	}
	if err := RemoveOriginals(context.Background(), e, srcs); err != nil {
		t.Fatal(err)
	}
	sidecar := filepath.Join(filepath.Dir(tr), "TEST-session")
	if exists(tr) || exists(sidecar) {
		t.Fatal("the originals are still there")
	}
	if !exists(filepath.Dir(tr)) {
		t.Fatal("the agent's own project directory was removed")
	}
	got, err := s.Get(testID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Extract(context.Background(), got, at(tr), Place{}); err != nil {
		t.Fatal(err)
	}
	if read(t, tr) != "line one\nline two\n" || read(t, filepath.Join(sidecar, "subagents", "a.jsonl")) != "sub\n" {
		t.Error("the restored files differ")
	}
	if err := s.Extract(context.Background(), got, at(tr), Place{}); err != nil {
		t.Errorf("a second restore over the same content: %v", err)
	}
	if err := s.Remove(context.Background(), testID, got.Revision()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(testID); !errors.Is(err, ErrNotFound) {
		t.Errorf("after Remove: %v, want ErrNotFound", err)
	}
}

func TestExtract_ToAnotherName(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	e, _ := put(t, s, session(t))
	dst := filepath.Join(t.TempDir(), "other", "TEST-session.jsonl")
	if err := s.Extract(context.Background(), e, at(dst), Place{}); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(filepath.Dir(dst), "TEST-session", "subagents", "a.jsonl")) {
		t.Error("the sidecar did not follow the session file")
	}
}

func TestExtract_RefusesADifferentFileAndWritesNothing(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	e, _ := put(t, s, session(t))
	dst := filepath.Join(t.TempDir(), "TEST-session.jsonl")
	side := filepath.Join(filepath.Dir(dst), "TEST-session", "subagents", "a.jsonl")
	write(t, side, "someone else's\n")
	if err := s.Extract(context.Background(), e, at(dst), Place{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if exists(dst) || read(t, side) != "someone else's\n" {
		t.Error("a refused restore still wrote")
	}
}

func TestExtract_DamagedCopyIsRefused(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	e, _ := put(t, s, session(t))
	write(t, filepath.Join(s.root, testID, filesDir, TranscriptName), "line one\nline 2!!\n")
	dst := filepath.Join(t.TempDir(), "TEST-session.jsonl")
	if err := s.Extract(context.Background(), e, at(dst), Place{}); err == nil {
		t.Fatal("a damaged copy was restored")
	}
	if exists(dst) {
		t.Error("the damaged file was left in place")
	}
}

func TestRemoveOriginals_KeepsAFileThatGrew(t *testing.T) {
	canCheck(t)
	tr := session(t)
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	e, srcs := put(t, s, tr)
	write(t, tr, "line one\nline two\nline three\n")
	if err := Unchanged(e, srcs); !errors.Is(err, ErrChanged) {
		t.Errorf("Unchanged = %v, want ErrChanged", err)
	}
	if err := RemoveOriginals(context.Background(), e, srcs); !errors.Is(err, ErrChanged) {
		t.Errorf("RemoveOriginals = %v, want ErrChanged", err)
	}
	if !exists(tr) {
		t.Error("a file with unarchived lines was deleted")
	}
}

func TestPut_ReplacesAnEntryWithTheSameID(t *testing.T) {
	tr := session(t)
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	put(t, s, tr)
	write(t, tr, "newer\n")
	put(t, s, tr)
	list, _, bad, err := s.List(context.Background(), 0, 10)
	if err != nil || bad != 0 || len(list) != 1 {
		t.Fatalf("list = %d entries, %d unreadable, %v", len(list), bad, err)
	}
	if read(t, filepath.Join(s.root, testID, filesDir, TranscriptName)) != "newer\n" {
		t.Error("the old copy is still stored")
	}
}

func TestRecover_PutsBackAnEntryWhoseReplacementNeverLanded(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	put(t, s, session(t))
	final := filepath.Join(s.root, testID)
	if err := os.Rename(final, filepath.Join(s.root, tempPrefix+testID+"-123-old")); err != nil {
		t.Fatal(err)
	}
	s.Recover(context.Background())
	if _, err := s.Get(testID); err != nil {
		t.Errorf("the entry was lost: %v", err)
	}
}

func TestList_MissingRootIsEmptyAndNewerFormatIsCounted(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	if list, _, bad, err := s.List(context.Background(), 0, 10); err != nil || bad != 0 || len(list) != 0 {
		t.Fatalf("missing root: %v %d %v", list, bad, err)
	}
	write(t, filepath.Join(s.root, testID, manifestName), `{"version":99,"id":"`+testID+`"}`)
	if list, _, bad, err := s.List(context.Background(), 0, 10); err != nil || bad != 1 || len(list) != 0 {
		t.Errorf("newer format: %v %d %v, want one unreadable", list, bad, err)
	}
}

func TestReadManifest_RefusesNamesThatLeaveTheEntry(t *testing.T) {
	for _, name := range []string{"../x", "/etc/x", `..\\x`, "C:x", "session/../../x", "session/../x", "session/", "session//x", "other", "session.jsonl"} {
		s := NewStore(t.TempDir())
		write(t, filepath.Join(s.root, testID, manifestName),
			`{"version":1,"id":"`+testID+`","pane":{},"files":[{"name":"session.jsonl"},{"name":"`+name+`"}]}`)
		if _, err := s.Get(testID); err == nil {
			t.Errorf("name %q was accepted", name)
		}
	}
}

func TestIDsAreChecked(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.Put(context.Background(), Entry{ID: "../x"}, nil); err == nil {
		t.Error("Put accepted a traversal id")
	}
	if err := s.Remove(context.Background(), "..", ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("Remove(..) = %v", err)
	}
}

// Each of these would lose data later: a restore reads the manifest, and the
// entry is deleted after it.
func TestReadManifest_RefusesAnIncompleteEntry(t *testing.T) {
	for name, body := range map[string]string{
		"null pane":     `"pane":null,"files":[{"name":"session.jsonl"}]`,
		"no pane":       `"files":[{"name":"session.jsonl"}]`,
		"no files":      `"pane":{}`,
		"no transcript": `"pane":{},"files":[{"name":"history.jsonl"}]`,
	} {
		s := NewStore(t.TempDir())
		write(t, filepath.Join(s.root, testID, manifestName), `{"version":1,"id":"`+testID+`",`+body+`}`)
		if _, err := s.Get(testID); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A session that went on after an interrupted restore is still that session.
func TestExtract_KeepsAContinuedFile(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	tr := session(t)
	e, _ := put(t, s, tr)
	write(t, tr, "line one\nline two\nline three\n")
	if err := s.Extract(context.Background(), e, at(tr), Place{}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(read(t, tr), "line three\n") {
		t.Error("the newer lines are gone")
	}
}

// The preflight cannot see a file that appears during the copy, so the publish
// itself must refuse to replace one.
func TestPublish_NeverReplacesAFile(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "from"), "archived\n")
	write(t, filepath.Join(dir, "to"), "newer\n")
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := publish(r, dir, "from", "to"); !errors.Is(err, ErrConflict) {
		t.Errorf("err = %v, want ErrConflict", err)
	}
	if read(t, filepath.Join(dir, "to")) != "newer\n" {
		t.Error("the newer file was replaced")
	}
}

// A link inside the agent's directory must not send a restore somewhere else,
// and somebody else's temporary file is not ours to delete.
func TestExtract_StaysInTheAgentsDirectory(t *testing.T) {
	canCheck(t)
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	tr := session(t)
	e, srcs := put(t, s, tr)
	if err := RemoveOriginals(context.Background(), e, srcs); err != nil {
		t.Fatal(err)
	}
	other := tr + ".quil-restore.tmp"
	write(t, other, "someone else's\n")
	outside := t.TempDir()
	side := filepath.Join(filepath.Dir(tr), "TEST-session")
	if err := os.MkdirAll(side, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(side, "subagents")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := s.Extract(context.Background(), e, at(tr), Place{}); err == nil {
		t.Error("the restore followed a link out of the directory")
	}
	if exists(filepath.Join(outside, "a.jsonl")) || exists(tr) {
		t.Error("a failed restore left files")
	}
	if !exists(other) {
		t.Error("another process's temporary file was deleted")
	}
}

func TestList_Pages(t *testing.T) {
	s := NewStore(t.TempDir())
	for _, id := range []string{"pane-00000001", "pane-00000002", "pane-00000003"} {
		write(t, filepath.Join(s.root, id, manifestName),
			`{"version":1,"id":"`+id+`","archived":"1970-01-01T00:00:00Z","pane":{},"files":[{"name":"session.jsonl","size":7}]}`)
	}
	var got []string
	for offset, more := 0, true; more; offset = len(got) {
		var page []Summary
		var err error
		if page, more, _, err = s.List(context.Background(), offset, 2); err != nil {
			t.Fatal(err)
		}
		for _, e := range page {
			got = append(got, e.ID)
			if e.Bytes != 7 || e.Files != nil {
				t.Errorf("summary = %d bytes, files %v", e.Bytes, e.Files)
			}
		}
	}
	if strings.Join(got, " ") != "pane-00000001 pane-00000002 pane-00000003" {
		t.Errorf("pages = %v", got)
	}
}

func TestPut_StopsWhenTheContextEnds(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	srcs, err := Sources(at(session(t)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Put(ctx, Entry{ID: testID, Pane: json.RawMessage(`{}`)}, srcs); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if des, _ := os.ReadDir(s.root); len(des) != 0 {
		t.Errorf("left behind: %v", des)
	}
}

// The way to publish on a disk without hard links must not replace either.
func TestRenameNoReplace(t *testing.T) {
	dir := t.TempDir()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	from, to := filepath.Join(dir, "sub", "from"), filepath.Join(dir, "sub", "to")
	write(t, from, "archived\n")
	if err := renameNoReplace(r, dir, filepath.Join("sub", "from"), filepath.Join("sub", "to")); err != nil {
		t.Fatal(err)
	}
	if read(t, to) != "archived\n" || exists(from) {
		t.Fatal("the file did not move")
	}
	write(t, from, "second\n")
	if err := renameNoReplace(r, dir, filepath.Join("sub", "from"), filepath.Join("sub", "to")); !errors.Is(err, fs.ErrExist) {
		t.Errorf("err = %v, want ErrExist", err)
	}
	if read(t, to) != "archived\n" || read(t, from) != "second\n" {
		t.Error("a refused rename changed a file")
	}
}

// Another process that holds the file open can still write to it, so the
// session stays whole and at its name, as the same file.
func TestRemoveOriginals_KeepsASessionThatIsOpenElsewhere(t *testing.T) {
	if _, err := openElsewhere(context.Background(), nil); errors.Is(err, errors.ErrUnsupported) {
		t.Skip("this system cannot tell; TestRemoveOriginals_KeepsEverythingWhenItCannotCheck covers it")
	}
	tr := session(t)
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	e, srcs := put(t, s, tr)
	before, err := os.Stat(tr)
	if err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(tr)
	if err != nil {
		t.Fatal(err)
	}
	// This test binary again, with the file as its input.
	child := exec.Command(os.Args[0], "-test.run=^TestHelperHoldsItsInput$")
	child.Env = append(os.Environ(), "QUIL_TEST_HOLD=1")
	child.Stdin = held
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() { _ = child.Process.Kill(); _ = child.Wait() }
	defer stop()
	held.Close()
	if _, err := io.ReadFull(out, make([]byte, 2)); err != nil {
		t.Fatalf("the helper did not start: %v", err)
	}

	if err := RemoveOriginals(context.Background(), e, srcs); !errors.Is(err, ErrInUse) {
		t.Fatalf("err = %v, want ErrInUse", err)
	}
	after, err := os.Stat(tr)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("the open file is not back at its name: %v", err)
	}
	if !exists(filepath.Join(filepath.Dir(tr), "TEST-session", "subagents", "a.jsonl")) {
		t.Error("a part of the session was deleted")
	}
	stop()
	if err := RemoveOriginals(context.Background(), e, srcs); err != nil {
		t.Errorf("after the other process ended: %v", err)
	}
	if exists(tr) {
		t.Error("the original is still there")
	}
}

// Only Linux and Windows can say that nobody has a file open.
func TestOpenElsewhere_WhoCanAnswer(t *testing.T) {
	_, err := openElsewhere(context.Background(), nil)
	if got := errors.Is(err, errors.ErrUnsupported); got == (runtime.GOOS == "linux" || runtime.GOOS == "windows") {
		t.Errorf("err = %v on %s", err, runtime.GOOS)
	}
}

func TestHelperHoldsItsInput(t *testing.T) {
	if os.Getenv("QUIL_TEST_HOLD") == "" {
		t.Skip("only runs as a child process")
	}
	_, _ = os.Stdout.WriteString("ok")
	time.Sleep(time.Minute)
}

// "Cannot tell" must read as "in use", and an ended context as "stop".
func TestRemoveOriginals_KeepsEverythingWhenItCannotCheck(t *testing.T) {
	prev := openElsewhereFn
	t.Cleanup(func() { openElsewhereFn = prev })
	tr := session(t)
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	e, srcs := put(t, s, tr)
	kept := func(what string, err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Errorf("%s: err = %v, want %v", what, err, want)
		}
		if read(t, tr) != "line one\nline two\n" {
			t.Errorf("%s: the original changed", what)
		}
		des, _ := os.ReadDir(filepath.Dir(tr))
		if len(des) != 2 {
			t.Errorf("%s: left behind: %v", what, des)
		}
	}
	openElsewhereFn = func(_ context.Context, paths []string) (bool, error) {
		if len(paths) > 0 {
			t.Error("the originals were moved on a system that cannot check")
		}
		return false, errors.ErrUnsupported
	}
	kept("a system that cannot check", RemoveOriginals(context.Background(), e, srcs), ErrCannotCheck)
	openElsewhereFn = func(context.Context, []string) (bool, error) { return false, errors.New("TEST") }
	kept("no answer", RemoveOriginals(context.Background(), e, srcs), ErrInUse)
	ctx, cancel := context.WithCancel(context.Background())
	openElsewhereFn = func(_ context.Context, paths []string) (bool, error) {
		if len(paths) > 0 {
			cancel()
		}
		return false, nil
	}
	kept("ended during the check", RemoveOriginals(ctx, e, srcs), context.Canceled)
	kept("ended before", RemoveOriginals(ctx, e, srcs), context.Canceled)
}

// A link inside the agent's own tree is still a way into another session.
func TestExtract_LinkIntoAnotherSessionIsRefused(t *testing.T) {
	canCheck(t)
	for _, linked := range []string{"TEST-session", filepath.Join("TEST-session", "subagents")} {
		s := NewStore(filepath.Join(t.TempDir(), "archive"))
		tr := session(t)
		e, srcs := put(t, s, tr)
		if err := RemoveOriginals(context.Background(), e, srcs); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(filepath.Dir(filepath.Dir(tr)), "other")
		link := filepath.Join(filepath.Dir(tr), linked)
		if err := errors.Join(os.MkdirAll(other, 0o700), os.MkdirAll(filepath.Dir(link), 0o700)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, link); err != nil {
			t.Skipf("no symlinks here: %v", err)
		}
		if err := s.Extract(context.Background(), e, at(tr), Place{}); err == nil {
			t.Errorf("%s: the restore followed the link", linked)
		}
		if des, _ := os.ReadDir(other); len(des) != 0 || exists(tr) {
			t.Errorf("%s: a refused restore wrote", linked)
		}
	}
}

// Another agent can have opened a placed file, so a later failure leaves it for
// the next try. No temporary file stays.
func TestExtract_FailureKeepsWhatIsPlaced(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	e, _ := put(t, s, session(t))
	dst := filepath.Join(t.TempDir(), "p", "TEST-session.jsonl")
	side := filepath.Join(filepath.Dir(dst), "TEST-session", "subagents", "a.jsonl")
	s.Commit = func() error { write(t, side, "someone else's\n"); return nil }
	if err := s.Extract(context.Background(), e, at(dst), Place{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if des, _ := os.ReadDir(filepath.Dir(side)); len(des) != 1 {
		t.Errorf("left behind: %v", des)
	}
	write(t, dst, read(t, dst)+"continued\n")
	if err := os.Remove(side); err != nil {
		t.Fatal(err)
	}
	s.Commit = nil
	if err := s.Extract(context.Background(), e, at(dst), Place{}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(read(t, dst), "continued\n") || read(t, side) != "sub\n" {
		t.Error("the second try lost something")
	}
}

// Nothing is visible before the commit, and a refused commit changes nothing.
func TestStore_CommitComesBeforeEveryChange(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	tr := session(t)
	e, srcs := put(t, s, tr)
	no := errors.New("TEST")
	s.Commit = func() error { return no }
	if _, err := s.Put(context.Background(), Entry{ID: testID, Pane: json.RawMessage(`{}`)}, srcs); !errors.Is(err, no) {
		t.Errorf("Put = %v", err)
	}
	if err := s.Remove(context.Background(), testID, e.Revision()); !errors.Is(err, no) {
		t.Errorf("Remove = %v", err)
	}
	dst := filepath.Join(t.TempDir(), "p", "TEST-session.jsonl")
	if err := s.Extract(context.Background(), e, at(dst), Place{}); !errors.Is(err, no) {
		t.Errorf("Extract = %v", err)
	}
	if des, _ := os.ReadDir(filepath.Dir(dst)); exists(dst) || len(des) != 1 { // the empty sidecar directory
		t.Errorf("Extract left %v", des)
	}
	if got, err := s.Get(testID); err != nil || got.Revision() != e.Revision() {
		t.Errorf("the entry changed: %v", err)
	}
}

// The pane id comes back when the pane is archived again. A delete that was
// confirmed for the first entry must not take the second, the only copy.
func TestRemove_RefusesANewerEntry(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	tr := session(t)
	first, _ := put(t, s, tr)
	second, _ := put(t, s, tr)
	for _, rev := range []string{first.Revision(), ""} {
		if err := s.Remove(context.Background(), testID, rev); !errors.Is(err, ErrStale) {
			t.Errorf("Remove(%q) = %v, want ErrStale", rev, err)
		}
	}
	if got, err := s.Get(testID); err != nil || got.Revision() != second.Revision() {
		t.Errorf("the newer entry is gone: %v", err)
	}
	old := Entry{Archived: time.Unix(1, 0)}
	if old.Revision() == "" || old.Revision() == (Entry{Archived: time.Unix(2, 0)}).Revision() {
		t.Error("entries without a stored revision cannot be told apart")
	}
}

// A file that was there at the start and went away during the copy is not
// restored, so the archive must not be used up.
func TestExtract_FileRemovedMeanwhileIsAnError(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	tr := session(t)
	e, _ := put(t, s, tr)
	side := filepath.Join(filepath.Dir(tr), "TEST-session", "subagents", "a.jsonl")
	s.Commit = func() error { return os.Remove(side) }
	if err := s.Extract(context.Background(), e, at(tr), Place{}); !errors.Is(err, ErrMissing) {
		t.Fatalf("err = %v, want ErrMissing", err)
	}
	s.Commit = nil
	if err := s.Extract(context.Background(), e, at(tr), Place{}); err != nil || read(t, side) != "sub\n" {
		t.Errorf("the next try did not put it back: %v", err)
	}
}

func TestExtract_WritesTheHistory(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	tr := session(t)
	hist := filepath.Join(t.TempDir(), "history", "TEST.jsonl")
	write(t, hist, "TEST prompt\n")
	srcs, err := Sources(at(tr))
	if err != nil {
		t.Fatal(err)
	}
	srcs = append(srcs, Source{Place: at(hist), Name: HistoryName})
	e, err := s.Put(context.Background(), Entry{ID: testID, Pane: json.RawMessage(`{}`)}, srcs)
	if err != nil {
		t.Fatal(err)
	}
	back := filepath.Join(t.TempDir(), "new", "history", "TEST.jsonl")
	if err := s.Extract(context.Background(), e, at(tr), at(back)); err != nil {
		t.Fatal(err)
	}
	if read(t, back) != "TEST prompt\n" {
		t.Error("the history differs")
	}
}

func TestSources_RefusesWhatIsNotAFile(t *testing.T) {
	tr := session(t)
	if _, err := Sources(at(filepath.Dir(tr) + "/TEST-session")); err == nil {
		t.Error("a directory was accepted as a session file")
	}
	if _, err := Sources(at(tr + "x")); err == nil {
		t.Error("a missing file was accepted")
	}
}

func TestStore_UnknownEntry(t *testing.T) {
	s := NewStore(t.TempDir())
	for _, id := range []string{testID, "../x"} {
		if _, err := s.Get(id); err == nil {
			t.Errorf("Get(%q) succeeded", id)
		}
		if err := s.Remove(context.Background(), id, ""); !errors.Is(err, ErrNotFound) {
			t.Errorf("Remove(%q) = %v, want ErrNotFound", id, err)
		}
	}
}

func TestReadManifest_RefusesAnotherEntrysManifest(t *testing.T) {
	s := NewStore(t.TempDir())
	write(t, filepath.Join(s.root, testID, manifestName),
		`{"version":1,"id":"pane-0000bbbb","pane":{},"files":[{"name":"session.jsonl"}]}`)
	if _, err := s.Get(testID); err == nil {
		t.Error("accepted")
	}
	write(t, filepath.Join(s.root, testID, manifestName), "not json")
	if _, err := s.Get(testID); err == nil {
		t.Error("broken JSON accepted")
	}
}

// A disk without a flush for directories still archives and restores, but the
// caller must hear that it may not delete the other copy.
func TestStore_ADiskThatCannotFlushIsReported(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	tr := session(t)
	first, srcs := put(t, s, tr)
	s.Flush = func(...string) error { return errors.ErrUnsupported }
	// The entry from before could be lost with its replacement.
	if _, err := s.Put(context.Background(), Entry{ID: testID, Pane: json.RawMessage(`{}`)}, srcs); !errors.Is(err, ErrKeepsOld) {
		t.Errorf("Put over an entry = %v, want ErrKeepsOld", err)
	}
	if got, err := s.Get(testID); err != nil || got.Revision() != first.Revision() {
		t.Fatalf("the entry from before is gone: %v", err)
	}
	if err := s.Remove(context.Background(), testID, first.Revision()); err != nil {
		t.Fatal(err)
	}
	e, err := s.Put(context.Background(), Entry{ID: testID, Transcript: tr, Archived: time.Now(), Pane: json.RawMessage(`{}`)}, srcs)
	if !errors.Is(err, ErrNotDurable) {
		t.Fatalf("Put = %v, want ErrNotDurable", err)
	}
	if got, err := s.Get(testID); err != nil || got.Revision() != e.Revision() || e.Revision() == first.Revision() {
		t.Errorf("the entry was not stored: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "p", "TEST-session.jsonl")
	if err := s.Extract(context.Background(), e, at(dst), Place{}); !errors.Is(err, ErrNotDurable) {
		t.Errorf("Extract = %v, want ErrNotDurable", err)
	}
	if read(t, dst) != "line one\nline two\n" {
		t.Error("the session was not restored")
	}

	// A real failure is not a success, and the entry from before stays.
	s.Flush = func(dirs ...string) error {
		if dirs[0] == s.root {
			return errors.New("TEST")
		}
		return nil
	}
	if _, err := s.Put(context.Background(), Entry{ID: testID, Pane: json.RawMessage(`{}`)}, srcs); err == nil || errors.Is(err, ErrNotDurable) {
		t.Errorf("Put on a failing disk = %v", err)
	}
	if got, err := s.Get(testID); err != nil || got.Revision() != e.Revision() {
		t.Errorf("the entry from before is gone: %v", err)
	}
}

// The id is random, so a new pane can have the one of an archived pane. The
// entry can be the only copy of its conversation.
func TestPut_NeverReplacesAnotherSession(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	tr := session(t)
	srcs, err := Sources(at(tr))
	if err != nil {
		t.Fatal(err)
	}
	store := func(agent, id string) error {
		_, err := s.Put(context.Background(), Entry{ID: testID, Agent: agent, SessionID: id, Pane: json.RawMessage(`{}`)}, srcs)
		return err
	}
	if err := store("claude-code", "TEST-1"); err != nil {
		t.Fatal(err)
	}
	if err := store("claude-code", "TEST-1"); err != nil {
		t.Errorf("the same session again: %v", err)
	}
	for _, other := range [][2]string{{"claude-code", "TEST-2"}, {"codex", "TEST-1"}} {
		if err := store(other[0], other[1]); !errors.Is(err, ErrOtherSession) {
			t.Errorf("%v = %v, want ErrOtherSession", other, err)
		}
	}
	if e, err := s.Get(testID); err != nil || e.SessionID != "TEST-1" || e.Agent != "claude-code" {
		t.Errorf("the entry is now %+v, %v", e, err)
	}
	// An entry that cannot be read can hold anything.
	manifest := filepath.Join(s.root, testID, manifestName)
	write(t, manifest, "TEST damaged")
	if err := store("claude-code", "TEST-1"); !errors.Is(err, ErrOtherSession) {
		t.Errorf("over an unreadable entry = %v, want ErrOtherSession", err)
	}
	if read(t, manifest) != "TEST damaged" {
		t.Error("the unreadable entry was replaced")
	}
	if des, _ := os.ReadDir(s.root); len(des) != 1 {
		t.Errorf("left behind: %v", des)
	}
}
