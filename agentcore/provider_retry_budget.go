package agentcore

import (
	"context"
	"fmt"
	"time"
)

type providerRetryBudgetKey struct{}
type providerRetryBudget struct {
	agent      *Agent
	retries    int64
	maxRetries int64
	waited     time.Duration
	maxWait    time.Duration
}

func (a *Agent) withProviderRetryBudget(ctx context.Context) context.Context {
	if budget, _ := ctx.Value(providerRetryBudgetKey{}).(*providerRetryBudget); budget != nil && budget.agent == a {
		return ctx
	}
	budget := &providerRetryBudget{agent: a, maxRetries: 3, maxWait: time.Minute}
	if cfg := a.config.RetryConfig; cfg != nil {
		if cfg.MaxRetries > 0 {
			budget.maxRetries = cfg.MaxRetries
		}
		if cfg.MaxWaitMs > 0 && cfg.MaxWaitMs <= int64((time.Duration(1<<63-1))/time.Millisecond) {
			budget.maxWait = time.Duration(cfg.MaxWaitMs) * time.Millisecond
		}
	}
	return context.WithValue(ctx, providerRetryBudgetKey{}, budget)
}

func (budget *providerRetryBudget) admit(delay time.Duration, cause error) error {
	if budget.retries >= budget.maxRetries || delay > budget.maxWait-budget.waited {
		return &ProviderFailure{cause: fmt.Errorf("provider retry budget exhausted (retries=%d, wait=%s, requested_delay=%s): %w", budget.maxRetries, budget.maxWait, delay, cause),
			reason: "retry_budget_exhausted"}
	}
	budget.retries++
	budget.waited += delay
	return nil
}
