package objstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
)

// manyObjects is more than one page of an S3 listing.
const manyObjects = 1001

// testStore is what every Store must do. It expects an empty one.
func testStore(t *testing.T, s Store) {
	t.Helper()
	ctx := context.Background()

	read := func(name string) (string, Object) {
		t.Helper()
		data, o, err := s.Get(ctx, name, 100)
		if err != nil {
			t.Fatalf("Get(%q): %v", name, err)
		}
		return string(data), o
	}

	first, at, err := s.Put(ctx, "v1/a", []byte("one"), Cond{IfNoneMatch: true})
	if err != nil || first == "" || at.IsZero() {
		t.Fatalf("create: etag %q, time %v, err %v", first, at, err)
	}
	if _, _, err := s.Put(ctx, "v1/a", []byte("other"), Cond{IfNoneMatch: true}); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("second create: %v, want ErrPrecondition", err)
	}
	if got, o := read("v1/a"); got != "one" || o.ETag != first || o.Size != 3 || o.Name != "v1/a" || o.Modified.IsZero() {
		t.Fatalf("after the refused create: %q, %+v", got, o)
	}

	second, _, err := s.Put(ctx, "v1/a", []byte("two"), Cond{IfMatch: first})
	if err != nil || second == "" || second == first {
		t.Fatalf("replace: etag %q (was %q), err %v", second, first, err)
	}
	if _, _, err := s.Put(ctx, "v1/a", []byte("stale"), Cond{IfMatch: first}); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("replace with the old ETag: %v, want ErrPrecondition", err)
	}
	if got, o := read("v1/a"); got != "two" || o.ETag != second {
		t.Fatalf("after the refused replace: %q, %+v", got, o)
	}

	_, _, err = s.Put(ctx, "v1/missing", []byte("x"), Cond{IfMatch: first})
	if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrPrecondition) {
		t.Fatalf("replace a missing object: %v", err)
	}
	if _, _, err := s.Get(ctx, "v1/missing", 100); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get of a missing object: %v, want ErrNotFound", err)
	}

	if data, _, err := s.Get(ctx, "v1/a", 3); err != nil || string(data) != "two" {
		t.Fatalf("Get with max = size: %q, %v", data, err)
	}
	if data, _, err := s.Get(ctx, "v1/a", 2); !errors.Is(err, ErrTooLarge) || data != nil {
		t.Fatalf("Get above max: %q, %v, want ErrTooLarge", data, err)
	}

	for i := range manyObjects {
		if _, _, err := s.Put(ctx, fmt.Sprintf("many/%04d", i), []byte("x"), Cond{}); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}
	seen := map[string]int{}
	err = s.List(ctx, "many/", func(o Object) error {
		if o.Size != 1 || o.ETag == "" || o.Modified.IsZero() {
			return fmt.Errorf("listed %+v", o)
		}
		seen[o.Name]++
		return nil
	})
	if err != nil || len(seen) != manyObjects {
		t.Fatalf("List: %d names, %v", len(seen), err)
	}
	for i := range manyObjects {
		if name := fmt.Sprintf("many/%04d", i); seen[name] != 1 {
			t.Fatalf("%s listed %d times", name, seen[name])
		}
	}

	stop := errors.New("stop here")
	calls := 0
	err = s.List(ctx, "many/", func(Object) error { calls++; return stop })
	if !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("List with a failing callback: %d calls, %v", calls, err)
	}

	// A listing cut short must not pass for a complete one.
	cancelled, cancel := context.WithCancel(ctx)
	calls = 0
	err = s.List(cancelled, "many/", func(Object) error { calls++; cancel(); return nil })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("List cancelled midway: %d calls, %v", calls, err)
	}

	for i := range 2 {
		if err := s.Delete(ctx, "v1/a"); err != nil {
			t.Fatalf("Delete %d: %v", i, err)
		}
	}
	if _, _, err := s.Get(ctx, "v1/a", 100); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete: %v, want ErrNotFound", err)
	}

	_, _, putErr := s.Put(cancelled, "v1/c", []byte("x"), Cond{})
	_, _, getErr := s.Get(cancelled, "many/0000", 100)
	listErr := s.List(cancelled, "many/", func(Object) error { return nil })
	for op, err := range map[string]error{
		"put": putErr, "get": getErr, "list": listErr, "delete": s.Delete(cancelled, "many/0000"),
	} {
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
			t.Errorf("%s with a cancelled context: %v", op, err)
		}
	}
}

func TestMemory_Contract(t *testing.T) {
	testStore(t, &Memory{})
}

func TestMemory_CopiesData(t *testing.T) {
	ctx := context.Background()
	m := &Memory{}
	in := []byte("abc")
	if _, _, err := m.Put(ctx, "n", in, Cond{}); err != nil {
		t.Fatal(err)
	}
	in[0] = 'X'
	out, _, err := m.Get(ctx, "n", 10)
	if err != nil || string(out) != "abc" {
		t.Fatalf("after changing the written slice: %q, %v", out, err)
	}
	out[0] = 'Y'
	if again, _, err := m.Get(ctx, "n", 10); err != nil || string(again) != "abc" {
		t.Fatalf("after changing the read slice: %q, %v", again, err)
	}
}

func TestMemory_ConcurrentCreateHasOneWinner(t *testing.T) {
	m := &Memory{}
	const writers = 50
	errs := make(chan error, writers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, err := m.Put(context.Background(), "n", []byte("x"), Cond{IfNoneMatch: true})
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	won := 0
	for err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ErrPrecondition):
			t.Fatal(err)
		}
	}
	if won != 1 {
		t.Fatalf("%d writers created the object, want 1", won)
	}
}

func TestMemory_Hooks(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	var failing string
	lose := false
	m := &Memory{
		Fault: func(op, name string) error {
			if op == failing && name == "n" {
				return boom
			}
			return nil
		},
		LoseAnswer: func(string, string) bool { return lose },
	}

	failing = "put"
	if _, _, err := m.Put(ctx, "n", []byte("x"), Cond{}); !errors.Is(err, boom) {
		t.Fatalf("faulted Put: %v", err)
	}
	failing = ""
	if _, _, err := m.Get(ctx, "n", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a faulted Put wrote: %v", err)
	}

	lose = true
	if _, _, err := m.Put(ctx, "n", []byte("x"), Cond{IfNoneMatch: true}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Put with a lost answer: %v, want ErrUnavailable", err)
	}
	if data, _, err := m.Get(ctx, "n", 10); err != nil || string(data) != "x" {
		t.Fatalf("a Put with a lost answer did not write: %q, %v", data, err)
	}
	if err := m.Delete(ctx, "n"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Delete with a lost answer: %v, want ErrUnavailable", err)
	}
	if _, _, err := m.Get(ctx, "n", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a Delete with a lost answer did not delete: %v", err)
	}
}
