package syncformat

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	// HeadVersion is the head version this build reads and writes.
	HeadVersion = 1

	// DeadFile is the Range.File of bytes that no file of the version uses: an
	// old side file in a piece that is still needed for its other bytes.
	DeadFile = -1

	// maxHeadBytes bounds the unpacked head.
	maxHeadBytes = 64 << 20
	// maxFileBytes bounds every size in a head, so that sums of them cannot
	// overflow where a caller adds them up.
	maxFileBytes = 1 << 40
	// maxQuoted bounds a stored value in an error text, in characters.
	maxQuoted = 80
	// transcriptName is the session file itself. It repeats
	// archive.TranscriptName, so that this package takes in no disk code.
	transcriptName = "session.jsonl"
)

var (
	// ErrNewerFormat: a newer Quil wrote the head, and it is never guessed at.
	ErrNewerFormat = errors.New("a newer version of Quil stored this session")
	// ErrWrongEntry: the head is of another entry than the one it is stored
	// under, so the storage moved or renamed it.
	ErrWrongEntry = errors.New("the stored data belongs to another session")
)

// PC is a computer that owns, or owned, a session.
type PC struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Range is a run of bytes of one file, or of dead bytes.
type Range struct {
	File   int   `json:"file"`   // index into Version.Files, or DeadFile
	Offset int64 `json:"offset"` // in the file; 0 for dead bytes
	Length int64 `json:"length"`
}

// Piece is one sealed object. Its plain bytes are its ranges in order.
type Piece struct {
	Name   string  `json:"name"`
	SHA256 string  `json:"sha256"`
	Size   int64   `json:"size"`
	Ranges []Range `json:"ranges"`
}

// File is one file of a session. Name is slash-separated and relative.
type File struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Version is the content of a session at one time.
type Version struct {
	Time   time.Time `json:"time"`
	Reason string    `json:"reason,omitempty"` // "", "rewritten" or "conflict"
	Files  []File    `json:"files"`
	Pieces []Piece   `json:"pieces"`
}

// Retired is a piece that no version uses any more, and that is to be deleted.
type Retired struct {
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

// Head is the manifest of one stored session.
//
// Every field that is added here, or in a type used here, raises HeadVersion.
// An older Quil that saves would erase a field it does not know, and then
// delete the pieces that only this field names. So it must refuse the head.
type Head struct {
	Version      int    `json:"version"`
	Entry        string `json:"entry"`
	Agent        string `json:"agent"`
	SessionID    string `json:"session_id"`
	AgentVersion string `json:"agent_version,omitempty"`
	Title        string `json:"title,omitempty"`
	LastPrompt   string `json:"last_prompt,omitempty"`
	PaneName     string `json:"pane_name,omitempty"`
	TabName      string `json:"tab_name,omitempty"`
	Note         string `json:"note,omitempty"`
	CWD          string `json:"cwd,omitempty"`
	OS           string `json:"os,omitempty"`
	Branch       string `json:"branch,omitempty"`
	Repo         string `json:"repo,omitempty"`
	// Rel is the slash-separated path of the session file inside the agent's
	// session directory.
	Rel    string `json:"rel,omitempty"`
	Plugin string `json:"plugin,omitempty"`
	// Options are the names of the plugin options that were on, never raw
	// arguments.
	Options       []string `json:"options,omitempty"`
	Owner         *PC      `json:"owner,omitempty"`
	PreviousOwner *PC      `json:"previous_owner,omitempty"`
	Seq           uint64   `json:"seq"`
	WriteID       string   `json:"write_id"`
	// WrittenBy is the PC id of the writer. It can differ from Owner: a PC that
	// could not open a session gives it back.
	WrittenBy string    `json:"written_by"`
	Written   time.Time `json:"written"`
	Current   *Version  `json:"current,omitempty"`
	// Pending is a version that is still being uploaded.
	Pending *Version  `json:"pending,omitempty"`
	Older   []Version `json:"older,omitempty"`
	Retired []Retired `json:"retired,omitempty"`
	Deleted bool      `json:"deleted,omitempty"`
}

// EncodeHead seals h. It refuses what DecodeHead would refuse, so that no head
// is stored that cannot be read again. It cleans Repo and a deleted head itself,
// so that no caller can store credentials, or keep the text of a session that
// the user deleted, by forgetting to.
func EncodeHead(k Key, h Head) ([]byte, error) {
	// EntryName stops the program on a zero Key.
	if k.secret == nil {
		return nil, errNoKey
	}
	if h.Deleted {
		h = tombstone(h)
	}
	h.Repo = CleanRepoURL(h.Repo)
	// JSON replaces bytes that are not UTF-8. In the text that is only shown
	// that is harmless, but a changed folder is another folder: with none, the
	// user selects one.
	if !utf8.ValidString(h.CWD) {
		h.CWD = ""
	}
	if err := checkHead(k, h); err != nil {
		return nil, err
	}
	plain, err := json.Marshal(h)
	if err != nil {
		return nil, fmt.Errorf("encode the session head: %w", err)
	}
	if len(plain) > maxHeadBytes {
		return nil, ErrTooLarge
	}
	return k.Seal(plain)
}

// tombstone is what stays of a deleted head. It names what is kept, so that a
// field added later is dropped until someone decides otherwise. The versions are
// kept for checkHead, which refuses them.
func tombstone(h Head) Head {
	return Head{
		Version: h.Version, Entry: h.Entry, Agent: h.Agent, SessionID: h.SessionID,
		Owner: h.Owner, PreviousOwner: h.PreviousOwner,
		Seq: h.Seq, WriteID: h.WriteID, WrittenBy: h.WrittenBy, Written: h.Written,
		Current: h.Current, Pending: h.Pending, Older: h.Older,
		Retired: h.Retired, Deleted: h.Deleted,
	}
}

// DecodeHead opens the head that is stored under the name entry. The storage is
// not trusted: everything that a caller later uses as a path, an object name or
// an offset is checked here.
func DecodeHead(k Key, entry string, sealed []byte) (Head, error) {
	plain, err := k.Open(sealed, maxHeadBytes)
	if err != nil {
		return Head{}, err
	}
	// The version first and alone: a newer format can change the type of any
	// other field, and must not be reported as damage.
	var format struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(plain, &format); err != nil {
		return Head{}, ErrDamaged
	}
	if format.Version > HeadVersion {
		return Head{}, ErrNewerFormat
	}
	var h Head
	if err := json.Unmarshal(plain, &h); err != nil {
		return Head{}, ErrDamaged
	}
	// Once more, and only for unknown fields: the library has no error type for
	// them, so in one pass they could not be told from damage.
	strict := json.NewDecoder(bytes.NewReader(plain))
	strict.DisallowUnknownFields()
	if err := strict.Decode(new(Head)); err != nil {
		return Head{}, ErrNewerFormat
	}
	if h.Entry != entry {
		return Head{}, ErrWrongEntry
	}
	if err := checkHead(k, h); err != nil {
		return Head{}, err
	}
	return h, nil
}

// damaged says what is wrong with a head. The values come from the storage and
// can be of any length, so they are cut here.
func damaged(format string, args ...any) error {
	for i, arg := range args {
		if s, ok := arg.(string); ok {
			args[i] = shorten(s)
		}
	}
	return fmt.Errorf("%w: "+format, append([]any{ErrDamaged}, args...)...)
}

func shorten(s string) string {
	n := 0
	for i := range s {
		if n == maxQuoted {
			return s[:i] + "…"
		}
		n++
	}
	return s
}

func checkHead(k Key, h Head) error {
	switch {
	case h.Version > HeadVersion:
		return ErrNewerFormat
	case h.Version != HeadVersion:
		return damaged("format version %d", h.Version)
	// JSON would change bytes that are not UTF-8, and the head would then not
	// match its entry name.
	case h.Agent == "" || !utf8.ValidString(h.Agent):
		return damaged("agent %q", h.Agent)
	case h.SessionID == "" || !utf8.ValidString(h.SessionID):
		return damaged("session id %q", h.SessionID)
	// Without it, a PC that gets a session back cannot tell that from another PC
	// with the same id.
	case h.WrittenBy == "" || !utf8.ValidString(h.WrittenBy):
		return damaged("writer %q", h.WrittenBy)
	// A head moved to another name, or one that claims another session.
	case h.Entry != k.EntryName(h.Agent, h.SessionID):
		return ErrWrongEntry
	}
	if h.Rel != "" || !h.Deleted {
		if !validName(h.Rel) {
			return damaged("session file path %q", h.Rel)
		}
	}
	if h.Deleted && (h.Current != nil || h.Pending != nil || len(h.Older) > 0) {
		return damaged("a deleted session has content")
	}
	if !h.Deleted && h.Current == nil && h.Pending == nil {
		return damaged("a session has no content")
	}
	used := map[string]Piece{} // every piece of every version, by name
	if h.Current != nil {
		if err := checkComplete(*h.Current, used); err != nil {
			return err
		}
	}
	if h.Pending != nil {
		if err := checkVersion(*h.Pending, false, used); err != nil {
			return err
		}
	}
	for _, v := range h.Older {
		if err := checkComplete(v, used); err != nil {
			return err
		}
	}
	retired := make(map[string]bool, len(h.Retired))
	for _, r := range h.Retired {
		// The name becomes part of the name of an object that is deleted.
		if !isHex(r.Name, 32) {
			return damaged("retired piece name %q", r.Name)
		}
		if retired[r.Name] {
			return damaged("piece %q is retired twice", r.Name)
		}
		retired[r.Name] = true
		if _, ok := used[r.Name]; ok {
			return damaged("piece %q is retired and still used", r.Name)
		}
	}
	return nil
}

// checkComplete checks a version that can be opened: phase 1 refuses an entry
// without the session file.
func checkComplete(v Version, used map[string]Piece) error {
	if !slices.ContainsFunc(v.Files, func(f File) bool { return f.Name == transcriptName }) {
		return damaged("a version has no session file")
	}
	return checkVersion(v, true, used)
}

// checkVersion checks one version. In a complete one the ranges cover every
// file exactly once; an unfinished upload can still have gaps. Dead bytes count
// for the size of their piece only.
// used collects the pieces of the versions checked so far.
func checkVersion(v Version, complete bool, used map[string]Piece) error {
	if v.Reason != "" && v.Reason != "rewritten" && v.Reason != "conflict" {
		return damaged("version reason %q", v.Reason)
	}
	keys := make([]string, 0, len(v.Files))
	for _, f := range v.Files {
		if !validName(f.Name) {
			return damaged("file name %q", f.Name)
		}
		keys = append(keys, nameKey(f.Name))
		if f.Size < 0 || f.Size > maxFileBytes {
			return damaged("size of file %q", f.Name)
		}
		if !isHex(f.SHA256, 64) {
			return damaged("hash of file %q", f.Name)
		}
	}

	slices.Sort(keys)
	for i := 1; i < len(keys); i++ {
		rest, ok := strings.CutPrefix(keys[i], keys[i-1])
		if ok && (rest == "" || rest[0] == 0) {
			return damaged("%q is named twice, or is a file and a folder", strings.ReplaceAll(keys[i-1], "\x00", "/"))
		}
	}

	var ranges []Range
	inVersion := make(map[string]bool, len(v.Pieces))
	for _, p := range v.Pieces {
		if !isHex(p.Name, 32) {
			return damaged("piece name %q", p.Name)
		}
		if !isHex(p.SHA256, 64) {
			return damaged("hash of piece %q", p.Name)
		}
		if p.Size < 0 || p.Size > maxFileBytes {
			return damaged("size of piece %q", p.Name)
		}
		if inVersion[p.Name] {
			return damaged("piece %q is listed twice", p.Name)
		}
		inVersion[p.Name] = true
		// Versions can share a piece: it is one stored object.
		if first, ok := used[p.Name]; ok && (first.SHA256 != p.SHA256 || first.Size != p.Size) {
			return damaged("piece %q differs between versions", p.Name)
		}
		used[p.Name] = p
		var sum int64
		live := false
		for _, r := range p.Ranges {
			dead := r.File == DeadFile
			// Subtractions below, because a sum of two stored numbers can overflow.
			switch {
			case dead:
				if r.Offset != 0 || r.Length <= 0 {
					return damaged("piece %q has a bad range of dead bytes", p.Name)
				}
			case r.File < 0 || r.File >= len(v.Files):
				return damaged("piece %q names file %d", p.Name, r.File)
			case r.Offset < 0 || r.Length <= 0 || r.Offset > v.Files[r.File].Size-r.Length:
				return damaged("piece %q has a range outside file %q", p.Name, v.Files[r.File].Name)
			}
			if r.Length > p.Size-sum {
				return damaged("piece %q is shorter than its ranges", p.Name)
			}
			sum += r.Length
			if !dead {
				live = true
				ranges = append(ranges, r)
			}
		}
		if sum != p.Size {
			return damaged("piece %q is longer than its ranges", p.Name)
		}
		// Such a piece belongs in Retired: here it would never be deleted.
		if !live {
			return damaged("piece %q holds nothing that its version uses", p.Name)
		}
	}

	// Sorted, so that one pass finds every overlap and gap: a hostile head can
	// hold too many ranges to compare each with each.
	slices.SortFunc(ranges, func(a, b Range) int {
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Offset, b.Offset))
	})
	next := 0 // the first range of the file in turn
	for i, f := range v.Files {
		var end int64
		for ; next < len(ranges) && ranges[next].File == i; next++ {
			r := ranges[next]
			if r.Offset < end {
				return damaged("ranges of file %q overlap", f.Name)
			}
			if complete && r.Offset > end {
				return damaged("ranges of file %q leave a gap", f.Name)
			}
			end = r.Offset + r.Length
		}
		if complete && end != f.Size {
			return damaged("ranges of file %q stop short", f.Name)
		}
	}
	return nil
}

// isHex reports whether s is n lower-case hex characters.
func isHex(s string, n int) bool {
	return len(s) == n && strings.Trim(s, "0123456789abcdef") == ""
}

// nameKey is the same for two names that are one file on some computer. Windows
// and macOS ignore case, and macOS also takes the composed and the decomposed
// form of a letter, such as é, for one. The case of a letter can change whether
// it composes with the mark after it, in both directions, so the form is made
// before and after the case.
//
// No name holds a zero byte, and as the separator it sorts a folder right after
// a file of the same name.
func nameKey(name string) string {
	folded := norm.NFC.String(strings.ToLower(strings.ToUpper(norm.NFC.String(name))))
	return strings.ReplaceAll(folded, "/", "\x00")
}

// validName accepts a relative, slash-separated path that stays in its
// directory on every system, so that a head from Linux cannot reach outside it
// on Windows. The characters < > " | ? * are accepted: they lead nowhere else,
// Windows only fails to create such a file, and to refuse them would stop every
// save of a Linux session that has one.
func validName(name string) bool {
	// JSON would replace bytes that are not UTF-8, and so change the name.
	if !utf8.ValidString(name) {
		return false
	}
	if strings.ContainsFunc(name, func(r rune) bool { return r == '\\' || r == ':' || unicode.IsControl(r) }) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		// The suffix rule also refuses "." and "..". Windows drops a final dot
		// or space, which turns one name into another.
		if part == "" || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") || isDevice(part) {
			return false
		}
	}
	return true
}

// isDevice reports whether Windows reads part as a device, not as a file. An
// extension does not change that: "NUL.txt" is the null device.
func isDevice(part string) bool {
	base, _, _ := strings.Cut(part, ".")
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	port, ok := strings.CutPrefix(base, "COM")
	if !ok {
		port, ok = strings.CutPrefix(base, "LPT")
	}
	// The superscript digits count as port numbers too.
	return ok && utf8.RuneCountInString(port) == 1 && strings.ContainsAny(port, "0123456789¹²³")
}

// CleanRepoURL returns the address of a repository without user, password,
// query or fragment, or "" when it cannot be read. When it is not certain where
// the credentials end, the answer is "": the result is stored for good.
func CleanRepoURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		// Without a scheme the result has no "://" and reads differently the
		// next time.
		if err != nil || u.Scheme == "" || u.Hostname() == "" {
			return ""
		}
		// A "/", "?" or "#" in a password ends the host early, and the rest of
		// the password and the "@" land behind it.
		if strings.Contains(u.Path+u.RawQuery+u.Fragment, "@") {
			return ""
		}
		u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
		return u.String()
	}

	// The short ssh form, "[user@]host:path".
	host, path, found := strings.Cut(raw, ":")
	// An "@" in the path means that the colon was inside "user:password@".
	if !found || strings.Contains(path, "@") {
		return ""
	}
	host = host[strings.LastIndex(host, "@")+1:]
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = strings.TrimRightFunc(path[:i], unicode.IsSpace)
	}
	// One letter is a Windows drive, and "::" names a remote helper.
	if len(host) < 2 || strings.ContainsAny(host, `/\?#`) || strings.ContainsFunc(host, unicode.IsSpace) || path == "" || strings.HasPrefix(path, ":") {
		return ""
	}
	return host + ":" + path
}
