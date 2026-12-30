package syncformat

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// HeadVersion is the head version this build reads and writes.
	HeadVersion = 1

	// maxHeadBytes bounds the unpacked head.
	maxHeadBytes = 64 << 20
	// maxFileBytes bounds every size in a head, so that sums of them cannot
	// overflow where a caller adds them up.
	maxFileBytes = 1 << 40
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

// Range is a run of bytes of one file.
type Range struct {
	File   int   `json:"file"` // index into Version.Files
	Offset int64 `json:"offset"`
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
	Options       []string  `json:"options,omitempty"`
	Owner         *PC       `json:"owner,omitempty"`
	PreviousOwner *PC       `json:"previous_owner,omitempty"`
	Seq           uint64    `json:"seq"`
	WriteID       string    `json:"write_id"`
	Written       time.Time `json:"written"`
	Current       *Version  `json:"current,omitempty"`
	// Pending is a version that is still being uploaded.
	Pending *Version  `json:"pending,omitempty"`
	Older   []Version `json:"older,omitempty"`
	Retired []Retired `json:"retired,omitempty"`
	Deleted bool      `json:"deleted,omitempty"`
}

// EncodeHead seals h. It refuses what DecodeHead would refuse, so that no head
// is stored that cannot be read again.
func EncodeHead(k Key, h Head) ([]byte, error) {
	if err := checkHead(h); err != nil {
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
	if h.Entry != entry {
		return Head{}, ErrWrongEntry
	}
	if err := checkHead(h); err != nil {
		return Head{}, err
	}
	return h, nil
}

func damaged(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrDamaged}, args...)...)
}

func checkHead(h Head) error {
	switch {
	case h.Version > HeadVersion:
		return ErrNewerFormat
	case h.Version != HeadVersion:
		return damaged("format version %d", h.Version)
	case !isHex(h.Entry, 64):
		return damaged("entry name %q", h.Entry)
	}
	if h.Rel != "" || !h.Deleted {
		if !validName(h.Rel) {
			return damaged("session file path %q", h.Rel)
		}
	}
	if h.Deleted && (h.Current != nil || h.Pending != nil || len(h.Older) > 0) {
		return damaged("a deleted session has content")
	}
	if h.Current != nil {
		if err := checkVersion(*h.Current, true); err != nil {
			return err
		}
	}
	if h.Pending != nil {
		if err := checkVersion(*h.Pending, false); err != nil {
			return err
		}
	}
	for _, v := range h.Older {
		if err := checkVersion(v, true); err != nil {
			return err
		}
	}
	for _, r := range h.Retired {
		// The name becomes part of the name of an object that is deleted.
		if !isHex(r.Name, 32) {
			return damaged("retired piece name %q", r.Name)
		}
	}
	return nil
}

// checkVersion checks one version. In a complete one the ranges cover every
// file exactly once; an unfinished upload can still have gaps.
func checkVersion(v Version, complete bool) error {
	if v.Reason != "" && v.Reason != "rewritten" && v.Reason != "conflict" {
		return damaged("version reason %q", v.Reason)
	}
	seen := make(map[string]bool, len(v.Files))
	for _, f := range v.Files {
		if !validName(f.Name) {
			return damaged("file name %q", f.Name)
		}
		// Windows and macOS would write two names that differ only in case
		// into one file.
		folded := strings.ToLower(strings.ToUpper(f.Name))
		if seen[folded] {
			return damaged("file %q is named twice", f.Name)
		}
		seen[folded] = true
		if f.Size < 0 || f.Size > maxFileBytes {
			return damaged("size of file %q", f.Name)
		}
		if !isHex(f.SHA256, 64) {
			return damaged("hash of file %q", f.Name)
		}
	}

	var ranges []Range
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
		var sum int64
		for _, r := range p.Ranges {
			if r.File < 0 || r.File >= len(v.Files) {
				return damaged("piece %q names file %d", p.Name, r.File)
			}
			// Subtractions, because a sum of two stored numbers can overflow.
			if r.Offset < 0 || r.Length <= 0 || r.Offset > v.Files[r.File].Size-r.Length {
				return damaged("piece %q has a range outside file %q", p.Name, v.Files[r.File].Name)
			}
			if r.Length > p.Size-sum {
				return damaged("piece %q is shorter than its ranges", p.Name)
			}
			sum += r.Length
			ranges = append(ranges, r)
		}
		if sum != p.Size {
			return damaged("piece %q is longer than its ranges", p.Name)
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

// validName accepts a relative, slash-separated path that stays in its
// directory and can be written on every system. The rules are the same on all
// of them, so that a head from Linux cannot carry a name that breaks Windows.
func validName(name string) bool {
	// JSON would replace bytes that are not UTF-8, and so change the name.
	if !utf8.ValidString(name) {
		return false
	}
	if strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || strings.ContainsRune(`\:*?"<>|`, r) }) {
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
		if err != nil || u.Hostname() == "" {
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
		path = path[:i]
	}
	// One letter is a Windows drive, and "::" names a remote helper.
	if len(host) < 2 || strings.ContainsAny(host, `/\?# `) || path == "" || strings.HasPrefix(path, ":") {
		return ""
	}
	return host + ":" + path
}
