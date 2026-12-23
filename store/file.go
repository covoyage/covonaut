package store

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/covoyage/covonaut/agentcore"
)

// FileStore implements agentcore.Store by writing JSON files to a local directory.
type FileStore struct {
	mu  sync.RWMutex
	dir string
}

func NewFileStore(dir string) (*FileStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create store directory: %w", err)
	}
	return &FileStore{dir: dir}, nil
}

func (fs *FileStore) Save(ctx context.Context, key string, snap agentcore.StateSnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal snapshot: %w", err)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	target := fs.path(key)
	tmp, err := os.CreateTemp(fs.dir, "."+key+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary snapshot: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("set snapshot permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write snapshot: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync snapshot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close snapshot: %w", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("replace snapshot: %w", err)
	}
	return nil
}

func (fs *FileStore) Load(ctx context.Context, key string) (agentcore.StateSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return agentcore.StateSnapshot{}, err
	}
	if err := validateKey(key); err != nil {
		return agentcore.StateSnapshot{}, err
	}
	fs.mu.RLock()
	data, err := os.ReadFile(fs.path(key))
	fs.mu.RUnlock()
	if err != nil {
		if os.IsNotExist(err) {
			return agentcore.StateSnapshot{}, err
		}
		return agentcore.StateSnapshot{}, fmt.Errorf("read snapshot: %w", err)
	}
	var snap agentcore.StateSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return agentcore.StateSnapshot{}, fmt.Errorf("unmarshal snapshot: %w", err)
	}
	return snap, nil
}

func (fs *FileStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	fs.mu.Lock()
	err := os.Remove(fs.path(key))
	fs.mu.Unlock()
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete snapshot: %w", err)
	}
	return nil
}

func (fs *FileStore) List(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fs.mu.RLock()
	entries, err := os.ReadDir(fs.dir)
	fs.mu.RUnlock()
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	var keys []string
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".json" {
			name := e.Name()
			keys = append(keys, name[:len(name)-5])
		}
	}
	return keys, nil
}

func (fs *FileStore) Has(ctx context.Context, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateKey(key); err != nil {
		return false, err
	}
	fs.mu.RLock()
	_, err := os.Stat(fs.path(key))
	fs.mu.RUnlock()
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, fmt.Errorf("check snapshot: %w", err)
}

func (fs *FileStore) path(key string) string {
	return filepath.Join(fs.dir, key+".json")
}

// validateKey rejects keys that could escape the store directory (path
// separators, ".", "..", or empty strings). Keys must resolve to a single
// path segment so that fs.path never writes/reads outside fs.dir.
func validateKey(key string) error {
	if key == "" {
		return fmt.Errorf("store key must not be empty")
	}
	if key == "." || key == ".." || key != filepath.Base(key) {
		return fmt.Errorf("invalid store key %q: must be a single path segment", key)
	}
	return nil
}
