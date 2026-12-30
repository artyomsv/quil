package objstore

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// panickyStore panics where its test says so.
type panickyStore struct {
	Memory
	panics func(op, name string, data []byte) bool
}

func (s *panickyStore) panicAt(op, name string, data []byte) {
	if s.panics(op, name, data) {
		panic("CANARY-PANIC-VALUE")
	}
}

func (s *panickyStore) Put(ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
	s.panicAt("put", name, data)
	return s.Memory.Put(ctx, name, data, c)
}

func (s *panickyStore) Delete(ctx context.Context, name string) error {
	s.panicAt("delete", name, nil)
	return s.Memory.Delete(ctx, name)
}

func wantPanicResult(t *testing.T, err error, step string) {
	t.Helper()
	var failed *ProbeError
	if !errors.As(err, &failed) || failed.Step != step || !errors.Is(err, errPanic) {
		t.Fatalf("Probe = %v, want the panic at step %q", err, step)
	}
	if text := err.Error(); strings.Contains(text, "CANARY") || !strings.Contains(text, "(string)") {
		t.Fatalf("the error must name the type and not the value: %s", text)
	}
}

// One writer of one race panics and every later race would pass: the test must
// fail all the same.
func TestProbe_APanickingWriterFailsTheTest(t *testing.T) {
	var done atomic.Bool
	s := &panickyStore{panics: func(op, _ string, data []byte) bool {
		return op == "put" && bytes.HasSuffix(data, []byte("writer 3")) && done.CompareAndSwap(false, true)
	}}
	wantPanicResult(t, probeErr(s), "accept only one of 8 writes at the same time")
}

// Every step passes, so only the cleanup's own goroutines meet the panic.
func TestProbe_APanickingCleanupFailsTheTest(t *testing.T) {
	s := &panickyStore{panics: func(op, name string, _ []byte) bool {
		return op == "delete" && strings.Contains(name, "/race-")
	}}
	wantPanicResult(t, probeErr(s), "cleanup")
}

// The log is where the panic's place is found, so it must have the stack and
// neither the value nor the text of an argument.
func TestProbe_APanicIsLoggedWithoutItsValue(t *testing.T) {
	var logged bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(prev) })
	s := &panickyStore{panics: func(op, name string, _ []byte) bool {
		return op == "delete" && strings.Contains(name, "/race-")
	}}
	wantPanicResult(t, probeErr(s), "cleanup")

	got := logged.String()
	if !strings.Contains(got, "panic (string)") || !strings.Contains(got, "panicAt") {
		t.Fatalf("the log has no type or no stack:\n%s", got)
	}
	// The value, and the object name that the panicking call was given.
	if strings.Contains(got, "CANARY") || strings.Contains(got, "v1/probe/") {
		t.Fatalf("the log quotes the panic or an argument:\n%s", got)
	}
}

// A client that is nil panics inside the library's GET, on openConns' own
// goroutines.
func TestS3_OpenConnsRecoversAPanic(t *testing.T) {
	s := &s3Store{bucket: "test-bucket", timeout: time.Second}
	err := s.openConns(context.Background(), "TEST-object", probeWriters)
	if !errors.Is(err, errPanic) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("openConns = %v", err)
	}
}

func probeErr(s Store) error {
	_, err := Probe(context.Background(), s)
	return err
}
