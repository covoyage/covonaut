package agentcore

import (
	"context"
	"encoding/json"
	"testing"
)

func TestModelToolDefinitionBindsSentSchemaToStepOnly(t *testing.T) {
	var agent *Agent
	var retained context.Context
	requests := 0
	provider := registrationProvider{complete: func(ctx context.Context, request *ProviderRequest) (*ProviderResponse, error) {
		retained = ctx
		requests++
		if _, found := agent.ModelToolDefinitionForContext(ctx, "hidden"); found {
			t.Fatal("hidden registration was treated as a sent schema")
		}
		definition, found := agent.ModelToolDefinitionForContext(ctx, "visible")
		if !found || definition.Parameters["type"] != "object" {
			t.Fatal("actual sent schema not bound to model step")
		}
		definition.Parameters["type"] = "mutated"
		again, _ := agent.ModelToolDefinitionForContext(ctx, "visible")
		if again.Parameters["type"] != "object" {
			t.Fatal("schema view was not detached")
		}
		if requests == 1 {
			return &ProviderResponse{ToolCalls: []ToolCall{{ID: "call", Name: "visible", Arguments: "{}"}}}, nil
		}
		return &ProviderResponse{Content: "done"}, nil
	}}
	cfg := Config{ModelConfig: ModelConfig{Provider: provider}}
	cfg.ToolSelection = &ToolSelectionConfig{Selector: ToolSelectorFunc(func(context.Context, ToolSelectionContext) ([]string, error) { return []string{"visible"}, nil })}
	agent = New(cfg)
	agent.RegisterTools(&Tool{Name: "hidden"}, &Tool{Name: "visible", Parameters: map[string]any{"type": "object"},
		Func: func(ctx context.Context, _ json.RawMessage) (any, error) {
			if _, found := agent.ModelToolDefinitionForContext(ctx, "visible"); !found {
				t.Fatal("tool call lost its model-step schema")
			}
			return "called", nil
		}})
	if _, err := agent.Run(context.Background(), "task"); err != nil {
		t.Fatal(err)
	}
	if _, found := agent.ModelToolDefinitionForContext(retained, "visible"); found {
		t.Fatal("closed step retained schema admission")
	}
	if _, found := agent.ModelToolDefinitionForContext(context.Background(), "visible"); found {
		t.Fatal("host invocation inherited old model review")
	}
}
