// Package syncformat is the encrypted form of the sessions that Quil syncs
// between computers (docs/roadmap/session-sync.md, phase 2): the recovery key,
// the names of the entries and the sealed pieces.
//
// A sealed piece is plain age around plain zstd, so the user can open the data
// with those two tools and no Quil.
package syncformat

import (
	"bytes"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"unicode"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"
)

const (
	// entryNameInfo separates the name key from any other use of the identity.
	// Changing it renames every stored entry.
	entryNameInfo = "quil sync v1 entry names"
	// maxWindow bounds the memory that a piece from the storage can make the
	// decoder take.
	maxWindow = 64 << 20
	// redacted is what a Key prints in place of itself.
	redacted = "[recovery key]"
)

var (
	// ErrBadKey: the text is not a recovery key. It never carries the text.
	ErrBadKey = errors.New("this is not a recovery key")
	// ErrWrongKey: the piece was sealed with another key.
	ErrWrongKey = errors.New("this recovery key does not open the data")
	// ErrTooLarge: the piece unpacks to more than the caller accepts.
	ErrTooLarge = errors.New("the data is larger than allowed")
	// ErrDamaged: the piece cannot be decrypted or unpacked.
	ErrDamaged = errors.New("the data is damaged")

	// errNoKey: a zero Key, which only a programming mistake can produce.
	errNoKey = errors.New("no recovery key")
	// errNegativeLimit: also only a programming mistake.
	errNegativeLimit = errors.New("the size limit is negative")
)

// Key is the recovery key. Only Reveal returns its text, so that a log line or
// an error cannot leak it by accident.
//
// Its age recipient, the public key, is secret here too and must never be shown:
// age does not prove who wrote, so whoever has the recipient can make data that
// opens with this key.
type Key struct {
	// A pointer: fmt does not call String on an unexported field of another
	// struct, and there it prints a pointer as an address, not its contents.
	secret *secret
}

type secret struct {
	identity *age.HybridIdentity
	nameKey  []byte
}

// NewKey makes a random recovery key.
func NewKey() (Key, error) {
	// The post-quantum type: the data can stay for years on a storage that
	// someone else holds.
	identity, err := age.GenerateHybridIdentity()
	if err != nil {
		return Key{}, fmt.Errorf("make a recovery key: %w", err)
	}
	return newKey(identity)
}

// ParseKey reads a key as a person pastes it: any letter case, and spaces or
// line breaks anywhere, because a terminal can wrap a long line.
func ParseKey(s string) (Key, error) {
	text := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToUpper(r)
	}, s)
	identity, err := age.ParseHybridIdentity(text)
	if err != nil {
		// The library's message can quote parts of the input.
		return Key{}, ErrBadKey
	}
	return newKey(identity)
}

func newKey(identity *age.HybridIdentity) (Key, error) {
	nameKey, err := hkdf.Key(sha256.New, []byte(identity.String()), nil, entryNameInfo, sha256.Size)
	if err != nil {
		return Key{}, fmt.Errorf("derive the name key: %w", err)
	}
	return Key{secret: &secret{identity: identity, nameKey: nameKey}}, nil
}

// Reveal returns the text of the key, "AGE-SECRET-KEY-PQ-1…".
func (k Key) Reveal() string {
	// No error result: a stop is better than a user who writes down no key.
	if k.secret == nil {
		panic("syncformat: Reveal called on a zero Key")
	}
	return k.secret.identity.String()
}

// String hides the key from %v and %s.
func (k Key) String() string { return redacted }

// GoString hides the key from %#v.
func (k Key) GoString() string { return redacted }

// MarshalJSON hides the key from JSON.
func (k Key) MarshalJSON() ([]byte, error) { return json.Marshal(redacted) }

// EntryName is the stored name of a session. It is the same on every computer
// that holds the key, and tells the storage nothing about the session.
func (k Key) EntryName(agent, sessionID string) string {
	// No error result: a stop is better than a name made without the key.
	if k.secret == nil {
		panic("syncformat: EntryName called on a zero Key")
	}
	mac := hmac.New(sha256.New, k.secret.nameKey)
	// The zero byte keeps ("a", "bc") apart from ("ab", "c").
	mac.Write([]byte(agent + "\x00" + sessionID))
	return hex.EncodeToString(mac.Sum(nil))
}

// Seal compresses plain and encrypts it to the key.
func (k Key) Seal(plain []byte) ([]byte, error) {
	if k.secret == nil {
		return nil, errNoKey
	}
	packer, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, fmt.Errorf("compress: %w", err)
	}
	packed := packer.EncodeAll(plain, nil)

	var sealed bytes.Buffer
	w, err := age.Encrypt(&sealed, k.secret.identity.Recipient())
	if err != nil {
		return nil, fmt.Errorf("encrypt: %w", err)
	}
	_, writeErr := w.Write(packed)
	// Close writes the last chunk.
	if err := errors.Join(writeErr, w.Close()); err != nil {
		return nil, fmt.Errorf("encrypt: %w", err)
	}
	return sealed.Bytes(), nil
}

// Open reverses Seal. max limits the unpacked size, because a small piece can
// unpack to far more memory than the machine has.
func (k Key) Open(sealed []byte, max int64) ([]byte, error) {
	if k.secret == nil {
		return nil, errNoKey
	}
	if max < 0 {
		return nil, errNegativeLimit
	}
	decrypted, err := age.Decrypt(bytes.NewReader(sealed), k.secret.identity)
	if err != nil {
		var noMatch *age.NoIdentityMatchError
		if errors.As(err, &noMatch) {
			return nil, ErrWrongKey
		}
		return nil, ErrDamaged
	}
	// All of it before any unpacking. age reports a cut piece as an unexpected
	// end, and zstd takes that for an ordinary end when it comes where a frame
	// would start: the caller would get part of the data, or none, as success.
	packed, err := io.ReadAll(decrypted)
	// Seal writes a frame even for empty input, so nothing at all is damage.
	if err != nil || len(packed) == 0 {
		return nil, ErrDamaged
	}
	// Not a bytes.Buffer: for a small one the decoder unpacks everything at
	// once, before the limit below applies.
	unpacker, err := zstd.NewReader(bytes.NewReader(packed),
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxWindow(maxWindow))
	if err != nil {
		return nil, ErrDamaged
	}
	defer unpacker.Close()

	// One byte past the limit tells "exactly max" from "more than max".
	limit := max
	if limit < math.MaxInt64 {
		limit++
	}
	plain, err := io.ReadAll(io.LimitReader(unpacker, limit))
	if err != nil {
		return nil, ErrDamaged
	}
	if int64(len(plain)) > max {
		return nil, ErrTooLarge
	}
	return plain, nil
}

// PieceName is a random name for a stored piece: it says nothing about the
// contents, and two computers cannot pick the same one.
func PieceName() string {
	var b [16]byte
	// Since Go 1.24 Read cannot fail: it ends the program instead.
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
