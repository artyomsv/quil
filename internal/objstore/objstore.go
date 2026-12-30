// Package objstore is the storage two computers share for session sync
// (docs/roadmap/session-sync.md, phase 2): named objects with conditional
// writes, in an S3 bucket or in memory for tests.
//
// The conditional write is the only thing that stops one computer from
// overwriting what the other just wrote, so a refused write (ErrPrecondition)
// and a write whose outcome is unknown (ErrUnavailable) are never mixed up.
package objstore

import (
	"context"
	"errors"
	"time"
)

// Object describes one stored object.
type Object struct {
	Name, ETag string
	Size       int64
	Modified   time.Time
}

// Cond limits a write. The zero value writes unconditionally.
type Cond struct {
	IfMatch     string // the object must still have this ETag
	IfNoneMatch bool   // the object must not exist
}

// Store holds objects by name. It is safe for concurrent use.
type Store interface {
	// Put writes data under name. serverTime is the storage's clock at that
	// write, zero when the storage did not tell. An error that is
	// ErrUnavailable or the ctx's own says nothing about whether the write
	// happened.
	Put(ctx context.Context, name string, data []byte, c Cond) (etag string, serverTime time.Time, err error)
	// Get reads an object of at most max bytes. A larger one is ErrTooLarge.
	Get(ctx context.Context, name string, max int64) (data []byte, o Object, err error)
	// List calls each for every object whose name starts with prefix, and
	// stops at the first error each returns.
	// A listing has no limit of its own in time or memory: give ctx a deadline, or
	// return an error from each. A repeated name, or one that does not start with
	// prefix, ends it with ErrUnavailable.
	List(ctx context.Context, prefix string, each func(Object) error) error
	// Delete removes an object. A missing object is success. A delete that got
	// no answer is ErrUnavailable: it may or may not have happened.
	Delete(ctx context.Context, name string) error
}

// The errors a Store wraps. Test with errors.Is.
var (
	ErrNotFound     = errors.New("object not found")
	ErrPrecondition = errors.New("object changed or already exists")
	ErrDenied       = errors.New("access denied")
	ErrClock        = errors.New("this computer's clock is too far from the server's")
	ErrNoBucket     = errors.New("bucket does not exist")
	// ErrRegion: the request was signed for another region than the bucket's, or
	// sent to another region's address.
	ErrRegion = errors.New("wrong region for this bucket")
	// ErrNotS3: something answered at the endpoint, but not an S3 storage.
	// Before Probe has written its first object, "not found" means this too.
	ErrNotS3       = errors.New("the endpoint did not answer like an S3 storage")
	ErrUnavailable = errors.New("storage unavailable")
	ErrTooLarge    = errors.New("object is too large")
	// ErrUnsupported: the storage does not offer what was asked, or what a
	// later write needs, so trying again cannot help. After a Put the object
	// can exist: a weak ETag is seen only once the write is made.
	ErrUnsupported = errors.New("the storage does not support the request")
)
