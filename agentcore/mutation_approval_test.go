package agentcore

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestMutationApprovalIsInvocationBoundAndSingleUse(t *testing.T) {
	core := New(Config{})
	defer core.Close()
	if err := core.DeferToolMutationApprovalForContext(t.Context(), func(context.Context, json.RawMessage) error { return nil }); err == nil {
		t.Fatal("approval bound outside a tool invocation")
	}
	calls := 0
	core.executor.config.Before = append(core.executor.config.Before, func(ctx context.Context, hc *HookContext) error {
		return core.DeferToolMutationApprovalForContext(ctx, func(context.Context, json.RawMessage) error { calls++; return nil })
	})
	core.RegisterTools(&Tool{Name: "mutation", Func: func(ctx context.Context, _ json.RawMessage) (any, error) {
		if err := ApproveToolMutation(ctx, json.RawMessage(`[]`)); err != nil {
			return nil, err
		}
		if err := ApproveToolMutation(ctx, json.RawMessage(`[]`)); err == nil {
			t.Fatal("approval reused")
		}
		return "done", nil
	}})
	for range 2 {
		if _, err := core.InvokeTool(t.Context(), "mutation", json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatal("approval leaked across invocations")
	}
}

func TestMalformedApprovalPreviewsFailBeforeRequest(t *testing.T) {
	core := New(Config{})
	defer core.Close()
	ctx := context.WithValue(t.Context(), mutationApprovalKey{}, &mutationApproval{})
	if err := core.DeferToolMutationApprovalForContext(ctx, func(context.Context, json.RawMessage) error {
		t.Fatal("invalid preview requested approval")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	err := ApproveToolMutation(ctx, json.RawMessage(`[{"path":"relative","oldText":null,"newText":"new"}]`))
	var marker interface{ MutationNotStarted() bool }
	if err == nil || !errors.As(err, &marker) || !marker.MutationNotStarted() {
		t.Fatal("invalid preview lost known no-effect failure")
	}
}
