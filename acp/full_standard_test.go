package acp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

type standardMemoryStore struct {
	mu                          sync.Mutex
	metas                       map[string]SessionMeta
	history                     map[string]agentcore.StateSnapshot
	saveErr, metaErr, deleteErr error
	order                       []string
	appendOnly                  bool
	coreSaves                   int
}

func newStandardMemoryStore() *standardMemoryStore {
	return &standardMemoryStore{metas: map[string]SessionMeta{}, history: map[string]agentcore.StateSnapshot{}}
}
func (s *standardMemoryStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.history, id)
	return nil
}
func (s *standardMemoryStore) List(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for key := range s.history {
		keys = append(keys, key)
	}
	return keys, nil
}
func (s *standardMemoryStore) Has(_ context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.history[id]
	return ok, nil
}
func (s *standardMemoryStore) Save(_ context.Context, id string, snapshot agentcore.StateSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveErr != nil {
		return s.saveErr
	}
	s.coreSaves++
	if s.appendOnly {
		snapshot.Messages = append(s.history[id].Messages, snapshot.Messages...)
	}
	s.history[id] = snapshot
	s.order = append(s.order, "history-save")
	return nil
}
func (s *standardMemoryStore) Load(_ context.Context, id string) (agentcore.StateSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.history[id]
	if !ok {
		return value, os.ErrNotExist
	}
	return value, nil
}
func (s *standardMemoryStore) LoadSessionMeta(id string) (SessionMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.metas[id]
	if !ok {
		return value, os.ErrNotExist
	}
	return value, nil
}
func (s *standardMemoryStore) SaveSessionMeta(meta SessionMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.metaErr != nil {
		return s.metaErr
	}
	s.metas[meta.SessionID] = meta
	s.order = append(s.order, "metadata-save")
	return nil
}
func (s *standardMemoryStore) ListSessions(string) []SessionMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []SessionMeta
	for _, value := range s.metas {
		result = append(result, value)
	}
	return result
}
func (s *standardMemoryStore) DeleteSessionMeta(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteErr != nil {
		return s.deleteErr
	}
	delete(s.metas, id)
	s.order = append(s.order, "metadata-delete")
	return nil
}

type fullStandardAgent struct {
	core                     *agentcore.Agent
	model, mode, effort      string
	closed                   atomic.Bool
	failure                  error
	started, release, joined chan struct{}
}

func (a *fullStandardAgent) Core() *agentcore.Agent { return a.core }
func (a *fullStandardAgent) Model() string          { return a.model }
func (a *fullStandardAgent) Mode() string           { return a.mode }
func (a *fullStandardAgent) Effort() string         { return a.effort }
func (a *fullStandardAgent) AvailableEfforts() []string {
	if a.model == "plain" {
		return nil
	}
	return []string{"default", "low", "high"}
}
func (a *fullStandardAgent) SetEffortContext(ctx context.Context, effort string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.failure != nil {
		return a.failure
	}
	if effort != "" {
		found := false
		for _, option := range a.AvailableEfforts() {
			found = found || option == effort
		}
		if !found {
			return errors.New("unsupported effort")
		}
	}
	a.effort = effort
	return nil
}
func (a *fullStandardAgent) Rebuild(mode, model string) error {
	a.mode, a.model = mode, model
	return nil
}
func (a *fullStandardAgent) Run(ctx context.Context, input string) (string, error) {
	return a.core.Run(ctx, input)
}
func (a *fullStandardAgent) RunWithMessage(ctx context.Context, input agentcore.Message) (string, error) {
	if a.started != nil {
		close(a.started)
		<-ctx.Done()
		<-a.release
		close(a.joined)
		return "", ctx.Err()
	}
	return a.core.RunWithMessage(ctx, input)
}
func (a *fullStandardAgent) Close() { a.closed.Store(true); a.core.Close() }

type fullStandardFactory struct {
	store                          *standardMemoryStore
	instances                      []*fullStandardAgent
	options                        []json.RawMessage
	forkErr, restoreErr, deleteErr error
	deleted                        []string
	snapshotSaves                  int
}

func (*fullStandardFactory) DefaultModel() string { return "provider:model" }
func (*fullStandardFactory) DefaultMode() string  { return "code" }
func (*fullStandardFactory) AvailableModes() []SessionMode {
	return []SessionMode{{ID: "code", Name: "Code"}}
}
func (*fullStandardFactory) AvailableModels() []ModelInfo {
	return []ModelInfo{{ModelID: "plain", Name: "Plain"}}
}
func (*fullStandardFactory) SupportsAdditionalDirectories() bool { return true }
func (*fullStandardFactory) SupportsPromptContent(kind string) bool {
	return kind == "text" || kind == "image" || kind == "resource" || kind == "resource_link"
}
func (f *fullStandardFactory) CreateAgent(ctx context.Context, id, cwd, model, mode string) (AgentInstance, error) {
	return f.CreateAgentWithOptions(ctx, id, cwd, model, mode, nil)
}
func (f *fullStandardFactory) CreateAgentWithOptions(_ context.Context, _, _, model, mode string, options json.RawMessage) (AgentInstance, error) {
	agent := &fullStandardAgent{core: agentcore.New(agentcore.NewConfig(agentcore.WithProvider(streamingACPProvider{}), agentcore.WithStreaming(true), agentcore.WithStore(f.store))), model: model, mode: mode, effort: "default"}
	if model == "plain" {
		agent.effort = ""
	}
	f.instances = append(f.instances, agent)
	f.options = append(f.options, append(json.RawMessage(nil), options...))
	return agent, nil
}
func (f *fullStandardFactory) RestoreAgentWithOptions(ctx context.Context, id, cwd, model, mode string, options json.RawMessage) (AgentInstance, error) {
	if f.restoreErr != nil {
		return nil, f.restoreErr
	}
	agent, err := f.CreateAgentWithOptions(ctx, id, cwd, model, mode, options)
	if err != nil {
		return nil, err
	}
	if err := agent.Core().LoadState(ctx, id); err != nil {
		closeSessionAgent(agent)
		return nil, err
	}
	return agent, nil
}
func (f *fullStandardFactory) ForkAgentWithOptions(ctx context.Context, id, cwd, model, mode string, options json.RawMessage, snapshot agentcore.StateSnapshot) (AgentInstance, error) {
	if f.forkErr != nil {
		return nil, f.forkErr
	}
	agent, err := f.CreateAgentWithOptions(ctx, id, cwd, model, mode, options)
	if err != nil {
		return nil, err
	}
	agent.Core().State().Restore(snapshot)
	return agent, nil
}
func (f *fullStandardFactory) DeleteAgentSession(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	delete(f.store.history, id)
	f.store.order = append(f.store.order, "history-delete")
	return nil
}
func (f *fullStandardFactory) SaveAgentSession(_ context.Context, id string, snapshot agentcore.StateSnapshot) error {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	if f.store.saveErr != nil {
		return f.store.saveErr
	}
	f.snapshotSaves++
	f.store.history[id] = snapshot
	f.store.order = append(f.store.order, "history-save")
	return nil
}

func fullStandardManager(t *testing.T) (*SessionManager, *fullStandardFactory, string) {
	t.Helper()
	cwd, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	factory := &fullStandardFactory{store: newStandardMemoryStore()}
	manager := NewSessionManager(SessionManagerConfig{AgentFactory: factory, SessionStore: factory.store})
	t.Cleanup(manager.Cleanup)
	return manager, factory, cwd
}

func TestFullStandardCapabilitiesAreOptionalAndHonest(t *testing.T) {
	manager, _, _ := fullStandardManager(t)
	caps := NewServer(ServerConfig{SessionManager: manager}).agentCapabilities()
	if !caps.LoadSession || !caps.PromptCapabilities.Image || !caps.PromptCapabilities.EmbeddedContext || caps.PromptCapabilities.Audio ||
		caps.SessionCapabilities.Fork == nil || caps.SessionCapabilities.Close == nil || caps.SessionCapabilities.Delete == nil ||
		caps.SessionCapabilities.AdditionalDirectories == nil {
		t.Fatalf("missing implemented capabilities: %+v", caps)
	}
	generic := NewServer(ServerConfig{SessionManager: NewSessionManager(SessionManagerConfig{AgentFactory: &coreAgentFactory{}})}).agentCapabilities()
	if generic.LoadSession || generic.PromptCapabilities.Image || generic.PromptCapabilities.EmbeddedContext || generic.SessionCapabilities.Fork != nil || generic.SessionCapabilities.Delete != nil {
		t.Fatalf("generic factory fabricated capabilities: %+v", generic)
	}
}

func TestFullStandardContentShapesAndRejection(t *testing.T) {
	supports := func(string) bool { return true }
	for _, input := range []string{
		`{"type":"text"}`, `{"type":"text","text":1}`, `{"type":"unknown"}`,
		`{"type":"audio","data":"aGk=","mimeType":"audio/wav"}`,
		`{"type":"image","data":"!!","mimeType":"image/png"}`,
		`{"type":"image","data":"aGk=","mimeType":"application/pdf"}`,
		`{"type":"image","uri":"relative.png","mimeType":"image/png"}`,
		`{"type":"resource","resource":{"uri":"file:///x","blob":"aGk=","mimeType":"application/pdf"}}`,
		`{"type":"resource","resource":{"uri":"file:///x","text":"hi","blob":"aGk="}}`,
		`{"type":"resource","resource":{"uri":"file:///x","text":"hi","mimeType":"application/octet-stream"}}`,
		`{"type":"resource_link","uri":"relative"}`,
	} {
		if _, err := parsePrompt([]json.RawMessage{json.RawMessage(input)}, supports); err == nil {
			t.Fatalf("malformed/unsupported input accepted: %s", input)
		}
	}
	blocks := []json.RawMessage{
		json.RawMessage(`{"type":"text","text":"question","annotations":{"audience":["assistant"]}}`),
		json.RawMessage(`{"type":"image","data":"aGk=","mimeType":"image/png","uri":"file:///image.png"}`),
		json.RawMessage(`{"type":"image","uri":"file:///never-read.png","mimeType":"image/png"}`),
		json.RawMessage(`{"type":"resource","resource":{"uri":"file:///x.txt","text":"supplied text","mimeType":"text/plain"}}`),
		json.RawMessage(`{"type":"resource","resource":{"uri":"file:///y.json","blob":"eyJhIjoxfQ==","mimeType":"application/json"}}`),
		json.RawMessage(`{"type":"resource","resource":{"uri":"file:///z.png","blob":"aGk=","mimeType":"image/png"}}`),
		json.RawMessage(`{"type":"resource_link","uri":"file:///never-read.txt","name":"reference"}`),
	}
	message, err := parsePrompt(blocks, supports)
	if err != nil {
		t.Fatal(err)
	}
	if message.Content != "" || len(message.Blocks) != len(blocks) || message.Blocks[1].URL != "data:image/png;base64,aGk=" ||
		message.Blocks[2].Kind != agentcore.BlockKindResourceLink || message.Blocks[4].Text != `{"a":1}` || message.Blocks[5].Blob != "aGk=" {
		t.Fatalf("typed input lost: %#v", message)
	}
	manager, _, cwd := fullStandardManager(t)
	state, err := manager.CreateSession(cwd, "rich")
	if err != nil {
		t.Fatal(err)
	}
	state.Agent.Core().State().AddMessage(message)
	output := &lockedBuffer{}
	NewServer(ServerConfig{SessionManager: manager, Writer: output}).replaySession(state)
	lines := bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n"))
	if len(lines) != len(blocks) {
		t.Fatalf("replay lost rich blocks: %s", output.Bytes())
	}
	for i, line := range lines {
		var value struct {
			Params struct {
				Update struct {
					Content json.RawMessage `json:"content"`
				} `json:"update"`
			} `json:"params"`
		}
		if err := json.Unmarshal(line, &value); err != nil {
			t.Fatal(err)
		}
		var want, got any
		_ = json.Unmarshal(blocks[i], &want)
		_ = json.Unmarshal(value.Params.Update.Content, &got)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("replay block %d differs: %s", i, line)
		}
	}
}

func TestFullStandardForkCopiesHistoryNotConnectionsOrGrants(t *testing.T) {
	manager, factory, cwd := fullStandardManager(t)
	options, _ := sessionOptions([]any{map[string]any{"name": "secret-server", "token": "secret"}}, nil, []string{cwd})
	source, err := manager.CreateSessionWithOptions(context.Background(), cwd, "source", options)
	if err != nil {
		t.Fatal(err)
	}
	source.Agent.Core().State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "history", Metadata: map[string]any{"nested": map[string]any{"value": "source"}}})
	source.Agent.(*fullStandardAgent).effort = "high"
	source.Effort = "high"
	fork, err := manager.ForkSessionWithOptions(context.Background(), source.SessionID, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fork.SessionID == source.SessionID || fork.Agent == source.Agent || fork.Model != source.Model || fork.Mode != source.Mode || fork.Effort != "high" ||
		len(fork.AdditionalDirectories) != 0 || bytes.Contains(fork.options, []byte("secret")) {
		t.Fatalf("fork crossed isolation boundary: %+v", fork)
	}
	snapshot := fork.Agent.Core().State().Snapshot()
	snapshot.Messages[0].Metadata["nested"].(map[string]any)["value"] = "fork"
	fork.Agent.Core().State().Restore(snapshot)
	if source.Agent.Core().State().Messages()[0].Metadata["nested"].(map[string]any)["value"] != "source" {
		t.Fatal("fork metadata aliases source")
	}
	if len(factory.store.history[fork.SessionID].Messages) != 1 {
		t.Fatal("fork was not persisted without running tools/model")
	}
	if err := manager.CloseSession(context.Background(), source.SessionID); err != nil {
		t.Fatal(err)
	}
	fork2, err := manager.ForkSessionWithOptions(context.Background(), source.SessionID, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(fork2.Agent.Core().State().Messages()) != 1 || manager.GetSession(source.SessionID) != nil ||
		len(factory.store.metas[source.SessionID].AdditionalDirectories) != 1 {
		t.Fatal("persisted source history/grants were lost or source remained attached")
	}
}

func TestFullStandardDirectoryReplacementAndEffortSurviveRestart(t *testing.T) {
	manager, factory, cwd := fullStandardManager(t)
	options, _ := sessionOptions(nil, nil, []string{cwd})
	source, err := manager.CreateSessionWithOptions(context.Background(), cwd, "session", options)
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: &lockedBuffer{}})
	if err := server.applySelection(context.Background(), source, "effort", "high"); err != nil {
		t.Fatal(err)
	}
	if err := manager.CloseSession(context.Background(), source.SessionID); err != nil {
		t.Fatal(err)
	}
	restored, err := manager.RestoreSessionWithOptions(context.Background(), source.SessionID, cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Effort != "high" || restored.Agent.(*fullStandardAgent).Effort() != "high" || len(restored.AdditionalDirectories) != 0 ||
		len(factory.store.metas[source.SessionID].AdditionalDirectories) != 0 || !bytes.Contains(factory.options[len(factory.options)-1], []byte(`"effort":"high"`)) {
		t.Fatal("effort was not restored or omitted directory grants were inherited")
	}
	updated, err := manager.RestoreSessionWithOptions(context.Background(), source.SessionID, cwd, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.AdditionalDirectories) != 1 {
		t.Fatal("explicit replacement grants were not applied")
	}
	if err := server.applySelection(context.Background(), updated, "model", "plain"); err != nil {
		t.Fatal(err)
	}
	if updated.Effort != "" || bytes.Contains(updated.options, []byte(`"effort"`)) {
		t.Fatal("model retained an invalid effort")
	}
}

func TestFullStandardLifecycleFailuresAreExplicitAndRetryable(t *testing.T) {
	manager, factory, cwd := fullStandardManager(t)
	state, err := manager.CreateSession(cwd, "session")
	if err != nil {
		t.Fatal(err)
	}
	factory.store.saveErr = errors.New("history failure")
	if err := manager.CloseSession(context.Background(), state.SessionID); err == nil || manager.GetSession(state.SessionID) != state || state.Agent.(*fullStandardAgent).closed.Load() {
		t.Fatal("failed close discarded live session")
	}
	factory.store.saveErr = nil
	factory.deleteErr = errors.New("history delete failure")
	if err := manager.DeleteSession(context.Background(), state.SessionID); err == nil || manager.GetSession(state.SessionID) == nil {
		t.Fatal("failed deletion was hidden")
	}
	factory.deleteErr = nil
	factory.store.deleteErr = errors.New("metadata delete failure")
	if err := manager.DeleteSession(context.Background(), state.SessionID); err == nil || manager.GetSession(state.SessionID) != nil {
		t.Fatal("metadata deletion failure not explicit")
	}
	factory.store.deleteErr = nil
	if err := manager.DeleteSession(context.Background(), state.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := manager.DeleteSession(context.Background(), state.SessionID); err != nil {
		t.Fatal("missing deletion must be idempotent")
	}
	order := factory.store.order
	if len(order) < 2 || order[len(order)-2] != "history-delete" || order[len(order)-1] != "metadata-delete" {
		t.Fatalf("deletion order = %v", order)
	}
	if err := manager.CloseSession(context.Background(), "missing"); err != nil {
		t.Fatal(err)
	}
}

func TestFullStandardCloseCancelsAndJoinsBeforeRelease(t *testing.T) {
	manager, _, cwd := fullStandardManager(t)
	state, err := manager.CreateSession(cwd, "session")
	if err != nil {
		t.Fatal(err)
	}
	instance := state.Agent.(*fullStandardAgent)
	instance.started, instance.release, instance.joined = make(chan struct{}), make(chan struct{}), make(chan struct{})
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
	server.handlePrompt(context.Background(), &JSONRPCRequest{ID: 1, Params: json.RawMessage(`{"sessionId":"session","prompt":[{"type":"text","text":"run"}]}`)})
	<-instance.started
	done := make(chan error, 1)
	go func() { done <- manager.CloseSession(context.Background(), "session") }()
	select {
	case err := <-done:
		t.Fatalf("closed before joining: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	if instance.closed.Load() {
		t.Fatal("runtime closed while prompt active")
	}
	close(instance.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("close did not join")
	}
	if !instance.closed.Load() || !bytes.Contains(output.Bytes(), []byte(`"stopReason":"cancelled"`)) {
		t.Fatal("close lost cancellation terminal semantics")
	}
}

func TestFullStandardSetupRejectsInvalidDirectories(t *testing.T) {
	manager, _, cwd := fullStandardManager(t)
	server := NewServer(ServerConfig{SessionManager: manager})
	for _, dirs := range [][]string{{"relative"}, {filepath.Join(cwd, "missing-directory")}, {filepath.Join(cwd, "acp.go")}} {
		if err := server.validateSessionDirectories(cwd, dirs); err == nil {
			t.Fatalf("accepted invalid grants %v", dirs)
		}
	}

	if err := server.validateSessionDirectories(cwd, []string{cwd}); err != nil {
		t.Fatal(err)
	}
}

func TestParsePromptInfersOptionalResourceBlobMIME(t *testing.T) {
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	pdfBytes := []byte("%PDF-1.7\n%binary\n")
	supports := func(string) bool { return true }

	msg, err := parsePrompt([]json.RawMessage{
		json.RawMessage(`{"type":"resource","resource":{"uri":"file:///workspace/data.json","blob":"eyJhIjoxfQ=="}}`),
		json.RawMessage(`{"type":"resource","resource":{"uri":"file:///workspace/screenshot","blob":"` + base64.StdEncoding.EncodeToString(pngBytes) + `"}}`),
		json.RawMessage(`{"type":"resource","resource":{"uri":"file:///workspace/Makefile","blob":"YWxsOgoJZWNobyBoaQo="}}`),
	}, supports)
	if err != nil {
		t.Fatalf("expected optional mimeType inference to succeed: %v", err)
	}
	if len(msg.Blocks) != 3 {
		t.Fatalf("got %d blocks, want 3", len(msg.Blocks))
	}
	if msg.Blocks[0].MediaType != "application/json" || msg.Blocks[0].Text != `{"a":1}` {
		t.Fatalf("json blob inference = %+v", msg.Blocks[0])
	}
	if msg.Blocks[1].MediaType != "image/png" || msg.Blocks[1].Blob == "" {
		t.Fatalf("png blob sniffing = %+v", msg.Blocks[1])
	}
	if msg.Blocks[2].MediaType != "text/plain" || !strings.Contains(msg.Blocks[2].Text, "echo hi") {
		t.Fatalf("text blob sniffing = %+v", msg.Blocks[2])
	}

	if _, err := parsePrompt([]json.RawMessage{
		json.RawMessage(`{"type":"resource","resource":{"uri":"file:///workspace/doc","blob":"` + base64.StdEncoding.EncodeToString(pdfBytes) + `"}}`),
	}, supports); err == nil {
		t.Fatal("unsupported binary blob without mimeType must still be rejected")
	}
}

func TestCloseDiscardsUnpromptedNewSessionOnly(t *testing.T) {
	manager, factory, cwd := fullStandardManager(t)
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})

	call := func(id int, method string, params any) JSONRPCResponse {
		raw, _ := json.Marshal(params)
		prevLen := len(output.Bytes())
		server.handleRequest(context.Background(), &JSONRPCRequest{JSONRPC: "2.0", ID: id, Method: method, Params: raw})
		chunk := output.Bytes()[prevLen:]
		lines := bytes.Split(bytes.TrimSpace(chunk), []byte("\n"))
		var resp JSONRPCResponse
		for _, line := range lines {
			var candidate JSONRPCResponse
			if err := json.Unmarshal(line, &candidate); err == nil && candidate.ID != nil {
				resp = candidate
				break
			}
		}
		if resp.Error != nil {
			t.Fatalf("%s failed: %+v", method, resp.Error)
		}
		return resp
	}

	newSession := func(id int) string {
		resp := call(id, "session/new", NewSessionParams{CWD: cwd})
		var res NewSessionResult
		if err := json.Unmarshal(resp.Result, &res); err != nil {
			t.Fatal(err)
		}
		return res.SessionID
	}

	unusedID := newSession(1)
	promptedID := newSession(2)
	elsewhereID := newSession(3)

	// Mark promptedID as prompted via handlePrompt (and give it a message).
	server.clearUnprompted(promptedID)
	manager.GetSession(promptedID).Agent.Core().State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "hello"})

	// Simulate another client adding a message to elsewhereID without handlePrompt on this Server.
	manager.GetSession(elsewhereID).Agent.Core().State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "elsewhere"})

	// Pre-existing saved session loaded via session/load must also be preserved on close.
	saved, err := manager.CreateSession(cwd, "saved-session")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.CloseSession(context.Background(), saved.SessionID); err != nil {
		t.Fatal(err)
	}
	call(4, "session/load", LoadSessionParams{SessionID: "saved-session", CWD: cwd})

	for i, sid := range []string{unusedID, promptedID, elsewhereID, "saved-session"} {
		call(10+i, "session/close", CloseSessionParams{SessionID: sid})
	}

	if _, ok := factory.store.metas[unusedID]; ok {
		t.Fatalf("unprompted empty session %s should have been discarded on close", unusedID)
	}
	if _, ok := factory.store.history[unusedID]; ok {
		t.Fatalf("unprompted empty session %s history should have been discarded on close", unusedID)
	}
	for _, kept := range []string{promptedID, elsewhereID, "saved-session"} {
		if _, ok := factory.store.metas[kept]; !ok {
			t.Fatalf("session %s should have been kept on close", kept)
		}
	}
}

type liveStandardProvider struct{ release chan struct{} }

func (*liveStandardProvider) Complete(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return nil, errors.New("stream only")
}
func (p *liveStandardProvider) Stream(ctx context.Context, _ *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	ch := make(chan agentcore.StreamDelta, 3)
	ch <- agentcore.StreamDelta{Content: "live answer"}
	ch <- agentcore.StreamDelta{Blocks: []agentcore.ContentBlock{{Kind: agentcore.BlockKindThinking, Text: "live reasoning"}}}
	go func() {
		defer close(ch)
		select {
		case <-p.release:
			ch <- agentcore.StreamDelta{Done: true, FinishReason: "stop"}
		case <-ctx.Done():
		}
	}()
	return ch, nil
}

func TestFullStandardTextAndThinkingAreLiveBeforeCompletion(t *testing.T) {
	provider := &liveStandardProvider{release: make(chan struct{})}
	core := agentcore.New(agentcore.NewConfig(agentcore.WithProvider(provider), agentcore.WithStreaming(true)))
	manager := NewSessionManager(SessionManagerConfig{AgentFactory: &coreAgentFactory{instance: &coreAgentInstance{core: core}}})
	defer manager.Cleanup()
	cwd, _ := filepath.Abs(".")
	if _, err := manager.CreateSession(cwd, "session"); err != nil {
		t.Fatal(err)
	}
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
	server.handlePrompt(context.Background(), &JSONRPCRequest{ID: 1, Params: json.RawMessage(`{"sessionId":"session","prompt":[{"type":"text","text":"run"}]}`)})
	deadline := time.Now().Add(time.Second)
	for !bytes.Contains(output.Bytes(), []byte("live reasoning")) {
		if time.Now().After(deadline) {
			close(provider.release)
			t.Fatal("thinking withheld until completion")
		}
		time.Sleep(time.Millisecond)
	}
	if bytes.Contains(output.Bytes(), []byte(`"id":1`)) || !bytes.Contains(output.Bytes(), []byte("live answer")) {
		close(provider.release)
		t.Fatalf("text was not live: %s", output.Bytes())
	}
	close(provider.release)
	server.prompts.Wait()
	wire := output.Bytes()
	if bytes.Count(wire, []byte("live answer")) != 1 || bytes.Count(wire, []byte("live reasoning")) != 1 || bytes.Contains(wire, []byte("message_reset")) {
		t.Fatalf("accepted output duplicated live deltas: %s", wire)
	}
}

func TestFullStandardEffortSelectorUsesStandardCategory(t *testing.T) {
	manager, _, cwd := fullStandardManager(t)
	state, err := manager.CreateSession(cwd, "session")
	if err != nil {
		t.Fatal(err)
	}
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
	server.handleSetConfigOption(context.Background(), &JSONRPCRequest{ID: 1, Params: json.RawMessage(`{"sessionId":"session","configId":"effort","value":"high"}`)})
	if bytes.Contains(output.Bytes(), []byte(`"error"`)) || !bytes.Contains(output.Bytes(), []byte(`"category":"thought_level"`)) || state.Effort != "high" {
		t.Fatalf("standard effort selector failed: %s", output.Bytes())
	}
	state.Agent.(*fullStandardAgent).failure = errors.New("effort failure")
	server.handleSetConfigOption(context.Background(), &JSONRPCRequest{ID: 2, Params: json.RawMessage(`{"sessionId":"session","configId":"effort","value":"low"}`)})
	if !bytes.Contains(output.Bytes(), []byte(`"id":2,"error"`)) || state.Effort != "high" {
		t.Fatal("failed effort changed selection")
	}
}

func TestFullStandardReconnectFailureKeepsPriorHistoryAndGrants(t *testing.T) {
	manager, factory, cwd := fullStandardManager(t)
	state, err := manager.CreateSession(cwd, "session")
	if err != nil {
		t.Fatal(err)
	}
	state.Agent.Core().State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "keep"})
	factory.restoreErr = errors.New("reconnect failure")
	options, _ := sessionOptions(nil, nil, []string{cwd})
	if _, err := manager.RestoreSessionWithOptions(context.Background(), state.SessionID, cwd, options); err == nil ||
		manager.GetSession(state.SessionID) != state || state.Agent.(*fullStandardAgent).closed.Load() || len(state.AdditionalDirectories) != 0 ||
		state.Agent.Core().State().Messages()[0].Content != "keep" {
		t.Fatal("failed reconnect replaced prior session")
	}
}

func TestFullStandardForkFailuresNeverDeletePossiblyCommittedHistory(t *testing.T) {
	manager, factory, cwd := fullStandardManager(t)
	source, err := manager.CreateSession(cwd, "source")
	if err != nil {
		t.Fatal(err)
	}
	source.Agent.Core().State().AddMessage(agentcore.Message{Role: agentcore.RoleUser, Content: "history"})
	factory.forkErr = errors.New("commit outcome uncertain")
	if _, err := manager.ForkSessionWithOptions(context.Background(), source.SessionID, cwd, nil); err == nil || len(factory.deleted) != 0 {
		t.Fatal("factory error fabricated success or deleted history")
	}
	factory.forkErr = nil
	factory.store.metaErr = errors.New("metadata outcome uncertain")
	if _, err := manager.ForkSessionWithOptions(context.Background(), source.SessionID, cwd, nil); err == nil || len(factory.deleted) != 0 || len(factory.store.history) != 1 {
		t.Fatal("metadata error discarded potentially committed history")
	}
	factory.store.metaErr = nil
}

func TestFullStandardImageOnlyPromptRunsRichAndMalformedInputDoesNotRun(t *testing.T) {
	manager, _, cwd := fullStandardManager(t)
	state, err := manager.CreateSession(cwd, "session")
	if err != nil {
		t.Fatal(err)
	}
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
	server.handlePrompt(context.Background(), &JSONRPCRequest{ID: 1, Params: json.RawMessage(`{"sessionId":"session","prompt":[{"type":"image","mimeType":"image/png","data":"aGk="}]}`)})
	server.prompts.Wait()
	messages := state.Agent.Core().State().Messages()
	if len(messages) != 2 || len(messages[0].Blocks) != 1 || messages[0].Blocks[0].Kind != agentcore.BlockKindImage || bytes.Contains(output.Bytes(), []byte("attached")) {
		t.Fatalf("image-only prompt was dropped or flattened: %#v %s", messages, output.Bytes())
	}
	server.handlePrompt(context.Background(), &JSONRPCRequest{ID: 2, Params: json.RawMessage(`{"sessionId":"session","prompt":[{"type":"audio","data":"aGk="}]}`)})
	if len(state.Agent.Core().State().Messages()) != 2 || !bytes.Contains(output.Bytes(), []byte(`"id":2,"error"`)) {
		t.Fatal("invalid input mutated history")
	}
}

type terminalOnlyAuth struct{}

func (terminalOnlyAuth) AuthMethods() []any {
	return []any{TerminalAuthMethod{ID: "login", Name: "Login", Type: "terminal", Args: []string{"--login"}}}
}

func TestFullStandardClientAuthAndFilesystemCapabilities(t *testing.T) {
	server := NewServer(ServerConfig{AuthProvider: terminalOnlyAuth{}, Writer: &lockedBuffer{}})
	without, _ := json.Marshal(server.negotiatedAuthMethods(nil))
	with, _ := json.Marshal(server.negotiatedAuthMethods(&ClientCapabilities{Auth: &AuthCapabilities{Terminal: true}}))
	if bytes.Contains(without, []byte(`"type":"terminal"`)) || bytes.Contains(without, []byte(`"args"`)) || !bytes.Contains(with, []byte(`"type":"terminal"`)) {
		t.Fatal("terminal authentication was not negotiated")
	}
	server.clientCaps = &ClientCapabilities{FS: &FileSystemCapability{ReadTextFile: true}}
	if err := server.WriteTextFile("session", "path", nil); err == nil {
		t.Fatal("unadvertised write was attempted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := server.readTextFile(ctx, "session", "path"); !errors.Is(err, context.Canceled) {
		t.Fatal("filesystem request lost cancellation")
	}
}

func TestFullStandardSessionListPagination(t *testing.T) {
	manager, factory, cwd := fullStandardManager(t)
	for i := range 101 {
		meta := SessionMeta{SessionID: fmt.Sprintf("%03d", i), CWD: cwd, UpdatedAt: "2026-11-07T01:00:00Z", AdditionalDirectories: []string{cwd}}
		if err := factory.store.SaveSessionMeta(meta); err != nil {
			t.Fatal(err)
		}
	}
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
	server.handleListSessions(&JSONRPCRequest{ID: 1, Params: json.RawMessage(`{}`)})
	var response JSONRPCResponse
	if err := json.Unmarshal(output.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	var page ListSessionsResult
	if err := json.Unmarshal(response.Result, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Sessions) != 100 || page.NextCursor == "" || len(page.Sessions[0].AdditionalDirectories) != 1 {
		t.Fatal("first list page/grants missing")
	}
	output = &lockedBuffer{}
	server.writer = output
	params, _ := json.Marshal(ListSessionsParams{Cursor: page.NextCursor})
	server.handleListSessions(&JSONRPCRequest{ID: 2, Params: params})
	if err := json.Unmarshal(output.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(response.Result, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Sessions) != 1 || page.Sessions[0].SessionID != "000" {
		t.Fatalf("cursor skipped/duplicated sessions: %+v", page)
	}
}
