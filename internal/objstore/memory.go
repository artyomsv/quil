package objstore

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// Memory is a Store held in memory, for the tests of this and other packages.
// The zero value is empty and ready. Set the hooks before the first call.
//
// An ETag is the MD5 of the data, as S3 gives for a single unencrypted write:
// equal data written twice has the same ETag. Other storages differ, so a
// caller must not rely on it either way.
type Memory struct {
	// Fault, when it returns an error, fails the operation before it does
	// anything. op is "put", "get", "list" (name is the prefix) or "delete".
	// It may call the Store, to act as the other computer.
	Fault func(op, name string) error
	// LoseAnswer, when true, lets a "put" or "delete" happen and then reports
	// ErrUnavailable, as when the connection drops before the answer.
	LoseAnswer func(op, name string) bool

	mu      sync.Mutex
	objects map[string]memoryObject
}

type memoryObject struct {
	data     []byte
	etag     string
	modified time.Time
}

var _ Store = (*Memory)(nil)

func (m *Memory) begin(ctx context.Context, op, name string) error {
	err := ctx.Err()
	if err == nil && m.Fault != nil {
		err = m.Fault(op, name)
	}
	if err != nil {
		return fmt.Errorf("memory %s: %w", op, err)
	}
	return nil
}

func (m *Memory) end(op, name string) error {
	if m.LoseAnswer != nil && m.LoseAnswer(op, name) {
		return fmt.Errorf("memory %s: %w", op, ErrUnavailable)
	}
	return nil
}

func (m *Memory) Put(ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
	if err := m.begin(ctx, "put", name); err != nil {
		return "", time.Time{}, err
	}
	sum := md5.Sum(data)
	o := memoryObject{data: bytes.Clone(data), etag: hex.EncodeToString(sum[:]), modified: time.Now().UTC()}
	if err := m.write(name, o, c); err != nil {
		return "", time.Time{}, fmt.Errorf("memory put: %w", err)
	}
	if err := m.end("put", name); err != nil {
		return "", time.Time{}, err
	}
	return o.etag, o.modified, nil
}

// write checks the condition and stores under one lock, so of two concurrent
// conditional writes exactly one wins.
func (m *Memory) write(name string, o memoryObject, c Cond) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, exists := m.objects[name]
	switch {
	case c.IfNoneMatch && exists:
		return ErrPrecondition
	case c.IfMatch != "" && !exists:
		return ErrNotFound // as S3 answers
	case c.IfMatch != "" && c.IfMatch != old.etag:
		return ErrPrecondition
	}
	if m.objects == nil {
		m.objects = make(map[string]memoryObject)
	}
	m.objects[name] = o
	return nil
}

func (m *Memory) Get(ctx context.Context, name string, max int64) ([]byte, Object, error) {
	if err := m.begin(ctx, "get", name); err != nil {
		return nil, Object{}, err
	}
	m.mu.Lock()
	o, ok := m.objects[name]
	m.mu.Unlock()
	switch {
	case !ok:
		return nil, Object{}, fmt.Errorf("memory get: %w", ErrNotFound)
	case int64(len(o.data)) > max:
		return nil, Object{}, fmt.Errorf("memory get: %w", ErrTooLarge)
	}
	return bytes.Clone(o.data), o.describe(name), nil
}

func (o memoryObject) describe(name string) Object {
	return Object{Name: name, ETag: o.etag, Size: int64(len(o.data)), Modified: o.modified}
}

func (m *Memory) List(ctx context.Context, prefix string, each func(Object) error) error {
	if err := m.begin(ctx, "list", prefix); err != nil {
		return err
	}
	var found []Object
	m.mu.Lock()
	for name, o := range m.objects {
		if strings.HasPrefix(name, prefix) {
			found = append(found, o.describe(name))
		}
	}
	m.mu.Unlock()
	slices.SortFunc(found, func(a, b Object) int { return strings.Compare(a.Name, b.Name) })
	// Unlocked, so each may call the Store.
	for _, o := range found {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("memory list: %w", err)
		}
		if err := each(o); err != nil {
			return err
		}
	}
	return nil
}

func (m *Memory) Delete(ctx context.Context, name string) error {
	if err := m.begin(ctx, "delete", name); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.objects, name)
	m.mu.Unlock()
	return m.end("delete", name)
}
