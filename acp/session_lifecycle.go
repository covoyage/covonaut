package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

func optionsWithEffort(options json.RawMessage, effort string) (json.RawMessage, error) {
	if effort == "" {
		return options, nil
	}
	value := map[string]any{}
	if len(options) > 0 {
		if err := json.Unmarshal(options, &value); err != nil {
			return nil, err
		}
	}
	if value == nil {
		return nil, fmt.Errorf("session options must be an object")
	}
	value["effort"] = effort
	return json.Marshal(value)
}

func applySessionOptions(ctx context.Context, state *sessionState, options json.RawMessage) error {
	var value struct {
		Effort                string   `json:"effort"`
		AdditionalDirectories []string `json:"additionalDirectories"`
	}
	if len(options) > 0 {
		if err := json.Unmarshal(options, &value); err != nil {
			return err
		}
	}
	state.AdditionalDirectories = append([]string(nil), value.AdditionalDirectories...)
	if thinker, ok := state.Agent.(ThinkingAgent); ok {
		if value.Effort != "" && thinker.Effort() != value.Effort {
			if err := thinker.SetEffortContext(ctx, value.Effort); err != nil {
				return fmt.Errorf("restore thought level: %w", err)
			}
		}
		state.Effort = thinker.Effort()
	} else if value.Effort != "" {
		return fmt.Errorf("agent does not support saved thought level")
	}
	updated, err := optionsWithEffort(options, state.Effort)
	if err != nil {
		return err
	}
	state.options = append(json.RawMessage(nil), updated...)
	return nil
}

func waitSession(ctx context.Context, state *sessionState) error {
	state.mu.Lock()
	state.closing = true
	cancel, done := state.cancel, state.done
	state.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			state.mu.Lock()
			state.closing = false
			state.mu.Unlock()
			return ctx.Err()
		}
	}
	return ctx.Err()
}

func (sm *SessionManager) saveHistory(ctx context.Context, state *sessionState) error {
	if factory, ok := sm.agentFactory.(SessionSnapshotFactory); ok {
		return factory.SaveAgentSession(ctx, state.SessionID, state.Agent.Core().State().Snapshot())
	}
	return state.Agent.Core().SaveState(ctx, state.SessionID)
}

func (sm *SessionManager) CloseSession(ctx context.Context, id string) error {
	sm.lifecycleMu.Lock()
	defer sm.lifecycleMu.Unlock()
	state := sm.GetSession(id)
	if state == nil {
		return nil
	}
	if err := waitSession(ctx, state); err != nil {
		return err
	}
	defer func() {
		state.mu.Lock()
		state.closing = false
		state.mu.Unlock()
	}()
	if err := sm.saveHistory(ctx, state); err != nil {
		return fmt.Errorf("save history before close: %w", err)
	}
	if err := sm.saveSessionMeta(state); err != nil {
		return err
	}
	closeSessionAgent(state.Agent)
	sm.mu.Lock()
	delete(sm.sessions, id)
	sm.mu.Unlock()
	return nil
}

// closeOrDiscardUnpromptedSession closes a session opened via session/new that
// never received a prompt. When it still has no messages and lifecycle deletion
// is available, its empty persisted records are removed instead of leaving an
// unused session behind.
func (sm *SessionManager) closeOrDiscardUnpromptedSession(ctx context.Context, id string) error {
	factory, hasFactoryDelete := sm.agentFactory.(SessionLifecycleFactory)
	store, hasStoreDelete := sm.sessionStore.(SessionMetaDeleter)
	if !hasFactoryDelete || !hasStoreDelete {
		return sm.CloseSession(ctx, id)
	}
	sm.lifecycleMu.Lock()
	defer sm.lifecycleMu.Unlock()
	state := sm.GetSession(id)
	if state == nil {
		return nil
	}
	if err := waitSession(ctx, state); err != nil {
		return err
	}
	defer func() {
		state.mu.Lock()
		state.closing = false
		state.mu.Unlock()
	}()
	if state.Agent != nil && state.Agent.Core() != nil && len(state.Agent.Core().State().Messages()) > 0 {
		if err := sm.saveHistory(ctx, state); err != nil {
			return fmt.Errorf("save history before close: %w", err)
		}
		if err := sm.saveSessionMeta(state); err != nil {
			return err
		}
		closeSessionAgent(state.Agent)
		sm.mu.Lock()
		delete(sm.sessions, id)
		sm.mu.Unlock()
		return nil
	}
	if err := factory.DeleteAgentSession(ctx, id); err != nil && !missingSession(err) {
		sm.logger.Warn("ACP could not remove unused session history on close", "session_id", id, "err", err)
	}
	closeSessionAgent(state.Agent)
	sm.mu.Lock()
	delete(sm.sessions, id)
	sm.mu.Unlock()
	if err := store.DeleteSessionMeta(id); err != nil && !missingSession(err) {
		sm.logger.Warn("ACP could not remove unused session metadata on close", "session_id", id, "err", err)
	}
	return nil
}

func missingSession(err error) bool {
	var missing interface{ ACPSessionNotFound() bool }
	return errors.Is(err, ErrSessionNotFound) || errors.Is(err, os.ErrNotExist) ||
		(errors.As(err, &missing) && missing.ACPSessionNotFound())
}

// Delete removes history first, then metadata. A failed metadata removal is
// explicit and retryable; it may leave a listing whose history is already gone.
func (sm *SessionManager) DeleteSession(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sm.lifecycleMu.Lock()
	defer sm.lifecycleMu.Unlock()
	factory, ok := sm.agentFactory.(SessionLifecycleFactory)
	if !ok {
		return fmt.Errorf("agent does not support session deletion")
	}
	store, ok := sm.sessionStore.(SessionMetaDeleter)
	if !ok {
		return fmt.Errorf("metadata store does not support session deletion")
	}
	state := sm.GetSession(id)
	if state != nil {
		if err := waitSession(ctx, state); err != nil {
			return err
		}
		defer func() {
			state.mu.Lock()
			state.closing = false
			state.mu.Unlock()
		}()
	}
	if err := factory.DeleteAgentSession(ctx, id); err != nil && !missingSession(err) {
		return fmt.Errorf("delete session history: %w", err)
	}
	if state != nil {
		closeSessionAgent(state.Agent)
		sm.mu.Lock()
		delete(sm.sessions, id)
		sm.mu.Unlock()
	}
	if err := store.DeleteSessionMeta(id); err != nil && !missingSession(err) {
		return fmt.Errorf("delete session metadata: %w", err)
	}
	return nil
}

func (sm *SessionManager) ForkSessionWithOptions(ctx context.Context, id, cwd string, options json.RawMessage) (*sessionState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sm.lifecycleMu.Lock()
	defer sm.lifecycleMu.Unlock()
	factory, ok := sm.agentFactory.(SessionLifecycleFactory)
	if !ok {
		return nil, fmt.Errorf("agent does not support session forking")
	}
	source := sm.GetSession(id)
	ownedSource := false
	if source == nil {
		if _, ok := sm.agentFactory.(SessionRestoreFactory); !ok {
			return nil, fmt.Errorf("persisted fork source requires history restoration support")
		}
		var err error
		meta, loadErr := sm.sessionStore.LoadSessionMeta(id)
		if loadErr != nil {
			if missingSession(loadErr) {
				return nil, errors.Join(ErrSessionNotFound, loadErr)
			}
			return nil, loadErr
		}
		sourceOptions, optionsErr := sessionOptions(nil, nil, meta.AdditionalDirectories)
		if optionsErr != nil {
			return nil, optionsErr
		}
		source, err = sm.restoreSession(ctx, id, cwd, sourceOptions)
		if err != nil {
			return nil, err
		}
		ownedSource = true
	}
	if ownedSource {
		defer func() {
			closeSessionAgent(source.Agent)
			sm.mu.Lock()
			delete(sm.sessions, id)
			sm.mu.Unlock()
		}()
	}
	if source.IsRunning() {
		return nil, fmt.Errorf("session is running")
	}
	if err := checkSessionCWD(source.CWD, cwd); err != nil {
		return nil, err
	}
	options, err := optionsWithEffort(options, source.Effort)
	if err != nil {
		return nil, err
	}
	// Snapshot clones messages and metadata; restore once more for independent
	// ownership of every state field, including the interrupt reason.
	copyState := agentcore.NewState()
	copyState.Restore(source.Agent.Core().State().Snapshot())
	newID := fmt.Sprintf("%d", time.Now().UnixNano())
	agent, err := factory.ForkAgentWithOptions(ctx, newID, source.CWD, source.Model, source.Mode, options, copyState.Snapshot())
	if err != nil {
		return nil, fmt.Errorf("fork session: %w", err)
	}
	state := &sessionState{SessionID: newID, Agent: agent, CWD: source.CWD, Model: agent.Model(), Mode: agent.Mode(), Title: source.Title, options: append(json.RawMessage(nil), options...)}
	if err := applySessionOptions(ctx, state, options); err != nil {
		closeSessionAgent(agent)
		return nil, err
	}
	if err := sm.saveHistory(ctx, state); err != nil {
		closeSessionAgent(agent)
		return nil, fmt.Errorf("persist fork history for %s (reconcile before retry): %w", newID, err)
	}
	if err := sm.saveSessionMeta(state); err != nil {
		closeSessionAgent(agent)
		return nil, fmt.Errorf("persist fork metadata for %s (reconcile before retry): %w", newID, err)
	}
	sm.mu.Lock()
	sm.sessions[newID] = state
	sm.mu.Unlock()
	return state, nil
}
