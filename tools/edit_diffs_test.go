package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

type snapshotEditOps struct {
	content []byte
	reads   int
	writes  int
}

func (*snapshotEditOps) Access(string) error                 { return nil }
func (ops *snapshotEditOps) ReadFile(string) ([]byte, error) { ops.reads++; return ops.content, nil }
func (ops *snapshotEditOps) WriteFile(_ string, content []byte) error {
	ops.writes++
	ops.content = content
	return nil
}

func TestEditDiffReusesSingleOriginalReadAndPreservesFullBytes(t *testing.T) {
	for _, binary := range []bool{false, true} {
		before := "\xef\xbb\xbfBEFORE\r\n" + strings.Repeat("complete text\r\n", 10000)
		if binary {
			before += "\x00"
		}
		ops := &snapshotEditOps{content: []byte(before)}
		dir := t.TempDir()
		result, err := NewEditTool(dir, &EditToolConfig{Operations: ops}).Func(context.Background(),
			json.RawMessage(`{"path":"file","edits":[{"oldText":"BEFORE","newText":"AFTER"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		raw := result.(ToolResult).ToolDiffsJSON()
		if ops.reads != 1 || ops.writes != 1 {
			t.Fatal("presentation introduced additional filesystem reads or writes")
		}
		if binary {
			if len(raw) != 0 {
				t.Fatal("binary edit invented a text before-image")
			}
			continue
		}
		var diffs []agentcore.FileDiff
		if err := json.Unmarshal(raw, &diffs); err != nil {
			t.Fatal(err)
		}
		expected := strings.Replace(before, "BEFORE", "AFTER", 1)
		if len(diffs) != 1 || diffs[0].Path != filepath.Join(dir, "file") || diffs[0].OldText == nil ||
			*diffs[0].OldText != before || diffs[0].NewText != expected || string(ops.content) != expected {
			t.Fatal("edit changed or truncated original/final bytes in presentation")
		}
	}
}
