package agentcore

import (
	"context"
	"encoding/json"
	"testing"
)

func TestMutationApprovalCannotOutliveInvocationOrBeSkipped(t *testing.T) {
	core := New(Config{})
	defer core.Close()
	var retained context.Context
	requests := 0
	core.executor.config.Before = append(core.executor.config.Before, func(ctx context.Context, _ *HookContext) error {
		retained = ctx
		return core.DeferToolMutationApprovalForContext(ctx, func(context.Context, json.RawMessage) error { requests++; return nil })
	})
	core.RegisterTools(&Tool{Name: "mutation", Func: func(context.Context, json.RawMessage) (any, error) { return "not approved", nil }})
	if _, err := core.InvokeTool(t.Context(), "mutation", json.RawMessage(`{}`)); err == nil {
		t.Fatal("missing planned approval became successful output")
	}
	if err := ApproveToolMutation(retained, json.RawMessage(`[]`)); err == nil || requests != 0 {
		t.Fatal("approval escaped its tool invocation")
	}
}
