// Package syncsecret keeps the three secrets of session sync (the recovery key
// and the storage's two keys) in an owner-only file, apart from config.toml:
// the browser's Settings page can read that one.
package syncsecret

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/artyomsv/quil/internal/atomicfile"
	"github.com/artyomsv/quil/internal/ipc"
	"github.com/artyomsv/quil/internal/persist"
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

// stored is the file. Previous is there only while a set-up changes from one
// storage to another: the secrets and config.toml are two files, so a process
// that ends between their saves leaves this file with both, and Load takes the
// one that config.toml names.
type stored struct {
	Secrets
	Previous *Secrets `json:"previous,omitempty"`
}

// ErrOtherStorage means that the file has no secrets for the storage asked for.
var ErrOtherStorage = errors.New("the stored sync secrets belong to another storage")

// Save writes the secrets into dir, for this account only, and has the disk
// confirm it. previous, when not nil, stays readable beside them until the next
// Save.
func Save(dir string, s Secrets, previous *Secrets) error {
	if err := privateDir(dir); err != nil {
		return err
	}
	data, err := json.MarshalIndent(stored{Secrets: s, Previous: previous}, "", "  ")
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
	f, err := os.CreateTemp(dir, "quil-check.*.tmp")
	if err != nil {
		return fmt.Errorf("write to the sync folder: %w", err)
	}
	if err := errors.Join(f.Close(), os.Remove(f.Name())); err != nil {
		return fmt.Errorf("write to the sync folder: %w", err)
	}
	return nil
}

// Load reads the secrets in dir that were given for storage. The error is
// fs.ErrNotExist when there is no file, and ErrOtherStorage when there is one
// without secrets for this storage.
func Load(dir string, storage Storage) (Secrets, error) {
	data, err := os.ReadFile(filepath.Join(dir, fileName))
	if err != nil {
		return Secrets{}, fmt.Errorf("read the sync secrets: %w", err)
	}
	var s stored
	if json.Unmarshal(data, &s) != nil {
		// The decoder's message can quote the file.
		return Secrets{}, errors.New("read the sync secrets: the file is damaged")
	}
	switch {
	case s.Storage == storage:
		return s.Secrets, nil
	case s.Previous != nil && s.Previous.Storage == storage:
		return *s.Previous, nil
	}
	return Secrets{}, ErrOtherStorage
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
			return write(path, old)
		case errors.Is(err, fs.ErrNotExist):
			return nil
		}
		return os.Remove(path)
	}, nil
}

func write(path string, data []byte) error {
	if err := atomicfile.Write(path, data); err != nil {
		return fmt.Errorf("write the sync secrets: %w", err)
	}
	if err := ipc.ProtectFile(path); err != nil {
		return fmt.Errorf("protect the sync secrets: %w", err)
	}
	// Without this a power cut could keep the later save of config.toml and lose
	// this one. Some disks cannot confirm a write; that is no reason to refuse them.
	if err := persist.Flush(path); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return fmt.Errorf("write the sync secrets to the disk: %w", err)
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
