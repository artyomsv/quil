//go:build linux || darwin

package codexhook

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// The daemon reads records while it shuts down, so a pipe with no writer in
// the place of a file must not hold it.
func TestReadPersistedSession_DoesNotWaitForAPipe(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessionIDFile(dir, "pane-abc"), []byte(sid+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{transcriptFile(dir, "pane-abc", sid), sessionIDFile(dir, "pane-pipe")} {
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if rec, err := ReadPersistedSession(dir, "pane-abc"); err != nil || rec.ID != sid || rec.TranscriptPath != "" {
			t.Errorf("record = %+v, %v", rec, err)
		}
		if _, err := ReadPersistedSession(dir, "pane-pipe"); err == nil {
			t.Error("a pipe was read as a record")
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the read waits for a writer")
	}
}
