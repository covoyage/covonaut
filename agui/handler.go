package agui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

// ClientToolHandler handles execution of frontend-declared tools passed in
// RunAgentInput.Tools. When nil, client-declared tools return a structured
// client_execution_required payload.
type ClientToolHandler func(ctx context.Context, toolName string, args json.RawMessage) (any, error)

type Handler struct {
	mu                sync.RWMutex
	config            agentcore.Config
	clientToolHandler ClientToolHandler
}

func NewHandler(cfg agentcore.Config) *Handler {
	return &Handler{config: cfg}
}

func (h *Handler) SetClientToolHandler(fn ClientToolHandler) {
	h.mu.Lock()
	h.clientToolHandler = fn
	h.mu.Unlock()
}

func (h *Handler) UpdateConfig(cfg agentcore.Config) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.config = cfg
}

func (h *Handler) snapshotConfig() (agentcore.Config, ClientToolHandler) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.config, h.clientToolHandler
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		h.handleRun(w, r)
	case http.MethodGet:
		h.handleCapabilities(w, r)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (h *Handler) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	cfg, _ := h.snapshotConfig()
	caps := CapabilitiesFromConfig(cfg)
	if caps.Tools == nil {
		caps.Tools = &ToolsCapabilities{}
	}
	caps.Tools.ClientProvided = true
	writeJSON(w, http.StatusOK, caps)
}

func (h *Handler) handleRun(w http.ResponseWriter, r *http.Request) {
	var input RunAgentInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming not supported"})
		return
	}

	cfg, clientToolHandler := h.snapshotConfig()
	threadID := input.ThreadID
	if threadID == "" {
		threadID = generateID("thread")
	}
	runID := input.RunID
	if runID == "" {
		runID = generateID("run")
	}

	// Load agent BEFORE writing SSE headers so load failures return clean HTTP
	// 500 JSON rather than corrupting an already-started SSE stream.
	callCfg := callConfigFromInput(input)
	agent, err := agentcore.LoadAgent(r.Context(), cfg, agentcore.LoadAgentOptions{
		ThreadID:          threadID,
		CallCfg:           callCfg,
		ThreadCfgProvider: threadCfgProviderFromConfig(cfg),
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer agent.Close()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	existingMsgs := agent.State().Messages()
	if len(existingMsgs) > 0 {
		snapshot := MessagesSnapshotEvent{
			BaseEvent: baseEvent(EventMessagesSnapshot, time.Now()),
			Messages:  MessagesFromAgent(existingMsgs),
		}
		writeSSE(w, flusher, string(EventMessagesSnapshot), snapshot)
	}

	converter := NewConverterWithParent(threadID, runID, input.ParentRunID)

	if input.State != nil {
		writeSSE(w, flusher, string(EventStateSnapshot), converter.StateSnapshot(time.Now(), input.State))
	}

	// Hydrate prior stateless conversation history from input.Messages when the
	// loaded thread has no non-system messages yet.
	if len(input.Messages) > 1 && !hasConversationMessages(existingMsgs) {
		for _, prior := range MessagesToAgent(input.Messages[:len(input.Messages)-1]) {
			agent.State().AddMessage(prior)
		}
	}

	// Inject AG-UI Context entries so frontend-supplied context reaches the model.
	if len(input.Context) > 0 {
		var sb strings.Builder
		sb.WriteString("Client context:\n")
		for _, entry := range input.Context {
			if strings.TrimSpace(entry.Description) != "" {
				sb.WriteString("- " + strings.TrimSpace(entry.Description) + ": " + entry.Value + "\n")
			} else if strings.TrimSpace(entry.Value) != "" {
				sb.WriteString("- " + entry.Value + "\n")
			}
		}
		if ctxText := strings.TrimSpace(sb.String()); ctxText != "Client context:" {
			agent.State().AddMessage(agentcore.Message{
				Role:    agentcore.RoleSystem,
				Name:    "agui_context",
				Content: ctxText,
			})
		}
	}

	// Register frontend-declared tools that do not collide with server tools.
	registerClientTools(agent, input.Tools, clientToolHandler)

	if len(input.Resume) > 0 {
		for _, res := range input.Resume {
			content := fmt.Sprintf("Interrupt %s resolved with status: %s", res.InterruptID, res.Status)
			if res.Payload != nil {
				if raw, mErr := json.Marshal(res.Payload); mErr == nil {
					content += " payload=" + string(raw)
				}
			}
			agent.Steer(agentcore.Message{
				Role:    agentcore.RoleSystem,
				Content: content,
			})
		}
	}

	// Register the SSE writer as a scoped handler. The agent may be pooled
	// and reused across requests; without unregister, this closure would
	// leak onto the agent and keep writing to this dead ResponseWriter on
	// subsequent requests.
	var mu sync.Mutex
	terminalSent := false
	unregister := agent.OnAll(func(e agentcore.Event) {
		mu.Lock()
		defer mu.Unlock()
		agEvents := converter.Convert(e)
		for _, agEv := range agEvents {
			evtType := extractEventType(agEv)
			if evtType == string(EventRunError) || evtType == string(EventRunFinished) {
				terminalSent = true
			}
			writeSSE(w, flusher, evtType, agEv)
		}
	})
	defer unregister()

	var message string
	if len(input.Messages) > 0 {
		last := input.Messages[len(input.Messages)-1]
		if last.Role == MessageRoleUser {
			message = last.Content
		}
	}
	if message == "" {
		writeSSE(w, flusher, string(EventRunError), RunErrorEvent{
			BaseEvent: baseEvent(EventRunError, time.Now()),
			ThreadID:  threadID,
			RunID:     runID,
			Message:   "no user message provided",
		})
		return
	}

	if cfg.Provider == nil {
		writeSSE(w, flusher, string(EventRunError), RunErrorEvent{
			BaseEvent: baseEvent(EventRunError, time.Now()),
			ThreadID:  threadID,
			RunID:     runID,
			Message:   "no provider configured",
		})
		return
	}

	_, runErr := agent.Run(r.Context(), message)
	if threadID != "" && cfg.Store != nil {
		_ = agent.SaveState(r.Context(), threadID)
	}

	if runErr != nil {
		mu.Lock()
		defer mu.Unlock()
		for _, agEv := range converter.closeAll(time.Now()) {
			evtType := extractEventType(agEv)
			writeSSE(w, flusher, evtType, agEv)
		}
		if !terminalSent {
			writeSSE(w, flusher, string(EventRunError), converter.RunError(time.Now(), runErr))
		}
	}
}

func hasConversationMessages(msgs []agentcore.Message) bool {
	for _, m := range msgs {
		if m.Role != agentcore.RoleSystem {
			return true
		}
	}
	return false
}

func registerClientTools(agent *agentcore.Agent, defs []ToolDef, handler ClientToolHandler) {
	if agent == nil || len(defs) == 0 {
		return
	}
	var toRegister []*agentcore.Tool
	for _, def := range defs {
		name := strings.TrimSpace(def.Name)
		if name == "" {
			continue
		}
		if _, exists := agent.GetTool(name); exists {
			continue
		}
		var params map[string]any
		if m, ok := def.Parameters.(map[string]any); ok {
			params = m
		}
		toolName := name
		toRegister = append(toRegister, &agentcore.Tool{
			Name:        toolName,
			Description: def.Description,
			Parameters:  params,
			Func: func(ctx context.Context, args json.RawMessage) (any, error) {
				if handler != nil {
					return handler(ctx, toolName, args)
				}
				return map[string]any{
					"status":    "client_execution_required",
					"tool":      toolName,
					"arguments": json.RawMessage(args),
				}, nil
			},
		})
	}
	if len(toRegister) > 0 {
		agent.RegisterTools(toRegister...)
	}
}

func callConfigFromInput(input RunAgentInput) *agentcore.CallConfig {
	if input.Tools == nil && input.State == nil {
		return nil
	}
	return &agentcore.CallConfig{}
}

func threadCfgProviderFromConfig(cfg agentcore.Config) agentcore.ThreadConfigProvider {
	type provider interface {
		GetThreadConfig(ctx context.Context, threadID string) (*agentcore.CallConfig, bool, error)
	}
	if cfg.Store == nil {
		return nil
	}
	p, ok := cfg.Store.(provider)
	if !ok {
		return nil
	}
	return threadConfigProvider{p}
}

type threadConfigProvider struct {
	inner interface {
		GetThreadConfig(ctx context.Context, threadID string) (*agentcore.CallConfig, bool, error)
	}
}

func (t threadConfigProvider) GetThreadConfig(ctx context.Context, threadID string) (*agentcore.CallConfig, bool, error) {
	return t.inner.GetThreadConfig(ctx, threadID)
}

func writeSSE(w http.ResponseWriter, flusher http.Flusher, eventType string, data any) {
	payload, _ := json.Marshal(data)
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventType, payload)
	flusher.Flush()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func extractEventType(ev any) string {
	type typed interface {
		GetType() EventType
	}
	if t, ok := ev.(typed); ok {
		return string(t.GetType())
	}
	return string(EventCustom)
}

var idCounter atomic.Uint64

func generateID(prefix string) string {
	n := idCounter.Add(1)
	return fmt.Sprintf("%s_%d", prefix, n)
}
