package acp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

func randomSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

type sessionState struct {
	SessionID             string
	Agent                 AgentInstance
	CWD                   string
	Model                 string
	Mode                  string
	Title                 string
	UpdatedAt             string
	Effort                string
	AdditionalDirectories []string
	options               json.RawMessage

	cancel  context.CancelFunc
	running bool
	closing bool
	done    chan struct{}
	mu      sync.Mutex
}

func (s *sessionState) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

func (s *sessionState) Cancel() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
}

type SessionManager struct {
	sessions    map[string]*sessionState
	mu          sync.RWMutex
	lifecycleMu sync.Mutex

	agentFactory AgentFactory
	sessionStore SessionStore
	homeDir      string
	persistPath  string
	logger       *slog.Logger
}

type SessionManagerConfig struct {
	AgentFactory AgentFactory
	SessionStore SessionStore
	HomeDir      string
	Logger       *slog.Logger
}

func NewSessionManager(cfg SessionManagerConfig) *SessionManager {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	if cfg.SessionStore == nil {
		cfg.SessionStore = &noopStore{}
	}

	sm := &SessionManager{
		sessions:     make(map[string]*sessionState),
		agentFactory: cfg.AgentFactory,
		sessionStore: cfg.SessionStore,
		homeDir:      cfg.HomeDir,
		persistPath:  filepath.Join(cfg.HomeDir, "acp_sessions.json"),
		logger:       cfg.Logger,
	}
	return sm
}

func (sm *SessionManager) CreateSession(cwd, sessionID string) (*sessionState, error) {
	return sm.CreateSessionWithOptions(context.Background(), cwd, sessionID, nil)
}

func (sm *SessionManager) CreateSessionWithOptions(ctx context.Context, cwd, sessionID string, options json.RawMessage) (*sessionState, error) {
	sm.lifecycleMu.Lock()
	defer sm.lifecycleMu.Unlock()
	if cwd == "" {
		cwd = "."
	}
	absCWD, err := filepath.Abs(cwd)
	if err != nil {
		return nil, fmt.Errorf("resolve session cwd: %w", err)
	}

	if sessionID == "" {
		sessionID = randomSessionID()
	}
	if sm.GetSession(sessionID) != nil {
		return nil, fmt.Errorf("session %s already exists", sessionID)
	}

	model := sm.agentFactory.DefaultModel()
	mode := sm.agentFactory.DefaultMode()

	agent, err := sm.createAgent(ctx, sessionID, absCWD, model, mode, options, false)
	if err != nil {
		return nil, fmt.Errorf("create agent: %w", err)
	}

	state := &sessionState{
		SessionID: sessionID,
		Agent:     agent,
		CWD:       absCWD,
		Model:     agent.Model(),
		Mode:      agent.Mode(),
		Title:     filepath.Base(absCWD),
		options:   append(json.RawMessage(nil), options...),
	}
	if err := applySessionOptions(ctx, state, options); err != nil {
		closeSessionAgent(agent)
		return nil, err
	}

	if err := sm.saveSessionMeta(state); err != nil {
		closeSessionAgent(agent)
		return nil, err
	}
	sm.mu.Lock()
	if prev, ok := sm.sessions[sessionID]; ok {
		if prev.Agent != nil && prev.Agent.Core() != nil {
			closeSessionAgent(prev.Agent)
		}
	}
	sm.sessions[sessionID] = state
	sm.mu.Unlock()

	sm.logger.Info("Created ACP session", "session_id", sessionID, "cwd", absCWD)
	return state, nil
}

func (sm *SessionManager) GetSession(sessionID string) *sessionState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.sessions[sessionID]
}

func (sm *SessionManager) UpdateCWD(sessionID, cwd string) *sessionState {
	state := sm.GetSession(sessionID)
	if state == nil {
		return nil
	}
	absCWD, err := filepath.Abs(cwd)
	if err != nil {
		absCWD = cwd
	}
	state.mu.Lock()
	state.CWD = absCWD
	state.mu.Unlock()
	if err := sm.saveSessionMeta(state); err != nil {
		sm.logger.Error("persist session cwd", "error", err)
	}
	return state
}

func (sm *SessionManager) UpdateModel(sessionID, model string) error {
	state := sm.GetSession(sessionID)
	if state == nil {
		return fmt.Errorf("session %s not found", sessionID)
	}
	state.mu.Lock()
	state.Model = model
	state.mu.Unlock()
	return sm.saveSessionMeta(state)
}

func (sm *SessionManager) UpdateMode(sessionID, mode string) error {
	state := sm.GetSession(sessionID)
	if state == nil {
		return fmt.Errorf("session %s not found", sessionID)
	}
	state.mu.Lock()
	state.Mode = mode
	state.mu.Unlock()
	return sm.saveSessionMeta(state)
}

func (sm *SessionManager) SetRunning(sessionID string, cancel context.CancelFunc) {
	sm.mu.RLock()
	state := sm.sessions[sessionID]
	sm.mu.RUnlock()
	if state == nil {
		return
	}
	state.mu.Lock()
	state.running = true
	state.cancel = cancel
	state.mu.Unlock()
}

func (sm *SessionManager) beginPrompt(sessionID string, cancel context.CancelFunc) (*sessionState, func(), error) {
	sm.lifecycleMu.Lock()
	defer sm.lifecycleMu.Unlock()
	state := sm.GetSession(sessionID)
	if state == nil {
		return nil, nil, ErrSessionNotFound
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.running || state.closing {
		return nil, nil, fmt.Errorf("session already running or closing")
	}
	done := make(chan struct{})
	state.running, state.cancel, state.done = true, cancel, done
	var once sync.Once
	return state, func() {
		once.Do(func() {
			state.mu.Lock()
			state.running, state.cancel, state.done = false, nil, nil
			close(done)
			state.mu.Unlock()
		})
	}, nil
}

func (sm *SessionManager) SetIdle(sessionID string) {
	sm.mu.RLock()
	state := sm.sessions[sessionID]
	sm.mu.RUnlock()
	if state == nil {
		return
	}
	state.mu.Lock()
	state.running = false
	state.cancel = nil
	state.mu.Unlock()
}

func (sm *SessionManager) ForkSession(sessionID, cwd string) (*sessionState, error) {
	return sm.ForkSessionWithOptions(context.Background(), sessionID, cwd, nil)
}

func (sm *SessionManager) ListSessions(cwd string) []SessionInfo {
	sessions, err := sm.ListSessionsContext(context.Background(), cwd)
	if err != nil {
		sm.logger.Error("list ACP sessions", "error", err)
	}
	return sessions
}

func (sm *SessionManager) ListSessionsContext(ctx context.Context, cwd string) ([]SessionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var metas []SessionMeta
	if store, ok := sm.sessionStore.(SessionListStore); ok {
		var err error
		metas, err = store.ListSessionsContext(ctx, cwd)
		if err != nil {
			return nil, fmt.Errorf("load ACP session index: %w", err)
		}
	} else {
		metas = sm.sessionStore.ListSessions(cwd)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sm.mu.RLock()
	active := make(map[string]SessionInfo, len(sm.sessions))
	for id, state := range sm.sessions {
		state.mu.Lock()
		cwdMatch := cwd == "" || state.CWD == cwd
		info := SessionInfo{
			SessionID:             id,
			CWD:                   state.CWD,
			Title:                 state.Title,
			UpdatedAt:             state.UpdatedAt,
			AdditionalDirectories: append([]string(nil), state.AdditionalDirectories...),
		}
		state.mu.Unlock()
		if !cwdMatch {
			continue
		}
		active[id] = info
	}
	sm.mu.RUnlock()

	result := make([]SessionInfo, 0, len(active))
	for _, meta := range metas {
		if cwd != "" && meta.CWD != cwd {
			continue
		}
		if _, loaded := active[meta.SessionID]; loaded {
			continue
		}
		result = append(result, SessionInfo{
			SessionID:             meta.SessionID,
			CWD:                   meta.CWD,
			Title:                 meta.Title,
			UpdatedAt:             meta.UpdatedAt,
			AdditionalDirectories: append([]string(nil), meta.AdditionalDirectories...),
		})
	}
	for _, info := range active {
		result = append(result, info)
	}
	return result, nil
}

func (sm *SessionManager) RestoreSession(sessionID string) (*sessionState, error) {
	return sm.RestoreSessionWithOptions(context.Background(), sessionID, "", nil)
}

func (sm *SessionManager) RestoreSessionWithOptions(ctx context.Context, sessionID, cwd string, options json.RawMessage) (*sessionState, error) {
	sm.lifecycleMu.Lock()
	defer sm.lifecycleMu.Unlock()
	return sm.restoreSession(ctx, sessionID, cwd, options)
}

func (sm *SessionManager) restoreSession(ctx context.Context, sessionID, cwd string, options json.RawMessage) (*sessionState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if state, ok := sm.sessions[sessionID]; ok {
		if state.IsRunning() {
			return nil, fmt.Errorf("session is running")
		}
		if err := checkSessionCWD(state.CWD, cwd); err != nil {
			return nil, err
		}
		options, err := optionsWithEffort(options, state.Effort)
		if err != nil {
			return nil, err
		}
		equal, err := sm.optionsEqual(state.options, options)
		if err != nil {
			return nil, err
		}
		if !equal {
			factory, ok := sm.agentFactory.(SessionRestoreFactory)
			if !ok {
				return nil, fmt.Errorf("agent cannot reconnect changed session configuration")
			}
			if err := sm.saveHistory(ctx, state); err != nil {
				return nil, fmt.Errorf("save history before reconnecting session: %w", err)
			}
			replacement, err := factory.RestoreAgentWithOptions(ctx, state.SessionID, state.CWD, state.Model, state.Mode, options)
			if err != nil {
				return nil, fmt.Errorf("reconnect session configuration: %w", err)
			}
			if err := validateRestoredAgent(replacement); err != nil {
				closeSessionAgent(replacement)
				return nil, err
			}
			prepared := &sessionState{SessionID: state.SessionID, Agent: replacement, CWD: state.CWD, Model: replacement.Model(), Mode: replacement.Mode()}
			prepared.Title = state.Title
			if err := applySessionOptions(ctx, prepared, options); err != nil {
				closeSessionAgent(replacement)
				return nil, err
			}
			if err := sm.saveSessionMeta(prepared); err != nil {
				closeSessionAgent(replacement)
				return nil, err
			}
			old := state.Agent
			state.Agent, state.options = replacement, append(json.RawMessage(nil), options...)
			state.Effort, state.AdditionalDirectories = prepared.Effort, prepared.AdditionalDirectories
			state.Model, state.Mode = prepared.Model, prepared.Mode
			state.UpdatedAt = prepared.UpdatedAt
			closeSessionAgent(old)
		}
		restoreMessageIDs(state.SessionID, state.Agent)
		return state, nil
	}

	meta, err := sm.sessionStore.LoadSessionMeta(sessionID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.Join(ErrSessionNotFound, err)
		}
		return nil, err
	}
	if meta.SessionID != sessionID {
		return nil, fmt.Errorf("persisted session identity mismatch")
	}
	if err := checkSessionCWD(meta.CWD, cwd); err != nil {
		return nil, err
	}

	options, err = optionsWithEffort(options, meta.Effort)
	if err != nil {
		return nil, err
	}
	agent, err := sm.createAgent(ctx, meta.SessionID, meta.CWD, meta.Model, meta.Mode, options, true)
	if err != nil {
		return nil, fmt.Errorf("restore session %s: %w", sessionID, err)
	}

	state := &sessionState{
		SessionID: meta.SessionID,
		Agent:     agent,
		CWD:       meta.CWD,
		Model:     agent.Model(),
		Mode:      agent.Mode(),
		Title:     meta.Title,
		options:   append(json.RawMessage(nil), options...),
	}
	if err := applySessionOptions(ctx, state, options); err != nil {
		closeSessionAgent(agent)
		return nil, err
	}
	if err := sm.saveSessionMeta(state); err != nil {
		closeSessionAgent(agent)
		return nil, err
	}

	sm.sessions[sessionID] = state
	restoreMessageIDs(state.SessionID, state.Agent)
	sm.logger.Info("restored session from disk", "session_id", sessionID)
	return state, nil
}

func (sm *SessionManager) Cleanup() {
	sm.lifecycleMu.Lock()
	defer sm.lifecycleMu.Unlock()
	sm.mu.RLock()
	states := make([]*sessionState, 0, len(sm.sessions))
	for _, state := range sm.sessions {
		states = append(states, state)
	}
	sm.mu.RUnlock()
	for _, state := range states {
		if err := waitSession(context.Background(), state); err != nil {
			sm.logger.Error("join session", "error", err)
		}
		if err := sm.saveHistory(context.Background(), state); err != nil {
			sm.logger.Debug("save session at shutdown", "error", err)
		}
		closeSessionAgent(state.Agent)
		sm.mu.Lock()
		delete(sm.sessions, state.SessionID)
		sm.mu.Unlock()
	}
}

func (sm *SessionManager) saveSessionMeta(state *sessionState) error {
	state.mu.Lock()
	meta := SessionMeta{
		SessionID:             state.SessionID,
		CWD:                   state.CWD,
		Model:                 state.Model,
		Mode:                  state.Mode,
		Title:                 state.Title,
		Effort:                state.Effort,
		AdditionalDirectories: append([]string(nil), state.AdditionalDirectories...),
		UpdatedAt:             time.Now().UTC().Format(time.RFC3339),
	}
	state.mu.Unlock()
	if err := sm.sessionStore.SaveSessionMeta(meta); err != nil {
		sm.logger.Error("failed to save session meta", "err", err)
		return fmt.Errorf("persist ACP session metadata: %w", err)
	}
	state.mu.Lock()
	state.UpdatedAt = meta.UpdatedAt
	state.mu.Unlock()
	return nil
}

func (sm *SessionManager) createAgent(ctx context.Context, id, cwd, model, mode string, options json.RawMessage, restore bool) (AgentInstance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if restore {
		if factory, ok := sm.agentFactory.(SessionRestoreFactory); ok {
			agent, err := factory.RestoreAgentWithOptions(ctx, id, cwd, model, mode, options)
			if err != nil {
				return nil, err
			}
			if err := validateRestoredAgent(agent); err != nil {
				closeSessionAgent(agent)
				return nil, err
			}
			return agent, nil
		}
	}
	if factory, ok := sm.agentFactory.(SessionOptionsFactory); ok {
		return factory.CreateAgentWithOptions(ctx, id, cwd, model, mode, options)
	}
	if len(options) != 0 {
		return nil, fmt.Errorf("agent does not support host session configuration")
	}
	return sm.agentFactory.CreateAgent(ctx, id, cwd, model, mode)
}

func validateRestoredAgent(agent AgentInstance) error {
	messages := agent.Core().State().Messages()
	if err := validateReplayToolOutcomes(messages); err != nil {
		return err
	}
	if err := validateReplayCompactions(messages); err != nil {
		return err
	}
	return restorePromptAudiences(agent)
}

func checkSessionCWD(stored, requested string) error {
	if requested == "" {
		return nil
	}
	abs, err := filepath.Abs(requested)
	if err != nil {
		return err
	}
	if filepath.Clean(stored) != abs {
		return fmt.Errorf("session cwd mismatch: start a new session for a different workspace")
	}
	return nil
}

func (sm *SessionManager) optionsEqual(a, b json.RawMessage) (bool, error) {
	if factory, ok := sm.agentFactory.(interface {
		SessionOptionsEqual(json.RawMessage, json.RawMessage) (bool, error)
	}); ok {
		return factory.SessionOptionsEqual(a, b)
	}
	var left, right any
	if len(a) > 0 {
		if err := json.Unmarshal(a, &left); err != nil {
			return false, err
		}
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &right); err != nil {
			return false, err
		}
	}
	return reflect.DeepEqual(left, right), nil
}

func closeSessionAgent(agent AgentInstance) {
	if closer, ok := agent.(interface{ Close() }); ok {
		closer.Close()
	} else if agent != nil && agent.Core() != nil {
		agent.Core().Close()
	}
}

var ErrSessionNotFound = errors.New("ACP session not found")

type noopStore struct{}

func (n *noopStore) LoadSessionMeta(sessionID string) (SessionMeta, error) {
	return SessionMeta{}, fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
}

func (n *noopStore) SaveSessionMeta(meta SessionMeta) error {
	return nil
}

func (n *noopStore) ListSessions(cwd string) []SessionMeta {
	return nil
}

func EnsureHomeDir(homeDir string) (string, error) {
	if homeDir == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("get home dir: %w", err)
		}
		homeDir = filepath.Join(homeDir, ".acp-agent")
	}
	if err := os.MkdirAll(homeDir, 0755); err != nil {
		return "", fmt.Errorf("create home dir: %w", err)
	}
	return homeDir, nil
}

// RegisterEventListeners attaches per-prompt event handlers to the agent and
// returns an unregister function that MUST be called when the prompt finishes.
// The agent is reused across prompts within a session; without unregister,
// handlers accumulate and each new prompt re-notifies through stale closures
// bound to the previous prompt's notify channel.
func RegisterEventListeners(sessionID string, core *agentcore.Agent, notify func(method string, params any)) (unregister func()) {
	return registerEventListeners(sessionID, core, "", notify)
}

func registerEventListeners(sessionID string, core *agentcore.Agent, cwd string, notify func(string, any)) func() {
	unsubs := make([]func(), 0, 4)
	var toolMu sync.Mutex
	calls := make(map[string]agentcore.ToolCall)
	started := make(map[string]bool)
	unsubs = append(unsubs, core.On(agentcore.EventToolCallStart, func(e agentcore.Event) {
		ev, ok := e.(*agentcore.ToolCallStartEvent)
		if !ok {
			return
		}
		toolMu.Lock()
		calls[ev.ToolCall.ID] = ev.ToolCall
		started[ev.ToolCall.ID] = true
		toolMu.Unlock()
		notify("session/update", SessionNotification{
			SessionID: sessionID,
			Update:    toolStartUpdate(cwd, ev.ToolCall),
		})
	}))

	unsubs = append(unsubs, core.On(agentcore.EventToolResultAccepted, func(e agentcore.Event) {
		ev, ok := e.(*agentcore.ToolResultAcceptedEvent)
		if !ok || ev.Message.Role != agentcore.RoleTool {
			return
		}
		message := ev.Message
		status, err := replayToolStatus(message)
		if err != nil {
			slog.Error("publish ACP tool outcome", "error", err)
			return
		}
		toolMu.Lock()
		call, found := calls[message.ToolCallID]
		wasStarted := started[message.ToolCallID]
		delete(calls, message.ToolCallID)
		delete(started, message.ToolCallID)
		toolMu.Unlock()
		if !found {
			call = agentcore.ToolCall{ID: message.ToolCallID, Name: message.Name}
		}
		if !wasStarted {
			update := toolStartUpdate(cwd, call)
			update.Status = "pending"
			notify("session/update", SessionNotification{SessionID: sessionID, Update: update})
		}
		detail := ""
		if message.ToolOutcome != nil {
			detail = message.ToolOutcome.Error
		}
		notify("session/update", SessionNotification{
			SessionID: sessionID,
			Update:    toolResultUpdate(cwd, call, message, status, detail),
		})
	}))

	var streamMu sync.Mutex
	streamed := make(map[string]map[agentcore.BlockKind]bool)
	unsubs = append(unsubs, core.On(agentcore.EventMessageDelta, func(e agentcore.Event) {
		ev, ok := e.(*agentcore.MessageDeltaEvent)
		if !ok || ev.Delta == "" {
			return
		}
		kind, variant := ev.Kind, "agent_message_chunk"
		if kind == "" {
			kind = agentcore.BlockKindText
		}
		if kind == agentcore.BlockKindThinking {
			variant = "agent_thought_chunk"
		} else if kind != agentcore.BlockKindText {
			return
		}
		streamMu.Lock()
		for _, key := range []string{ev.MessageID, ev.AttemptID} {
			if key == "" {
				continue
			}
			if streamed[key] == nil {
				streamed[key] = make(map[agentcore.BlockKind]bool)
			}
			streamed[key][kind] = true
		}
		streamMu.Unlock()
		messageID := ev.MessageID
		if kind == agentcore.BlockKindThinking {
			messageID = reasoningMessageID(messageID, ev.BlockIndex)
		}
		notify("session/update", SessionNotification{SessionID: sessionID, Update: SessionUpdate{
			SessionUpdate: variant, MessageID: messageID, Content: TextContentBlock{Type: "text", Text: ev.Delta},
		}})
	}))
	unsubs = append(unsubs, core.On(agentcore.EventModelOutputAccepted, func(e agentcore.Event) {
		ev, ok := e.(*agentcore.ModelOutputAcceptedEvent)
		if !ok {
			return
		}
		toolMu.Lock()
		for _, call := range ev.Message.ToolCalls {
			calls[call.ID] = call
		}
		toolMu.Unlock()
		streamMu.Lock()
		kinds := make(map[agentcore.BlockKind]bool)
		for _, key := range []string{ev.Message.ID, ev.Message.InvocationID} {
			if key == "" {
				continue
			}
			for k, v := range streamed[key] {
				kinds[k] = kinds[k] || v
			}
			delete(streamed, key)
		}
		streamMu.Unlock()
		message := ev.Message.Clone()
		if kinds[agentcore.BlockKindText] {
			message.Content = ""
		}
		blocks := message.Blocks[:0]
		for _, block := range message.Blocks {
			if !kinds[block.Kind] {
				blocks = append(blocks, block)
			}
		}
		message.Blocks = blocks
		publishMessageText(sessionID, message, notify)
	}))

	var once sync.Once
	return func() {
		once.Do(func() {
			for _, u := range unsubs {
				u()
			}
		})
	}
}

func publishMessageText(sessionID string, message agentcore.Message, notify func(string, any)) {
	variant := "agent_message_chunk"
	if message.Role == agentcore.RoleUser {
		if !publicUserMessage(message) {
			return
		}
		variant = "user_message_chunk"
		if publishPrompt(sessionID, message, notify) {
			return
		}
	}
	send := func(kind, id, text string) {
		if text == "" {
			return
		}
		notify("session/update", SessionNotification{SessionID: sessionID, Update: SessionUpdate{
			SessionUpdate: kind, MessageID: id, Content: TextContentBlock{Type: "text", Text: text},
		}})
	}
	hasText := false
	reasoningIndex := 0
	for _, block := range message.Blocks {
		switch block.Kind {
		case agentcore.BlockKindText:
			hasText = true
			send(variant, message.ID, block.Text)
		case agentcore.BlockKindThinking:
			if message.Role == agentcore.RoleAssistant {
				send("agent_thought_chunk", reasoningMessageID(message.ID, reasoningIndex), block.Text)
				reasoningIndex++
			}
		case agentcore.BlockKindImage:
			if strings.HasPrefix(block.URL, "data:") {
				parts := strings.SplitN(block.URL, ";base64,", 2)
				if len(parts) == 2 {
					notify("session/update", SessionNotification{SessionID: sessionID, Update: SessionUpdate{
						SessionUpdate: variant, MessageID: message.ID, Content: ImageContentBlock{Type: "image", MIMEType: strings.TrimPrefix(parts[0], "data:"), Data: parts[1], URI: block.URI},
					}})
				}
			} else if validURI(block.URL) {
				notify("session/update", SessionNotification{SessionID: sessionID, Update: SessionUpdate{
					SessionUpdate: variant, MessageID: message.ID, Content: map[string]any{"type": "resource_link", "uri": block.URL, "name": block.Name, "mimeType": block.MediaType},
				}})
			}
		case agentcore.BlockKindResource, agentcore.BlockKindResourceLink:
			content := map[string]any{"type": "resource_link", "uri": block.URI, "name": block.Name, "mimeType": block.MediaType}
			if block.Kind == agentcore.BlockKindResource {
				resource := map[string]any{"uri": block.URI, "mimeType": block.MediaType}
				if block.Blob != "" {
					resource["blob"] = block.Blob
				} else {
					resource["text"] = block.Text
				}
				content = map[string]any{"type": "resource", "resource": resource}
			}
			notify("session/update", SessionNotification{SessionID: sessionID, Update: SessionUpdate{SessionUpdate: variant, MessageID: message.ID, Content: content}})
		}
	}
	if !hasText {
		send(variant, message.ID, message.Content)
	}
}

func parseToolArgs(raw string) map[string]any {
	args := make(map[string]any)
	if raw == "" {
		return args
	}
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		args["raw"] = raw
	}
	return args
}

func ToolKind(name string) string {
	kinds := map[string]string{
		"read":               "read",
		"read_image":         "read",
		"write":              "edit",
		"edit":               "edit",
		"edit_block":         "edit",
		"append_file":        "edit",
		"apply_patch":        "edit",
		"move":               "move",
		"delete":             "delete",
		"delete_file":        "delete",
		"bash":               "execute",
		"grep":               "search",
		"glob":               "search",
		"read_file":          "read",
		"write_file":         "edit",
		"patch":              "edit",
		"search_files":       "search",
		"terminal":           "execute",
		"process":            "execute",
		"execute_code":       "execute",
		"todo":               "other",
		"skill":              "read",
		"skill_manage":       "edit",
		"web_search":         "fetch",
		"web_extract":        "fetch",
		"browser_navigate":   "fetch",
		"browser_click":      "execute",
		"browser_type":       "execute",
		"browser_snapshot":   "read",
		"browser_vision":     "read",
		"browser_scroll":     "execute",
		"browser_press":      "execute",
		"browser_back":       "execute",
		"browser_get_images": "read",
		"delegate_task":      "execute",
		"vision_analyze":     "read",
		"image_generate":     "execute",
		"_thinking":          "think",
	}
	if k, ok := kinds[name]; ok {
		return k
	}
	return "other"
}

func BuildToolTitle(name string, args map[string]any) string {
	switch name {
	case "terminal", "bash":
		if cmd, ok := args["command"].(string); ok {
			if len(cmd) > 80 {
				cmd = cmd[:77] + "..."
			}
			return name + ": " + cmd
		}
	case "read_file", "read", "read_image":
		if path, ok := args["path"].(string); ok && path != "" {
			return "read: " + path
		}
		if items, ok := args["paths"].([]any); ok {
			var paths []string
			for _, item := range items {
				if path, ok := item.(string); ok && path != "" {
					paths = append(paths, path)
				}
			}
			if len(paths) > 0 {
				return "read: " + strings.Join(paths, ", ")
			}
		}
		return name
	case "write_file", "write":
		return "write: " + fmt.Sprint(args["path"])
	case "edit_block", "edit":
		path, _ := args["path"].(string)
		if path == "" {
			path, _ = args["file_path"].(string)
		}
		return "edit: " + path
	case "append_file":
		return "append: " + fmt.Sprint(args["file_path"])
	case "apply_patch":
		return "apply patch"
	case "move":
		return "move: " + fmt.Sprint(args["source"]) + " -> " + fmt.Sprint(args["dest"])
	case "delete", "delete_file":
		return "delete: " + fmt.Sprint(args["path"])
	case "patch":
		mode, _ := args["mode"].(string)
		path := fmt.Sprint(args["path"])
		if mode == "" {
			return "patch: " + path
		}
		return "patch (" + mode + "): " + path
	case "search_files":
		return "search: " + fmt.Sprint(args["pattern"])
	case "web_search":
		return "web search: " + fmt.Sprint(args["query"])
	case "web_extract":
		if urls, ok := args["urls"].([]any); ok && len(urls) > 0 {
			label := fmt.Sprint(urls[0])
			if len(urls) > 1 {
				label += fmt.Sprintf(" (+%d)", len(urls)-1)
			}
			return "extract: " + label
		}
		return "web extract"
	case "delegate_task":
		if goal, ok := args["goal"].(string); ok && goal != "" {
			if len(goal) > 60 {
				goal = goal[:57] + "..."
			}
			return "delegate: " + goal
		}
		return "delegate task"
	case "execute_code":
		if code, ok := args["code"].(string); ok {
			lines := splitLines(code)
			for _, line := range lines {
				line = trimSpace(line)
				if line != "" {
					if len(line) > 70 {
						line = line[:67] + "..."
					}
					return "python: " + line
				}
			}
		}
		return "python code"
	case "browser_navigate":
		return "navigate: " + fmt.Sprint(args["url"])
	case "browser_snapshot":
		return "browser snapshot"
	case "browser_vision":
		return "browser vision: " + truncateStr(fmt.Sprint(args["question"]), 50)
	case "browser_get_images":
		return "browser images"
	case "vision_analyze":
		return "analyze image: " + truncateStr(fmt.Sprint(args["question"]), 50)
	case "image_generate":
		prompt := ""
		if p, ok := args["prompt"].(string); ok {
			prompt = p
		} else if d, ok := args["description"].(string); ok {
			prompt = d
		}
		if prompt != "" {
			return "generate image: " + truncateStr(prompt, 50)
		}
		return "generate image"
	case "mcp":
		action, _ := args["action"].(string)
		server, _ := args["server"].(string)
		if server == "" {
			server, _ = args["name"].(string)
		}
		tool, _ := args["tool"].(string)
		if action == "call" || (action == "" && tool != "") {
			if server != "" && tool != "" {
				return "mcp: " + server + "/" + tool
			}
			if tool != "" {
				return "mcp: " + tool
			}
		}
		if action != "" && server != "" {
			return "mcp " + action + ": " + server
		}
		if action != "" {
			return "mcp " + action
		}
	}
	if strings.HasPrefix(name, "mcp__") {
		rest := strings.TrimPrefix(name, "mcp__")
		if server, tool, ok := strings.Cut(rest, "__"); ok && server != "" && tool != "" {
			return "mcp: " + server + "/" + tool
		}
	}
	return name
}

func splitLines(s string) []string {
	result := []string{}
	current := ""
	for _, c := range s {
		if c == '\n' {
			result = append(result, current)
			current = ""
		} else {
			current += string(c)
		}
	}
	if current != "" {
		result = append(result, current)
	}
	return result
}

func trimSpace(s string) string {
	start := 0
	end := len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

func truncateStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
