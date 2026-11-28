package agentcore

import (
	"context"
	"errors"
	"fmt"
)

var ErrCompactionHistoryChanged = errors.New("conversation changed during compaction; original history retained")

// The factory captures host/session identity before summary generation. The
// returned committer runs with the history lock held and must not access State.
func (a *Agent) SetCompactionCommitter(factory func(context.Context) (func(context.Context, StateSnapshot) error, error)) {
	a.configMu.Lock()
	defer a.configMu.Unlock()
	a.compactionCommitter = factory
}

func (e *CompressorEngine) PrepareCompaction(ctx context.Context, messages []Message, focus string) ([]Message, int64, func(), error) {
	candidate := *e
	if e.state != nil {
		state := *e.state
		candidate.state = &state
	}
	result, cut, err := candidate.CompressForTransition(ctx, messages, focus)
	if err != nil {
		return nil, 0, nil, err
	}
	return result, cut, func() {
		e.state, e.compressionCnt = candidate.state, candidate.compressionCnt
	}, nil
}

func (e *TruncateEngine) PrepareCompaction(ctx context.Context, messages []Message, focus string) ([]Message, int64, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, nil, err
	}
	candidate := *e
	result, cut, err := candidate.Compress(ctx, messages, focus)
	if err != nil {
		return nil, 0, nil, err
	}
	return result, cut, func() { e.compressionCnt = candidate.compressionCnt }, nil
}

func (a *Agent) compactPrepared(ctx context.Context, focus string, factory func(context.Context) (func(context.Context, StateSnapshot) error, error)) error {
	commit, err := factory(ctx)
	if err != nil {
		return err
	}
	if commit == nil {
		return fmt.Errorf("compaction committer is unavailable")
	}
	engine, ok := a.contextEngine.(interface {
		PrepareCompaction(context.Context, []Message, string) ([]Message, int64, func(), error)
	})
	if !ok {
		return fmt.Errorf("context engine %q does not support prepared compaction", a.contextEngine.Name())
	}
	source, revision := a.state.compactionSource()
	messages, cut, publishEngine, err := engine.PrepareCompaction(ctx, source, focus)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if cut <= 0 {
		a.finishCompaction(ctx, 0)
		return nil
	}
	if EstimateMessagesTokens(messages) >= EstimateMessagesTokens(source) {
		return fmt.Errorf("prepared compaction made no measurable progress")
	}
	if err := a.state.publishCompaction(ctx, revision, messages, commit); err != nil {
		return err
	}
	if publishEngine != nil {
		publishEngine()
	}
	a.finishCompaction(ctx, cut)
	return nil
}

func (s *AgentState) compactionSource() ([]Message, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneStateMessages(s.messages), s.messageRevision
}

func (s *AgentState) publishCompaction(ctx context.Context, revision uint64, messages []Message, commit func(context.Context, StateSnapshot) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.messageRevision != revision {
		return ErrCompactionHistoryChanged
	}
	snapshot := s.snapshotLocked()
	snapshot.Messages = cloneStateMessages(messages)
	if err := commit(ctx, snapshot); err != nil {
		return err
	}
	// Persistence is the commit point; cancellation afterwards cannot undo it.
	s.messages = cloneStateMessages(messages)
	s.messageRevision++
	return nil
}

func cloneStateMessages(messages []Message) []Message {
	copy := make([]Message, len(messages))
	for i, message := range messages {
		copy[i] = message.Clone()
	}
	return copy
}
