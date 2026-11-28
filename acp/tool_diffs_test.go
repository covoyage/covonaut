package acp

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestStandardDiffNullEmptyAndReplayShapes(t *testing.T) {
	empty := ""
	cwd := t.TempDir()
	diffs := []agentcore.FileDiff{
		{Path: filepath.Join(cwd, "created"), OldText: nil, NewText: ""},
		{Path: filepath.Join(cwd, "deleted"), OldText: &empty, NewText: ""},
	}
	message := agentcore.Message{Role: agentcore.RoleTool, Name: "apply_patch", ToolCallID: "call", Content: "committed", ToolDiffs: diffs}
	update := toolResultUpdate(cwd, agentcore.ToolCall{ID: "call", Name: "apply_patch", Arguments: `{}`}, message, "completed", "")
	encoded, err := json.Marshal(update)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoded, []byte(`"oldText":null,"newText":""`)) || !bytes.Contains(encoded, []byte(`"oldText":"","newText":""`)) {
		t.Fatalf("required diff null/empty values omitted: %s", encoded)
	}
	core := agentcore.New(agentcore.Config{})
	defer core.Close()
	core.State().ReplaceMessages([]agentcore.Message{
		{Role: agentcore.RoleAssistant, ToolCalls: []agentcore.ToolCall{{ID: "call", Name: "apply_patch", Arguments: `{}`}}},
		message,
	})
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{Writer: output})
	if err := server.replaySession(&sessionState{SessionID: "session", CWD: cwd, Agent: &coreAgentInstance{core: core}}); err != nil {
		t.Fatal(err)
	}
	updates := outputUpdates(t, output.Bytes())
	var replayed SessionUpdate
	for _, current := range updates {
		if current.SessionUpdate == "tool_call_update" {
			replayed = current
		}
	}
	content, err := json.Marshal(replayed.Content)
	if err != nil {
		t.Fatal(err)
	}
	var values []ToolCallContent
	if err := json.Unmarshal(content, &values); err != nil || len(values) != 3 || values[1].OldText != nil ||
		values[1].NewText == nil || *values[1].NewText != "" || values[2].OldText == nil {
		t.Fatalf("replay lost native diff data: %s %v", content, err)
	}
	var want any
	var got any
	expectedContent, _ := json.Marshal(update.Content)
	if err := json.Unmarshal(expectedContent, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(content, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatal("live and replayed diff content differ")
	}
}

func TestInvalidDiffHistoryFailsBeforePartialReplay(t *testing.T) {
	core := agentcore.New(agentcore.Config{})
	defer core.Close()
	core.State().ReplaceMessages([]agentcore.Message{
		{Role: agentcore.RoleUser, Content: "must not partially replay"},
		{Role: agentcore.RoleTool, ToolDiffs: []agentcore.FileDiff{{Path: "relative", NewText: "invalid"}}},
	})
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{Writer: output})
	if err := server.replaySession(&sessionState{SessionID: "session", Agent: &coreAgentInstance{core: core}}); err == nil || len(output.Bytes()) != 0 {
		t.Fatal("invalid diff produced successful partial history")
	}
}
