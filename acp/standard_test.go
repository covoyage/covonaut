package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

type standardAttemptProvider struct {
	attempts atomic.Int64
	fail     bool
}

func (*standardAttemptProvider) Complete(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return nil, errors.New("streaming fixture only")
}

func (p *standardAttemptProvider) Stream(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	result := make(chan agentcore.StreamDelta, 3)
	if p.attempts.Add(1) == 1 {
		if p.fail {
			result <- agentcore.StreamDelta{Content: "unaccepted text"}
			result <- agentcore.StreamDelta{Err: errors.New("permanent fixture failure")}
		} else {
			result <- agentcore.StreamDelta{Blocks: []agentcore.ContentBlock{{Kind: agentcore.BlockKindThinking, Text: "rejected reasoning"}}}
			result <- agentcore.StreamDelta{Done: true, Usage: &agentcore.TokenUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}}
		}
	} else {
		result <- agentcore.StreamDelta{Content: "accepted answer"}
		result <- agentcore.StreamDelta{Done: true, FinishReason: "length", Usage: &agentcore.TokenUsage{PromptTokens: 10, CompletionTokens: 3, TotalTokens: 13}}
	}
	close(result)
	return result, nil
}

func TestStandardACPDoesNotRequireRetractionExtensions(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty-output-recovery", true: "failed-stream"}[fail], func(t *testing.T) {
			provider := &standardAttemptProvider{fail: fail}
			core := agentcore.New(agentcore.NewConfig(agentcore.WithProvider(provider), agentcore.WithStreaming(true)))
			if err := core.SetOutputRecoveryRetries(2); err != nil {
				t.Fatal(err)
			}
			factory := &coreAgentFactory{instance: &coreAgentInstance{core: core}}
			manager := NewSessionManager(SessionManagerConfig{AgentFactory: factory})
			if _, err := manager.CreateSession(t.TempDir(), "session"); err != nil {
				t.Fatal(err)
			}
			defer manager.Cleanup()
			output := &lockedBuffer{}
			server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
			server.handlePrompt(context.Background(), &JSONRPCRequest{ID: 1, Params: json.RawMessage(`{"sessionId":"session","prompt":[{"type":"text","text":"run"}]}`)})
			deadline := time.Now().Add(2 * time.Second)
			for !bytes.Contains(output.Bytes(), []byte(`"id":1`)) {
				if time.Now().After(deadline) {
					t.Fatalf("no response: %s", output.Bytes())
				}
				time.Sleep(time.Millisecond)
			}
			wire := output.Bytes()
			for _, rejected := range []string{"message_reset", "attempt_id"} {
				if bytes.Contains(wire, []byte(rejected)) {
					t.Fatalf("nonstandard/rejected output %q escaped: %s", rejected, wire)
				}
				live := "rejected reasoning"
				if fail {
					live = "unaccepted text"
				}
				if bytes.Count(wire, []byte(live)) != 1 {
					t.Fatalf("live delta missing or duplicated: %s", wire)
				}
			}
			if !fail && (bytes.Count(wire, []byte("accepted answer")) != 1 || !bytes.Contains(wire, []byte(`"totalTokens":25`))) {
				t.Fatalf("accepted answer or observed usage lost: %s", wire)
			}
			if !fail && !bytes.Contains(wire, []byte(`"stopReason":"max_tokens"`)) {
				t.Fatal("output limit was reported as normal completion")
			}
			if fail && !bytes.Contains(wire, []byte(`"error"`)) {
				t.Fatal("stream failure hidden")
			}
		})
	}
}

func TestStandardLoadReplaysButResumeDoesNot(t *testing.T) {
	factory := &coreAgentFactory{}
	manager := NewSessionManager(SessionManagerConfig{AgentFactory: factory})
	state, err := manager.CreateSession(t.TempDir(), "session")
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Cleanup()
	state.Agent.Core().State().ReplaceMessages([]agentcore.Message{
		{Role: agentcore.RoleSystem, Content: "private system"},
		{Role: agentcore.RoleUser, Name: "covo_project_context", Content: "private context"},
		{Role: agentcore.RoleUser, Content: "human request"},
		{Role: agentcore.RoleAssistant, Content: "narration", ToolCalls: []agentcore.ToolCall{{ID: "call", Name: "read", Arguments: `{"path":"fixture"}`}}},
		{Role: agentcore.RoleTool, ToolCallID: "call", Name: "read", Content: "tool output"},
		{Role: agentcore.RoleAssistant, Content: "final answer"},
	})
	for _, resume := range []bool{false, true} {
		output := &lockedBuffer{}
		server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
		params, err := json.Marshal(map[string]string{"sessionId": "session", "cwd": state.CWD})
		if err != nil {
			t.Fatal(err)
		}
		request := &JSONRPCRequest{ID: 1, Params: params}
		if resume {
			server.handleResumeSession(request)
		} else {
			server.handleLoadSession(request)
		}
		wire := output.Bytes()
		if bytes.Contains(wire, []byte("private")) {
			t.Fatalf("host internals replayed: %s", wire)
		}
		if resume {
			assertOnlyCommandCatalogUpdates(t, wire)
		} else {
			for _, content := range []string{"human request", "narration", "tool output", "final answer", `"toolCallId":"call"`} {
				if !bytes.Contains(wire, []byte(content)) {
					t.Fatalf("missing replay %q: %s", content, wire)
				}
			}
			if bytes.Index(wire, []byte("final answer")) > bytes.Index(wire, []byte(`"id":1`)) {
				t.Fatal("response preceded replay")
			}
		}
	}
}

type standardConfigAgent struct {
	*coreAgentInstance
	model, mode string
}

func (a *standardConfigAgent) Model() string { return a.model }
func (a *standardConfigAgent) Mode() string  { return a.mode }
func (a *standardConfigAgent) Rebuild(mode, model string) error {
	a.mode, a.model = mode, model
	return nil
}

func TestStandardConfigOptionsAreValidatedAndApplied(t *testing.T) {
	manager := NewSessionManager(SessionManagerConfig{AgentFactory: &coreAgentFactory{}})
	state, err := manager.CreateSession(t.TempDir(), "session")
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Cleanup()
	state.Agent = &standardConfigAgent{coreAgentInstance: &coreAgentInstance{core: state.Agent.Core()}, model: state.Model, mode: state.Mode}
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
	server.handleSetConfigOption(context.Background(), &JSONRPCRequest{ID: 1, Params: json.RawMessage(`{"sessionId":"session","configId":"model","value":"unknown"}`)})
	if !bytes.Contains(output.Bytes(), []byte(`"error"`)) {
		t.Fatal("unadvertised model accepted")
	}
	output = &lockedBuffer{}
	server.writer = output
	server.handleSetConfigOption(context.Background(), &JSONRPCRequest{ID: 2, Params: json.RawMessage(`{"sessionId":"session","configId":"model","value":"test"}`)})
	if bytes.Contains(output.Bytes(), []byte(`"error"`)) || !bytes.Contains(output.Bytes(), []byte(`"configOptions"`)) {
		t.Fatalf("invalid config result: %s", output.Bytes())
	}
	server.handleInitialize(&JSONRPCRequest{ID: 3})
	if bytes.Contains(output.Bytes(), []byte(`"fork"`)) {
		t.Fatal("unimplemented fork advertised")
	}
}
