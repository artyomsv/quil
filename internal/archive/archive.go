// Package archive keeps closed agent sessions on disk so they can be opened
// again later (docs/roadmap/session-sync.md, phase 1).
//
// An archive entry is one directory:
//
//	<root>/<pane id>/entry.json     the manifest
//	<root>/<pane id>/files/<name>   the agent's own session files
//
// It is written under a temporary name and renamed into place, so an entry is
// complete or absent. Every copy is read back and compared before Put reports
// success, because the caller deletes the originals next: after that the
// archive is the only copy of the conversation.
//
// The package knows nothing about panes, agents or IPC. The daemon describes
// what to store and decides when the originals may go.
package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/artyomsv/quil/internal/atomicfile"
)

const (
	// FormatVersion is the manifest version this build writes. A newer one is
	// reported as unreadable, never guessed at.
	FormatVersion = 1

	// TranscriptName is the stored name of the session file itself.
	TranscriptName = "session.jsonl"
	// HistoryName is the stored name of the pane's input history (Quil's own).
	HistoryName = "history.jsonl"
	// sidecarPrefix holds the files of the directory an agent keeps beside its
	// session file (Claude Code: "<session id>/").
	sidecarPrefix = "session/"

	manifestName = "entry.json"
	filesDir     = "files"
	tempPrefix   = ".tmp-"
	// maxManifestBytes bounds a manifest read; a real one is a few KB.
	maxManifestBytes = 4 << 20
	// staleTempAge is when a temporary directory counts as a crash leftover.
	staleTempAge = 24 * time.Hour
)

var (
	// ErrChanged: an original was written to while it was being copied.
	ErrChanged = errors.New("the session file changed while it was being archived")
	// ErrConflict: a different file already exists where a restore would write.
	ErrConflict = errors.New("a different file already exists there")
	// ErrNotFound: no readable entry has that id.
	ErrNotFound = errors.New("no such archived session")
)

var entryIDRe = regexp.MustCompile(`^pane-[0-9a-f]{8}$`)

// File is one stored file. Name is slash-separated and relative.
type File struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	SHA256  string    `json:"sha256"`
	ModTime time.Time `json:"mod_time"`
}

// Entry is the manifest.
type Entry struct {
	Version   int    `json:"version"`
	ID        string `json:"id"`
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	// Transcript is the absolute path the session file was archived from.
	Transcript string    `json:"transcript"`
	Title      string    `json:"title,omitempty"`
	LastPrompt string    `json:"last_prompt,omitempty"`
	Name       string    `json:"name,omitempty"`
	CWD        string    `json:"cwd"`
	Branch     string    `json:"branch,omitempty"`
	Archived   time.Time `json:"archived"`
	// Pane is the pane exactly as the workspace snapshot writes it, so a
	// restore reads it with the same code a daemon restart does.
	Pane  json.RawMessage `json:"pane"`
	Files []File          `json:"files"`
}

// Size is the total size of the stored files.
func (e Entry) Size() int64 {
	var n int64
	for _, f := range e.Files {
		n += f.Size
	}
	return n
}

// Source is one original file and the name it is stored under.
type Source struct {
	Path string
	Name string
}

// Sources lists what belongs to one session: the transcript, and the regular
// files of the directory beside it that carries the same name without
// ".jsonl". A missing directory is ordinary. A link in it is left out, and so
// is never deleted either.
func Sources(transcript string) ([]Source, error) {
	fi, err := os.Lstat(transcript)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", transcript)
	}
	out := []Source{{Path: transcript, Name: TranscriptName}}
	dir := sidecarDir(transcript)
	if dir == "" {
		return out, nil
	}
	if fi, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return out, nil
	}
	err = filepath.WalkDir(dir, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !de.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		out = append(out, Source{Path: p, Name: sidecarPrefix + filepath.ToSlash(rel)})
		return nil
	})
	return out, err
}

func sidecarDir(transcript string) string {
	dir, ok := strings.CutSuffix(transcript, ".jsonl")
	if !ok {
		return ""
	}
	return dir
}

// Store is an archive on the local disk.
type Store struct{ root string }

// NewStore returns the archive rooted at dir. The directory is created by the
// first Put.
func NewStore(dir string) *Store { return &Store{root: dir} }

// Put copies the sources and writes the entry, then reads every copy back.
// The returned entry carries the file list. An entry already stored under the
// same id is replaced only once the new one is complete.
func (s *Store) Put(e Entry, sources []Source) (Entry, error) {
	if !entryIDRe.MatchString(e.ID) {
		return Entry{}, fmt.Errorf("invalid archive id %q", e.ID)
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return Entry{}, err
	}
	s.sweepTemp()
	tmp, err := os.MkdirTemp(s.root, tempPrefix+e.ID+"-")
	if err != nil {
		return Entry{}, err
	}
	defer os.RemoveAll(tmp) // a no-op once the directory was renamed away

	e.Version = FormatVersion
	e.Files = nil
	for _, src := range sources {
		f, err := storeFile(tmp, src)
		if err != nil {
			return Entry{}, fmt.Errorf("archive %s: %w", src.Path, err)
		}
		e.Files = append(e.Files, f)
	}
	data, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return Entry{}, err
	}
	if err := atomicfile.Write(filepath.Join(tmp, manifestName), data); err != nil {
		return Entry{}, err
	}
	if _, err := readManifest(tmp, e.ID); err != nil {
		return Entry{}, fmt.Errorf("verify archive: %w", err)
	}

	final := filepath.Join(s.root, e.ID)
	old := ""
	if _, err := os.Lstat(final); err == nil {
		old = tmp + "-old"
		if err := os.Rename(final, old); err != nil {
			return Entry{}, err
		}
	}
	if err := os.Rename(tmp, final); err != nil {
		if old != "" {
			_ = os.Rename(old, final)
		}
		return Entry{}, err
	}
	if old != "" {
		_ = os.RemoveAll(old)
	}
	return e, nil
}

// storeFile copies one source under dir, syncs it, reads it back, and checks
// that the original did not move meanwhile.
func storeFile(dir string, src Source) (File, error) {
	if err := checkName(src.Name); err != nil {
		return File{}, err
	}
	before, err := os.Lstat(src.Path)
	if err != nil {
		return File{}, err
	}
	if !before.Mode().IsRegular() {
		return File{}, errors.New("not a regular file")
	}
	dst := filepath.Join(dir, filesDir, filepath.FromSlash(src.Name))
	size, sum, err := copyFile(src.Path, dst)
	if err != nil {
		return File{}, err
	}
	gotSize, gotSum, err := hashFile(dst)
	if err != nil {
		return File{}, fmt.Errorf("verify: %w", err)
	}
	if gotSize != size || gotSum != sum {
		return File{}, errors.New("verify: the copy differs from what was read")
	}
	f := File{Name: src.Name, Size: size, SHA256: sum, ModTime: before.ModTime()}
	if !unchanged(src.Path, f) {
		return File{}, ErrChanged
	}
	return f, nil
}

// unchanged reports whether path is still the file f was copied from.
func unchanged(path string, f File) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Size() == f.Size && fi.ModTime().Equal(f.ModTime)
}

// Unchanged returns ErrChanged when any original differs from its stored copy
// by size or time.
func Unchanged(e Entry, sources []Source) error {
	byName := make(map[string]File, len(e.Files))
	for _, f := range e.Files {
		byName[f.Name] = f
	}
	for _, src := range sources {
		f, ok := byName[src.Name]
		if !ok || !unchanged(src.Path, f) {
			return ErrChanged
		}
	}
	return nil
}

// RemoveOriginals deletes the archived originals. A file that changed since it
// was copied is kept and reported, and a directory goes only once it is empty.
func RemoveOriginals(e Entry, sources []Source) error {
	var errs []error
	dirs := map[string]bool{}
	for _, src := range sources {
		if err := Unchanged(e, []Source{src}); err != nil {
			errs = append(errs, fmt.Errorf("kept %s: %w", src.Path, err))
			continue
		}
		if err := os.Remove(src.Path); err != nil {
			errs = append(errs, err)
			continue
		}
		if rel, ok := strings.CutPrefix(src.Name, sidecarPrefix); ok {
			// Every level from the file up to the sidecar directory itself.
			d := filepath.Dir(src.Path)
			for range strings.Count(rel, "/") + 1 {
				dirs[d] = true
				d = filepath.Dir(d)
			}
		}
	}
	ordered := make([]string, 0, len(dirs))
	for d := range dirs {
		ordered = append(ordered, d)
	}
	sort.Slice(ordered, func(i, j int) bool { return len(ordered[i]) > len(ordered[j]) })
	for _, d := range ordered {
		_ = os.Remove(d) // fails on a directory that still holds something
	}
	return errors.Join(errs...)
}

// List returns the readable entries, newest first, and how many directories
// could not be read (damaged, or written by a newer version).
func (s *Store) List() (entries []Entry, unreadable int, err error) {
	des, err := os.ReadDir(s.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	for _, de := range des {
		if !de.IsDir() || !entryIDRe.MatchString(de.Name()) {
			continue
		}
		e, err := readManifest(filepath.Join(s.root, de.Name()), de.Name())
		if err != nil {
			unreadable++
			continue
		}
		entries = append(entries, e)
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Archived.After(entries[j].Archived) })
	return entries, unreadable, nil
}

// Get returns one entry.
func (s *Store) Get(id string) (Entry, error) {
	if !entryIDRe.MatchString(id) {
		return Entry{}, ErrNotFound
	}
	e, err := readManifest(filepath.Join(s.root, id), id)
	if errors.Is(err, fs.ErrNotExist) {
		return Entry{}, ErrNotFound
	}
	return e, err
}

// Remove deletes one entry. The rename first means a half-deleted entry is
// never listed.
func (s *Store) Remove(id string) error {
	if !entryIDRe.MatchString(id) {
		return ErrNotFound
	}
	gone := filepath.Join(s.root, fmt.Sprintf("%s%s-%d-del", tempPrefix, id, time.Now().UnixNano()))
	if err := os.Rename(filepath.Join(s.root, id), gone); errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	return os.RemoveAll(gone)
}

// Extract writes the entry's files back: the session file at transcript, its
// directory beside it, and the input history at history.
//
// A file already there with the same content is kept: a restore interrupted
// half way can run again. A different one is ErrConflict, and nothing is
// written. A failure removes what this call wrote. The entry stays in the
// archive; the caller removes it once the session is open.
func (s *Store) Extract(e Entry, transcript, history string) error {
	type job struct {
		f        File
		src, dst string
	}
	var jobs []job
	for _, f := range e.Files {
		if err := checkName(f.Name); err != nil {
			return err
		}
		var dst string
		if rel, ok := strings.CutPrefix(f.Name, sidecarPrefix); ok {
			dir := sidecarDir(transcript)
			if dir == "" {
				return fmt.Errorf("session file %q has no .jsonl name", transcript)
			}
			dst = filepath.Join(dir, filepath.FromSlash(rel))
		} else if f.Name == TranscriptName {
			dst = transcript
		} else if f.Name == HistoryName {
			dst = history
		} else {
			return fmt.Errorf("unknown archived file %q", f.Name)
		}
		if _, err := os.Lstat(dst); err == nil {
			size, sum, err := hashFile(dst)
			if err != nil {
				return err
			}
			if size != f.Size || sum != f.SHA256 {
				return fmt.Errorf("%s: %w", dst, ErrConflict)
			}
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		jobs = append(jobs, job{f: f, dst: dst,
			src: filepath.Join(s.root, e.ID, filesDir, filepath.FromSlash(f.Name))})
	}
	var written []string
	for _, j := range jobs {
		// Copied under a temporary name beside the target, so an agent never
		// sees half a session file.
		tmp := j.dst + ".quil-restore.tmp"
		_ = os.Remove(tmp)
		size, sum, err := copyFile(j.src, tmp)
		if err == nil && (size != j.f.Size || sum != j.f.SHA256) {
			err = fmt.Errorf("archived file %s is damaged", j.f.Name)
		}
		if err == nil {
			err = os.Rename(tmp, j.dst)
		}
		if err != nil {
			_ = os.Remove(tmp)
			for _, w := range written {
				_ = os.Remove(w)
			}
			return err
		}
		written = append(written, j.dst)
	}
	return nil
}

// sweepTemp removes what a crash left behind. A leftover "-old" is a complete
// previous entry whose replacement never landed, so it is put back instead.
func (s *Store) sweepTemp() {
	des, err := os.ReadDir(s.root)
	if err != nil {
		return
	}
	for _, de := range des {
		if !strings.HasPrefix(de.Name(), tempPrefix) {
			continue
		}
		p := filepath.Join(s.root, de.Name())
		if strings.HasSuffix(de.Name(), "-old") {
			id := strings.TrimPrefix(de.Name(), tempPrefix)
			if len(id) > len("pane-00000000") {
				id = id[:len("pane-00000000")]
			}
			final := filepath.Join(s.root, id)
			if _, err := os.Lstat(final); entryIDRe.MatchString(id) && errors.Is(err, fs.ErrNotExist) {
				_ = os.Rename(p, final)
				continue
			}
		}
		if fi, err := de.Info(); err == nil && time.Since(fi.ModTime()) > staleTempAge {
			_ = os.RemoveAll(p)
		}
	}
}

func readManifest(dir, id string) (Entry, error) {
	f, err := os.Open(filepath.Join(dir, manifestName))
	if err != nil {
		return Entry{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
	if err != nil {
		return Entry{}, err
	}
	if len(data) > maxManifestBytes {
		return Entry{}, errors.New("manifest is too large")
	}
	var e Entry
	if err := json.Unmarshal(data, &e); err != nil {
		return Entry{}, err
	}
	if e.Version != FormatVersion {
		return Entry{}, fmt.Errorf("archive format %d is not supported", e.Version)
	}
	if e.ID != id {
		return Entry{}, fmt.Errorf("manifest names %q, not %q", e.ID, id)
	}
	for _, f := range e.Files {
		if err := checkName(f.Name); err != nil {
			return Entry{}, err
		}
	}
	return e, nil
}

// checkName refuses a stored name that could leave its directory on any
// platform: absolute, "..", a drive or a backslash.
func checkName(name string) error {
	if strings.ContainsAny(name, "\\:\x00") || !filepath.IsLocal(filepath.FromSlash(name)) {
		return fmt.Errorf("invalid archived file name %q", name)
	}
	return nil
}

// copyFile writes src to dst (0600, parents 0700), syncs it, and returns what
// was read. dst must not exist.
func copyFile(src, dst string) (size int64, sum string, err error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, "", err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return 0, "", err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, "", err
	}
	h := sha256.New()
	size, err = io.Copy(io.MultiWriter(out, h), in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return size, hex.EncodeToString(h.Sum(nil)), err
}

func hashFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return n, hex.EncodeToString(h.Sum(nil)), err
}
