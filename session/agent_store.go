package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

const agentStateEntryKind = "agent_state"
const threadThinkingEntryKind = "thread_thinking"
const threadConfigEntryKind = "thread_config"

type agentStateData struct {
	Kind            string                     `json:"kind"`
	Version         int                        `json:"version,omitempty"`
	Status          agentcore.Status           `json:"status"`
	Turn            int64                      `json:"turn"`
	TotalUsage      agentcore.TokenUsage       `json:"total_usage"`
	InterruptReason *agentcore.InterruptReason `json:"interrupt_reason,omitempty"`
}

type threadThinkingData struct {
	Kind     string                    `json:"kind"`
	Thinking *agentcore.ThinkingConfig `json:"thinking,omitempty"`
}

type threadConfigData struct {
	Kind   string                `json:"kind"`
	Config *agentcore.CallConfig `json:"config,omitempty"`
}

// AgentStore adapts session.FileStore to agentcore.Store so thread state can be
// persisted as append-only JSONL sessions while preserving message history.
type AgentStore struct {
	sessions *FileStore
	cwd      string
}

// ThreadMessage is one transcript item with a stable entry id for branching.
type ThreadMessage struct {
	EntryID string            `json:"entry_id,omitempty"`
	Message agentcore.Message `json:"message"`
}

// ThreadSnapshot is a thread-oriented view over a persisted agent session.
type ThreadSnapshot struct {
	Info       Info                      `json:"info"`
	Messages   []agentcore.Message       `json:"messages"`
	Transcript []ThreadMessage           `json:"transcript,omitempty"`
	Status     agentcore.Status          `json:"status"`
	Turn       int64                     `json:"turn"`
	TotalUsage agentcore.TokenUsage      `json:"total_usage"`
	Config     *agentcore.CallConfig     `json:"config,omitempty"`
	Thinking   *agentcore.ThinkingConfig `json:"thinking,omitempty"`
}

// NewAgentStore wraps a session FileStore for agent state persistence.
func NewAgentStore(sessions *FileStore, cwd string) *AgentStore {
	return &AgentStore{sessions: sessions, cwd: cwd}
}

func (s *AgentStore) Save(ctx context.Context, key string, snap agentcore.StateSnapshot) error {
	mgr, err := s.openOrCreate(ctx, key)
	if err != nil {
		return err
	}
	threadCfg, threadCfgSet := latestThreadConfig(mgr)

	mgr, err = s.syncMessages(ctx, mgr, snap.Messages)
	if err != nil {
		return err
	}
	if threadCfgSet {
		currentCfg, currentSet := latestThreadConfig(mgr)
		if !currentSet || !reflect.DeepEqual(currentCfg, threadCfg) {
			if err := appendThreadConfig(ctx, mgr, threadCfg); err != nil {
				return err
			}
		}
	}

	meta, err := json.Marshal(agentStateData{
		Kind:            agentStateEntryKind,
		Version:         snap.Version,
		Status:          snap.Status,
		Turn:            snap.Turn,
		TotalUsage:      snap.TotalUsage,
		InterruptReason: snap.InterruptReason,
	})
	if err != nil {
		return fmt.Errorf("marshal agent state: %w", err)
	}

	if err := mgr.Append(ctx, Entry{Type: EntryCustom, Data: meta}); err != nil {
		return fmt.Errorf("append agent state: %w", err)
	}
	return nil
}

func (s *AgentStore) Load(ctx context.Context, key string) (agentcore.StateSnapshot, error) {
	mgr, err := s.sessions.Open(ctx, key)
	if err != nil {
		return agentcore.StateSnapshot{}, fmt.Errorf("open agent session: %w", err)
	}

	return agentStateFromManager(mgr), nil
}

func (s *AgentStore) Delete(ctx context.Context, key string) error {
	return s.sessions.Delete(ctx, key)
}

func (s *AgentStore) Has(ctx context.Context, key string) (bool, error) {
	return s.sessions.Has(ctx, key)
}

func (s *AgentStore) List(ctx context.Context) ([]string, error) {
	info, err := s.sessions.List(ctx)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(info))
	for _, item := range info {
		keys = append(keys, item.ID)
	}
	return keys, nil
}

// ListThreads returns thread metadata ordered by most recently updated first.
func (s *AgentStore) ListThreads(ctx context.Context) ([]Info, error) {
	return s.sessions.List(ctx)
}

// GetThread returns the persisted thread transcript and agent metadata.
func (s *AgentStore) GetThread(ctx context.Context, key string) (*ThreadSnapshot, error) {
	mgr, err := s.sessions.Open(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("open agent session: %w", err)
	}
	return buildThreadSnapshot(mgr), nil
}

// GetThreadConfig returns the persisted call config for a thread. The second
// return value reports whether an explicit thread-level config exists.
func (s *AgentStore) GetThreadConfig(ctx context.Context, key string) (*agentcore.CallConfig, bool, error) {
	mgr, err := s.sessions.Open(ctx, key)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("open agent session: %w", err)
	}
	cfg, ok := latestThreadConfig(mgr)
	return agentcore.CloneCallConfig(cfg), ok, nil
}

// SetThreadConfig persists a thread-level config override. Passing nil clears
// the effective thread override while recording that reset in history.
func (s *AgentStore) SetThreadConfig(ctx context.Context, key string, cfg *agentcore.CallConfig) (*ThreadSnapshot, error) {
	mgr, err := s.openOrCreate(ctx, key)
	if err != nil {
		return nil, err
	}
	if err := appendThreadConfig(ctx, mgr, cfg); err != nil {
		return nil, err
	}
	if err := mgr.flushAll(); err != nil {
		return nil, err
	}
	return buildThreadSnapshot(mgr), nil
}

// GetThreadThinking returns the persisted thinking config for a thread. The
// second return value reports whether an explicit thread-level config exists.
func (s *AgentStore) GetThreadThinking(ctx context.Context, key string) (*agentcore.ThinkingConfig, bool, error) {
	cfg, ok, err := s.GetThreadConfig(ctx, key)
	if err != nil {
		return nil, false, err
	}
	if !ok || cfg == nil {
		return nil, false, nil
	}
	return agentcore.CloneThinkingConfig(cfg.Thinking), cfg.Thinking != nil, nil
}

// SetThreadThinking persists a thread-level thinking override, merging it with
// any existing thread CallConfig so other fields are preserved. Passing nil
// clears the thinking override (and clears the whole config if no other fields remain).
func (s *AgentStore) SetThreadThinking(ctx context.Context, key string, cfg *agentcore.ThinkingConfig) (*ThreadSnapshot, error) {
	existing, ok, err := s.GetThreadConfig(ctx, key)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		if !ok || existing == nil {
			return s.SetThreadConfig(ctx, key, nil)
		}
		merged := agentcore.CloneCallConfig(existing)
		merged.Thinking = nil
		if merged.Model == "" && merged.ResponseFormat == nil && len(merged.Skills) == 0 {
			return s.SetThreadConfig(ctx, key, nil)
		}
		return s.SetThreadConfig(ctx, key, merged)
	}
	var merged *agentcore.CallConfig
	if ok && existing != nil {
		merged = agentcore.CloneCallConfig(existing)
	} else {
		merged = &agentcore.CallConfig{}
	}
	merged.Thinking = agentcore.CloneThinkingConfig(cfg)
	return s.SetThreadConfig(ctx, key, merged)
}

// CreateThread creates a new empty thread and returns its initial snapshot.
func (s *AgentStore) CreateThread(ctx context.Context) (*ThreadSnapshot, error) {
	mgr, err := s.sessions.Create(ctx, CreateOptions{Cwd: s.cwd})
	if err != nil {
		return nil, fmt.Errorf("create thread: %w", err)
	}
	return &ThreadSnapshot{
		Info:       mgr.Info(),
		Status:     agentcore.StatusIdle,
		Messages:   nil,
		Transcript: nil,
	}, nil
}

// BranchThread creates a new thread from an existing thread. If entryID is empty,
// it branches from the current leaf; otherwise it branches from the given entry.
func (s *AgentStore) BranchThread(ctx context.Context, key, entryID string) (*ThreadSnapshot, error) {
	mgr, err := s.sessions.Open(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("open agent session: %w", err)
	}
	if entryID != "" {
		if err := mgr.Branch(entryID); err != nil {
			return nil, fmt.Errorf("branch thread at entry: %w", err)
		}
	}

	newID, err := mgr.CreateBranchedSession(ctx, s.sessions)
	if err != nil {
		return nil, fmt.Errorf("branch thread: %w", err)
	}
	return s.GetThread(ctx, newID)
}

func (s *AgentStore) openOrCreate(ctx context.Context, key string) (*Manager, error) {
	mgr, err := s.sessions.Open(ctx, key)
	if err == nil {
		return mgr, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("open session %q: %w", key, err)
	}
	mgr, err = s.sessions.Create(ctx, CreateOptions{ID: key, Cwd: s.cwd})
	if err != nil {
		return nil, fmt.Errorf("create session %q: %w", key, err)
	}
	return mgr, nil
}

func (s *AgentStore) syncMessages(ctx context.Context, mgr *Manager, want []agentcore.Message) (*Manager, error) {
	have := mgr.MessagesOnPath()
	if len(have) > len(want) || !messagesHavePrefix(want, have) {
		return s.rewriteSession(ctx, mgr, want)
	}
	for _, msg := range want[len(have):] {
		if err := mgr.AppendMessage(ctx, msg); err != nil {
			return nil, fmt.Errorf("append session message: %w", err)
		}
	}
	return mgr, nil
}

func (s *AgentStore) rewriteSession(ctx context.Context, prev *Manager, msgs []agentcore.Message) (*Manager, error) {
	header := prev.Header()
	threadCfg, threadCfgSet := latestThreadConfig(prev)

	filePath, err := s.sessions.safePath(header.ID)
	if err != nil {
		return nil, fmt.Errorf("recreate diverged session: %w", err)
	}

	// Build the replacement session in memory first, then atomically swap it
	// onto disk via temp file + fsync + rename under the session lock so a
	// crash or error never leaves a truncated session file behind.
	newHeader := Header{
		Type:          EntryHeader,
		Version:       CurrentVersion,
		ID:            header.ID,
		Timestamp:     time.Now().Format(time.RFC3339),
		Cwd:           header.Cwd,
		ParentSession: header.ParentSession,
	}
	stage := newManager(newHeader, filePath, false)
	for _, msg := range msgs {
		if err := stage.AppendMessage(ctx, msg); err != nil {
			return nil, fmt.Errorf("rewrite session message: %w", err)
		}
	}
	if threadCfgSet {
		if err := appendThreadConfig(ctx, stage, threadCfg); err != nil {
			return nil, err
		}
	}
	stage.persist = true

	lock, release := s.sessions.acquireSessionLock(header.ID)
	lock.Lock()
	err = stage.flushAll()
	lock.Unlock()
	release()
	if err != nil {
		return nil, fmt.Errorf("recreate diverged session: %w", err)
	}
	return stage, nil
}

func latestAgentState(mgr *Manager) (agentStateData, bool) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	for i := len(mgr.entries) - 1; i >= 0; i-- {
		entry := mgr.entries[i]
		if entry.Type != EntryCustom {
			continue
		}
		var data agentStateData
		if json.Unmarshal(entry.Data, &data) == nil && data.Kind == agentStateEntryKind {
			return data, true
		}
	}
	return agentStateData{}, false
}

func buildThreadSnapshot(mgr *Manager) *ThreadSnapshot {
	snap := agentStateFromManager(mgr)
	cfg, _ := latestThreadConfig(mgr)
	return &ThreadSnapshot{
		Info:       mgr.Info(),
		Messages:   snap.Messages,
		Transcript: threadMessagesOnPath(mgr),
		Status:     snap.Status,
		Turn:       snap.Turn,
		TotalUsage: snap.TotalUsage,
		Config:     agentcore.CloneCallConfig(cfg),
		Thinking:   agentcore.CloneThinkingConfig(configThinking(cfg)),
	}
}

func agentStateFromManager(mgr *Manager) agentcore.StateSnapshot {
	snap := agentcore.StateSnapshot{
		Messages: mgr.MessagesOnPath(),
	}
	if meta, ok := latestAgentState(mgr); ok {
		snap.Version = meta.Version
		snap.Status = meta.Status
		snap.Turn = meta.Turn
		snap.TotalUsage = meta.TotalUsage
		snap.InterruptReason = meta.InterruptReason
	} else if len(snap.Messages) > 0 {
		snap.Status = agentcore.StatusFinished
	} else {
		snap.Status = agentcore.StatusIdle
	}
	return snap
}

func threadMessagesOnPath(mgr *Manager) []ThreadMessage {
	mgr.mu.RLock()
	path := mgr.pathToLeaf()
	mgr.mu.RUnlock()
	return extractThreadMessages(path)
}

func messagesHavePrefix(full, prefix []agentcore.Message) bool {
	if len(prefix) > len(full) {
		return false
	}
	for i := range prefix {
		if !reflect.DeepEqual(full[i], prefix[i]) {
			return false
		}
	}
	return true
}

func latestThreadConfig(mgr *Manager) (*agentcore.CallConfig, bool) {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()

	for i := len(mgr.entries) - 1; i >= 0; i-- {
		entry := mgr.entries[i]
		if entry.Type != EntryCustom {
			continue
		}
		var cfgData threadConfigData
		if json.Unmarshal(entry.Data, &cfgData) == nil && cfgData.Kind == threadConfigEntryKind {
			return cfgData.Config, true
		}
		var data threadThinkingData
		if json.Unmarshal(entry.Data, &data) == nil && data.Kind == threadThinkingEntryKind {
			return &agentcore.CallConfig{Thinking: agentcore.CloneThinkingConfig(data.Thinking)}, true
		}
	}
	return nil, false
}

func appendThreadConfig(ctx context.Context, mgr *Manager, cfg *agentcore.CallConfig) error {
	meta, err := json.Marshal(threadConfigData{
		Kind:   threadConfigEntryKind,
		Config: agentcore.CloneCallConfig(cfg),
	})
	if err != nil {
		return fmt.Errorf("marshal thread config: %w", err)
	}
	if err := mgr.Append(ctx, Entry{Type: EntryCustom, Data: meta}); err != nil {
		return fmt.Errorf("append thread config: %w", err)
	}
	return nil
}

func configThinking(cfg *agentcore.CallConfig) *agentcore.ThinkingConfig {
	if cfg == nil {
		return nil
	}
	return cfg.Thinking
}

var _ agentcore.Store = (*AgentStore)(nil)
