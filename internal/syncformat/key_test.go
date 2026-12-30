package syncformat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"
)

// A fixed identity made from the bytes "CANARY-TEST-ONLY-NOT-A-REAL-KEY!".
const testIdentity = "AGE-SECRET-KEY-1GDQ5US2JTYK4G32N2SK57NJVTYK5UN6594QJ65J9G9XZ6J69TYSS7ZWRTP"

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

func TestEntryName_StableAndSeparated(t *testing.T) {
	k, err := ParseKey(testIdentity)
	if err != nil {
		t.Fatalf("ParseKey: %v", err)
	}
	// Computed apart from this package. A change here orphans stored entries.
	const want = "a95b56fcb82eb4d052e5923576684fd379064995cf50e16d2d6196ff5afdf1fb"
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

func TestKey_NeverPrintsItself(t *testing.T) {
	k, err := ParseKey(testIdentity)
	if err != nil {
		t.Fatalf("ParseKey: %v", err)
	}
	// The part after the prefix, in the letters that are secret.
	body := strings.ToLower(testIdentity[len("AGE-SECRET-KEY-1"):])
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
	identity, err := age.ParseX25519Identity(k.Reveal())
	if err != nil {
		t.Fatalf("ParseX25519Identity: %v", err)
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
