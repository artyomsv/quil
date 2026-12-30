package binswap

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func plantNumber(t *testing.T, path string, n uint64, text string) {
	t.Helper()
	if err := os.WriteFile(numbered(path, n), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func thisHost(t *testing.T) string {
	t.Helper()
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	return host
}

func TestLockByName_Excludes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "TEST.lock")
	for range 3 {
		release, err := LockByName(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := LockByName(path); !errors.Is(err, ErrLockHeld) {
			t.Fatalf("second holder: %v, want ErrLockHeld", err)
		}
		release()
	}
}

// Of many that find a dead owner at once, one takes over.
func TestLockByName_OneTakesOverADeadOwner(t *testing.T) {
	const deadPID = 0x7fffffff
	if processAlive(deadPID) {
		t.Skipf("pid %d is alive", deadPID)
	}
	for range 20 {
		path := filepath.Join(t.TempDir(), "TEST.lock")
		plantNumber(t, path, 4, fmt.Sprintf("held %d %s\n", deadPID, thisHost(t)))
		var wg sync.WaitGroup
		var mu sync.Mutex
		won := 0
		var held func()
		start := make(chan struct{})
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				release, err := LockByName(path)
				if err != nil && !errors.Is(err, ErrLockHeld) {
					t.Error(err)
				}
				if err == nil {
					mu.Lock()
					won++
					held = release // kept until all have tried
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()
		if held != nil {
			held()
		}
		if won != 1 {
			t.Fatalf("%d took over, want 1", won)
		}
	}
}

// It found number 2 free, and others came and went as 3 to 5 since then.
func TestLockByName_ASlowTakerLoses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "TEST.lock")
	plantNumber(t, path, 5, fmt.Sprintf("held %d %s\n", os.Getpid(), thisHost(t)))
	if _, err := takeNumber(path, 3); !errors.Is(err, ErrLockHeld) {
		t.Fatalf("got %v, want ErrLockHeld", err)
	}
	if _, err := os.Stat(numbered(path, 3)); !os.IsNotExist(err) {
		t.Errorf("its file stayed: %v", err)
	}
}

// An owner that cannot be judged keeps the lock, and the error says what to do.
func TestLockByName_NeverGuesses(t *testing.T) {
	for name, text := range map[string]string{
		"another computer": "held 0x TEST-other-host\n",
		"other host's pid": "held 2147483647 TEST-other-host\n",
		"no owner yet":     "",
	} {
		path := filepath.Join(t.TempDir(), "TEST.lock")
		plantNumber(t, path, 1, text)
		if _, err := LockByName(path); !errors.Is(err, ErrLockHeld) || !strings.Contains(err.Error(), numbered(path, 1)) {
			t.Errorf("%s: %v, want ErrLockHeld with the file", name, err)
		}
	}
}

func TestLockByName_RemovesOnlyOldNumbers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "TEST.lock")
	for n := uint64(1); n <= 3; n++ {
		plantNumber(t, path, n, "free")
	}
	old := time.Now().Add(-2 * keepNumbers)
	if err := os.Chtimes(numbered(path, 1), old, old); err != nil {
		t.Fatal(err)
	}
	release, err := LockByName(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for n, want := range map[uint64]bool{1: false, 2: true, 3: true, 4: true} {
		if _, err := os.Stat(numbered(path, n)); (err == nil) != want {
			t.Errorf("number %d is there: %v, want %v", n, err == nil, want)
		}
	}
}
