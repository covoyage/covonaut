package acp

import (
	"bytes"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestReplaySettlesToolCallsWithoutRecordedResults(t *testing.T) {
	manager, _, cwd := fullStandardManager(t)
	defer manager.Cleanup()
	state, err := manager.CreateSession(cwd, "incomplete")
	if err != nil {
		t.Fatal(err)
	}
	state.Agent.Core().State().AddMessage(agentcore.Message{
		Role: agentcore.RoleAssistant, ToolCalls: []agentcore.ToolCall{{ID: "missing", Name: "fixture"}},
	})
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
	if err := server.replaySession(state); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(output.Bytes(), []byte(`"status":"failed"`)) || !bytes.Contains(output.Bytes(), []byte("interrupted before it produced a result")) {
		t.Fatalf("incomplete call remained running or became success: %s", output.Bytes())
	}
	if len(state.Agent.Core().State().Messages()) != 1 {
		t.Fatal("replay modified the source history")
	}
}
