package agentcore

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestPreparedCompactionAlwaysSettlesItsStartedLifecycle(t *testing.T) {
	for _, name := range []string{"success", "noop", "engine-error", "storage-error", "cancelled", "factory-error", "post-commit-cancel"} {
		t.Run(name, func(t *testing.T) {
			cause := errors.New("fixture failure")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			core := publicationAgent(t, func(_ context.Context, source []Message) ([]Message, int64, func(), error) {
				switch name {
				case "engine-error":
					return nil, 0, nil, cause
				case "cancelled":
					return nil, 0, nil, context.Canceled
				case "noop":
					return source, 0, nil, nil
				default:
					return []Message{{Role: RoleSystem, Content: "short"}}, 1, nil, nil
				}
			})
			defer core.Close()
			before := core.State().Snapshot()
			core.SetCompactionCommitter(func(context.Context) (func(context.Context, StateSnapshot) error, error) {
				if name == "factory-error" {
					return nil, cause
				}
				return func(context.Context, StateSnapshot) error {
					if name == "storage-error" {
						return cause
					}
					if name == "post-commit-cancel" {
						cancel()
					}
					return nil
				}, nil
			})
			var started []*CompactionStartEvent
			var ended []*CompactionEndEvent
			var failed []*CompactionFailedEvent
			core.On(EventCompactionStart, func(event Event) { started = append(started, event.(*CompactionStartEvent)) })
			core.On(EventCompactionEnd, func(event Event) { ended = append(ended, event.(*CompactionEndEvent)) })
			core.On(EventCompactionFailed, func(event Event) { failed = append(failed, event.(*CompactionFailedEvent)) })
			err := core.ForceCompact(ctx)
			core.FlushEvents()
			if len(started) != 1 || started[0].CompactionID == "" || started[0].Reason != "manual" {
				t.Fatalf("missing stable start: %+v", started)
			}
			if name == "success" || name == "noop" || name == "post-commit-cancel" {
				if err != nil || len(ended) != 1 || len(failed) != 0 || ended[0].CompactionID != started[0].CompactionID {
					t.Fatalf("successful/noop lifecycle not settled: %v %+v %+v", err, ended, failed)
				}
			} else {
				if err == nil || len(ended) != 0 || len(failed) != 1 || failed[0].CompactionID != started[0].CompactionID ||
					failed[0].Cancelled != (name == "cancelled") || !reflect.DeepEqual(before, core.State().Snapshot()) {
					t.Fatalf("failed lifecycle lost status or changed state: %v %+v", err, failed)
				}
			}
		})
	}
}

type compactionSummaryProvider struct{}

func (compactionSummaryProvider) Complete(context.Context, *ProviderRequest) (*ProviderResponse, error) {
	return &ProviderResponse{Content: `{"active_task":"preserved fixture task"}`}, nil
}
func (compactionSummaryProvider) Stream(context.Context, *ProviderRequest) (<-chan StreamDelta, error) {
	return nil, errors.New("unused stream")
}

func TestCompactionSummaryIdentityIsCommittedAndClonedBeforePublication(t *testing.T) {
	core := New(Config{})
	defer core.Close()
	core.SetContextEngine(NewCompressorEngine(ContextEngineConfig{
		Provider: compactionSummaryProvider{}, Model: "fixture", StructuredCompaction: true, ProtectFirstN: 1, KeepRecentTokens: 50,
	}))
	var messages []Message
	for i := 0; i < 12; i++ {
		messages = append(messages, Message{Role: RoleUser, Content: strings.Repeat("conversation detail ", 100)})
	}
	core.State().ReplaceMessages(messages)
	var persisted StateSnapshot
	core.SetCompactionCommitter(func(context.Context) (func(context.Context, StateSnapshot) error, error) {
		return func(_ context.Context, snapshot StateSnapshot) error { persisted = snapshot; return nil }, nil
	})
	var completed *CompactionEndEvent
	core.On(EventCompactionEnd, func(event Event) { completed = event.(*CompactionEndEvent) })
	if err := core.ForceCompactWithTopic(context.Background(), "fixture task"); err != nil {
		t.Fatal(err)
	}
	core.FlushEvents()
	var record *CompactionRecord
	for _, message := range persisted.Messages {
		if message.Compaction != nil {
			if message.ID != message.Compaction.ID {
				t.Fatal("summary identity differs from durable compaction")
			}
			record = message.Compaction
			clone := message.Clone()
			clone.Compaction.Summary = "mutated"
			if message.Compaction.Summary == "mutated" {
				t.Fatal("compaction clone aliases its source")
			}
			data, err := json.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			var restored Message
			if err := json.Unmarshal(data, &restored); err != nil || !reflect.DeepEqual(restored.Compaction, record) {
				t.Fatalf("summary record lost in JSON: %s %v", data, err)
			}
		}
	}
	if record == nil || completed == nil || completed.CompactionID != record.ID || completed.Summary != record.Summary ||
		record.Reason != "manual" || !strings.Contains(record.Summary, "preserved fixture task") || strings.Contains(record.Summary, compactionSummaryPrefix) {
		t.Fatalf("live and committed summaries differ: record=%+v completed=%+v", record, completed)
	}
}

func TestAutomaticCompactionUsesAutomaticReason(t *testing.T) {
	core := New(NewConfig(WithContextWindow(100)))
	defer core.Close()
	core.SetContextEngine(NewTruncateEngine(ContextEngineConfig{ContextWindow: 100}))
	core.State().AddMessage(Message{Role: RoleUser, Content: strings.Repeat("x", 1000)})
	reason := ""
	core.On(EventCompactionStart, func(event Event) { reason = event.(*CompactionStartEvent).Reason })
	if err := core.maybeCompact(context.Background()); err != nil {
		t.Fatal(err)
	}
	core.FlushEvents()
	if reason != "auto" {
		t.Fatalf("automatic compaction claimed manual provenance: %q", reason)
	}
}
