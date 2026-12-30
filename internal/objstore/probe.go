package objstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"slices"
	"sync"
	"time"
)

// ErrUnsuitable is a storage that answered, and answered wrongly or does not
// offer a conditional write: two computers sharing it could overwrite each other
// without knowing. A test that failed for any other reason says nothing against
// the storage.
var ErrUnsuitable = errors.New("the storage cannot be used for sync")

// errPanic is a panic on a goroutine that runs the storage library. Unrecovered
// it would end the process. It is not ErrUnavailable: a race with such a writer
// failed, and is not made again until it passes.
var errPanic = errors.New("the storage test failed inside the storage library")

// panicError logs where a recovered panic happened and returns it as an error.
// Both name the type of r only: the value can quote a request, and with it a
// key. The stack shows arguments as addresses, never as text.
func panicError(r any) error {
	log.Printf("sync storage: panic (%T)\n%s", r, debug.Stack())
	return fmt.Errorf("%w: panic (%T)", errPanic, r)
}

// ProbeError says at which step of Probe the storage failed, and how.
type ProbeError struct {
	Step string
	Err  error
}

func (e *ProbeError) Error() string {
	return fmt.Sprintf("storage test, step %q: %v", e.Step, e.Err)
}

func (e *ProbeError) Unwrap() error { return e.Err }

const (
	// stepWrite is the first step. Until it has passed, nothing says that the
	// endpoint is a storage at all.
	stepWrite = "write"

	probeWriters = 8
	// probeRaces is how many races of each kind must end with one winner: one
	// such race says little about a storage that is unsafe for a short moment.
	probeRaces = 3
	// probeAttempts is how many races that decide nothing, by a lost answer or a
	// refusal of every writer, end the test.
	probeAttempts = 3
)

// Leftover says what Probe could not remove. The zero value is nothing.
type Leftover struct {
	Dir string // the folder of the test, below the Store's own prefix
	Err error  // the first failure of a delete
}

// probeCleanup bounds the removal of what Probe wrote; a test shortens it.
var probeCleanup = 15 * time.Second

// connOpener is a Store whose calls go over connections that take time to open.
// Probe has them open before its writers start: a writer that must dial first
// arrives after another has written, which hides a storage that is not atomic.
type connOpener interface {
	openConns(ctx context.Context, name string, n int) error
}

// Probe tests that s keeps the conditions of a write, which some S3-compatible
// storages ignore without an error. It writes only under v1/probe/ and removes
// what it wrote. It sets no deadline for its steps: the caller gives ctx one.
// A failure is a *ProbeError. An object that could not be removed again is no
// failure of the storage: left names the folder, whatever the result. Pass the
// Store from OpenS3 itself, not a wrapper: a wrapper hides openConns, and the
// writers then may not overlap.
func Probe(ctx context.Context, s Store) (left Leftover, result error) {
	p := &probe{s: s, dir: "v1/probe/" + rand.Text() + "/"}
	defer func() {
		failed, panicked := p.cleanup(ctx)
		if panicked != nil && result == nil {
			result = &ProbeError{Step: "cleanup", Err: panicked}
		}
		if failed != nil && p.wrote {
			left = Leftover{Dir: p.dir, Err: failed}
		}
	}()
	p.object = p.newName("in/object")

	for _, step := range []struct {
		name string
		run  func(context.Context) error
	}{
		{stepWrite, p.write},
		{"read", p.read},
		{"list", p.list},
		{"refuse a second first write", p.refuseSecondFirstWrite},
		{"refuse an old write", p.refuseOldWrite},
		{"accept a current write", p.acceptCurrentWrite},
		{"accept only one of 8 writes at the same time", p.oneOfManyWrites},
		{"delete", p.delete},
	} {
		if err := step.run(ctx); err != nil {
			return Leftover{}, &ProbeError{Step: step.name, Err: verdict(step.name, err)}
		}
	}
	return Leftover{}, nil
}

// errRefusedAll is a race that nobody won. S3 may answer so under load (409), so
// one such race proves nothing.
var errRefusedAll = fmt.Errorf("%w: it refused every write of the current version", ErrUnsuitable)

// verdict marks the errors that, in this test, only a storage that misbehaves
// gives: every object asked for was written a moment before, by nobody else.
// The first write asks for nothing, so "not found" there is the answer of an
// ordinary web server.
func verdict(step string, err error) error {
	if step == stepWrite && errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%w: %v", ErrNotS3, err)
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrPrecondition) || errors.Is(err, ErrTooLarge) || errors.Is(err, errOutsidePrefix) {
		// %v: the caller must not take this for an ordinary refused write.
		return fmt.Errorf("%w: %v", ErrUnsuitable, err)
	}
	return err
}

type probe struct {
	s   Store
	dir string
	// used holds every name a write was tried on, whatever the answer was.
	used []string
	// wrote is true once the storage may hold something of this test: a storage
	// that refused the first write has nothing to remove. A write without an answer
	// may have happened.
	wrote bool

	// object is what the single-writer steps work on; content and etag are what
	// it must hold now.
	object, etag string
	content      []byte
}

func (p *probe) newName(leaf string) string {
	name := p.dir + leaf
	p.used = append(p.used, name)
	return name
}

// cleanup runs also after ctx has ended. The deletes go side by side, so that
// one that hangs does not use up the time of the others. failed is the first of
// their errors; a panic is returned apart as well, because it fails the test.
func (p *probe) cleanup(ctx context.Context) (failed, panicked error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeCleanup)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	note := func(first *error, err error) {
		mu.Lock()
		defer mu.Unlock()
		if *first == nil {
			*first = err
		}
	}
	slots := make(chan struct{}, probeWriters)
	for _, name := range p.used {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			defer func() {
				if r := recover(); r != nil {
					err := panicError(r) // logs each one
					note(&panicked, err)
					note(&failed, err)
				}
			}()
			if err := p.s.Delete(ctx, name); err != nil {
				note(&failed, err)
			}
		}()
	}
	wg.Wait()
	return failed, panicked
}

// holds checks that the object has exactly this content and ETag.
func (p *probe) holds(ctx context.Context, name string, content []byte, etag string) error {
	data, o, err := p.s.Get(ctx, name, int64(len(content)))
	switch {
	case err != nil:
		return err
	case !bytes.Equal(data, content):
		return fmt.Errorf("%w: it gives other content than was written", ErrUnsuitable)
	case o.ETag != etag:
		return fmt.Errorf("%w: a read gives another ETag than the write did", ErrUnsuitable)
	}
	return nil
}

// putIf writes under a condition. A storage that does not offer the condition is
// of no use here.
func (p *probe) putIf(ctx context.Context, name string, data []byte, c Cond) (string, error) {
	etag, _, err := p.s.Put(ctx, name, data, c)
	if errors.Is(err, ErrUnsupported) {
		err = fmt.Errorf("%w: %w", ErrUnsuitable, err)
	}
	return etag, err
}

// write sets no condition: a storage that rejects conditions is told apart from
// one that takes no write at all.
func (p *probe) write(ctx context.Context) error {
	p.content = []byte("quil storage test, first write")
	etag, _, err := p.s.Put(ctx, p.object, p.content, Cond{})
	p.etag = etag
	p.wrote = !slices.ContainsFunc(
		[]error{ErrDenied, ErrClock, ErrNoBucket, ErrRegion, ErrNotS3, ErrNotFound, ErrPrecondition},
		func(refusal error) bool { return errors.Is(err, refusal) })
	return err
}

func (p *probe) read(ctx context.Context) error {
	return p.holds(ctx, p.object, p.content, p.etag)
}

func (p *probe) list(ctx context.Context) error {
	outside := p.newName("outside")
	if _, _, err := p.s.Put(ctx, outside, []byte("quil storage test, not listed"), Cond{}); err != nil {
		return err
	}
	found := false
	err := p.s.List(ctx, p.dir+"in/", func(o Object) error {
		switch {
		case o.Name != p.object:
			return fmt.Errorf("%w: a listing gives names outside its prefix", ErrUnsuitable)
		case o.ETag != p.etag:
			return fmt.Errorf("%w: a listing gives another ETag than the write did", ErrUnsuitable)
		}
		found = true
		return nil
	})
	if err == nil && !found {
		return fmt.Errorf("%w: a listing does not show the object just written", ErrUnsuitable)
	}
	return err
}

// mustRefuse writes under a condition that does not hold. The object is read
// back because a storage can refuse a write and still make it.
func (p *probe) mustRefuse(ctx context.Context, c Cond) error {
	_, err := p.putIf(ctx, p.object, []byte("quil storage test, must be refused"), c)
	switch {
	case err == nil:
		return fmt.Errorf("%w: it accepted a write that it had to refuse", ErrUnsuitable)
	case !errors.Is(err, ErrPrecondition):
		return err
	}
	return p.holds(ctx, p.object, p.content, p.etag)
}

func (p *probe) refuseSecondFirstWrite(ctx context.Context) error {
	return p.mustRefuse(ctx, Cond{IfNoneMatch: true})
}

func (p *probe) refuseOldWrite(ctx context.Context) error {
	old := p.etag
	p.content = []byte("quil storage test, second version")
	etag, _, err := p.s.Put(ctx, p.object, p.content, Cond{})
	if err != nil {
		return err
	}
	p.etag = etag
	return p.mustRefuse(ctx, Cond{IfMatch: old})
}

func (p *probe) acceptCurrentWrite(ctx context.Context) error {
	next := []byte("quil storage test, third version")
	etag, err := p.putIf(ctx, p.object, next, Cond{IfMatch: p.etag})
	if errors.Is(err, ErrPrecondition) {
		// S3 may refuse a current write under load (409), so once more, on a
		// new object.
		p.object = p.newName("in/again")
		if p.etag, _, err = p.s.Put(ctx, p.object, p.content, Cond{}); err != nil {
			return err
		}
		etag, err = p.putIf(ctx, p.object, next, Cond{IfMatch: p.etag})
	}
	if err != nil {
		return err
	}
	p.content, p.etag = next, etag
	return p.holds(ctx, p.object, p.content, p.etag)
}

// oneOfManyWrites races writers that replace one version, then writers that
// create one name: two computers do both, and a storage may be atomic in one
// only. A race that decided nothing is made again on a new object, because a
// lost write may still arrive.
func (p *probe) oneOfManyWrites(ctx context.Context) error {
	undecided := 0
	for _, create := range []bool{false, true} {
		kind := "replace"
		if create {
			kind = "create"
		}
		for try, decided := 0, 0; decided < probeRaces; try++ {
			err := p.race(ctx, p.newName(fmt.Sprintf("race-%s-%d", kind, try)), create)
			switch {
			case err == nil:
				decided++
			case !errors.Is(err, ErrUnavailable) && !errors.Is(err, errRefusedAll):
				return err
			default:
				if undecided++; undecided == probeAttempts {
					return err
				}
			}
		}
	}
	return nil
}

// race checks that exactly one wins of writers that all create name, or that all
// replace the version they saw. A storage that checks the condition and writes
// in two separate moments lets several through.
func (p *probe) race(ctx context.Context, name string, create bool) error {
	cond := Cond{IfNoneMatch: true}
	if !create {
		seed, err := p.putIf(ctx, name, []byte("quil storage test, before the race"), cond)
		if err != nil {
			return err
		}
		cond = Cond{IfMatch: seed}
	}
	if s, ok := p.s.(connOpener); ok {
		// p.object is there to be read; name may not exist yet.
		if err := s.openConns(ctx, p.object, probeWriters); err != nil {
			return err
		}
	}

	var contents [probeWriters][]byte
	var etags [probeWriters]string
	var errs [probeWriters]error
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range probeWriters {
		contents[i] = fmt.Appendf(nil, "quil storage test, writer %d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					errs[i] = panicError(r)
				}
			}()
			<-start
			etags[i], errs[i] = p.putIf(ctx, name, contents[i], cond)
		}()
	}
	close(start)
	wg.Wait()

	wins, winner := 0, 0
	var failed error
	for i, err := range errs {
		switch {
		case err == nil:
			wins, winner = wins+1, i
		case errors.Is(err, ErrPrecondition):
		case failed == nil || rank(err) < rank(failed):
			failed = err
		}
	}
	switch {
	case wins > 1: // proof, whatever happened to the other writers
		return fmt.Errorf("%w: it accepted %d writes where one could win", ErrUnsuitable, wins)
	case failed != nil:
		return failed
	case wins == 0:
		return errRefusedAll
	}
	return p.holds(ctx, name, contents[winner], etags[winner])
}

// rank orders the failures of one race, the one to report first, so that the
// result does not depend on which writer got which. A lost answer comes last:
// it alone is worth another race.
func rank(err error) int {
	first := []error{ErrDenied, ErrClock, ErrNoBucket, ErrRegion, ErrNotS3, ErrUnsupported}
	for i, kind := range first {
		if errors.Is(err, kind) {
			return i
		}
	}
	if errors.Is(err, ErrUnavailable) {
		return len(first) + 1
	}
	return len(first)
}

func (p *probe) delete(ctx context.Context) error {
	if err := p.s.Delete(ctx, p.object); err != nil {
		return err
	}
	_, _, err := p.s.Get(ctx, p.object, int64(len(p.content)))
	switch {
	case errors.Is(err, ErrNotFound):
		return nil
	case err == nil:
		return fmt.Errorf("%w: a deleted object can still be read", ErrUnsuitable)
	}
	return err
}
