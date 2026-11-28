package agentcore

import (
	"context"
	"time"
)

type compactionRun struct {
	record CompactionRecord
	before int64
	start  time.Time
}

type compactionRunKey struct{}

// FlushEvents waits for pending event callbacks, without starting a run.
func (a *Agent) FlushEvents() { a.eventBus.Drain() }

func (a *Agent) finishCompaction(ctx context.Context, cut int64) {
	run, ok := ctx.Value(compactionRunKey{}).(compactionRun)
	if !ok {
		return
	}
	messages := a.state.Messages()
	summary := ""
	for _, message := range messages {
		if message.Compaction != nil && message.Compaction.ID == run.record.ID {
			summary = message.Compaction.Summary
			break
		}
	}
	a.emit(ctx, &CompactionEndEvent{
		baseEvent: newBase(EventCompactionEnd), CompactionID: run.record.ID, Reason: run.record.Reason,
		Summary: summary, TokensBefore: run.before,
		TokensAfter: EstimateMessagesTokens(messages) + EstimateToolDefinitionsTokens(a.registry.Definitions()),
		MessagesCut: cut, Duration: time.Since(run.start),
	})
}
