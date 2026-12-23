package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestFileStoreSaveLoad(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	ctx := context.Background()
	snap := agentcore.StateSnapshot{
		Messages: []agentcore.Message{{Role: "user", Content: "hello"}},
	}

	if err := fs.Save(ctx, "test-key", snap); err != nil {
		t.Fatalf("Save: %v", err)
	}

	loaded, err := fs.Load(ctx, "test-key")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if len(loaded.Messages) != 1 || loaded.Messages[0].Content != "hello" {
		t.Errorf("Load: got %+v, want hello message", loaded)
	}

	// Verify file exists on disk
	path := filepath.Join(dir, "test-key.json")
	if _, err := os.Stat(path); err != nil {
		t.Errorf("file not on disk: %v", err)
	}
}

func TestFileStoreDelete(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	ctx := context.Background()
	snap := agentcore.StateSnapshot{}
	_ = fs.Save(ctx, "del-key", snap)

	if err := fs.Delete(ctx, "del-key"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if _, err := fs.Load(ctx, "del-key"); err == nil {
		t.Error("expected error loading deleted key")
	}

	// Delete non-existent should not error
	if err := fs.Delete(ctx, "nonexistent"); err != nil {
		t.Errorf("Delete nonexistent: %v", err)
	}
}

func TestFileStoreHas(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	ctx := context.Background()

	exists, err := fs.Has(ctx, "missing")
	if err != nil {
		t.Fatalf("Has missing: %v", err)
	}
	if exists {
		t.Error("Has missing: should be false")
	}

	_ = fs.Save(ctx, "present", agentcore.StateSnapshot{})
	exists, err = fs.Has(ctx, "present")
	if err != nil {
		t.Fatalf("Has present: %v", err)
	}
	if !exists {
		t.Error("Has present: should be true")
	}
}

func TestFileStoreList(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	ctx := context.Background()
	_ = fs.Save(ctx, "alpha", agentcore.StateSnapshot{})
	_ = fs.Save(ctx, "beta", agentcore.StateSnapshot{})

	keys, err := fs.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(keys) != 2 {
		t.Errorf("List: got %d keys, want 2: %v", len(keys), keys)
	}
}

func TestFileStoreNewCreatesDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "store")
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("directory not created: %v", err)
	}
	_ = fs
}

func TestFileStoreSaveModeAndCanceledContext(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	if err := fs.Save(context.Background(), "secret", agentcore.StateSnapshot{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	fi, err := os.Stat(filepath.Join(dir, "secret.json"))
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", fi.Mode().Perm())
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := fs.Save(ctx, "canceled", agentcore.StateSnapshot{}); err == nil {
		t.Fatal("expected error for canceled Save")
	}
	if _, err := fs.Load(ctx, "secret"); err == nil {
		t.Fatal("expected error for canceled Load")
	}
	if err := fs.Delete(ctx, "secret"); err == nil {
		t.Fatal("expected error for canceled Delete")
	}
	if _, err := fs.List(ctx); err == nil {
		t.Fatal("expected error for canceled List")
	}
	if _, err := fs.Has(ctx, "secret"); err == nil {
		t.Fatal("expected error for canceled Has")
	}
}

func TestFileStoreConcurrentSaveLoad(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	ctx := context.Background()
	done := make(chan error, 2)
	go func() {
		for i := 0; i < 50; i++ {
			if err := fs.Save(ctx, "shared", agentcore.StateSnapshot{Turn: int64(i)}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	go func() {
		for i := 0; i < 50; i++ {
			_, err := fs.Load(ctx, "shared")
			if err != nil && !os.IsNotExist(err) {
				// Read error before first save is wrapped; ignore only not-exist.
				if i > 5 {
					done <- err
					return
				}
			}
		}
		done <- nil
	}()
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatalf("concurrent op failed: %v", err)
		}
	}
}
