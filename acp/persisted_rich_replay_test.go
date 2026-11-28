package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestPersistedNamedRichUserReplaysAfterResumeAndReconnect(t *testing.T) {
	manager, factory, cwd := fullStandardManager(t)
	state, err := manager.CreateSession(cwd, "session")
	if err != nil {
		t.Fatal(err)
	}
	user, err := parsePrompt([]json.RawMessage{
		json.RawMessage(`{"type":"text","text":"standard fixture task"}`),
		json.RawMessage(`{"type":"image","data":"aGk=","mimeType":"image/png"}`),
		json.RawMessage(`{"type":"resource","resource":{"uri":"file:///context.txt","text":"embedded fixture context","mimeType":"text/plain"}}`),
	}, factory.SupportsPromptContent)
	if err != nil {
		t.Fatal(err)
	}
	// A host may retain a sender name in its durable chat row. Original ACP
	// prompt metadata still identifies this as public input, not host DATA.
	user.Name = "user"
	state.Agent.Core().State().ReplaceMessages([]agentcore.Message{
		{Role: agentcore.RoleUser, Name: "covo_project_context", Content: "private host DATA"},
		user,
		{Role: agentcore.RoleAssistant, Content: "tool narration", ToolCalls: []agentcore.ToolCall{{ID: "call", Name: "read_file", Arguments: `{"path":"context.txt"}`}}},
		{Role: agentcore.RoleTool, ToolCallID: "call", Name: "read_file", Content: "tool result"},
		{Role: agentcore.RoleAssistant, Content: "accepted fixture answer", Blocks: []agentcore.ContentBlock{{Kind: agentcore.BlockKindText, Text: "accepted fixture answer"}}},
	})
	if err := manager.CloseSession(context.Background(), state.SessionID); err != nil {
		t.Fatal(err)
	}
	// Exercise actual encoding/decoding, rather than an in-memory snapshot that
	// would accidentally preserve typed metadata values unsupported by JSON.
	data, err := json.Marshal(factory.store.history[state.SessionID])
	if err != nil {
		t.Fatal(err)
	}
	var snapshot agentcore.StateSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	factory.store.history[state.SessionID] = snapshot
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
	params, _ := json.Marshal(ResumeSessionParams{SessionID: state.SessionID, CWD: cwd})
	server.handleResumeSession(&JSONRPCRequest{ID: 1, Params: params})
	assertOnlyCommandCatalogUpdates(t, output.Bytes())
	output = &lockedBuffer{}
	server.writer = output
	// Reconnect with newly supplied grants. Saving the source snapshot before
	// replacement must not admit another user message or append assistant text.
	params, _ = json.Marshal(LoadSessionParams{SessionID: state.SessionID, CWD: cwd, AdditionalDirectories: []string{cwd}})
	server.handleLoadSession(&JSONRPCRequest{ID: 2, Params: params})
	wire := output.Bytes()
	if bytes.Contains(wire, []byte(`"error"`)) || bytes.Contains(wire, []byte("private host DATA")) {
		t.Fatalf("restore failed or internal DATA leaked: %s", wire)
	}
	for _, want := range []string{"standard fixture task", `"type":"image"`, `"type":"resource"`, "embedded fixture context", `"toolCallId":"call"`} {
		if !bytes.Contains(wire, []byte(want)) {
			t.Fatalf("persisted rich input missing %q: %s", want, wire)
		}
	}
	if bytes.Count(wire, []byte("accepted fixture answer")) != 1 {
		t.Fatalf("snapshot reconnect duplicated accepted text: %s", wire)
	}
	restored := manager.GetSession(state.SessionID).Agent.Core().State().Messages()
	if len(restored) != len(snapshot.Messages) {
		t.Fatalf("snapshot reconnect changed message count: %d != %d", len(restored), len(snapshot.Messages))
	}
}

func TestEmptyStoredACPContentFallsBackToTypedMessage(t *testing.T) {
	output := &lockedBuffer{}
	publishMessageText("session", agentcore.Message{
		Role: agentcore.RoleUser, Content: "user text",
		Metadata: map[string]any{"acp.prompt": []any{}},
		Blocks:   []agentcore.ContentBlock{{Kind: agentcore.BlockKindImage, URL: "data:image/png;base64,aGk="}},
	}, NewServer(ServerConfig{Writer: output}).writeNotification)
	if !bytes.Contains(output.Bytes(), []byte("user text")) || !bytes.Contains(output.Bytes(), []byte(`"type":"image"`)) {
		t.Fatalf("empty stored metadata suppressed fallback: %s", output.Bytes())
	}
}

func TestLifecycleSnapshotFactoryBypassesAppendOrientedCoreSave(t *testing.T) {
	manager, factory, cwd := fullStandardManager(t)
	factory.store.appendOnly = true
	state, err := manager.CreateSession(cwd, "session")
	if err != nil {
		t.Fatal(err)
	}
	state.Agent.Core().State().ReplaceMessages([]agentcore.Message{
		{Role: agentcore.RoleUser, Content: "user"},
		{Role: agentcore.RoleAssistant, Content: "answer"},
	})
	// Simulate history already appended by a host lifecycle hook.
	factory.store.history[state.SessionID] = state.Agent.Core().State().Snapshot()
	options, _ := sessionOptions(nil, nil, []string{cwd})
	if _, err := manager.RestoreSessionWithOptions(context.Background(), state.SessionID, cwd, options); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ForkSessionWithOptions(context.Background(), state.SessionID, cwd, nil); err != nil {
		t.Fatal(err)
	}
	if err := manager.CloseSession(context.Background(), state.SessionID); err != nil {
		t.Fatal(err)
	}
	if factory.store.coreSaves != 0 || factory.snapshotSaves != 3 {
		t.Fatalf("lifecycle used append core save: core=%d snapshot=%d", factory.store.coreSaves, factory.snapshotSaves)
	}
	if len(factory.store.history[state.SessionID].Messages) != 2 {
		t.Fatal("reconnect/close duplicated durable messages")
	}
	manager.Cleanup()
	if factory.store.coreSaves != 0 {
		t.Fatal("cleanup used append-oriented core store")
	}
}

type legacySnapshotFactory struct{ AgentFactory }

func TestLegacyLifecycleStillUsesCoreSaveState(t *testing.T) {
	store := newStandardMemoryStore()
	core := agentcore.New(agentcore.NewConfig(agentcore.WithStore(store)))
	factory := &coreAgentFactory{instance: &coreAgentInstance{core: core}}
	manager := NewSessionManager(SessionManagerConfig{AgentFactory: legacySnapshotFactory{factory}, SessionStore: store})
	defer manager.Cleanup()
	state, err := manager.CreateSession(".", "session")
	if err != nil {
		t.Fatal(err)
	}
	state.Agent.Core().State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "legacy"})
	if err := manager.CloseSession(context.Background(), state.SessionID); err != nil {
		t.Fatal(err)
	}
	if store.coreSaves != 1 || len(store.history[state.SessionID].Messages) != 1 {
		t.Fatal("legacy snapshot fallback was lost")
	}
}
