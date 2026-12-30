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

// plantNumber makes number n with this owner, or a free one for "free".
func plantNumber(t *testing.T, path string, n uint64, owner string) {
	t.Helper()
	dir := numbered(path, n)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := numberOwner
	if owner == numberFree {
		file, owner = numberFree, ""
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(owner), 0o600); err != nil {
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
		plantNumber(t, path, 4, fmt.Sprintf("%d %s\n", deadPID, thisHost(t)))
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
	plantNumber(t, path, 5, fmt.Sprintf("%d %s\n", os.Getpid(), thisHost(t)))
	if _, err := takeNumber(path, 3); !errors.Is(err, ErrLockHeld) {
		t.Fatalf("got %v, want ErrLockHeld", err)
	}
	if err := numberTaken(numbered(path, 3)); err != nil {
		t.Errorf("its own number stays held: %v", err)
	}
}

// An owner that cannot be judged keeps the lock, and the error says what to do.
func TestLockByName_NeverGuesses(t *testing.T) {
	for name, text := range map[string]string{
		"another computer": "0x TEST-other-host\n",
		"other host's pid": "2147483647 TEST-other-host\n",
		"no owner":         "",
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

// A process that is killed before it publishes a number blocks nobody, and what
// it left is removed later.
func TestLockByName_AKillBeforeThePublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "TEST.lock")
	left, err := prepareNumber(path)
	if err != nil {
		t.Fatal(err)
	}
	release, err := LockByName(path)
	if err != nil {
		t.Fatalf("blocked by a leftover: %v", err)
	}
	release()
	if _, err := os.Stat(left); err != nil {
		t.Fatalf("a folder that can still be in use was removed: %v", err)
	}
	old := time.Now().Add(-2 * keepNumbers)
	if err := os.Chtimes(left, old, old); err != nil {
		t.Fatal(err)
	}
	if release, err = LockByName(path); err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Errorf("the leftover stays: %v", err)
	}
}

// The rename that takes a number never takes one that is there.
func TestLockByName_PublishesNoNumberTwice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "TEST.lock")
	const owner = "1 TEST-first\n"
	plantNumber(t, path, 1, owner)
	tmp, err := prepareNumber(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := publishNumber(tmp, numbered(path, 1)); !errors.Is(err, ErrLockHeld) {
		t.Errorf("got %v, want ErrLockHeld", err)
	}
	// The rename alone, as when the number came after the look for it.
	if err := os.Rename(tmp, numbered(path, 1)); err == nil {
		t.Error("the system replaced a folder that is not empty")
	}
	if data, err := os.ReadFile(filepath.Join(numbered(path, 1), numberOwner)); err != nil || string(data) != owner {
		t.Errorf("owner %q, %v", data, err)
	}
}

// Whoever looks at any moment finds an owner in the highest number.
func TestLockByName_ANumberAlwaysHasItsOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "TEST.lock")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			if release, err := LockByName(path); err != nil {
				t.Error(err)
			} else {
				release()
			}
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
		}
		top, err := topNumber(path)
		if err != nil {
			t.Fatal(err)
		}
		if top == 0 {
			continue
		}
		if data, err := os.ReadFile(filepath.Join(numbered(path, top), numberOwner)); err != nil || len(strings.Fields(string(data))) != 2 {
			t.Fatalf("number %d: owner %q, %v", top, data, err)
		}
	}
}

// The folder can hold anything beside the lock: none of it is a number, and none
// of it is removed.
func TestLockByName_LeavesOtherFoldersAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "TEST.lock")
	plantNumber(t, path, 3, "free")
	old := time.Now().Add(-2 * keepNumbers)
	others := []string{"1", "2", "99", "x.tmp", "OTHER.lock.1", "TEST.lock.01", "TEST.lock.1x", "TEST.lock"}
	for _, name := range others {
		other := filepath.Join(dir, name)
		if err := os.Mkdir(other, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(other, old, old); err != nil {
			t.Fatal(err)
		}
	}
	release, err := LockByName(path)
	if err != nil {
		t.Fatalf("blocked by a folder that is no lock: %v", err)
	}
	release()
	for _, name := range others {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := os.Stat(numbered(path, 4)); err != nil {
		t.Errorf("the lock was not taken as number 4: %v", err)
	}
}
