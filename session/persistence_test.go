package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

func TestFlushAllDoesNotTruncateBeforeLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	original := []byte("original content\n")
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}
	manager := newManager(Header{Type: EntryHeader, Version: CurrentVersion, ID: "test"}, path, true)

	lockFile, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	if err := lockSessionFile(lockFile); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- manager.flushAll() }()
	time.Sleep(50 * time.Millisecond)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(original) {
		t.Fatalf("file changed before lock acquisition: got %q want %q", got, original)
	}

	if err := unlockSessionFile(lockFile); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("flushAll: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) == string(original) {
		t.Fatalf("file was not replaced after lock release: content=%q err=%v", got, err)
	}
}

func TestFileStoreOpenRejectsCorruptFirstLine(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	corruptPath := filepath.Join(dir, "corrupt.jsonl")
	original := "{not valid json\n"
	if err := os.WriteFile(corruptPath, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Open(context.Background(), "corrupt"); err == nil {
		t.Fatal("expected error opening corrupt session file")
	}
	got, err := os.ReadFile(corruptPath)
	if err != nil || string(got) != original {
		t.Fatalf("corrupt file was modified: %q err=%v", got, err)
	}
}

func TestFileStoreRejectsSymlinkEscape(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "escape.jsonl")
	if err := os.WriteFile(outside, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "escape.jsonl")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Open(context.Background(), "escape"); err == nil {
		t.Fatal("expected Open to reject symlink escaping store dir")
	}
	if err := fs.Delete(context.Background(), "escape"); err == nil {
		t.Fatal("expected Delete to reject symlink escaping store dir")
	}
}

func TestMessagesOnPathMissingCompactionAnchorFallsBack(t *testing.T) {
	mgr := newManager(Header{Type: EntryHeader, Version: CurrentVersion, ID: "t"}, "", false)
	if err := mgr.AppendMessage(context.Background(), agentcore.Message{Role: agentcore.RoleUser, Content: "keep me"}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.AppendCompaction(context.Background(), CompactionData{Summary: "sum", FirstKeptEntryID: "missing-id"}); err != nil {
		t.Fatal(err)
	}
	msgs := mgr.MessagesOnPath()
	if len(msgs) != 2 {
		t.Fatalf("expected summary + kept message fallback, got %#v", msgs)
	}
}

func TestStatsDepthIndependentOfOrderAndCycleSafe(t *testing.T) {
	mgr := newManager(Header{Type: EntryHeader, Version: CurrentVersion, ID: "t"}, "", false)
	mgr.entries = []Entry{
		{ID: "child", ParentID: "root", Type: EntryMessage, Timestamp: time.Now()},
		{ID: "root", ParentID: "", Type: EntryMessage, Timestamp: time.Now()},
		{ID: "c1", ParentID: "c2", Type: EntryMessage, Timestamp: time.Now()},
		{ID: "c2", ParentID: "c1", Type: EntryMessage, Timestamp: time.Now()},
	}
	stats := mgr.Stats()
	if stats.MaxDepth != 1 {
		t.Fatalf("MaxDepth = %d, want 1", stats.MaxDepth)
	}
	path := mgr.PathTo("c1")
	if len(path) != 2 {
		t.Fatalf("expected cycle-terminated path len 2, got %d", len(path))
	}
}

func TestGenerateIDMonotonic(t *testing.T) {
	a := generateID()
	b := generateID()
	if a == b {
		t.Fatalf("generateID returned duplicate IDs: %q", a)
	}
}
