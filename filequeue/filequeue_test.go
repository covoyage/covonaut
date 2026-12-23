package filequeue

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestWriteAndRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.txt")

	fmq := New()

	if err := fmq.WriteFileSafe(path, []byte("hello"), 0644); err != nil {
		t.Fatalf("WriteFileSafe: %v", err)
	}

	data, err := fmq.ReadFileSafe(path)
	if err != nil {
		t.Fatalf("ReadFileSafe: %v", err)
	}
	if string(data) != "hello" {
		t.Errorf("got %q, want %q", string(data), "hello")
	}
}

func TestConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "concurrent.txt")

	fmq := New()
	var wg sync.WaitGroup

	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if err := fmq.WriteFileSafe(path, []byte("data"), 0644); err != nil {
				t.Errorf("WriteFileSafe: %v", err)
			}
		}(i)
	}
	wg.Wait()
}

func TestDifferentFiles(t *testing.T) {
	dir := t.TempDir()
	fmq := New()

	paths := []string{
		filepath.Join(dir, "a.txt"),
		filepath.Join(dir, "b.txt"),
	}
	var wg sync.WaitGroup

	for _, p := range paths {
		wg.Add(1)
		go func(path string) {
			defer wg.Done()
			if err := fmq.WriteFileSafe(path, []byte(path), 0644); err != nil {
				t.Errorf("WriteFileSafe: %v", err)
			}
		}(p)
	}
	wg.Wait()

	for _, p := range paths {
		data, err := fmq.ReadFileSafe(p)
		if err != nil {
			t.Fatalf("ReadFileSafe(%s): %v", p, err)
		}
		if string(data) != p {
			t.Errorf("%s: got %q", p, string(data))
		}
	}
}

func TestWithFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.txt")

	fmq := New()
	called := false

	err := fmq.WithFile(path, func() error {
		called = true
		return nil
	})
	if err != nil {
		t.Fatalf("WithFile: %v", err)
	}
	if !called {
		t.Error("fn was not called")
	}
}

func TestWithFileCreatesDir(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "sub", "file.txt")

	fmq := New()
	if err := fmq.WriteFileSafe(path, []byte("data"), 0644); err != nil {
		t.Fatalf("WriteFileSafe nested: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("file not created: %v", err)
	}
}

func TestResolveKeySymlink(t *testing.T) {
	dir := t.TempDir()
	realFile := filepath.Join(dir, "real.txt")
	symlink := filepath.Join(dir, "link.txt")

	if err := os.WriteFile(realFile, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.txt", symlink); err != nil {
		t.Fatal(err)
	}

	key1 := resolveKey(realFile)
	key2 := resolveKey(symlink)
	if key1 != key2 {
		t.Errorf("resolveKey: symlink %q != real %q", key2, key1)
	}
}

func TestQueueEntriesReleasedAfterUse(t *testing.T) {
	dir := t.TempDir()
	fmq := New()

	// Touch many distinct paths sequentially; none should leave a residual
	// entry behind once WithFile returns.
	for i := 0; i < 100; i++ {
		path := filepath.Join(dir, filepath.Base(t.TempDir()), "file.txt")
		if err := fmq.WithFile(path, func() error { return nil }); err != nil {
			t.Fatalf("WithFile: %v", err)
		}
	}

	fmq.mu.Lock()
	n := len(fmq.queues)
	fmq.mu.Unlock()
	if n != 0 {
		t.Fatalf("expected queues map to be empty after use, got %d entries", n)
	}
}

func TestQueueEntryReleasedUnderConcurrency(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "shared.txt")
	fmq := New()

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fmq.WithFile(path, func() error { return nil }); err != nil {
				t.Errorf("WithFile: %v", err)
			}
		}()
	}
	wg.Wait()

	fmq.mu.Lock()
	n := len(fmq.queues)
	fmq.mu.Unlock()
	if n != 0 {
		t.Fatalf("expected queues map to be empty after all concurrent users finish, got %d entries", n)
	}
}

func TestWithFilePanicReleasesLockAndEntry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "panic.txt")
	fmq := New()

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic")
			}
		}()
		_ = fmq.WithFile(path, func() error {
			panic("boom")
		})
	}()

	fmq.mu.Lock()
	n := len(fmq.queues)
	fmq.mu.Unlock()
	if n != 0 {
		t.Fatalf("expected queues map empty after panic, got %d", n)
	}

	called := false
	if err := fmq.WithFile(path, func() error {
		called = true
		return nil
	}); err != nil {
		t.Fatalf("WithFile after panic: %v", err)
	}
	if !called {
		t.Fatal("lock was not released after panic")
	}
}

func TestResolveKeyDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "missing.txt")
	link := filepath.Join(dir, "dangling.txt")
	if err := os.Symlink("missing.txt", link); err != nil {
		t.Fatal(err)
	}
	if got, want := resolveKey(link), resolveKey(target); got != want {
		t.Fatalf("dangling symlink key %q != target key %q", got, want)
	}
}

func TestWriteFileSafePreservesModeAndSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.txt")
	link := filepath.Join(dir, "link.txt")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.txt", link); err != nil {
		t.Fatal(err)
	}

	fmq := New()
	if err := fmq.WriteFileSafe(link, []byte("new"), 0o644); err != nil {
		t.Fatalf("WriteFileSafe: %v", err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected symlink to be preserved, fi=%v err=%v", fi, err)
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected target mode 0600 preserved, got %v err=%v", fi.Mode().Perm(), err)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "new" {
		t.Fatalf("target data = %q err=%v", data, err)
	}
}
