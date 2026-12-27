package persist

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
)

// Save writes workspace state as JSON to path atomically. state is typically
// ipc.WorkspaceState (the broadcast/disk builder's return type) but any value
// json.Marshal accepts works — persist does not need to know the shape.
// The previous file is renamed to path.bak for rollback.
func Save(path string, state any) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal workspace: %w", err)
	}

	tmpPath := path + ".tmp"
	bakPath := path + ".bak"

	if err := os.WriteFile(tmpPath, data, 0600); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}

	// Rotate: current → .bak (best-effort — log but don't fail)
	if _, err := os.Stat(path); err == nil {
		if err := os.Remove(bakPath); err != nil && !os.IsNotExist(err) {
			log.Printf("warning: remove old backup: %v", err)
		}
		if err := os.Rename(path, bakPath); err != nil {
			log.Printf("warning: rotate workspace to backup: %v", err)
		}
	}

	// Promote: .tmp → current
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp to workspace: %w", err)
	}

	return nil
}

// Flush forces the file at path, and its name in the directory, to the disk.
// Save does not: it runs every few seconds, and an old workspace after a power
// cut is fine for it. A caller that deletes data the old one needs is not.
func Flush(path string) error {
	// Opened for writing because Windows refuses to flush a read-only handle.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil || runtime.GOOS == "windows" {
		return err // Windows has no flush for a directory
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Load reads workspace state from a JSON file.
// Falls back to path.bak if the primary file is missing or corrupt.
// Returns nil, nil if neither file exists (fresh workspace).
func Load(path string) (map[string]any, error) {
	state, err := loadFile(path)
	if err == nil {
		return state, nil
	}

	// Try backup
	bakPath := path + ".bak"
	state, bakErr := loadFile(bakPath)
	if bakErr == nil {
		return state, nil
	}

	// Neither file exists → fresh workspace
	if os.IsNotExist(err) && os.IsNotExist(bakErr) {
		return nil, nil
	}

	return nil, fmt.Errorf("load workspace: primary: %w, backup: %v", err, bakErr)
}

func loadFile(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var state map[string]any
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	return state, nil
}
