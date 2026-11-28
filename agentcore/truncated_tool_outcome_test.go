package agentcore

import (
	"context"
	"encoding/json"
	"testing"
)

type truncatedOutcomeProvider struct{ calls int }

func (p *truncatedOutcomeProvider) Complete(context.Context, *ProviderRequest) (*ProviderResponse, error) {
	p.calls++
	if p.calls == 1 {
		return &ProviderResponse{FinishReason: "length", ToolCalls: []ToolCall{{ID: "truncated", Name: "fixture", Arguments: `{"incomplete":`}}}, nil
	}
	return &ProviderResponse{Content: "handled"}, nil
}
func (*truncatedOutcomeProvider) Stream(context.Context, *ProviderRequest) (<-chan StreamDelta, error) {
	panic("not streaming")
}

func TestTruncationGuardPersistsFailedOutcomeWithoutExecutingTool(t *testing.T) {
	executed := false
	agent := New(Config{
		ModelConfig: ModelConfig{Provider: &truncatedOutcomeProvider{}},
		Tools: []*Tool{{Name: "fixture", Func: func(context.Context, json.RawMessage) (any, error) {
			executed = true
			return "not executed", nil
		}}},
	})
	defer agent.Close()
	if _, err := agent.Run(context.Background(), "fixture"); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, message := range agent.State().Messages() {
		if message.Role == RoleTool && message.ToolCallID == "truncated" {
			found = true
			if message.ToolOutcome == nil || message.ToolOutcome.Status != ToolOutcomeFailed {
				t.Fatal("truncation refusal became successful history")
			}
		}
	}
	if !found || executed {
		t.Fatal("truncation guard executed the tool or did not record a refusal")
	}
}
