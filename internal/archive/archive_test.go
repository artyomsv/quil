package archive

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

func put(t *testing.T, s *Store, tr string) (Entry, []Source) {
	t.Helper()
	srcs, err := Sources(tr)
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.Put(Entry{ID: testID, Transcript: tr, Archived: time.Now(), Pane: json.RawMessage(`{}`)}, srcs)
	if err != nil {
		t.Fatal(err)
	}
	return e, srcs
}

func TestPutRemoveExtract_RoundTrip(t *testing.T) {
	tr := session(t)
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	e, srcs := put(t, s, tr)
	if len(e.Files) != 2 {
		t.Fatalf("files = %+v, want the transcript and one sidecar file", e.Files)
	}
	if err := RemoveOriginals(e, srcs); err != nil {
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
	if err := s.Extract(got, tr, ""); err != nil {
		t.Fatal(err)
	}
	if read(t, tr) != "line one\nline two\n" || read(t, filepath.Join(sidecar, "subagents", "a.jsonl")) != "sub\n" {
		t.Error("the restored files differ")
	}
	if err := s.Extract(got, tr, ""); err != nil {
		t.Errorf("a second restore over the same content: %v", err)
	}
	if err := s.Remove(testID); err != nil {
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
	if err := s.Extract(e, dst, ""); err != nil {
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
	if err := s.Extract(e, dst, ""); !errors.Is(err, ErrConflict) {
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
	if err := s.Extract(e, dst, ""); err == nil {
		t.Fatal("a damaged copy was restored")
	}
	if exists(dst) {
		t.Error("the damaged file was left in place")
	}
}

func TestRemoveOriginals_KeepsAFileThatGrew(t *testing.T) {
	tr := session(t)
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	e, srcs := put(t, s, tr)
	write(t, tr, "line one\nline two\nline three\n")
	if err := Unchanged(e, srcs); !errors.Is(err, ErrChanged) {
		t.Errorf("Unchanged = %v, want ErrChanged", err)
	}
	if err := RemoveOriginals(e, srcs); !errors.Is(err, ErrChanged) {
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
	list, bad, err := s.List()
	if err != nil || bad != 0 || len(list) != 1 {
		t.Fatalf("list = %d entries, %d unreadable, %v", len(list), bad, err)
	}
	if read(t, filepath.Join(s.root, testID, filesDir, TranscriptName)) != "newer\n" {
		t.Error("the old copy is still stored")
	}
}

func TestSweepTemp_PutsBackAnEntryWhoseReplacementNeverLanded(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	put(t, s, session(t))
	final := filepath.Join(s.root, testID)
	if err := os.Rename(final, filepath.Join(s.root, tempPrefix+testID+"-123-old")); err != nil {
		t.Fatal(err)
	}
	s.sweepTemp()
	if _, err := s.Get(testID); err != nil {
		t.Errorf("the entry was lost: %v", err)
	}
}

func TestList_MissingRootIsEmptyAndNewerFormatIsCounted(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "archive"))
	if list, bad, err := s.List(); err != nil || bad != 0 || len(list) != 0 {
		t.Fatalf("missing root: %v %d %v", list, bad, err)
	}
	write(t, filepath.Join(s.root, testID, manifestName), `{"version":99,"id":"`+testID+`"}`)
	if list, bad, err := s.List(); err != nil || bad != 1 || len(list) != 0 {
		t.Errorf("newer format: %v %d %v, want one unreadable", list, bad, err)
	}
}

func TestReadManifest_RefusesNamesThatLeaveTheEntry(t *testing.T) {
	for _, name := range []string{"../x", "/etc/x", `..\\x`, "C:x", "session/../../x"} {
		s := NewStore(t.TempDir())
		write(t, filepath.Join(s.root, testID, manifestName),
			`{"version":1,"id":"`+testID+`","files":[{"name":"`+name+`"}]}`)
		if _, err := s.Get(testID); err == nil {
			t.Errorf("name %q was accepted", name)
		}
	}
}

func TestIDsAreChecked(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.Put(Entry{ID: "../x"}, nil); err == nil {
		t.Error("Put accepted a traversal id")
	}
	if err := s.Remove(".."); !errors.Is(err, ErrNotFound) {
		t.Errorf("Remove(..) = %v", err)
	}
}
