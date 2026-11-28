package agentcore

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
)

type mutationApprovalKey struct{}
type mutationApproval struct {
	mu       sync.Mutex
	request  func(context.Context, json.RawMessage) error
	consumed bool
	closed   bool
}

func (scope *mutationApproval) close() {
	scope.mu.Lock()
	defer scope.mu.Unlock()
	scope.closed = true
	scope.request = nil
}

type mutationNotStartedError struct{ cause error }

func (e *mutationNotStartedError) Error() string          { return e.cause.Error() }
func (e *mutationNotStartedError) Unwrap() error          { return e.cause }
func (*mutationNotStartedError) MutationNotStarted() bool { return true }

// DeferToolMutationApprovalForContext binds a single approval to this invocation.
func (*Agent) DeferToolMutationApprovalForContext(ctx context.Context, request func(context.Context, json.RawMessage) error) error {
	scope, _ := ctx.Value(mutationApprovalKey{}).(*mutationApproval)
	if scope == nil || request == nil {
		return fmt.Errorf("mutation approval requires an active tool invocation")
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if scope.request != nil || scope.consumed || scope.closed {
		return fmt.Errorf("mutation approval is already bound")
	}
	scope.request = request
	return nil
}

func (*Agent) HasToolMutationApprovalForContext(ctx context.Context) bool {
	scope, _ := ctx.Value(mutationApprovalKey{}).(*mutationApproval)
	if scope == nil {
		return false
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	return scope.request != nil && !scope.closed
}

func (*Agent) ApproveToolMutationForContext(ctx context.Context, diffs json.RawMessage) error {
	return ApproveToolMutation(ctx, diffs)
}

// ApproveToolMutation runs after planning and before any mutating operation.
// Its requester must revalidate the planned versions after obtaining approval.
func ApproveToolMutation(ctx context.Context, diffs json.RawMessage) error {
	scope, _ := ctx.Value(mutationApprovalKey{}).(*mutationApproval)
	if scope == nil {
		return nil
	}
	scope.mu.Lock()
	if scope.closed {
		scope.mu.Unlock()
		return fmt.Errorf("mutation approval invocation has ended")
	}
	request := scope.request
	if request == nil {
		scope.mu.Unlock()
		return nil
	}
	if scope.consumed {
		scope.mu.Unlock()
		return fmt.Errorf("mutation approval is single-use; previous effects may already exist")
	}
	scope.consumed = true
	scope.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return &mutationNotStartedError{cause: err}
	}
	if _, err := DecodeFileDiffs(diffs); err != nil {
		return &mutationNotStartedError{cause: err}
	}
	if err := request(ctx, diffs); err != nil {
		return &mutationNotStartedError{cause: err}
	}
	if err := ctx.Err(); err != nil {
		return &mutationNotStartedError{cause: err}
	}
	return nil
}
