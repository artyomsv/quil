package objstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrUnsuitable is a storage that answered, and answered wrongly or does not
// offer a conditional write: two computers sharing it could overwrite each other
// without knowing. A test that failed for any other reason says nothing against
// the storage.
var ErrUnsuitable = errors.New("the storage cannot be used for sync")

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
	probeWriters = 8
	// probeAttempts is how often the step with concurrent writers is tried
	// before a lost answer, or a refusal of every writer, ends the test.
	probeAttempts = 3
	probeCleanup  = 15 * time.Second
)

// Probe tests that s keeps the conditions of a write, which some S3-compatible
// storages ignore without an error. It writes only under v1/probe/ and removes
// what it wrote. It sets no deadline for its steps: the caller gives ctx one.
// A failure is a *ProbeError.
func Probe(ctx context.Context, s Store) error {
	p := &probe{s: s, dir: "v1/probe/" + rand.Text() + "/"}
	defer p.cleanup(ctx)
	p.object = p.newName("in/object")

	for _, step := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"write", p.write},
		{"read", p.read},
		{"list", p.list},
		{"refuse a second first write", p.refuseSecondFirstWrite},
		{"refuse an old write", p.refuseOldWrite},
		{"accept a current write", p.acceptCurrentWrite},
		{"accept only one of 8 writes at the same time", p.oneOfManyWrites},
		{"delete", p.delete},
	} {
		if err := step.run(ctx); err != nil {
			return &ProbeError{Step: step.name, Err: verdict(err)}
		}
	}
	return nil
}

// errRefusedAll is a race that nobody won. S3 may answer so under load (409), so
// one such race proves nothing.
var errRefusedAll = fmt.Errorf("%w: it refused every write of the current version", ErrUnsuitable)

// verdict marks the errors that, in this test, only a storage that misbehaves
// gives: every object asked for was written a moment before, by nobody else.
func verdict(err error) error {
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrPrecondition) || errors.Is(err, ErrTooLarge) {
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

// cleanup runs also after ctx has ended. Its errors are dropped: they say
// nothing that the steps have not.
func (p *probe) cleanup(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeCleanup)
	defer cancel()
	for _, name := range p.used {
		_ = p.s.Delete(ctx, name)
	}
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
	p.content = []byte("quil storage test, third version")
	etag, err := p.putIf(ctx, p.object, p.content, Cond{IfMatch: p.etag})
	if err != nil {
		return err
	}
	p.etag = etag
	return p.holds(ctx, p.object, p.content, p.etag)
}

// oneOfManyWrites repeats a race that showed nothing, each time on a new object:
// a lost write may still arrive.
func (p *probe) oneOfManyWrites(ctx context.Context) error {
	var err error
	for attempt := range probeAttempts {
		err = p.race(ctx, p.newName(fmt.Sprintf("race-%d", attempt)))
		if !errors.Is(err, ErrUnavailable) && !errors.Is(err, errRefusedAll) {
			break
		}
	}
	return err
}

// race checks that of writers that saw the same version exactly one wins. A
// storage that checks the condition and writes in two separate moments lets
// several through.
func (p *probe) race(ctx context.Context, name string) error {
	seed, err := p.putIf(ctx, name, []byte("quil storage test, before the race"), Cond{IfNoneMatch: true})
	if err != nil {
		return err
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
			<-start
			etags[i], errs[i] = p.putIf(ctx, name, contents[i], Cond{IfMatch: seed})
		}()
	}
	close(start)
	wg.Wait()

	wins, winner := 0, 0
	var lost, failed error
	for i, err := range errs {
		switch {
		case err == nil:
			wins, winner = wins+1, i
		case errors.Is(err, ErrPrecondition):
		case errors.Is(err, ErrUnavailable):
			lost = err
		default:
			failed = err
		}
	}
	switch {
	case wins > 1: // proof, whatever happened to the other writers
		return fmt.Errorf("%w: it accepted %d writes of the same version", ErrUnsuitable, wins)
	case failed != nil:
		return failed
	case lost != nil:
		return lost
	case wins == 0:
		return errRefusedAll
	}
	return p.holds(ctx, name, contents[winner], etags[winner])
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
