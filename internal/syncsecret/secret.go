// Package syncsecret keeps the three secrets of session sync (the recovery key
// and the storage's two keys) in an owner-only file, apart from config.toml:
// the browser's Settings page can read that one.
package syncsecret

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/artyomsv/quil/internal/fsync"
	"github.com/artyomsv/quil/internal/ipc"
)

// The name starts with "quil-" so that ipc.ProtectDir takes it for quil's own.
const fileName = "quil-secrets.json"

// Storage names the storage the keys were given for. It is not secret. The keys
// and config.toml are two files, and somebody can edit the second one, so the
// reader compares.
type Storage struct {
	Endpoint string `json:"endpoint"`
	Region   string `json:"region"`
	Bucket   string `json:"bucket"`
	Prefix   string `json:"prefix"`
}

// Secrets is what the daemon needs to reach the storage and read it.
type Secrets struct {
	RecoveryKey string  `json:"recovery_key"`
	AccessKey   string  `json:"access_key"`
	SecretKey   string  `json:"secret_key"`
	Storage     Storage `json:"storage"`
}

const redacted = "[sync secrets]"

// String hides the secrets from %v and %s.
func (Secrets) String() string { return redacted }

// GoString hides them from %#v.
func (Secrets) GoString() string { return redacted }

// stored is the file. Others is there only until the disk has a config.toml that
// names Storage: the secrets and config.toml are two files, so until then a kill
// or a power cut can leave a config that names one of these, and Load takes the
// one that it names.
type stored struct {
	Secrets
	Others []Secrets `json:"others,omitempty"`
}

// ErrOtherStorage means that the file has no secrets for the storage asked for.
var ErrOtherStorage = errors.New("the stored sync secrets belong to another storage")

// Save writes the secrets into dir, for this account only, and has the disk
// confirm it. others stay readable beside them until the next Save.
func Save(dir string, s Secrets, others []Secrets) error {
	if err := privateDir(dir); err != nil {
		return err
	}
	data, err := json.MarshalIndent(stored{Secrets: s, Others: others}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the sync secrets: %w", err)
	}
	return write(filepath.Join(dir, fileName), data)
}

// Check makes dir as Save would and tries a write in it, so that a caller learns
// of a folder that Save cannot use before anything depends on the save.
func Check(dir string) error {
	if err := privateDir(dir); err != nil {
		return err
	}
	// The name is one that ProtectDir takes for quil's, if a crash leaves it.
	tmp, err := writeTemp(filepath.Join(dir, "quil-check"), []byte("quil"))
	if err != nil {
		return fmt.Errorf("write to the sync folder: %w", err)
	}
	if err := errors.Join(flushNames(dir), os.Remove(tmp)); err != nil {
		return fmt.Errorf("write to the sync folder: %w", err)
	}
	return nil
}

// Load reads the secrets in dir that were given for storage. The error is
// fs.ErrNotExist when there is no file, and ErrOtherStorage when there is one
// without secrets for this storage.
func Load(dir string, storage Storage) (Secrets, error) {
	all, err := loadAll(dir)
	if err != nil {
		return Secrets{}, err
	}
	for _, s := range all {
		if s.Storage == storage {
			return s, nil
		}
	}
	return Secrets{}, ErrOtherStorage
}

// Others returns the secrets in dir that were given for any storage but this
// one. A file that cannot be read has none that a caller could keep.
func Others(dir string, storage Storage) []Secrets {
	all, err := loadAll(dir)
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(all, func(s Secrets) bool { return s.Storage == storage })
}

func loadAll(dir string) ([]Secrets, error) {
	data, err := os.ReadFile(filepath.Join(dir, fileName))
	if err != nil {
		return nil, fmt.Errorf("read the sync secrets: %w", err)
	}
	var s stored
	if json.Unmarshal(data, &s) != nil {
		// The decoder's message can quote the file.
		return nil, errors.New("read the sync secrets: the file is damaged")
	}
	return append([]Secrets{s.Secrets}, s.Others...), nil
}

// Backup returns a func that makes the secrets file in dir what it is now, byte
// for byte, or removes it when there is none now. It does nothing when the file
// has not changed, so a save that never reached the file is not reported as one
// that cannot be undone.
func Backup(dir string) (restore func() error, err error) {
	path := filepath.Join(dir, fileName)
	old, err := os.ReadFile(path)
	existed := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read the sync secrets: %w", err)
	}
	return func() error {
		now, err := os.ReadFile(path)
		switch {
		case existed && err == nil && bytes.Equal(now, old):
			return nil
		case existed:
			// The file is what it was, also when the disk cannot confirm it. After a
			// power cut it would be the new one, which holds the old keys as well.
			if err := write(path, old); !errors.Is(err, errNotConfirmed) {
				return err
			}
			return nil
		case errors.Is(err, fs.ErrNotExist):
			return nil
		}
		return os.Remove(path)
	}, nil
}

// errNotConfirmed is a disk that may still lose what was written.
var errNotConfirmed = fmt.Errorf("the disk with quil's folder cannot confirm that a file is saved, "+
	"so a power cut could lose the sync keys (%w)", errors.ErrUnsupported)

// write replaces the file at path and returns once the disk has it: config.toml
// names a storage only after that. The steps are those of atomicfile, with two
// more: the file belongs to this account alone from its first moment, and its
// content is on the disk before it gets the name, so that a power cut leaves the
// old keys or the new ones.
func write(path string, data []byte) error {
	// What a process that was killed here left behind holds keys too.
	if old, err := filepath.Glob(path + ".*.tmp"); err == nil {
		for _, tmp := range old {
			os.Remove(tmp)
		}
	}
	tmp, err := writeTemp(path, data)
	if err != nil {
		return fmt.Errorf("write the sync secrets: %w", err)
	}
	// On Windows a rename fails while another program reads the old file.
	if err = os.Rename(tmp, path); err != nil {
		time.Sleep(50 * time.Millisecond)
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("write the sync secrets: %w", err)
	}
	if err := flushNames(filepath.Dir(path)); err != nil {
		return fmt.Errorf("write the sync secrets to the disk: %w", err)
	}
	return nil
}

// writeTemp makes a new private file beside path, with data on the disk.
func writeTemp(path string, data []byte) (tmp string, err error) {
	tmp = path + "." + rand.Text() + ".tmp"
	f, err := ipc.CreatePrivateFile(tmp)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

// flushDirFn is a seam: a test's disk can confirm a write.
var flushDirFn = fsync.Dir

// flushNames has the disk confirm the names in dir, and dir's own, which can be
// new. Further up nothing is: config.toml is beside dir, so a power cut that
// takes the folder above takes both. All systems quil runs on have this call,
// Windows as well (see internal/fsync); a disk that refuses it is an error.
func flushNames(dir string) error {
	for _, d := range []string{dir, filepath.Dir(dir)} {
		if err := flushDirFn(d); errors.Is(err, errors.ErrUnsupported) {
			return errNotConfirmed
		} else if err != nil {
			return err
		}
	}
	return nil
}

// privateDir creates dir for this account only. On Windows a new directory
// inherits the access list of its parent, which can be a shared folder that
// ProtectDir refused to change.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create the sync folder: %w", err)
	}
	if err := ipc.ProtectDir(dir); err != nil {
		return fmt.Errorf("protect the sync folder: %w", err)
	}
	if warning, err := ipc.DirAccessWarning(dir); err != nil {
		return fmt.Errorf("check the sync folder: %w", err)
	} else if warning != "" {
		return errors.New("the sync folder is open to other accounts: " + warning)
	}
	return nil
}
