package objstore

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// brokenStore is a Memory with some operations replaced.
type brokenStore struct {
	*Memory
	put  func(ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error)
	get  func(ctx context.Context, name string, max int64) ([]byte, Object, error)
	list func(ctx context.Context, prefix string, each func(Object) error) error
	del  func(ctx context.Context, name string) error

	// races counts the writes of the concurrent writers, see onRace.
	races atomic.Int32
}

func (b *brokenStore) Put(ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
	if b.put != nil {
		return b.put(ctx, name, data, c)
	}
	return b.Memory.Put(ctx, name, data, c)
}

func (b *brokenStore) Get(ctx context.Context, name string, max int64) ([]byte, Object, error) {
	if b.get != nil {
		return b.get(ctx, name, max)
	}
	return b.Memory.Get(ctx, name, max)
}

func (b *brokenStore) List(ctx context.Context, prefix string, each func(Object) error) error {
	if b.list != nil {
		return b.list(ctx, prefix, each)
	}
	return b.Memory.List(ctx, prefix, each)
}

func (b *brokenStore) Delete(ctx context.Context, name string) error {
	if b.del != nil {
		return b.del(ctx, name)
	}
	return b.Memory.Delete(ctx, name)
}

func (b *brokenStore) left() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.objects)
}

func newStore(breakIt func(b *brokenStore)) *brokenStore {
	b := &brokenStore{Memory: &Memory{}}
	breakIt(b)
	return b
}

func failPut(err error) (string, time.Time, error) { return "", time.Time{}, err }

// isWriter tells the concurrent writers from the other writes by their names:
// in a race to replace, only the write before it has no IfMatch.
func isWriter(name string, c Cond) bool {
	return strings.Contains(name, "/race-create-") || strings.Contains(name, "/race-replace-") && c.IfMatch != ""
}

// onRace replaces the writes of the concurrent writers, nth counting from 1.
func onRace(f func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond, nth int) (string, time.Time, error)) *brokenStore {
	return newStore(func(b *brokenStore) {
		b.put = func(ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
			if isWriter(name, c) {
				return f(b, ctx, name, data, c, int(b.races.Add(1)))
			}
			return b.Memory.Put(ctx, name, data, c)
		}
	})
}

// refusedButWritten answers as m does, but makes the refused writes too.
func refusedButWritten(ctx context.Context, m *Memory, name string, data []byte, c Cond) (string, time.Time, error) {
	etag, at, err := m.Put(ctx, name, data, c)
	if errors.Is(err, ErrPrecondition) {
		if _, _, werr := m.Put(ctx, name, data, Cond{}); werr != nil {
			return failPut(werr)
		}
	}
	return etag, at, err
}

// notAtomic is atomic for one kind of condition only. For the other, create or
// replace, it checks, then holds every writer until all have checked, so all of
// them pass and write.
func notAtomic(t *testing.T, create bool) *brokenStore {
	var checked atomic.Int32
	all := make(chan struct{})
	return onRace(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond, _ int) (string, time.Time, error) {
		if c.IfNoneMatch != create {
			return b.Memory.Put(ctx, name, data, c)
		}
		_, o, err := b.Memory.Get(ctx, name, 1<<10)
		if checked.Add(1) == probeWriters {
			close(all)
		}
		select {
		case <-all:
		case <-time.After(5 * time.Second):
			t.Error("the writers did not run at the same time")
		}
		switch {
		case create && err == nil:
			return failPut(ErrPrecondition)
		case create && !errors.Is(err, ErrNotFound), !create && err != nil:
			return failPut(err)
		case !create && o.ETag != c.IfMatch:
			return failPut(ErrPrecondition)
		}
		return b.Memory.Put(ctx, name, data, Cond{})
	})
}

// firstGet changes what the first read gives.
func firstGet(change func(data []byte, o Object) ([]byte, Object, error)) *brokenStore {
	return newStore(func(b *brokenStore) {
		var gets atomic.Int32
		b.get = func(ctx context.Context, name string, max int64) ([]byte, Object, error) {
			data, o, err := b.Memory.Get(ctx, name, max)
			if err == nil && gets.Add(1) == 1 {
				return change(data, o)
			}
			return data, o, err
		}
	})
}

// firstDelete replaces the first delete only, so the cleanup still works.
func firstDelete(err error) *brokenStore {
	return newStore(func(b *brokenStore) {
		var deletes atomic.Int32
		b.del = func(ctx context.Context, name string) error {
			if deletes.Add(1) == 1 {
				return err
			}
			return b.Memory.Delete(ctx, name)
		}
	})
}

// nthPut fails the nth write whose condition matches.
func nthPut(nth int32, matches func(Cond) bool, err error) *brokenStore {
	return newStore(func(b *brokenStore) {
		var seen atomic.Int32
		b.put = func(ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
			if matches(c) && seen.Add(1) == nth {
				return failPut(err)
			}
			return b.Memory.Put(ctx, name, data, c)
		}
	})
}

type brokenCase struct {
	name, step string
	want       error
	// cause, when set, must be reachable too.
	cause error
	// races is how many concurrent writes must have been made.
	races int
	store func(t *testing.T, cancel context.CancelFunc) *brokenStore
}

func brokenCases() []brokenCase {
	const (
		write   = "write"
		read    = "read"
		list    = "list"
		second  = "refuse a second first write"
		old     = "refuse an old write"
		current = "accept a current write"
		race    = "accept only one of 8 writes at the same time"
		del     = "delete"
	)
	plain := func(b func() *brokenStore) func(*testing.T, context.CancelFunc) *brokenStore {
		return func(*testing.T, context.CancelFunc) *brokenStore { return b() }
	}
	withPut := func(put func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error)) func(*testing.T, context.CancelFunc) *brokenStore {
		return plain(func() *brokenStore {
			return newStore(func(b *brokenStore) {
				b.put = func(ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
					return put(b, ctx, name, data, c)
				}
			})
		})
	}
	withList := func(l func(m *Memory, ctx context.Context, prefix string, each func(Object) error) error) func(*testing.T, context.CancelFunc) *brokenStore {
		return plain(func() *brokenStore {
			return newStore(func(b *brokenStore) {
				b.list = func(ctx context.Context, prefix string, each func(Object) error) error {
					return l(b.Memory, ctx, prefix, each)
				}
			})
		})
	}
	withRace := func(f func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond, nth int) (string, time.Time, error)) func(*testing.T, context.CancelFunc) *brokenStore {
		return plain(func() *brokenStore { return onRace(f) })
	}

	return []brokenCase{
		{name: "write denied", step: write, want: ErrDenied,
			store: withPut(func(*brokenStore, context.Context, string, []byte, Cond) (string, time.Time, error) {
				return failPut(ErrDenied)
			})},
		{name: "write of a new name refused", step: write, want: ErrUnsuitable,
			store: withPut(func(*brokenStore, context.Context, string, []byte, Cond) (string, time.Time, error) {
				return failPut(ErrPrecondition)
			})},
		// Nothing was asked for, so nothing can be missing: no storage answered.
		{name: "write not found", step: write, want: ErrNotS3,
			store: withPut(func(*brokenStore, context.Context, string, []byte, Cond) (string, time.Time, error) {
				return failPut(ErrNotFound)
			})},
		{name: "wrong region", step: write, want: ErrRegion,
			store: withPut(func(*brokenStore, context.Context, string, []byte, Cond) (string, time.Time, error) {
				return failPut(ErrRegion)
			})},
		{name: "answer of the write lost", step: write, want: ErrUnavailable,
			store: withPut(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
				if _, _, err := b.Memory.Put(ctx, name, data, c); err != nil {
					return failPut(err)
				}
				return failPut(ErrUnavailable)
			})},

		{name: "writes not supported", step: write, want: ErrUnsupported,
			store: withPut(func(*brokenStore, context.Context, string, []byte, Cond) (string, time.Time, error) {
				return failPut(ErrUnsupported)
			})},

		{name: "read gives other content", step: read, want: ErrUnsuitable,
			store: plain(func() *brokenStore {
				return firstGet(func(data []byte, o Object) ([]byte, Object, error) {
					data[0] ^= 1
					return data, o, nil
				})
			})},
		{name: "read gives another ETag", step: read, want: ErrUnsuitable,
			store: plain(func() *brokenStore {
				return firstGet(func(data []byte, o Object) ([]byte, Object, error) {
					o.ETag = "TEST-other"
					return data, o, nil
				})
			})},
		{name: "read does not find the object", step: read, want: ErrUnsuitable,
			store: plain(func() *brokenStore {
				return firstGet(func([]byte, Object) ([]byte, Object, error) { return nil, Object{}, ErrNotFound })
			})},

		{name: "list shows nothing", step: list, want: ErrUnsuitable,
			store: withList(func(*Memory, context.Context, string, func(Object) error) error { return nil })},
		{name: "list gives another ETag", step: list, want: ErrUnsuitable,
			store: withList(func(m *Memory, ctx context.Context, prefix string, each func(Object) error) error {
				return m.List(ctx, prefix, func(o Object) error {
					o.ETag = "TEST-other"
					return each(o)
				})
			})},
		{name: "list ignores the prefix", step: list, want: ErrUnsuitable,
			store: withList(func(m *Memory, ctx context.Context, _ string, each func(Object) error) error {
				return m.List(ctx, "", each)
			})},
		{name: "cancelled", step: list, want: context.Canceled,
			store: func(_ *testing.T, cancel context.CancelFunc) *brokenStore {
				return newStore(func(b *brokenStore) {
					b.list = func(ctx context.Context, _ string, _ func(Object) error) error {
						cancel()
						return ctx.Err()
					}
				})
			}},

		{name: "IfNoneMatch ignored", step: second, want: ErrUnsuitable,
			store: withPut(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
				c.IfNoneMatch = false
				return b.Memory.Put(ctx, name, data, c)
			})},
		{name: "second first write refused but written", step: second, want: ErrUnsuitable,
			store: withPut(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
				if c.IfNoneMatch {
					return refusedButWritten(ctx, b.Memory, name, data, c)
				}
				return b.Memory.Put(ctx, name, data, c)
			})},

		{name: "IfNoneMatch not supported", step: second, want: ErrUnsuitable, cause: ErrUnsupported,
			store: withPut(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
				if c.IfNoneMatch {
					return failPut(ErrUnsupported)
				}
				return b.Memory.Put(ctx, name, data, c)
			})},
		{name: "conditional write not found", step: second, want: ErrUnsuitable,
			store: withPut(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
				if c.IfNoneMatch {
					return failPut(ErrNotFound)
				}
				return b.Memory.Put(ctx, name, data, c)
			})},
		{name: "a concurrent write with the wrong region", step: race, want: ErrRegion, races: probeWriters,
			store: withRace(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond, nth int) (string, time.Time, error) {
				if nth == 1 {
					return failPut(ErrRegion)
				}
				return b.Memory.Put(ctx, name, data, c)
			})},
		{name: "IfMatch not supported", step: old, want: ErrUnsuitable, cause: ErrUnsupported,
			store: withPut(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
				if c.IfMatch != "" {
					return failPut(ErrUnsupported)
				}
				return b.Memory.Put(ctx, name, data, c)
			})},
		{name: "current write not supported", step: current, want: ErrUnsuitable, cause: ErrUnsupported,
			store: plain(func() *brokenStore { return nthPut(2, func(c Cond) bool { return c.IfMatch != "" }, ErrUnsupported) })},
		{name: "write before the race not supported", step: race, want: ErrUnsuitable, cause: ErrUnsupported,
			store: plain(func() *brokenStore { return nthPut(2, func(c Cond) bool { return c.IfNoneMatch }, ErrUnsupported) })},
		{name: "concurrent writes not supported", step: race, want: ErrUnsuitable, cause: ErrUnsupported, races: probeWriters,
			store: withRace(func(*brokenStore, context.Context, string, []byte, Cond, int) (string, time.Time, error) {
				return failPut(ErrUnsupported)
			})},

		{name: "IfMatch ignored", step: old, want: ErrUnsuitable,
			store: withPut(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
				c.IfMatch = ""
				return b.Memory.Put(ctx, name, data, c)
			})},
		{name: "old write refused but written", step: old, want: ErrUnsuitable,
			store: withPut(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
				if c.IfMatch != "" {
					return refusedButWritten(ctx, b.Memory, name, data, c)
				}
				return b.Memory.Put(ctx, name, data, c)
			})},

		{name: "current write refused", step: current, want: ErrUnsuitable,
			store: withPut(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
				if c.IfMatch != "" {
					return failPut(ErrPrecondition)
				}
				return b.Memory.Put(ctx, name, data, c)
			})},
		{name: "current write accepted and dropped", step: current, want: ErrUnsuitable,
			store: withPut(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
				if c.IfMatch != "" {
					if _, o, err := b.Memory.Get(ctx, name, 1<<10); err == nil && o.ETag == c.IfMatch {
						return "TEST-dropped", time.Time{}, nil
					}
				}
				return b.Memory.Put(ctx, name, data, c)
			})},

		{name: "IfNoneMatch refused on a new name", step: race, want: ErrUnsuitable,
			store: withPut(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
				if c.IfNoneMatch {
					return failPut(ErrPrecondition)
				}
				return b.Memory.Put(ctx, name, data, c)
			})},
		{name: "replace not atomic", step: race, want: ErrUnsuitable, races: probeWriters,
			store: func(t *testing.T, _ context.CancelFunc) *brokenStore { return notAtomic(t, false) }},
		{name: "create not atomic", step: race, want: ErrUnsuitable, races: (probeRaces + 1) * probeWriters,
			store: func(t *testing.T, _ context.CancelFunc) *brokenStore { return notAtomic(t, true) }},
		// The third race that decides nothing is the first of the second kind.
		{name: "undecided races of both kinds", step: race, want: ErrUnsuitable, races: 6 * probeWriters,
			store: withRace(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond, nth int) (string, time.Time, error) {
				if nth <= 2*probeWriters || nth > 5*probeWriters {
					return failPut(ErrPrecondition)
				}
				return b.Memory.Put(ctx, name, data, c)
			})},
		{name: "every concurrent write refused", step: race, want: ErrUnsuitable, races: probeAttempts * probeWriters,
			store: withRace(func(*brokenStore, context.Context, string, []byte, Cond, int) (string, time.Time, error) {
				return failPut(ErrPrecondition)
			})},
		{name: "answers lost, then every write refused", step: race, want: ErrUnsuitable, races: probeAttempts * probeWriters,
			store: withRace(func(_ *brokenStore, _ context.Context, _ string, _ []byte, _ Cond, nth int) (string, time.Time, error) {
				if nth <= probeWriters {
					return failPut(ErrUnavailable)
				}
				return failPut(ErrPrecondition)
			})},
		{name: "every write refused, then answers lost", step: race, want: ErrUnavailable, races: probeAttempts * probeWriters,
			store: withRace(func(_ *brokenStore, _ context.Context, _ string, _ []byte, _ Cond, nth int) (string, time.Time, error) {
				if nth <= 2*probeWriters {
					return failPut(ErrPrecondition)
				}
				return failPut(ErrUnavailable)
			})},
		{name: "refused concurrent writes still written", step: race, want: ErrUnsuitable, races: probeWriters,
			store: withRace(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond, _ int) (string, time.Time, error) {
				return refusedButWritten(ctx, b.Memory, name, data, c)
			})},
		{name: "two wins beside lost answers", step: race, want: ErrUnsuitable, races: probeWriters,
			store: withRace(func(b *brokenStore, ctx context.Context, name string, data []byte, _ Cond, nth int) (string, time.Time, error) {
				if nth <= 2 {
					return b.Memory.Put(ctx, name, data, Cond{})
				}
				return failPut(ErrUnavailable)
			})},
		{name: "a concurrent write denied", step: race, want: ErrDenied, races: probeWriters,
			store: withRace(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond, nth int) (string, time.Time, error) {
				if nth == 1 {
					return failPut(ErrDenied)
				}
				return b.Memory.Put(ctx, name, data, c)
			})},
		{name: "answers always lost in the race", step: race, want: ErrUnavailable, races: probeAttempts * probeWriters,
			store: withRace(func(*brokenStore, context.Context, string, []byte, Cond, int) (string, time.Time, error) {
				return failPut(ErrUnavailable)
			})},

		{name: "delete does nothing", step: del, want: ErrUnsuitable,
			store: plain(func() *brokenStore { return firstDelete(nil) })},
		{name: "delete denied", step: del, want: ErrDenied,
			store: plain(func() *brokenStore { return firstDelete(ErrDenied) })},
	}
}

func TestProbe_NamesTheStep(t *testing.T) {
	for _, c := range brokenCases() {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := c.store(t, cancel)

			_, err := Probe(ctx, s)

			var failed *ProbeError
			if !errors.As(err, &failed) {
				t.Fatalf("got %v, want a ProbeError", err)
			}
			if failed.Step != c.step || !strings.Contains(err.Error(), c.step) {
				t.Errorf("step %q in %q, want %q", failed.Step, err, c.step)
			}
			if !errors.Is(err, c.want) {
				t.Errorf("got %v, want %v", err, c.want)
			}
			if c.cause != nil && !errors.Is(err, c.cause) {
				t.Errorf("%v does not hold %v", err, c.cause)
			}
			// Only a wrong result speaks against the storage, and it must not
			// read as an ordinary refused write.
			if c.want != ErrUnsuitable && errors.Is(err, ErrUnsuitable) {
				t.Errorf("%v calls the storage unsuitable", err)
			}
			if errors.Is(err, ErrPrecondition) || errors.Is(err, ErrNotFound) {
				t.Errorf("%v passes on the store's refusal", err)
			}
			if n := int(s.races.Load()); n != c.races {
				t.Errorf("%d concurrent writes, want %d", n, c.races)
			}
		})
	}
}

func TestProbe_CleansUp(t *testing.T) {
	for _, c := range brokenCases() {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := c.store(t, cancel)
			if _, err := Probe(ctx, s); err == nil {
				t.Fatal("no error")
			}
			if n := s.left(); n != 0 {
				t.Errorf("%d objects left", n)
			}
		})
	}
}

func TestProbe_GoodStore(t *testing.T) {
	var mu sync.Mutex
	var names []string
	s := newStore(func(b *brokenStore) {
		b.Memory.Fault = func(op, name string) error {
			if op == "delete" {
				mu.Lock()
				defer mu.Unlock()
				names = append(names, name)
			}
			return nil
		}
	})
	for range 2 {
		if _, err := Probe(context.Background(), s); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.left(); n != 0 {
		t.Errorf("%d objects left", n)
	}
	seen := map[string]bool{}
	for _, name := range names {
		if !strings.HasPrefix(name, "v1/probe/") {
			t.Errorf("used %q", name)
		}
		if parts := strings.Split(name, "/"); len(parts) > 2 {
			seen[parts[2]] = true
		}
	}
	// Two runs, so two computers testing at once do not meet.
	if len(seen) != 2 {
		t.Errorf("both runs used the same names: %v", seen)
	}
}

// A dropped connection in the step with concurrent writers says nothing about
// the storage, so the step is made again.
func TestProbe_RepeatsTheRaceAfterALostAnswer(t *testing.T) {
	// The winner's write happens and its answer is lost, in the first lost
	// attempts.
	const all = 2 * probeRaces * probeWriters
	for lost, races := range map[int32]int{0: all, 1: all + probeWriters, 2: all + 2*probeWriters} {
		var dropped atomic.Int32
		s := onRace(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond, _ int) (string, time.Time, error) {
			etag, at, err := b.Memory.Put(ctx, name, data, c)
			if err == nil && dropped.Add(1) <= lost {
				return failPut(ErrUnavailable)
			}
			return etag, at, err
		})
		if _, err := Probe(context.Background(), s); err != nil {
			t.Errorf("%d answers lost: %v", lost, err)
		}
		if n := int(s.races.Load()); n != races {
			t.Errorf("%d answers lost: %d concurrent writes, want %d", lost, n, races)
		}
		if n := s.left(); n != 0 {
			t.Errorf("%d answers lost: %d objects left", lost, n)
		}
	}

	// S3 may answer every concurrent writer with 409.
	t.Run("every write refused twice", func(t *testing.T) {
		s := onRace(func(b *brokenStore, ctx context.Context, name string, data []byte, c Cond, nth int) (string, time.Time, error) {
			if nth <= 2*probeWriters {
				return failPut(ErrPrecondition)
			}
			return b.Memory.Put(ctx, name, data, c)
		})
		if _, err := Probe(context.Background(), s); err != nil {
			t.Fatal(err)
		}
		if n := int(s.races.Load()); n != all+2*probeWriters {
			t.Errorf("%d concurrent writes, want %d", n, all+2*probeWriters)
		}
		if n := s.left(); n != 0 {
			t.Errorf("%d objects left", n)
		}
	})

	t.Run("of the write before the race", func(t *testing.T) {
		var firsts atomic.Int32
		s := newStore(func(b *brokenStore) {
			b.put = func(ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
				etag, at, err := b.Memory.Put(ctx, name, data, c)
				// The second first write: after the one that must be refused.
				if c.IfNoneMatch && firsts.Add(1) == 2 {
					return failPut(ErrUnavailable)
				}
				return etag, at, err
			}
		})
		if _, err := Probe(context.Background(), s); err != nil {
			t.Fatal(err)
		}
		if n := s.left(); n != 0 {
			t.Errorf("%d objects left", n)
		}
	})
}

func TestProbe_CleanupHasItsOwnDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var deletes atomic.Int32
	s := newStore(func(b *brokenStore) {
		b.list = func(context.Context, string, func(Object) error) error {
			cancel()
			return context.Canceled
		}
		b.del = func(ctx context.Context, name string) error {
			deletes.Add(1)
			if at, ok := ctx.Deadline(); !ok || time.Until(at) > 15*time.Second || ctx.Err() != nil {
				t.Errorf("delete with deadline %v (set %v), err %v", at, ok, ctx.Err())
			}
			return b.Memory.Delete(ctx, name)
		}
	})
	if _, err := Probe(ctx, s); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if deletes.Load() == 0 {
		t.Fatal("nothing was deleted")
	}
}

func TestProbe_CleanupErrorIsNotTheResult(t *testing.T) {
	s := newStore(func(b *brokenStore) {
		b.del = func(ctx context.Context, name string) error {
			// A name that only the cleanup deletes.
			if strings.HasSuffix(name, "/outside") {
				return ErrDenied
			}
			return b.Memory.Delete(ctx, name)
		}
	})
	left, err := Probe(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	// It is told all the same, with the folder to look in.
	if !strings.HasPrefix(left.Dir, "v1/probe/") || !strings.HasSuffix(left.Dir, "/") || !errors.Is(left.Err, ErrDenied) {
		t.Errorf("left %+v, want the folder and %v", left, ErrDenied)
	}
	if n := s.left(); n != 1 {
		t.Errorf("%d objects left, want only the one whose delete failed", n)
	}
}

func TestProbe_CleanupGetsPastAHangingDelete(t *testing.T) {
	old := probeCleanup
	probeCleanup = time.Second
	t.Cleanup(func() { probeCleanup = old })

	s := newStore(func(b *brokenStore) {
		b.del = func(ctx context.Context, name string) error {
			// The second name written, so most are still to be deleted.
			if strings.HasSuffix(name, "/outside") {
				<-ctx.Done()
				return ctx.Err()
			}
			return b.Memory.Delete(ctx, name)
		}
	})
	left, err := Probe(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	// It is told all the same, with the folder to look in.
	if !strings.HasPrefix(left.Dir, "v1/probe/") || !strings.HasSuffix(left.Dir, "/") || !errors.Is(left.Err, context.DeadlineExceeded) {
		t.Errorf("left %+v, want the folder and %v", left, context.DeadlineExceeded)
	}
	if n := s.left(); n != 1 {
		t.Errorf("%d objects left, want only the one whose delete hung", n)
	}
}

// S3 may refuse a current write under load (409).
func TestProbe_TakesOneRefusedCurrentWrite(t *testing.T) {
	// The second write with IfMatch: after the old one that must be refused.
	s := nthPut(2, func(c Cond) bool { return c.IfMatch != "" }, ErrPrecondition)
	if _, err := Probe(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if n := s.left(); n != 0 {
		t.Errorf("%d objects left", n)
	}
}

func TestProbe_ChoosesOneOfSeveralErrors(t *testing.T) {
	order := []error{ErrDenied, ErrClock, ErrNoBucket, ErrRegion, ErrNotS3, ErrUnsupported, ErrUnavailable}
	for i, want := range order {
		// Every writer fails, with want or one that comes after it, dealt out
		// both ways round.
		errs := order[i:]
		for _, reversed := range []bool{false, true} {
			s := onRace(func(_ *brokenStore, _ context.Context, _ string, _ []byte, _ Cond, nth int) (string, time.Time, error) {
				k := nth % len(errs)
				if reversed {
					k = len(errs) - 1 - k
				}
				return failPut(errs[k])
			})
			if _, err := Probe(context.Background(), s); !errors.Is(err, want) {
				t.Errorf("reversed %v: got %v, want %v", reversed, err, want)
			}
		}
	}
}

func TestProbe_Leftover(t *testing.T) {
	cannotDelete := func(b *brokenStore) {
		b.del = func(context.Context, string) error { return ErrDenied }
	}
	// A failed step does not hide it.
	left, err := Probe(context.Background(), newStore(func(b *brokenStore) {
		cannotDelete(b)
		b.get = func(context.Context, string, int64) ([]byte, Object, error) { return nil, Object{}, ErrUnavailable }
	}))
	if !errors.Is(err, ErrUnavailable) || left.Dir == "" || !errors.Is(left.Err, ErrDenied) {
		t.Errorf("after a failed read: left %+v, %v", left, err)
	}
	// A storage that took nothing has nothing to remove.
	left, err = Probe(context.Background(), newStore(func(b *brokenStore) {
		cannotDelete(b)
		b.put = func(context.Context, string, []byte, Cond) (string, time.Time, error) { return failPut(ErrDenied) }
	}))
	if !errors.Is(err, ErrDenied) || left != (Leftover{}) {
		t.Errorf("after a refused first write: left %+v, %v", left, err)
	}
	// One whose answer got lost may have it.
	left, err = Probe(context.Background(), newStore(func(b *brokenStore) {
		cannotDelete(b)
		b.put = func(ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
			if _, _, err := b.Memory.Put(ctx, name, data, c); err != nil {
				return failPut(err)
			}
			return failPut(ErrUnavailable)
		}
	}))
	if !errors.Is(err, ErrUnavailable) || left.Dir == "" || !errors.Is(left.Err, ErrDenied) {
		t.Errorf("after a first write without an answer: left %+v, %v", left, err)
	}
	if left, err := Probe(context.Background(), newStore(func(*brokenStore) {})); err != nil || left != (Leftover{}) {
		t.Errorf("a good storage: left %+v, %v", left, err)
	}
}
