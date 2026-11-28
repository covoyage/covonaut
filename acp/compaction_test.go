package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestCompactionRequiresExplicitNonNullClientCapability(t *testing.T) {
	for _, test := range []struct {
		capabilities string
		supported    bool
	}{
		{`{}`, false},
		{`{"session":null}`, false},
		{`{"session":{}}`, false},
		{`{"session":{"compaction":null}}`, false},
		{`{"session":{"compaction":{}}}`, true},
	} {
		var caps ClientCapabilities
		if err := json.Unmarshal([]byte(test.capabilities), &caps); err != nil {
			t.Fatal(err)
		}
		output := &lockedBuffer{}
		server := NewServer(ServerConfig{Writer: output})
		server.clientCaps = &caps
		if server.supportsCompaction() != test.supported {
			t.Fatalf("incorrect capability negotiation: %s", test.capabilities)
		}
		server.publishCompaction("session", "id", "completed", "manual", "summary", "")
		if bytes.Contains(output.Bytes(), []byte(`"sessionUpdate":"compaction_update"`)) != test.supported {
			t.Fatalf("unnegotiated update leaked or negotiated update missing: %s", output.Bytes())
		}
		if !test.supported && (!bytes.Contains(output.Bytes(), []byte(`"sessionUpdate":"session_info_update"`)) ||
			!bytes.Contains(output.Bytes(), []byte(`"io.covoyage/compaction":{"compactionId":"id","reason":"manual","status":"completed"}`))) {
			t.Fatalf("ordinary client lost neutral compaction marker: %s", output.Bytes())
		}
	}
}

func TestCompactionTerminalShapesAndSummaryReplay(t *testing.T) {
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{Writer: output})
	server.clientCaps = &ClientCapabilities{Session: &ClientSessionCapabilities{Compaction: &struct{}{}}}
	for _, status := range []string{"in_progress", "completed", "failed", "cancelled"} {
		server.publishCompaction("session", "id", status, "manual", "", "fixture failure")
	}
	lines := bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n"))
	for i, line := range lines {
		var frame struct {
			Params struct {
				Update map[string]json.RawMessage `json:"update"`
			} `json:"params"`
		}
		if err := json.Unmarshal(line, &frame); err != nil {
			t.Fatal(err)
		}
		_, hasSummary := frame.Params.Update["summary"]
		if hasSummary != (i != 0) || (i != 0 && string(frame.Params.Update["summary"]) != "null") {
			t.Fatalf("missing/null summary contract violated: %s", line)
		}
		if _, hasError := frame.Params.Update["error"]; hasError != (i == 2) {
			t.Fatalf("failure/cancellation error shape differs: %s", line)
		}
	}
	core := agentcore.New(agentcore.Config{})
	defer core.Close()
	core.State().ReplaceMessages([]agentcore.Message{
		{ID: "id", Role: agentcore.RoleSystem, Type: agentcore.MessageTypeCompactionSummary,
			Content:    "private internal summary scaffold",
			Compaction: &agentcore.CompactionRecord{ID: "id", Reason: "manual", Summary: "public compacted handoff"}},
		{Role: agentcore.RoleAssistant, Type: agentcore.MessageTypeCompactionSummary, Content: "internal compaction acknowledgement"},
	})
	output = &lockedBuffer{}
	server.writer = output
	if err := server.replaySession(&sessionState{SessionID: "session", Agent: &coreAgentInstance{core: core}}); err != nil {
		t.Fatal(err)
	}
	wire := output.Bytes()
	if bytes.Count(wire, []byte("public compacted handoff")) != 1 || bytes.Contains(wire, []byte("private internal")) ||
		bytes.Contains(wire, []byte("internal compaction acknowledgement")) || bytes.Contains(wire, []byte(`"status":"in_progress"`)) {
		t.Fatalf("summary replay leaked scaffolding or fabricated running state: %s", wire)
	}
}

func TestInvalidStoredCompactionFailsBeforeReplay(t *testing.T) {
	core := agentcore.New(agentcore.Config{})
	defer core.Close()
	core.State().AddMessage(agentcore.Message{ID: "different", Role: agentcore.RoleSystem, Type: agentcore.MessageTypeCompactionSummary,
		Compaction: &agentcore.CompactionRecord{ID: "id", Reason: "manual", Summary: "summary"}})
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{Writer: output})
	if err := server.replaySession(&sessionState{SessionID: "session", Agent: &coreAgentInstance{core: core}}); err == nil || len(output.Bytes()) != 0 {
		t.Fatal("corrupt compaction identity became successful partial replay")
	}
}

func TestNoopCompactionSettlesLiveNotification(t *testing.T) {
	core := agentcore.New(agentcore.Config{})
	defer core.Close()
	core.SetContextEngine(agentcore.NewTruncateEngine(agentcore.ContextEngineConfig{}))
	state := &sessionState{SessionID: "session", Agent: &coreAgentInstance{core: core}}
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{Writer: output})
	server.clientCaps = &ClientCapabilities{Session: &ClientSessionCapabilities{Compaction: &struct{}{}}}
	unregister := server.registerCompactionEvents(state)
	defer unregister()
	if err := core.ForceCompact(context.Background()); err != nil {
		t.Fatal(err)
	}
	core.FlushEvents()
	updates := outputUpdates(t, output.Bytes())
	if len(updates) != 2 || updates[0].Status != "in_progress" || updates[1].Status != "completed" ||
		updates[0].CompactionID == "" || updates[0].CompactionID != updates[1].CompactionID {
		t.Fatalf("noop notification remained in progress: %s", output.Bytes())
	}
	unregister()
	unregister()
	if err := core.ForceCompact(context.Background()); err != nil {
		t.Fatal(err)
	}
	core.FlushEvents()
	if len(outputUpdates(t, output.Bytes())) != 2 {
		t.Fatal("removed compaction listeners continued sending notifications")
	}
}
