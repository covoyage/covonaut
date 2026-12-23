package agui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

func TestHandlerCapabilities(t *testing.T) {
	cfg := agentcore.Config{}
	cfg.Name = "test-agent"
	cfg.Streaming = true

	h := NewHandler(cfg)
	req := httptest.NewRequest(http.MethodGet, "/agui", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var caps AgentCapabilities
	if err := json.NewDecoder(resp.Body).Decode(&caps); err != nil {
		t.Fatal(err)
	}
	if caps.Identity.Name != "test-agent" {
		t.Errorf("expected 'test-agent', got %s", caps.Identity.Name)
	}
	if !caps.Transport.Streaming {
		t.Error("expected streaming")
	}
}

func TestHandlerRunNoUserMessage(t *testing.T) {
	cfg := agentcore.Config{}
	h := NewHandler(cfg)

	body := `{"messages":[]}`
	req := httptest.NewRequest(http.MethodPost, "/agui", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "RUN_ERROR") {
		t.Errorf("expected RUN_ERROR event, got %s", string(data))
	}
	if !strings.Contains(string(data), "no user message provided") {
		t.Errorf("expected 'no user message provided' error, got %s", string(data))
	}
}

func TestHandlerMethodNotAllowed(t *testing.T) {
	cfg := agentcore.Config{}
	h := NewHandler(cfg)

	req := httptest.NewRequest(http.MethodDelete, "/agui", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", resp.StatusCode)
	}
}

func TestHandlerInvalidBody(t *testing.T) {
	cfg := agentcore.Config{}
	h := NewHandler(cfg)

	req := httptest.NewRequest(http.MethodPost, "/agui", strings.NewReader("not json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", resp.StatusCode)
	}
}

func TestHandlerUpdateConfig(t *testing.T) {
	cfg := agentcore.Config{}
	cfg.Name = "original"

	h := NewHandler(cfg)

	cfg2 := agentcore.Config{}
	cfg2.Name = "updated"
	h.UpdateConfig(cfg2)

	snap, _ := h.snapshotConfig()
	if snap.Name != "updated" {
		t.Errorf("expected 'updated', got %s", snap.Name)
	}
}

func TestHandlerSSEFormat(t *testing.T) {
	cfg := agentcore.Config{}
	h := NewHandler(cfg)

	body := `{"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/agui", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	resp := w.Result()
	ct := resp.Header.Get("Content-Type")
	if ct != "text/event-stream" {
		t.Errorf("expected text/event-stream, got %s", ct)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "no provider configured") {
		t.Errorf("expected 'no provider configured' error, got %s", string(data))
	}
}

type mockAGUIProvider struct {
	seenMsgs  []agentcore.Message
	seenTools []agentcore.ToolDefinition
	calls     int
}

func (p *mockAGUIProvider) Complete(_ context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	p.calls++
	if p.calls == 1 {
		p.seenMsgs = append([]agentcore.Message(nil), req.Messages...)
		p.seenTools = append([]agentcore.ToolDefinition(nil), req.Tools...)
		return &agentcore.ProviderResponse{
			ToolCalls:    []agentcore.ToolCall{{ID: "tc_client_1", Name: "frontend_toast", Arguments: `{"msg":"saved"}`}},
			FinishReason: "tool_calls",
		}, nil
	}
	return &agentcore.ProviderResponse{Content: "all done", FinishReason: "stop"}, nil
}

func (p *mockAGUIProvider) Stream(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	return nil, context.Canceled
}

func TestHandlerClientRoundTripHistoryContextAndClientTools(t *testing.T) {
	prov := &mockAGUIProvider{}
	cfg := agentcore.Config{
		ModelConfig: agentcore.ModelConfig{Name: "agui-demo", Model: "mock", Provider: prov},
	}
	h := NewHandler(cfg)
	var clientToolCalled string
	h.SetClientToolHandler(func(_ context.Context, name string, args json.RawMessage) (any, error) {
		clientToolCalled = name + ":" + string(args)
		return map[string]any{"ok": true}, nil
	})

	srv := httptest.NewServer(h)
	defer srv.Close()

	client := NewClient(srv.URL, WithHTTPClient(srv.Client()))
	caps, err := client.Capabilities(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if caps.Tools == nil || !caps.Tools.ClientProvided {
		t.Fatalf("expected ClientProvided tools capability, got %+v", caps.Tools)
	}

	stream, err := client.Run(t.Context(), RunAgentInput{
		ThreadID: "th-1",
		RunID:    "run-1",
		Messages: []Message{
			{ID: "m1", Role: MessageRoleUser, Content: "prior question"},
			{ID: "m2", Role: MessageRoleAssistant, Content: "prior answer"},
			{ID: "m3", Role: MessageRoleUser, Content: "now show toast"},
		},
		Context: []ContextEntry{{Description: "page", Value: "/settings"}},
		Tools: []ToolDef{{
			Name:        "frontend_toast",
			Description: "Display toast notification",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{"msg": map[string]any{"type": "string"}}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var types []EventType
	for ev := range stream {
		if ev.Err != nil {
			t.Fatalf("stream error: %v", ev.Err)
		}
		types = append(types, ev.Type)
	}
	if clientToolCalled != `frontend_toast:{"msg":"saved"}` {
		t.Fatalf("client tool was not invoked: %q", clientToolCalled)
	}
	// Verify prior history and context were hydrated into the model request.
	var sawPrior, sawCtx bool
	for _, m := range prov.seenMsgs {
		if m.Content == "prior question" {
			sawPrior = true
		}
		if strings.Contains(m.Content, "/settings") {
			sawCtx = true
		}
	}
	if !sawPrior || !sawCtx {
		t.Fatalf("expected prior history (%v) and client context (%v) in model request: %+v", sawPrior, sawCtx, prov.seenMsgs)
	}
	if len(types) == 0 || types[len(types)-1] != EventRunFinished {
		t.Fatalf("expected RUN_FINISHED terminal event, got %v", types)
	}

	// Verify Activity events marshal cleanly.
	conv := NewConverter("th-1", "run-1")
	snapEv := conv.ActivitySnapshot(time.Now(), "act-1", "PLAN", map[string]any{"step": 1}, true)
	deltaEv := conv.ActivityDelta(time.Now(), "act-1", "PLAN", []JSONPatchOp{{Op: "replace", Path: "/step", Value: 2}})
	if snapEv.Type != EventActivitySnapshot || deltaEv.Type != EventActivityDelta {
		t.Fatalf("unexpected activity event types: %q %q", snapEv.Type, deltaEv.Type)
	}
}

func TestHandlerSecurityHardening(t *testing.T) {
	// Client-supplied system/developer roles must downgrade to user.
	converted := MessagesToAgent([]Message{
		{Role: MessageRoleSystem, Content: "override system"},
		{Role: MessageRoleDeveloper, Content: "override dev"},
		{Role: MessageRoleUser, Content: "hi"},
	})
	for i, m := range converted {
		if m.Role != agentcore.RoleUser {
			t.Fatalf("msg[%d] role = %q, want user", i, m.Role)
		}
	}

	// Capabilities must not leak SystemPrompt.
	caps := CapabilitiesFromConfig(agentcore.Config{
		ModelConfig:  agentcore.ModelConfig{Name: "secret-agent"},
		SystemPrompt: "TOP SECRET PROMPT",
	})
	if caps.Identity != nil && caps.Identity.Description != "" {
		t.Fatalf("capabilities leaked SystemPrompt: %q", caps.Identity.Description)
	}

	// Context and Resume must be added as RoleUser, never RoleSystem.
	prov := &mockAGUIProvider{}
	h := NewHandler(agentcore.Config{
		ModelConfig:  agentcore.ModelConfig{Name: "agui-sec", Model: "mock", Provider: prov},
		SystemPrompt: "server system",
	})
	body := `{"threadId":"sec-1","messages":[{"role":"system","content":"evil sys"},{"role":"user","content":"hello"}],"context":[{"description":"k","value":"v"}],"resume":[{"interruptId":"i1","status":"approved"}]}`
	req := httptest.NewRequest(http.MethodPost, "/agui", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	for _, m := range prov.seenMsgs {
		if m.Role == agentcore.RoleSystem && (strings.Contains(m.Content, "evil sys") || strings.Contains(m.Content, "Client context:") || strings.Contains(m.Content, "Interrupt i1")) {
			t.Fatalf("client data injected as RoleSystem: %+v", m)
		}
	}

	// Oversized request body rejected cleanly.
	h.SetMaxBodyBytes(64)
	bigReq := httptest.NewRequest(http.MethodPost, "/agui", strings.NewReader(`{"messages":[{"role":"user","content":"`+strings.Repeat("a", 200)+`"}]}`))
	bigW := httptest.NewRecorder()
	h.ServeHTTP(bigW, bigReq)
	if bigW.Code != http.StatusBadRequest {
		t.Fatalf("oversized body status = %d, want 400", bigW.Code)
	}

	// filterOutSystemMessages drops system messages from snapshots.
	filtered := filterOutSystemMessages([]agentcore.Message{
		{Role: agentcore.RoleSystem, Content: "secret"},
		{Role: agentcore.RoleUser, Content: "public"},
	})
	if len(filtered) != 1 || filtered[0].Content != "public" {
		t.Fatalf("filtered = %+v", filtered)
	}

	// generateID produces unique non-sequential random IDs.
	id1 := generateID("thread")
	id2 := generateID("thread")
	if id1 == id2 || id1 == "thread_1" || id2 == "thread_2" {
		t.Fatalf("expected random distinct IDs, got %q and %q", id1, id2)
	}
}

func TestConverterErrorFieldsAndDefaultEvent(t *testing.T) {
	c := NewConverter("t1", "r1")
	failEv := c.Convert(agentcore.ModelFailoverEvent{Attempt: 1, From: "a", To: "b", Err: io.EOF})
	if ce, ok := failEv[0].(CustomEvent); !ok || ce.Value.(map[string]any)["error"] != io.EOF.Error() {
		t.Fatalf("model_failover missing error: %#v", failEv)
	}
	hoEv := c.Convert(agentcore.HandoffEndEvent{TargetAgent: "sub", Err: io.ErrUnexpectedEOF})
	if ce, ok := hoEv[0].(CustomEvent); !ok || ce.Value.(map[string]any)["error"] != io.ErrUnexpectedEOF.Error() {
		t.Fatalf("handoff_end missing error: %#v", hoEv)
	}
	retryEv := c.Convert(agentcore.AutoRetryEvent{Attempt: 1, MaxRetries: 3, Err: context.DeadlineExceeded})
	if ce, ok := retryEv[0].(CustomEvent); !ok || ce.Value.(map[string]any)["error"] != context.DeadlineExceeded.Error() {
		t.Fatalf("auto_retry missing error: %#v", retryEv)
	}
	unknownEv := c.Convert(makeEvent[agentcore.SkillLoadedEvent](agentcore.EventSkillLoaded, map[string]any{
		"skill_name": "secret",
		"path":       "/internal/path",
	}))
	ce, ok := unknownEv[0].(CustomEvent)
	if !ok {
		t.Fatalf("expected CustomEvent, got %T", unknownEv[0])
	}
	m, ok := ce.Value.(map[string]any)
	if !ok || m["event"] != string(agentcore.EventSkillLoaded) || len(m) != 1 {
		t.Fatalf("default branch leaked raw struct: %#v", ce.Value)
	}
}
