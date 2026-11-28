package agentcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type outcomeBlockingHook struct{ BaseLifecycleHook }

func (*outcomeBlockingHook) BeforeToolExecution(context.Context, *AgentRunContext, *ToolExecutionContext) error {
	return errors.New("blocked by policy")
}

func TestToolExecutionOutcomesPersistThroughSnapshots(t *testing.T) {
	for _, test := range []struct {
		name    string
		err     error
		status  ToolOutcomeStatus
		blocked bool
	}{
		{name: "success", status: ToolOutcomeCompleted},
		{name: "failure", err: errors.New("operation failed"), status: ToolOutcomeFailed},
		{name: "cancelled", err: fmt.Errorf("execution stopped: %w", context.Canceled), status: ToolOutcomeCancelled},
		{name: "timeout", err: context.DeadlineExceeded, status: ToolOutcomeFailed},
		{name: "policy", status: ToolOutcomeFailed, blocked: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := Config{Tools: []*Tool{{
				Name: "fixture",
				Func: func(context.Context, json.RawMessage) (any, error) { return "output", test.err },
			}}}
			if test.blocked {
				config.Lifecycle = LifecycleChain{&outcomeBlockingHook{}}
			}
			agent := New(config)
			defer agent.Close()
			if err := agent.executeToolCalls(context.Background(), []ToolCall{{ID: "call", Name: "fixture", Arguments: `{}`}}); err != nil {
				t.Fatal(err)
			}
			messages := agent.State().Messages()
			if len(messages) != 1 || messages[0].ToolOutcome == nil || messages[0].ToolOutcome.Status != test.status {
				t.Fatalf("tool outcome missing: %#v", messages)
			}
			raw, err := json.Marshal(agent.State().Snapshot())
			if err != nil {
				t.Fatal(err)
			}
			var snapshot StateSnapshot
			if err := json.Unmarshal(raw, &snapshot); err != nil {
				t.Fatal(err)
			}
			restored := NewState()
			restored.Restore(snapshot)
			outcome := restored.Messages()[0].ToolOutcome
			if outcome == nil || outcome.Status != test.status || outcome.Error != messages[0].ToolOutcome.Error ||
				(test.err != nil && !strings.Contains(outcome.Error, test.err.Error())) {
				t.Fatalf("roundtrip lost outcome: %+v", outcome)
			}
			clone := messages[0].Clone()
			clone.ToolOutcome.Status = "changed"
			if messages[0].ToolOutcome.Status != test.status {
				t.Fatal("tool outcome aliases cloned history")
			}
		})
	}
}

func TestNormalizedInterruptedToolHasExplicitOutcome(t *testing.T) {
	messages := NormalizeToolCallHistory([]Message{{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "missing", Name: "fixture"}}}})
	if len(messages) != 2 || messages[1].ToolOutcome == nil || messages[1].ToolOutcome.Status != ToolOutcomeCancelled {
		t.Fatal("synthetic interrupted result looked successful")
	}
}
