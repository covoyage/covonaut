package agentcore

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type publicationEngine struct {
	ContextEngine
	prepare func(context.Context, []Message) ([]Message, int64, func(), error)
}

func (e publicationEngine) PrepareCompaction(ctx context.Context, messages []Message, _ string) ([]Message, int64, func(), error) {
	return e.prepare(ctx, messages)
}

func publicationAgent(t *testing.T, prepare func(context.Context, []Message) ([]Message, int64, func(), error)) *Agent {
	t.Helper()
	agent := New(Config{})
	agent.SetContextEngine(publicationEngine{ContextEngine: NewCompressorEngine(ContextEngineConfig{}), prepare: prepare})
	agent.State().AddMessage(Message{Role: RoleUser, Content: "original conversation history that must survive a failed compaction"})
	return agent
}

func TestCompactionPublicationPersistencePrecedesMemoryAndCounters(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "storage-error"}[failure], func(t *testing.T) {
			committedEngine := false
			agent := publicationAgent(t, func(context.Context, []Message) ([]Message, int64, func(), error) {
				return []Message{{Role: RoleSystem, Content: "summary"}}, 1, func() { committedEngine = true }, nil
			})
			before := agent.State().Messages()
			storageError := errors.New("storage failed")
			persisted := false
			agent.SetCompactionCommitter(func(context.Context) (func(context.Context, StateSnapshot) error, error) {
				return func(_ context.Context, snapshot StateSnapshot) error {
					// The callback owns the history lock and cannot call State methods.
					if !reflect.DeepEqual(before, agent.state.messages) || committedEngine || snapshot.Messages[0].Content != "summary" {
						t.Fatal("memory or engine state was published before persistence")
					}
					if failure {
						return storageError
					}
					persisted = true
					return nil
				}, nil
			})
			err := agent.ForceCompact(context.Background())
			if failure {
				if !errors.Is(err, storageError) || !reflect.DeepEqual(before, agent.State().Messages()) || committedEngine {
					t.Fatal("failed persistence published candidate state", err)
				}
			} else if err != nil || !persisted || !committedEngine || agent.State().Messages()[0].Content != "summary" {
				t.Fatal("successful publication did not install its committed snapshot", err)
			}
		})
	}
}

func TestCompactionPublicationRejectsHistoryABA(t *testing.T) {
	var agent *Agent
	agent = publicationAgent(t, func(_ context.Context, source []Message) ([]Message, int64, func(), error) {
		agent.State().ReplaceMessages(source)
		return []Message{{Role: RoleSystem, Content: "summary"}}, 1, nil, nil
	})
	persisted := false
	agent.SetCompactionCommitter(func(context.Context) (func(context.Context, StateSnapshot) error, error) {
		return func(context.Context, StateSnapshot) error { persisted = true; return nil }, nil
	})
	if err := agent.ForceCompact(context.Background()); !errors.Is(err, ErrCompactionHistoryChanged) || persisted {
		t.Fatal("an ABA history update passed revision validation", err)
	}
}

func TestCompactionPublicationCancellationAfterCommitStillInstallsSnapshot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := publicationAgent(t, func(context.Context, []Message) ([]Message, int64, func(), error) {
		return []Message{{Role: RoleSystem, Content: "summary"}}, 1, nil, nil
	})
	agent.SetCompactionCommitter(func(context.Context) (func(context.Context, StateSnapshot) error, error) {
		return func(context.Context, StateSnapshot) error { cancel(); return nil }, nil
	})
	if err := agent.ForceCompact(ctx); err != nil || agent.State().Messages()[0].Content != "summary" {
		t.Fatal("post-commit cancellation left memory behind durable history", err)
	}
}
