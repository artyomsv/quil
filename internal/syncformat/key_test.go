package syncformat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"
)

// A fixed identity made from the bytes "CANARY-TEST-ONLY-NOT-A-REAL-KEY!".
const testIdentity = "AGE-SECRET-KEY-PQ-1GDQ5US2JTYK4G32N2SK57NJVTYK5UN6594QJ65J9G9XZ6J69TYSSYVWZ9F"

func newTestKey(t *testing.T) Key {
	t.Helper()
	k, err := NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	return k
}

func seal(t *testing.T, k Key, plain []byte) []byte {
	t.Helper()
	sealed, err := k.Seal(plain)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return sealed
}

func TestSealOpen_RoundTrip(t *testing.T) {
	k := newTestKey(t)
	big := bytes.Repeat([]byte("CANARY-0123456789\n"), (5<<20)/18+1)[:5<<20]
	for name, plain := range map[string][]byte{
		"empty":    {},
		"one byte": {'x'},
		"5 MB":     big,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := k.Open(seal(t, k, plain), 8<<20)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if !bytes.Equal(got, plain) {
				t.Errorf("got %d bytes, want the %d bytes that were sealed", len(got), len(plain))
			}
		})
	}
}

func TestSeal_SameInputDiffers(t *testing.T) {
	k := newTestKey(t)
	plain := []byte("CANARY-same-input")
	if bytes.Equal(seal(t, k, plain), seal(t, k, plain)) {
		t.Error("two seals of one input are equal")
	}
}

func TestOpen_WrongKey(t *testing.T) {
	sealed := seal(t, newTestKey(t), []byte("CANARY-wrong-key"))
	got, err := newTestKey(t).Open(sealed, 1<<20)
	if !errors.Is(err, ErrWrongKey) {
		t.Errorf("err = %v, want ErrWrongKey", err)
	}
	if got != nil {
		t.Errorf("got %d bytes with the wrong key", len(got))
	}
}

func TestOpen_ChangedByte(t *testing.T) {
	k := newTestKey(t)
	sealed := seal(t, k, []byte("CANARY-changed-byte, long enough to fill more than forty bytes"))
	for i := len(sealed) - 40; i < len(sealed); i++ {
		changed := bytes.Clone(sealed)
		changed[i] ^= 0x01
		got, err := k.Open(changed, 1<<20)
		if !errors.Is(err, ErrDamaged) {
			t.Errorf("byte %d changed: err = %v, want ErrDamaged", i, err)
		}
		if got != nil {
			t.Errorf("byte %d changed: got %d bytes", i, len(got))
		}
	}
	if _, err := k.Open([]byte("CANARY-not-sealed"), 1<<20); !errors.Is(err, ErrDamaged) {
		t.Errorf("not an age file: err = %v, want ErrDamaged", err)
	}
}

func TestOpen_StopsAtLimit(t *testing.T) {
	k := newTestKey(t)
	sealed := seal(t, k, make([]byte, 64<<20))
	got, err := k.Open(sealed, 1<<20)
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
	if got != nil {
		t.Errorf("got %d bytes over the limit", len(got))
	}

	exact := seal(t, k, []byte("12345"))
	if got, err := k.Open(exact, 5); err != nil || string(got) != "12345" {
		t.Errorf("at the limit: got %q, %v", got, err)
	}
	if _, err := k.Open(exact, 4); !errors.Is(err, ErrTooLarge) {
		t.Errorf("one byte over: err = %v, want ErrTooLarge", err)
	}
}

// rawFrame is a zstd frame made by hand: magic number, descriptor, a 128 KB
// window, then one last block that holds content as it is.
func rawFrame(content []byte) []byte {
	block := len(content)<<3 | 1
	frame := []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x38, byte(block), byte(block >> 8), byte(block >> 16)}
	return append(frame, content...)
}

// The provider can cut a stored piece anywhere. No cut may open.
func TestOpen_CutPiece(t *testing.T) {
	k := newTestKey(t)
	for name, plain := range map[string][]byte{
		"small": []byte("CANARY-cut"),
		"empty": {},
	} {
		t.Run(name, func(t *testing.T) {
			sealed := seal(t, k, plain)
			for n := range len(sealed) {
				if got, err := k.Open(sealed[:n], 1<<20); err == nil || got != nil {
					t.Fatalf("cut to %d of %d bytes: got %d bytes, nil=%t, err = %v",
						n, len(sealed), len(got), got == nil, err)
				}
			}
		})
	}
}

// The worst cut: the first zstd frame ends exactly where the first 64 KB age
// chunk ends, so what remains is a whole frame.
func TestOpen_CutAtChunkBorder(t *testing.T) {
	const chunk, tag = 64 << 10, 16
	k := newTestKey(t)
	first := rawFrame(make([]byte, chunk-len(rawFrame(nil))))
	second := rawFrame([]byte("x"))
	sealed := sealFrame(t, k, append(first, second...))

	got, err := k.Open(sealed, 1<<20)
	if err != nil || len(got) != chunk-len(rawFrame(nil))+1 {
		t.Fatalf("whole piece: got %d bytes, %v", len(got), err)
	}
	got, err = k.Open(sealed[:len(sealed)-len(second)-tag], 1<<20)
	if !errors.Is(err, ErrDamaged) || got != nil {
		t.Errorf("cut at the chunk border: got %d bytes, err = %v, want ErrDamaged", len(got), err)
	}
}

// Bytes after the frame show whether Open read past its limit.
func TestOpen_TrailingBytes(t *testing.T) {
	k := newTestKey(t)
	for name, tail := range map[string]string{"one byte": "?", "text": "CANARY-garbage"} {
		sealed := sealFrame(t, k, append(rawFrame(make([]byte, 100)), tail...))
		if _, err := k.Open(sealed, 10); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s, over the limit: err = %v, want ErrTooLarge", name, err)
		}
		for _, max := range []int64{100, 1 << 20} {
			if got, err := k.Open(sealed, max); !errors.Is(err, ErrDamaged) || got != nil {
				t.Errorf("%s, max %d: got %d bytes, err = %v, want ErrDamaged", name, max, len(got), err)
			}
		}
	}
	// Seal never writes an empty payload.
	if got, err := k.Open(sealFrame(t, k, nil), 1<<20); !errors.Is(err, ErrDamaged) || got != nil {
		t.Errorf("empty payload: got %d bytes, err = %v, want ErrDamaged", len(got), err)
	}
}

func TestOpen_LimitBounds(t *testing.T) {
	k := newTestKey(t)
	sealed := seal(t, k, []byte("12345"))
	if got, err := k.Open(sealed, math.MaxInt64); err != nil || string(got) != "12345" {
		t.Errorf("MaxInt64: got %q, %v", got, err)
	}
	if got, err := k.Open(sealed, -1); !errors.Is(err, errNegativeLimit) || got != nil {
		t.Errorf("-1: got %q, %v", got, err)
	}
}

func TestZeroKey_RevealPanics(t *testing.T) {
	defer func() {
		const want = "syncformat: Reveal called on a zero Key"
		if got := recover(); got != want {
			t.Errorf("recover() = %v, want %q", got, want)
		}
	}()
	text := (Key{}).Reveal()
	t.Errorf("Reveal = %q, want a panic", text)
}

func TestEntryName_StableAndSeparated(t *testing.T) {
	k, err := ParseKey(testIdentity)
	if err != nil {
		t.Fatalf("ParseKey: %v", err)
	}
	// Computed apart from this package. A change here orphans stored entries.
	const want = "690d0128ee690c9968dfa7131e566ad47f8df58e28e223141bf4a36a94e0204f"
	if got := k.EntryName("claude", "TEST-session"); got != want {
		t.Errorf("EntryName = %s, want %s", got, want)
	}
	if k.EntryName("a", "bc") == k.EntryName("ab", "c") {
		t.Error(`("a","bc") and ("ab","c") give one name`)
	}
	if newTestKey(t).EntryName("claude", "TEST-session") == want {
		t.Error("another key gives the same name")
	}
}

func TestParseKey_AcceptsPastedForms(t *testing.T) {
	forms := map[string]string{
		"as written":          testIdentity,
		"spaces around":       "  " + testIdentity + "  ",
		"line end":            testIdentity + "\r\n",
		"lower case":          strings.ToLower(testIdentity),
		"no-break spaces":     "\u00a0" + testIdentity + "\u00a0",
		"space inside":        testIdentity[:30] + " " + testIdentity[30:],
		"wrapped by terminal": testIdentity[:20] + "\r\n  " + testIdentity[20:50] + "\n" + testIdentity[50:],
	}
	for name, form := range forms {
		t.Run(name, func(t *testing.T) {
			k, err := ParseKey(form)
			if err != nil {
				t.Fatalf("ParseKey: %v", err)
			}
			if got := k.Reveal(); got != testIdentity {
				t.Errorf("Reveal = %s, want the test identity", got)
			}
		})
	}
}

// A valid key of the other age type, made from the same bytes. One key type
// only: a stored piece must never be sealed without the post-quantum part.
func TestParseKey_RefusesX25519(t *testing.T) {
	const x25519 = "AGE-SECRET-KEY-1GDQ5US2JTYK4G32N2SK57NJVTYK5UN6594QJ65J9G9XZ6J69TYSS7ZWRTP"
	if _, err := age.ParseX25519Identity(x25519); err != nil {
		t.Fatalf("the fixture is not a valid X25519 key: %v", err)
	}
	if _, err := ParseKey(x25519); !errors.Is(err, ErrBadKey) {
		t.Errorf("err = %v, want ErrBadKey", err)
	}
}

// sealFrame encrypts bytes that Seal would not produce.
func sealFrame(t *testing.T, k Key, frame []byte) []byte {
	t.Helper()
	var sealed bytes.Buffer
	w, err := age.Encrypt(&sealed, k.secret.identity.Recipient())
	if err != nil {
		t.Fatalf("age.Encrypt: %v", err)
	}
	if _, err := w.Write(frame); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return sealed.Bytes()
}

func TestOpen_RefusesLargeWindow(t *testing.T) {
	k := newTestKey(t)
	// A zstd frame by hand: magic number, descriptor, window size, then one
	// last raw block that holds "x". 0x80 asks for 64 MB, 0x88 for 128 MB.
	frame := func(window byte) []byte {
		return []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, window, 0x09, 0x00, 0x00, 'x'}
	}
	if got, err := k.Open(sealFrame(t, k, frame(0x80)), 1<<20); err != nil || string(got) != "x" {
		t.Fatalf("64 MB window: got %q, %v", got, err)
	}
	if _, err := k.Open(sealFrame(t, k, frame(0x88)), 1<<20); !errors.Is(err, ErrDamaged) {
		t.Errorf("128 MB window: err = %v, want ErrDamaged", err)
	}
}

func TestZeroKey_SealFails(t *testing.T) {
	if sealed, err := (Key{}).Seal([]byte("CANARY-zero-key")); !errors.Is(err, errNoKey) || sealed != nil {
		t.Errorf("Seal = %d bytes, %v", len(sealed), err)
	}
}

func TestZeroKey_OpenFails(t *testing.T) {
	sealed := seal(t, newTestKey(t), []byte("CANARY-zero-key"))
	if plain, err := (Key{}).Open(sealed, 1<<20); !errors.Is(err, errNoKey) || plain != nil {
		t.Errorf("Open = %d bytes, %v", len(plain), err)
	}
}

func TestZeroKey_EntryNamePanics(t *testing.T) {
	defer func() {
		const want = "syncformat: EntryName called on a zero Key"
		if got := recover(); got != want {
			t.Errorf("recover() = %v, want %q", got, want)
		}
	}()
	name := (Key{}).EntryName("claude", "TEST-session")
	t.Errorf("EntryName = %q, want a panic", name)
}

func TestKey_NeverPrintsItself(t *testing.T) {
	k, err := ParseKey(testIdentity)
	if err != nil {
		t.Fatalf("ParseKey: %v", err)
	}
	// The part after the prefix, in the letters that are secret.
	body := strings.ToLower(testIdentity[len("AGE-SECRET-KEY-PQ-1"):])
	check := func(name, out string) {
		t.Helper()
		if strings.Contains(strings.ToLower(out), body[:12]) {
			t.Errorf("%s shows the key: %s", name, out)
		}
	}

	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		out := fmt.Sprintf(verb, k)
		if out != "[recovery key]" {
			t.Errorf("Sprintf(%q) = %q", verb, out)
		}
		check(verb+" pointer", fmt.Sprintf(verb, &k))
		check(verb+" inside a struct", fmt.Sprintf(verb, struct{ key Key }{k}))
	}

	encoded, err := json.Marshal(k)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(encoded) != `"[recovery key]"` {
		t.Errorf("json.Marshal = %s", encoded)
	}

	// One character short, so it is refused and still holds nearly all the key.
	_, err = ParseKey(testIdentity[:len(testIdentity)-1])
	if !errors.Is(err, ErrBadKey) {
		t.Fatalf("err = %v, want ErrBadKey", err)
	}
	check("ParseKey error", err.Error())
}

func TestOpen_PlainAgeAndZstd(t *testing.T) {
	k := newTestKey(t)
	plain := []byte("CANARY-open-without-quil")
	identity, err := age.ParseHybridIdentity(k.Reveal())
	if err != nil {
		t.Fatalf("ParseHybridIdentity: %v", err)
	}
	decrypted, err := age.Decrypt(bytes.NewReader(seal(t, k, plain)), identity)
	if err != nil {
		t.Fatalf("age.Decrypt: %v", err)
	}
	unpacked, err := zstd.NewReader(decrypted)
	if err != nil {
		t.Fatalf("zstd.NewReader: %v", err)
	}
	defer unpacked.Close()
	got, err := io.ReadAll(unpacked)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Errorf("got %q, want %q", got, plain)
	}
}

func TestPieceName(t *testing.T) {
	name := PieceName()
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(name) {
		t.Errorf("PieceName = %q, want 32 hex characters", name)
	}
	if PieceName() == name {
		t.Error("two piece names are equal")
	}
}
