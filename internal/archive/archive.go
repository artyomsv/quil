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
	"strings"
	"syscall"
	"time"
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
	// Transcript is the absolute path the session file was archived from, for
	// a person reading the manifest. A restore uses Rel.
	Transcript string `json:"transcript"`
	// Rel is the slash-separated path of the session file inside the agent's
	// session directory. That directory can move between two runs.
	Rel        string    `json:"rel"`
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

// Summary is an entry without its file list and pane, so a listing of many
// entries does not hold every file name of every session.
type Summary struct {
	Entry
	Bytes int64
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
type Store struct{ root string }

// NewStore returns the archive rooted at dir. The directory is created by the
// first Put.
func NewStore(dir string) *Store { return &Store{root: dir} }

// Put copies the sources, reads every copy back, checks that no source moved
// meanwhile, and publishes the entry. Everything is flushed to the disk before
// Put returns, because the caller deletes the originals next. An entry already
// stored under the same id is replaced only once the new one is in place.
func (s *Store) Put(ctx context.Context, e Entry, sources []Source) (Entry, error) {
	if !entryIDRe.MatchString(e.ID) {
		return Entry{}, fmt.Errorf("invalid archive id %q", e.ID)
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return Entry{}, err
	}
	s.Recover()
	tmp, err := os.MkdirTemp(s.root, tempPrefix+e.ID+"-")
	if err != nil {
		return Entry{}, err
	}
	defer os.RemoveAll(tmp) // a no-op once the directory was renamed away

	e.Version = FormatVersion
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
	if err := syncTree(tmp); err != nil {
		return Entry{}, err
	}
	if err := Unchanged(e, sources); err != nil {
		return Entry{}, err
	}

	final := filepath.Join(s.root, e.ID)
	old := ""
	if _, err := os.Lstat(final); err == nil {
		old = tmp + oldSuffix
		if err := os.Rename(final, old); err != nil {
			return Entry{}, err
		}
	}
	err = os.Rename(tmp, final)
	if err == nil {
		if err = errors.Join(syncDir(s.root), syncDir(filepath.Dir(s.root))); err != nil {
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
	return e, nil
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

// RemoveOriginals deletes the archived originals. A file that changed since it
// was copied is kept and reported, and a directory goes only once it is empty.
func RemoveOriginals(e Entry, sources []Source) error {
	byName := make(map[string]File, len(e.Files))
	for _, f := range e.Files {
		byName[f.Name] = f
	}
	var errs []error
	for _, src := range sources {
		f, ok := byName[src.Name]
		if !ok {
			errs = append(errs, fmt.Errorf("kept %s: it was not archived", src.Path()))
			continue
		}
		if err := removeOriginal(src, f); err != nil {
			errs = append(errs, fmt.Errorf("kept %s: %w", src.Path(), err))
		}
	}
	return errors.Join(errs...)
}

// removeOriginal moves the file aside first and checks it THERE, so an agent
// that appends by name between the check and the delete starts a new file
// instead of writing into one that is about to go. What remains is a process
// that already holds the file open; the daemon stops its own agent first.
func removeOriginal(src Source, f File) error {
	r, err := os.OpenRoot(src.Root)
	if err != nil {
		return err
	}
	defer r.Close()
	if !unchanged(r, src.Rel, f) {
		return ErrChanged
	}
	aside := src.Rel + ".quil-archived-" + rand.Text()
	if err := r.Rename(src.Rel, aside); err != nil {
		return err
	}
	if !unchanged(r, aside, f) {
		if err := publish(context.Background(), r, aside, src.Rel); err != nil {
			return fmt.Errorf("it changed and is now at %s: %w", filepath.Join(src.Root, aside), err)
		}
		return ErrChanged
	}
	if err := r.Remove(aside); err != nil {
		return err
	}
	if rel, ok := strings.CutPrefix(src.Name, sidecarPrefix); ok {
		// Every level from the file up to the sidecar directory itself. Remove
		// fails on a directory that still holds something.
		d := filepath.Dir(src.Rel)
		for range strings.Count(rel, "/") + 1 {
			if r.Remove(d) != nil {
				break
			}
			d = filepath.Dir(d)
		}
	}
	return nil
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
// A file already there that starts with the archived content is kept: it is the
// same session, restored before and maybe continued since. Any other file is
// ErrConflict and is never replaced, not even one that appears during the copy.
// A failure removes what this call wrote. The entry stays in the archive; the
// caller removes it once the session is open.
func (s *Store) Extract(ctx context.Context, e Entry, transcript, history Place) (err error) {
	roots := map[string]*os.Root{}
	defer func() {
		for _, r := range roots {
			r.Close()
		}
	}()
	type job struct {
		f    File
		root *os.Root
		dst  Place
	}
	var jobs []job
	for _, f := range e.Files {
		dst, err := target(f.Name, transcript, history)
		if err != nil {
			return err
		}
		r := roots[dst.Root]
		if r == nil {
			if err := os.MkdirAll(dst.Root, 0o700); err != nil {
				return err
			}
			if r, err = os.OpenRoot(dst.Root); err != nil {
				return err
			}
			roots[dst.Root] = r
		}
		there, err := holds(ctx, r, dst.Rel, f)
		if err != nil {
			return fmt.Errorf("%s: %w", dst.Path(), err)
		}
		if !there {
			jobs = append(jobs, job{f: f, root: r, dst: dst})
		}
	}
	var written []job
	defer func() {
		if err == nil {
			return
		}
		for _, w := range written {
			if there, herr := holds(context.Background(), w.root, w.dst.Rel, w.f); there && herr == nil {
				if fi, serr := w.root.Lstat(w.dst.Rel); serr == nil && fi.Size() == w.f.Size {
					_ = w.root.Remove(w.dst.Rel)
				}
			}
		}
	}()
	for _, j := range jobs {
		src := filepath.Join(s.root, e.ID, filesDir, filepath.FromSlash(j.f.Name))
		wrote, err := extractFile(ctx, src, j.root, j.dst.Rel, j.f)
		if err != nil {
			return fmt.Errorf("%s: %w", j.dst.Path(), err)
		}
		if wrote {
			written = append(written, j)
		}
	}
	return nil
}

// target is where a stored file goes.
func target(name string, transcript, history Place) (Place, error) {
	if err := checkName(name); err != nil {
		return Place{}, err
	}
	switch name {
	case TranscriptName:
		return transcript, nil
	case HistoryName:
		return history, nil
	}
	dir := sidecarDir(transcript.Rel)
	if dir == "" {
		return Place{}, fmt.Errorf("session file %q has no .jsonl name", transcript.Rel)
	}
	rel := strings.TrimPrefix(name, sidecarPrefix)
	return Place{Root: transcript.Root, Rel: filepath.Join(dir, filepath.FromSlash(rel))}, nil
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

// extractFile copies src to a temporary name beside rel and publishes it, so an
// agent never sees half a session file. wrote is false when the same content
// appeared there first.
func extractFile(ctx context.Context, src string, r *os.Root, rel string, f File) (wrote bool, err error) {
	in, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer in.Close()
	dir := filepath.Dir(rel)
	if dir != "." {
		if err := r.MkdirAll(dir, 0o700); err != nil {
			return false, err
		}
	}
	tmp := rel + ".quil-restore-" + rand.Text() + ".tmp"
	out, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	defer r.Remove(tmp) // this call's own file; already gone after a publish
	size, sum, err := copyTo(ctx, in, out)
	if err != nil {
		return false, err
	}
	if size != f.Size || sum != f.SHA256 {
		return false, fmt.Errorf("archived file %s is damaged", f.Name)
	}
	if err := publish(ctx, r, tmp, rel); errors.Is(err, ErrConflict) {
		_, err = holds(ctx, r, rel, f)
		return false, err
	} else if err != nil {
		return false, err
	}
	// The caller deletes the archive next, so the new names must be on disk.
	for ; ; dir = filepath.Dir(dir) {
		d, err := r.Open(dir)
		if err != nil {
			return true, err
		}
		err = syncOpenDir(d)
		d.Close()
		if err != nil || dir == "." {
			return true, err
		}
	}
}

// publish gives the complete file from the name to, and fails with ErrConflict
// when to exists. A rename would replace it without a word on Unix.
func publish(ctx context.Context, r *os.Root, from, to string) error {
	err := r.Link(from, to)
	if err == nil {
		_ = r.Remove(from)
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		return ErrConflict
	}
	return publishCopy(ctx, r, from, to)
}

// publishCopy is publish without hard links (exFAT, some network shares): an
// exclusive create has the same guarantee, and only a crash can leave it half
// written.
func publishCopy(ctx context.Context, r *os.Root, from, to string) error {
	in, err := r.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := r.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if _, _, err := copyTo(ctx, in, out); err != nil {
		_ = r.Remove(to)
		return err
	}
	_ = r.Remove(from)
	return nil
}

// Recover removes what a crash left behind. A leftover "-old" is a complete
// previous entry whose replacement never landed, so it is put back instead.
// Never call it while a Put runs: that one's own "-old" looks the same.
func (s *Store) Recover() {
	des, err := os.ReadDir(s.root)
	if err != nil {
		return
	}
	for _, de := range des {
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

// syncTree flushes the names in dir and in every directory below it.
func syncTree(dir string) error {
	return filepath.WalkDir(dir, func(p string, de fs.DirEntry, err error) error {
		if err != nil || !de.IsDir() {
			return err
		}
		return syncDir(p)
	})
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return syncOpenDir(d)
}

// syncOpenDir flushes a directory's names. Windows has no such call for a
// directory, and some network filesystems refuse it; neither is a failure.
func syncOpenDir(d *os.File) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	err := d.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
		return nil
	}
	return err
}
