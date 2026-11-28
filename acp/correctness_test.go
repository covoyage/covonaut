package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestReplayRetainsExplicitToolOutcomesAfterLoadAndFork(t *testing.T) {
	manager, factory, cwd := fullStandardManager(t)
	defer manager.Cleanup()
	state, err := manager.CreateSession(cwd, "outcomes")
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []agentcore.ToolOutcomeStatus{agentcore.ToolOutcomeCompleted, agentcore.ToolOutcomeFailed, agentcore.ToolOutcomeCancelled} {
		state.Agent.Core().State().AddMessage(agentcore.Message{
			Role:      agentcore.RoleAssistant,
			ToolCalls: []agentcore.ToolCall{{ID: string(status), Name: "fixture", Arguments: `{}`}},
		})
		state.Agent.Core().State().AddMessage(agentcore.Message{
			Role: agentcore.RoleTool, ToolCallID: string(status), Name: "fixture", Content: "partial result",
			ToolOutcome: &agentcore.ToolOutcome{Status: status},
		})
	}
	if err := manager.CloseSession(context.Background(), state.SessionID); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(factory.store.history[state.SessionID])
	if err != nil {
		t.Fatal(err)
	}
	var snapshot agentcore.StateSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	factory.store.history[state.SessionID] = snapshot
	restored, err := manager.RestoreSessionWithOptions(context.Background(), state.SessionID, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	forked, err := manager.ForkSessionWithOptions(context.Background(), state.SessionID, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range []*sessionState{restored, forked} {
		output := &lockedBuffer{}
		server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
		if err := server.replaySession(session); err != nil {
			t.Fatal(err)
		}
		statuses := map[string]string{}
		for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
			var frame struct {
				Params SessionNotification `json:"params"`
			}
			if err := json.Unmarshal(line, &frame); err != nil {
				t.Fatal(err)
			}
			if frame.Params.Update.SessionUpdate == "tool_call_update" {
				statuses[frame.Params.Update.ToolCallID] = frame.Params.Update.Status
			}
		}
		if statuses["completed"] != "completed" || statuses["failed"] != "failed" || statuses["cancelled"] != "failed" {
			t.Fatalf("replay changed outcomes: %+v", statuses)
		}
	}
}

func TestInvalidStoredToolOutcomeFailsBeforeReplay(t *testing.T) {
	manager, _, cwd := fullStandardManager(t)
	defer manager.Cleanup()
	state, err := manager.CreateSession(cwd, "invalid")
	if err != nil {
		t.Fatal(err)
	}
	state.Agent.Core().State().AddMessage(agentcore.Message{
		Role: agentcore.RoleTool, ToolCallID: "invalid", ToolOutcome: &agentcore.ToolOutcome{Status: "unknown"},
	})
	if err := manager.CloseSession(context.Background(), state.SessionID); err != nil {
		t.Fatal(err)
	}
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
	params, err := json.Marshal(LoadSessionParams{SessionID: state.SessionID, CWD: cwd})
	if err != nil {
		t.Fatal(err)
	}
	server.handleLoadSession(&JSONRPCRequest{ID: 1, Params: params})
	var response JSONRPCResponse
	if err := json.Unmarshal(output.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Error == nil || len(response.Result) != 0 {
		t.Fatalf("corrupt tool outcome became success: %s", output.Bytes())
	}
	if manager.GetSession(state.SessionID) != nil {
		t.Fatal("failed restore retained a corrupt active session")
	}
}

type failingSessionListStore struct {
	SessionStore
	err    error
	called bool
}

func (s *failingSessionListStore) ListSessionsContext(context.Context, string) ([]SessionMeta, error) {
	s.called = true
	return []SessionMeta{{SessionID: "partial"}}, s.err
}

func TestPromptAudienceSurvivesReplayAndLegacyHistoryRestore(t *testing.T) {
	manager, factory, cwd := fullStandardManager(t)
	defer manager.Cleanup()
	state, err := manager.CreateSession(cwd, "audience")
	if err != nil {
		t.Fatal(err)
	}
	message, err := parsePrompt([]json.RawMessage{
		json.RawMessage(`{"type":"text","text":"human task"}`),
		json.RawMessage(`{"type":"text","text":"synthetic context","annotations":{"audience":["assistant"]}}`),
		json.RawMessage(`{"type":"text","text":"display only","annotations":{"audience":["user"]}}`),
	}, factory.SupportsPromptContent)
	if err != nil {
		t.Fatal(err)
	}
	for i := range message.Blocks {
		message.Blocks[i].Audience = nil // Older payloads retained only the original ACP metadata.
	}
	state.Agent.Core().State().ReplaceMessages([]agentcore.Message{message})
	if err := manager.CloseSession(context.Background(), state.SessionID); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(factory.store.history[state.SessionID])
	if err != nil {
		t.Fatal(err)
	}
	var snapshot agentcore.StateSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	factory.store.history[state.SessionID] = snapshot
	restored, err := manager.RestoreSessionWithOptions(context.Background(), state.SessionID, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	history := restored.Agent.Core().State().Messages()
	projected := agentcore.DefaultConvertToLLM(history)
	if len(projected) != 1 || projected[0].Content != "human task\nsynthetic context" || history[0].UserInputText() != "human task" {
		t.Fatalf("restored annotations became model/user task text: %#v", projected)
	}
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
	if err := server.replaySession(restored); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"display only", "synthetic context", `"audience":["user"]`, `"audience":["assistant"]`} {
		if !strings.Contains(string(output.Bytes()), want) {
			t.Fatalf("replay lost original annotated content %q: %s", want, output.Bytes())
		}
	}
	for _, input := range []string{
		`{"type":"text","text":"hidden","annotations":{"audience":["system"]}}`,
		`{"type":"text","text":"hidden","annotations":{"audience":"user"}}`,
	} {
		if _, err := parsePrompt([]json.RawMessage{json.RawMessage(input)}, factory.SupportsPromptContent); err == nil {
			t.Fatal("invalid audience was silently accepted", input)
		}
	}
}
func TestSessionListPropagatesStorageFailureAndCancellation(t *testing.T) {
	manager, factory, cwd := fullStandardManager(t)
	defer manager.Cleanup()
	if _, err := manager.CreateSession(cwd, "active"); err != nil {
		t.Fatal(err)
	}
	storageErr := errors.New("index unreadable")
	store := &failingSessionListStore{SessionStore: factory.store, err: storageErr}
	manager.sessionStore = store
	if sessions, err := manager.ListSessionsContext(context.Background(), ""); !errors.Is(err, storageErr) || sessions != nil {
		t.Fatalf("partial/active list masked failure: %v %v", sessions, err)
	}
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
	server.handleListSessions(&JSONRPCRequest{ID: 1, Params: json.RawMessage(`{}`)})
	var response JSONRPCResponse
	if err := json.Unmarshal(output.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Error == nil || len(response.Result) != 0 || !bytes.Contains(output.Bytes(), []byte("index unreadable")) {
		t.Fatalf("storage failure became list success: %s", output.Bytes())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	store.called = false
	if _, err := manager.ListSessionsContext(ctx, ""); !errors.Is(err, context.Canceled) || store.called {
		t.Fatal("cancelled request reached storage or lost cancellation")
	}
}
