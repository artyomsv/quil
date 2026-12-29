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
// The originals and the restore targets are named as a Place: a directory the
// agent owns and a path inside it. Every access goes through os.Root, so a
// link inside that directory cannot send a read, a write or a delete out of it.
//
// The package knows nothing about panes, agents or IPC. The daemon describes
// what to store and decides when the originals may go.
package archive

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/artyomsv/quil/internal/fsync"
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
	oldSuffix    = "-old"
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
	// ErrMissing: a restored file went away while the others were written.
	ErrMissing = errors.New("the file was removed during the restore; try again")
	// ErrNotDurable comes after complete success: everything is in place, but
	// the disk cannot confirm that it would survive a power cut. The caller must
	// not delete the other copy.
	ErrNotDurable = errors.New("the disk cannot confirm that the files are stored")
	// ErrKeepsOld: replacing an entry deletes the one from before, and this disk
	// cannot confirm that the new one is stored.
	ErrKeepsOld = errors.New("this disk cannot confirm that a copy is stored, so the older archived copy of this pane is not replaced; delete it in Archived sessions first")
	// ErrOtherSession: the entry under this id holds another conversation, or
	// cannot be read. It can be the only copy, so it is never replaced.
	ErrOtherSession = errors.New("the archive already holds another session under the id of this pane, and it is not replaced; see Archived sessions")
	// ErrInUse: another process has an original open, or that is not known.
	ErrInUse = errors.New("another program has the session file open")
	// ErrCannotCheck: this system cannot say who has a file open, so no original
	// is ever deleted here.
	ErrCannotCheck = errors.New("this system cannot tell whether another program has the session file open")
	// ErrStale: the id names a newer entry than the caller means.
	ErrStale = errors.New("this session was archived again since the list was read; press r to read it again")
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
	Version int    `json:"version"`
	ID      string `json:"id"`
	// Rev is new for every Put. The id is the pane's and comes back when the
	// pane is archived again; see Revision.
	Rev       string `json:"rev"`
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	// Transcript is the absolute path the session file was archived from, for
	// a person reading the manifest. A restore uses Rel.
	Transcript string `json:"transcript"`
	// Rel is the slash-separated path of the session file inside the agent's
	// session directory. That directory can move between two runs.
	Rel        string `json:"rel"`
	Title      string `json:"title,omitempty"`
	LastPrompt string `json:"last_prompt,omitempty"`
	Name       string `json:"name,omitempty"`
	// TabName is the user's own name for the tab that closed with the pane.
	TabName  string    `json:"tab_name,omitempty"`
	CWD      string    `json:"cwd"`
	Branch   string    `json:"branch,omitempty"`
	Archived time.Time `json:"archived"`
	// Pane is the pane exactly as the workspace snapshot writes it, so a
	// restore reads it with the same code a daemon restart does.
	Pane  json.RawMessage `json:"pane"`
	Files []File          `json:"files"`
}

// Summary is an entry without its file list and pane, so a listing of many
// entries does not hold every file name of every session.
type Summary struct {
	Entry
	Bytes int64
}

// Revision names this one archiving of the pane. A request that a person
// confirmed on a list must carry it, or it could hit a newer entry with the
// same id. An entry from before Rev existed is told apart by its time.
func (e Entry) Revision() string {
	if e.Rev != "" {
		return e.Rev
	}
	return strconv.FormatInt(e.Archived.UnixNano(), 10)
}

// Size is the total size of the stored files.
func (e Entry) Size() int64 {
	var n int64
	for _, f := range e.Files {
		n += f.Size
	}
	return n
}

// Place is a file inside a directory its owner trusts. Rel is relative to Root
// and never leaves it, through a link or otherwise.
type Place struct{ Root, Rel string }

// Path is the place as one path.
func (p Place) Path() string { return filepath.Join(p.Root, p.Rel) }

// open opens a regular file for reading. A link at the last element is refused.
func (p Place) open() (*os.File, fs.FileInfo, error) {
	r, err := os.OpenRoot(p.Root)
	if err != nil {
		return nil, nil, err
	}
	defer r.Close()
	named, err := r.Lstat(p.Rel)
	if err != nil {
		return nil, nil, err
	}
	if !named.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", p.Path())
	}
	f, err := r.Open(p.Rel)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err == nil && !os.SameFile(named, fi) {
		err = ErrChanged
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

// Source is one original file and the name it is stored under.
type Source struct {
	Place
	Name string
}

// Sources lists what belongs to one session: the transcript, and the regular
// files of the directory beside it that carries the same name without
// ".jsonl". A missing directory is ordinary. A link in it is left out, and so
// is never deleted either.
func Sources(transcript Place) ([]Source, error) {
	r, err := os.OpenRoot(transcript.Root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	fi, err := r.Lstat(transcript.Rel)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", transcript.Path())
	}
	out := []Source{{Place: transcript, Name: TranscriptName}}
	dir := sidecarDir(transcript.Rel)
	if dir == "" {
		return out, nil
	}
	if fi, err := r.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return out, nil
	}
	top := filepath.ToSlash(dir)
	err = fs.WalkDir(r.FS(), top, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if de.Type().IsRegular() {
			out = append(out, Source{
				Place: Place{Root: transcript.Root, Rel: filepath.FromSlash(p)},
				Name:  sidecarPrefix + strings.TrimPrefix(p, top+"/"),
			})
		}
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
type Store struct {
	root string
	// Commit, when set, is called once per change: after all long reads and
	// copies, which only touch temporary names, and before the first step that
	// others can see. An error stops the change there.
	Commit func() error
	// Flush forces the names in the directories, and all above them, to the
	// disk. NewStore sets fsync.Up.
	Flush func(dirs ...string) error
}

func (s *Store) commit(ctx context.Context) error {
	if s.Commit != nil {
		return s.Commit()
	}
	return ctx.Err()
}

// NewStore returns the archive rooted at dir. The directory is created by the
// first Put.
func NewStore(dir string) *Store { return &Store{root: dir, Flush: fsync.Up} }

// Put copies the sources, reads every copy back, checks that no source moved
// meanwhile, and publishes the entry. Everything is flushed to the disk before
// Put returns, because the caller deletes the originals next. With
// ErrNotDurable the entry is stored, but that is not known. An entry already
// stored under the same id is replaced only once the new one is known to be on
// the disk; ErrKeepsOld when that cannot be known.
func (s *Store) Put(ctx context.Context, e Entry, sources []Source) (Entry, error) {
	if !entryIDRe.MatchString(e.ID) {
		return Entry{}, fmt.Errorf("invalid archive id %q", e.ID)
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return Entry{}, err
	}
	tmp, err := os.MkdirTemp(s.root, tempPrefix+e.ID+"-")
	if err != nil {
		return Entry{}, err
	}
	defer os.RemoveAll(tmp) // a no-op once the directory was renamed away

	e.Version, e.Rev = FormatVersion, rand.Text()
	e.Files = nil
	for _, src := range sources {
		f, err := storeFile(ctx, tmp, src)
		if err != nil {
			return Entry{}, fmt.Errorf("archive %s: %w", src.Path(), err)
		}
		e.Files = append(e.Files, f)
	}
	data, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return Entry{}, err
	}
	out, err := os.OpenFile(filepath.Join(tmp, manifestName), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return Entry{}, err
	}
	if _, _, err := copyTo(ctx, bytes.NewReader(data), out); err != nil {
		return Entry{}, err
	}
	if _, err := readManifest(tmp, e.ID); err != nil {
		return Entry{}, fmt.Errorf("verify archive: %w", err)
	}
	dirs, err := treeDirs(tmp)
	if err != nil {
		return Entry{}, err
	}
	flushed := s.Flush(dirs...)
	if flushed != nil && !errors.Is(flushed, errors.ErrUnsupported) {
		return Entry{}, flushed
	}
	final := filepath.Join(s.root, e.ID)
	if err := s.replaceable(e); err != nil {
		return Entry{}, err
	}
	if _, err := os.Lstat(final); err == nil && flushed != nil {
		return Entry{}, fmt.Errorf("%w (%w)", ErrKeepsOld, flushed)
	}
	if err := Unchanged(e, sources); err != nil {
		return Entry{}, err
	}
	if err := s.commit(ctx); err != nil {
		return Entry{}, err
	}

	old := ""
	if _, err := os.Lstat(final); err == nil {
		old = tmp + oldSuffix
		if err := os.Rename(final, old); err != nil {
			return Entry{}, err
		}
	}
	err = os.Rename(tmp, final)
	if err == nil {
		if err = s.Flush(s.root); old == "" && errors.Is(err, errors.ErrUnsupported) {
			flushed, err = err, nil
		} else if err != nil {
			_ = os.Rename(final, tmp)
		}
	}
	if err != nil {
		if old != "" {
			_ = os.Rename(old, final)
		}
		return Entry{}, err
	}
	if old != "" {
		_ = os.RemoveAll(old)
	}
	if flushed != nil {
		return e, fmt.Errorf("%w: %w", ErrNotDurable, flushed)
	}
	return e, nil
}

// replaceable fails unless the slot of e is known to be empty, or holds the same
// conversation. The id alone proves nothing: it is 32 random bits, so a new pane
// can have the id of an archived one.
func (s *Store) replaceable(e Entry) error {
	if _, err := os.Lstat(filepath.Join(s.root, e.ID)); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("%w (%w)", ErrOtherSession, err)
	}
	old, err := s.Get(e.ID)
	if err != nil {
		return fmt.Errorf("%w (%w)", ErrOtherSession, err)
	}
	if old.SessionID != e.SessionID || old.Agent != e.Agent {
		return ErrOtherSession
	}
	return nil
}

// storeFile copies one source under dir, syncs it, reads it back, and checks
// that the original did not move meanwhile.
func storeFile(ctx context.Context, dir string, src Source) (File, error) {
	if err := checkName(src.Name); err != nil {
		return File{}, err
	}
	in, before, err := src.open()
	if err != nil {
		return File{}, err
	}
	defer in.Close()
	dst := filepath.Join(dir, filesDir, filepath.FromSlash(src.Name))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return File{}, err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return File{}, err
	}
	size, sum, err := copyTo(ctx, in, out)
	if err != nil {
		return File{}, err
	}
	back, err := os.Open(dst)
	if err != nil {
		return File{}, fmt.Errorf("verify: %w", err)
	}
	defer back.Close()
	gotSize, gotSum, err := hash(ctx, back)
	if err != nil {
		return File{}, fmt.Errorf("verify: %w", err)
	}
	if gotSize != size || gotSum != sum {
		return File{}, errors.New("verify: the copy differs from what was read")
	}
	f := File{Name: src.Name, Size: size, SHA256: sum, ModTime: before.ModTime()}
	if err := Unchanged(Entry{Files: []File{f}}, []Source{src}); err != nil {
		return File{}, err
	}
	return f, nil
}

// unchanged reports whether rel is still the file f was copied from.
func unchanged(r *os.Root, rel string, f File) bool {
	fi, err := r.Lstat(rel)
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
		if !ok {
			return ErrChanged
		}
		r, err := os.OpenRoot(src.Root)
		if err != nil {
			return err
		}
		same := unchanged(r, src.Rel, f)
		r.Close()
		if !same {
			return ErrChanged
		}
	}
	return nil
}

// RemoveOriginals deletes the archived originals, all of them or none: a session
// that another agent still has open must stay whole.
//
// The files are moved aside first and checked THERE. After the move nothing can
// open one by its name, so when no process has it open either, nobody can write
// to it any more. A file that changed, or that is open somewhere (a codex that
// the user started in another terminal keeps its session file open), goes back
// to its name as the same file, and that agent goes on writing to it.
//
// Where the system cannot answer that at all (macOS), nothing is moved and the
// error is ErrCannotCheck.
func RemoveOriginals(ctx context.Context, e Entry, sources []Source) error {
	if _, err := openElsewhereFn(ctx, nil); errors.Is(err, errors.ErrUnsupported) {
		return ErrCannotCheck
	}
	byName := make(map[string]File, len(e.Files))
	for _, f := range e.Files {
		byName[f.Name] = f
	}
	roots := map[string]*os.Root{}
	defer closeRoots(roots)
	type moved struct {
		src   Source
		root  *os.Root
		aside string
	}
	var done []moved
	putBack := func(cause error) error {
		errs := []error{cause}
		for _, m := range done {
			if err := publish(m.root, m.src.Root, m.aside, m.src.Rel); err != nil {
				errs = append(errs, fmt.Errorf("%s is now at %s: %w", m.src.Path(), filepath.Join(m.src.Root, m.aside), err))
			}
		}
		return errors.Join(errs...)
	}
	for _, src := range sources {
		f, ok := byName[src.Name]
		if !ok {
			return putBack(fmt.Errorf("%s was not archived", src.Path()))
		}
		r := roots[src.Root]
		if r == nil {
			var err error
			if r, err = os.OpenRoot(src.Root); err != nil {
				return putBack(err)
			}
			roots[src.Root] = r
		}
		if err := ctx.Err(); err != nil {
			return putBack(err)
		}
		if !unchanged(r, src.Rel, f) {
			return putBack(fmt.Errorf("%s: %w", src.Path(), ErrChanged))
		}
		aside := src.Rel + ".quil-archived-" + rand.Text()
		if err := r.Rename(src.Rel, aside); err != nil {
			if runtime.GOOS == "windows" && errors.Is(err, sharingViolation) {
				err = fmt.Errorf("%w (%w)", ErrInUse, err)
			}
			return putBack(err)
		}
		done = append(done, moved{src: src, root: r, aside: aside})
	}
	paths := make([]string, len(done))
	for i, m := range done {
		paths[i] = filepath.Join(m.src.Root, m.aside)
	}
	if held, err := openElsewhereFn(ctx, paths); err != nil {
		return putBack(fmt.Errorf("%w (%w)", ErrInUse, err))
	} else if held {
		return putBack(ErrInUse)
	}
	for _, m := range done {
		if !unchanged(m.root, m.aside, byName[m.src.Name]) {
			return putBack(fmt.Errorf("%s: %w", m.src.Path(), ErrChanged))
		}
	}
	if err := ctx.Err(); err != nil {
		return putBack(err)
	}
	var errs []error
	for _, m := range done {
		if err := m.root.Remove(m.aside); err != nil {
			errs = append(errs, err)
			continue
		}
		if rel, ok := strings.CutPrefix(m.src.Name, sidecarPrefix); ok {
			// Every level from the file up to the sidecar directory itself.
			// Remove fails on a directory that still holds something.
			d := filepath.Dir(m.src.Rel)
			for range strings.Count(rel, "/") + 1 {
				if m.root.Remove(d) != nil {
					break
				}
				d = filepath.Dir(d)
			}
		}
	}
	return errors.Join(errs...)
}

// sharingViolation is how Windows refuses to rename a file that another program
// has open. The number means something else on other systems.
const sharingViolation = syscall.Errno(32)

// openElsewhereFn is a seam for tests.
var openElsewhereFn = openElsewhere

func closeRoots(roots map[string]*os.Root) {
	for _, r := range roots {
		r.Close()
	}
}

// List returns up to limit readable entries from offset on, newest first,
// whether more follow, and how many directories could not be read (damaged, or
// written by a newer version).
func (s *Store) List(ctx context.Context, offset, limit int) (page []Summary, more bool, unreadable int, err error) {
	des, err := os.ReadDir(s.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, 0, nil
	}
	if err != nil {
		return nil, false, 0, err
	}
	var all []Summary
	for _, de := range des {
		if err := ctx.Err(); err != nil {
			return nil, false, 0, err
		}
		if !de.IsDir() || !entryIDRe.MatchString(de.Name()) {
			continue
		}
		e, err := readManifest(filepath.Join(s.root, de.Name()), de.Name())
		if err != nil {
			unreadable++
			continue
		}
		sum := Summary{Entry: e, Bytes: e.Size()}
		sum.Files, sum.Pane = nil, nil
		all = append(all, sum)
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].Archived.Equal(all[j].Archived) {
			return all[i].Archived.After(all[j].Archived)
		}
		return all[i].ID < all[j].ID // a page boundary must not move
	})
	offset = max(0, min(offset, len(all)))
	end := min(offset+max(0, limit), len(all))
	return all[offset:end], end < len(all), unreadable, nil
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

// Remove deletes the entry id when it still has the revision rev, and fails
// with ErrStale when it is a newer one. The rename first means a half-deleted
// entry is never listed.
func (s *Store) Remove(ctx context.Context, id, rev string) error {
	e, err := s.Get(id)
	if err != nil {
		return err
	}
	if e.Revision() != rev {
		return ErrStale
	}
	if err := s.commit(ctx); err != nil {
		return err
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
// directory beside it, and the input history at history. When it returns nil,
// every file and every new directory name is on the disk. With ErrNotDurable
// everything is in place, but that is not known.
//
// A file already there that starts with the archived content is kept: it is the
// same session, restored before and maybe continued since. Any other file is
// ErrConflict and is never replaced, not even one that appears during the copy.
//
// All files are copied under temporary names first, and placed after that. A
// failure leaves the files already placed. Another agent can have opened one
// by then, and the next try keeps them. The entry stays in the archive; the
// caller removes it once the session is open.
func (s *Store) Extract(ctx context.Context, e Entry, transcript, history Place) error {
	roots := map[string]*os.Root{}
	defer closeRoots(roots)
	open := func(dir string) (*os.Root, error) {
		if r := roots[dir]; r != nil {
			return r, nil
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		r, err := os.OpenRoot(dir)
		if err == nil {
			roots[dir] = r
		}
		return r, err
	}
	agent, err := open(transcript.Root)
	if err != nil {
		return err
	}
	type job struct {
		f     File
		root  *os.Root
		dir   string // the path of root
		rel   string
		there bool
		tmp   string // the finished copy, when the file is not there
	}
	var jobs []job
	for _, f := range e.Files {
		if err := checkName(f.Name); err != nil {
			return err
		}
		j := job{f: f, root: agent, dir: transcript.Root, rel: transcript.Rel}
		switch f.Name {
		case TranscriptName:
		case HistoryName:
			if j.root, err = open(history.Root); err != nil {
				return err
			}
			j.dir, j.rel = history.Root, history.Rel
		default:
			// The directory beside the session file is a root of its own, so a
			// link in it cannot lead into another session's files.
			dir := sidecarDir(transcript.Rel)
			if dir == "" {
				return fmt.Errorf("session file %q has no .jsonl name", transcript.Rel)
			}
			key := filepath.Join(transcript.Root, dir)
			if roots[key] == nil {
				if roots[key], err = openPlainDir(agent, dir); err != nil {
					delete(roots, key)
					return err
				}
			}
			j.root, j.dir = roots[key], key
			j.rel = filepath.FromSlash(strings.TrimPrefix(f.Name, sidecarPrefix))
		}
		if j.there, err = holds(ctx, j.root, j.rel, f); err != nil {
			return fmt.Errorf("%s: %w", filepath.Join(j.dir, j.rel), err)
		}
		jobs = append(jobs, j)
	}
	defer func() {
		for _, j := range jobs {
			if j.tmp != "" {
				_ = j.root.Remove(j.tmp) // already gone when it was placed
			}
		}
	}()
	for i := range jobs {
		j := &jobs[i]
		if j.there {
			continue
		}
		src := filepath.Join(s.root, e.ID, filesDir, filepath.FromSlash(j.f.Name))
		if j.tmp, err = stageFile(ctx, src, j.root, j.rel, j.f); err != nil {
			return fmt.Errorf("%s: %w", filepath.Join(j.dir, j.rel), err)
		}
	}
	if err := s.commit(ctx); err != nil {
		return err
	}
	for _, j := range jobs {
		if j.there {
			continue
		}
		err := publish(j.root, j.dir, j.tmp, j.rel)
		if errors.Is(err, ErrConflict) {
			// The same content that appeared there first is success.
			var same bool
			if same, err = holds(ctx, j.root, j.rel, j.f); err == nil && !same {
				err = ErrMissing
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.Join(j.dir, j.rel), err)
		}
	}
	// A file found at the start can be gone by now, and the archive is about
	// to be the only copy of it. The next try puts it back.
	for _, j := range jobs {
		if fi, err := j.root.Lstat(j.rel); err != nil || !fi.Mode().IsRegular() || fi.Size() < j.f.Size {
			return fmt.Errorf("%s: %w", filepath.Join(j.dir, j.rel), ErrMissing)
		}
	}
	// The caller deletes the archive next, so the names must be on the disk.
	// Those of files that were already there too: an earlier try can have been
	// killed before this point.
	dirs := make([]string, len(jobs))
	for i, j := range jobs {
		dirs[i] = filepath.Join(j.dir, filepath.Dir(j.rel))
	}
	if err := s.Flush(dirs...); errors.Is(err, errors.ErrUnsupported) {
		return fmt.Errorf("%w: %w", ErrNotDurable, err)
	} else if err != nil {
		return err
	}
	return nil
}

// openPlainDir opens the directory rel below r, and makes it when it is not
// there. A link in its place is refused.
func openPlainDir(r *os.Root, rel string) (*os.Root, error) {
	if err := r.MkdirAll(rel, 0o700); err != nil {
		return nil, err
	}
	named, err := r.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if !named.IsDir() {
		return nil, fmt.Errorf("%s: %w", filepath.Join(r.Name(), rel), ErrConflict)
	}
	sub, err := r.OpenRoot(rel)
	if err != nil {
		return nil, err
	}
	if fi, err := sub.Stat("."); err != nil || !os.SameFile(named, fi) {
		sub.Close()
		return nil, fmt.Errorf("%s: %w", filepath.Join(r.Name(), rel), ErrConflict)
	}
	return sub, nil
}

// holds reports whether rel is a regular file that starts with f's content.
// Absent is false; anything else that is there is ErrConflict.
func holds(ctx context.Context, r *os.Root, rel string, f File) (bool, error) {
	fi, err := r.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() || fi.Size() < f.Size {
		return false, ErrConflict
	}
	in, err := r.Open(rel)
	if err != nil {
		return false, err
	}
	defer in.Close()
	size, sum, err := hash(ctx, io.LimitReader(in, f.Size))
	if err != nil {
		return false, err
	}
	if size != f.Size || sum != f.SHA256 {
		return false, ErrConflict
	}
	return true, nil
}

// stageFile copies src to a temporary name beside rel and checks the copy, so
// an agent never sees half a session file.
func stageFile(ctx context.Context, src string, r *os.Root, rel string, f File) (tmp string, err error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	if parent := filepath.Dir(rel); parent != "." {
		if err := r.MkdirAll(parent, 0o700); err != nil {
			return "", err
		}
	}
	tmp = rel + ".quil-restore-" + rand.Text() + ".tmp"
	out, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	size, sum, err := copyTo(ctx, in, out)
	if err == nil && (size != f.Size || sum != f.SHA256) {
		err = fmt.Errorf("archived file %s is damaged", f.Name)
	}
	if err != nil {
		_ = r.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

// publish gives the complete file from the name to, in the same directory, and
// fails with ErrConflict when to exists. An ordinary rename would replace it
// without a word on Unix. A disk that has neither hard links nor a rename that
// refuses to replace is an error: a copy could be cut off halfway, under the
// real name. dir is the path r was opened at.
func publish(r *os.Root, dir, from, to string) error {
	err := r.Link(from, to)
	if err == nil {
		_ = r.Remove(from)
		return nil
	}
	if !errors.Is(err, fs.ErrExist) {
		err = renameNoReplace(r, dir, from, to)
	}
	if errors.Is(err, fs.ErrExist) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("this disk cannot place a file safely: %w", err)
	}
	return nil
}

// Recover removes what a crash left behind. A leftover "-old" is a complete
// previous entry whose replacement never landed, so it is put back instead.
// Call it at the start, never while a Put runs: that one's own "-old" looks the
// same.
func (s *Store) Recover(ctx context.Context) {
	if s.commit(ctx) != nil {
		return
	}
	des, err := os.ReadDir(s.root)
	if err != nil {
		return
	}
	for _, de := range des {
		if ctx.Err() != nil {
			return
		}
		if !strings.HasPrefix(de.Name(), tempPrefix) {
			continue
		}
		p := filepath.Join(s.root, de.Name())
		if strings.HasSuffix(de.Name(), oldSuffix) {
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
	if !bytes.HasPrefix(bytes.TrimSpace(e.Pane), []byte("{")) {
		return Entry{}, errors.New("manifest has no pane")
	}
	seen := make(map[string]bool, len(e.Files))
	for _, f := range e.Files {
		if err := checkName(f.Name); err != nil {
			return Entry{}, err
		}
		if seen[f.Name] {
			return Entry{}, fmt.Errorf("manifest names %q twice", f.Name)
		}
		seen[f.Name] = true
	}
	if !seen[TranscriptName] {
		return Entry{}, errors.New("manifest has no session file")
	}
	return e, nil
}

// checkName accepts the three kinds of stored name and refuses one that could
// leave its directory on any platform: absolute, "..", a drive or a backslash.
// The part after the sidecar prefix is joined to another directory later, so
// the name must be canonical: "session/../x" is local but is not a sidecar.
func checkName(name string) error {
	ok := name == TranscriptName || name == HistoryName ||
		(strings.HasPrefix(name, sidecarPrefix) && len(name) > len(sidecarPrefix))
	if !ok || path.Clean(name) != name || strings.ContainsAny(name, "\\:\x00") ||
		!filepath.IsLocal(filepath.FromSlash(name)) {
		return fmt.Errorf("invalid archived file name %q", name)
	}
	return nil
}

// ctxReader stops a long copy between two reads when ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// copyTo writes in to out, syncs and closes out, and returns what was read.
func copyTo(ctx context.Context, in io.Reader, out *os.File) (size int64, sum string, err error) {
	h := sha256.New()
	size, err = io.Copy(io.MultiWriter(out, h), ctxReader{ctx, in})
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return size, hex.EncodeToString(h.Sum(nil)), err
}

func hash(ctx context.Context, in io.Reader) (int64, string, error) {
	h := sha256.New()
	n, err := io.Copy(h, ctxReader{ctx, in})
	return n, hex.EncodeToString(h.Sum(nil)), err
}

// treeDirs lists dir and every directory below it.
func treeDirs(dir string) (dirs []string, err error) {
	err = filepath.WalkDir(dir, func(p string, de fs.DirEntry, err error) error {
		if err == nil && de.IsDir() {
			dirs = append(dirs, p)
		}
		return err
	})
	return dirs, err
}
