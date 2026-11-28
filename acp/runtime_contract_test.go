package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

type runtimeContractAgent struct {
	err  error
	core *agentcore.Agent
}

func (a *runtimeContractAgent) Run(context.Context, string) (string, error) { return "partial", a.err }
func (a *runtimeContractAgent) Core() *agentcore.Agent                      { return a.core }
func (*runtimeContractAgent) Model() string                                 { return "test:model" }
func (*runtimeContractAgent) Mode() string                                  { return "code" }

type runtimeContractFactory struct {
	agent   *runtimeContractAgent
	options json.RawMessage
}

func (f *runtimeContractFactory) CreateAgent(context.Context, string, string, string, string) (AgentInstance, error) {
	return f.agent, nil
}
func (f *runtimeContractFactory) CreateAgentWithOptions(_ context.Context, _, _, _, _ string, options json.RawMessage) (AgentInstance, error) {
	f.options = append(json.RawMessage(nil), options...)
	return f.agent, nil
}
func (*runtimeContractFactory) DefaultModel() string          { return "test:model" }
func (*runtimeContractFactory) DefaultMode() string           { return "general" }
func (*runtimeContractFactory) AvailableModes() []SessionMode { return nil }

type failingRuntimeStore struct{ err error }

func (s failingRuntimeStore) LoadSessionMeta(string) (SessionMeta, error) {
	return SessionMeta{}, s.err
}
func (failingRuntimeStore) SaveSessionMeta(SessionMeta) error { return nil }
func (failingRuntimeStore) ListSessions(string) []SessionMeta { return nil }

type runtimeRecordingStore struct{ lifecycleStore }

func (s *runtimeRecordingStore) SaveSessionMeta(meta SessionMeta) error {
	s.metas = append(s.metas, meta)
	return nil
}

func TestRuntimePromptOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		reason string
	}{
		{"success", nil, `"stopReason":"end_turn"`},
		{"failure", errors.New("quota exhausted"), `"message":"Agent execution failed"`},
		{"cancel", context.Canceled, `"stopReason":"cancelled"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := &runtimeContractFactory{agent: &runtimeContractAgent{err: tc.err, core: agentcore.New(agentcore.Config{})}}
			manager := NewSessionManager(SessionManagerConfig{AgentFactory: factory})
			defer manager.Cleanup()
			if _, err := manager.CreateSession(t.TempDir(), "session"); err != nil {
				t.Fatal(err)
			}
			output := &lockedBuffer{}
			server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
			server.handlePrompt(context.Background(), &JSONRPCRequest{ID: 1, Params: json.RawMessage(`{"sessionId":"session","prompt":[{"type":"text","text":"run"}]}`)})
			deadline := time.Now().Add(time.Second)
			for !bytes.Contains(output.Bytes(), []byte(`"id":1`)) {
				if time.Now().After(deadline) {
					t.Fatal("no terminal response")
				}
				time.Sleep(time.Millisecond)
			}
			if !bytes.Contains(output.Bytes(), []byte(tc.reason)) {
				t.Fatalf("wrong outcome: %s", output.Bytes())
			}
		})
	}
}

func TestRuntimeResumeNeverCreatesOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"missing", os.ErrNotExist, -32002},
		{"damaged", errors.New("damaged metadata"), -32603},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := &lifecycleFactory{}
			manager := NewSessionManager(SessionManagerConfig{AgentFactory: factory, SessionStore: failingRuntimeStore{tc.err}})
			output := &lockedBuffer{}
			server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
			server.handleResumeSession(&JSONRPCRequest{ID: 1, Params: json.RawMessage(`{"sessionId":"missing","cwd":"/tmp"}`)})
			var response JSONRPCResponse
			if err := json.Unmarshal(output.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.Error == nil || response.Error.Code != tc.code || factory.created.Load() != 0 {
				t.Fatalf("resume hid failure: %s", output.Bytes())
			}
		})
	}
}

func TestRuntimeSessionOptionsAreEphemeralAndModeIsActual(t *testing.T) {
	factory := &runtimeContractFactory{agent: &runtimeContractAgent{core: agentcore.New(agentcore.Config{})}}
	store := &runtimeRecordingStore{}
	manager := NewSessionManager(SessionManagerConfig{AgentFactory: factory, SessionStore: store})
	defer manager.Cleanup()
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
	server.handleNewSession(&JSONRPCRequest{ID: 1, Params: json.RawMessage(`{"cwd":"/tmp","mcpServers":[{"name":"host","command":"fixture","env":[{"name":"TOKEN","value":"ephemeral"}]}]}`)})
	if !bytes.Contains(factory.options, []byte("ephemeral")) || !bytes.Contains(output.Bytes(), []byte(`"currentModeId":"code"`)) {
		t.Fatalf("options/mode lost: %s %s", factory.options, output.Bytes())
	}
	encoded, err := json.Marshal(store.metas)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.metas) != 1 || bytes.Contains(encoded, []byte("ephemeral")) {
		t.Fatal("credentials persisted")
	}
}

func TestRuntimePermissionWaitIsCancellable(t *testing.T) {
	server := NewServer(ServerConfig{Writer: &lockedBuffer{}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := server.requestPermissionContext(ctx, "session", PermissionToolCall{}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
