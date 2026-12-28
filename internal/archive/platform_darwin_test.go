package archive

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// lsof does not show another account's open files, so a file it may write to
// is never "free".
func TestOpenElsewhere_RefusesWhatOthersCanWrite(t *testing.T) {
	p := filepath.Join(t.TempDir(), "TEST-session.jsonl")
	write(t, p, "TEST\n")
	check := func(what string, want bool) {
		t.Helper()
		held, err := openElsewhere(context.Background(), []string{p})
		if held || (err != nil) != want {
			t.Errorf("%s: held %v, err %v", what, held, err)
		}
	}
	check("a private file", false)
	if err := os.Chmod(p, 0o620); err != nil {
		t.Fatal(err)
	}
	check("a group that may write", true)
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/chmod", "+a", "everyone allow write", p).CombinedOutput(); err != nil {
		t.Fatalf("chmod: %v %s", err, out)
	}
	check("an access list", true)
}

func TestForeignAgent(t *testing.T) {
	ps := "  501 /TEST/bin/claude --resume TEST\n    0 /usr/sbin/TESTd\n"
	if got := foreignAgent([]byte(ps), 501); got != "" {
		t.Errorf("our own agent: %q", got)
	}
	if got := foreignAgent([]byte(ps+"    0 node /TEST/bin/codex\n"), 501); got != "0" {
		t.Errorf("an agent of root: %q", got)
	}
}
