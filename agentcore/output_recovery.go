package agentcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var ErrInvalidModelOutput = errors.New("model produced no usable output")

func (response *ProviderResponse) ModelRetryUnsafe() bool {
	return response != nil && response.RetryUnsafe
}

func (a *Agent) SetOutputRecoveryRetries(retries int) error {
	if retries < 0 || retries > 10 {
		return fmt.Errorf("empty output retry count must be between 0 and 10")
	}
	a.configMu.Lock()
	defer a.configMu.Unlock()
	a.outputRecoveryRetries, a.outputRecoveryEnabled = retries, true
	return nil
}

func usableModelOutput(response *ProviderResponse) bool {
	if response == nil {
		return false
	}
	if response.SuppressPersist || len(response.ToolCalls) > 0 || json.Valid(response.Structured) || strings.TrimSpace(response.Content) != "" {
		return true
	}
	for _, block := range response.Blocks {
		if block.Kind == BlockKindText && strings.TrimSpace(block.Text) != "" ||
			block.Kind == BlockKindImage && block.URL != "" {
			return true
		}
	}
	return false
}

func (a *Agent) recordObservedResponseUsage(ctx context.Context, model string, response *ProviderResponse) {
	if response == nil {
		return
	}
	usage := response.Usage
	usage.Merge(TokenUsage{})
	if usage.TotalTokens > 0 {
		a.state.AddUsage(usage)
		if a.contextEngine != nil {
			a.contextEngine.UpdateFromResponse(usage)
		}
		a.emit(ctx, &ObservedUsageEvent{baseEvent: newBase(EventObservedUsage), Model: model, Usage: usage})
	}
}

func (a *Agent) callProviderWithOutputRecovery(ctx context.Context, request *ProviderRequest) (*ProviderResponse, error) {
	return a.callProviderWithOutputRecoveryBudget(ctx, request, nil)
}

func (a *Agent) callProviderWithOutputRecoveryBudget(ctx context.Context, request *ProviderRequest, stalledEmptyRetries *int) (*ProviderResponse, error) {
	a.configMu.RLock()
	enabled, maxRetries := a.outputRecoveryEnabled, a.outputRecoveryRetries
	a.configMu.RUnlock()
	maxStalled := max(maxRetries, 1) * 2
	for attempt := 0; ; attempt++ {
		response, err := a.callProviderWithRetry(ctx, request)
		if err != nil || !enabled || usableModelOutput(response) {
			return response, err
		}
		if err := ctx.Err(); err != nil {
			return response, err
		}
		if response != nil && response.streamAttemptID != "" {
			a.emit(ctx, &MessageResetEvent{baseEvent: newBase(EventMessageReset), AttemptID: response.streamAttemptID, Reason: ErrInvalidModelOutput.Error()})
		}
		unsafe := response != nil && response.RetryUnsafe
		if response != nil {
			for _, block := range response.Blocks {
				unsafe = unsafe || block.Kind == BlockKindToolCall
			}
		}
		if unsafe {
			return response, fmt.Errorf("%w; response may contain tool effects and was not replayed", ErrInvalidModelOutput)
		}
		if stalledEmptyRetries != nil {
			*stalledEmptyRetries++
			if *stalledEmptyRetries > maxStalled {
				return response, fmt.Errorf("%w after %d stalled empty attempts without progress", ErrInvalidModelOutput, *stalledEmptyRetries)
			}
		}
		if attempt >= maxRetries {
			return response, fmt.Errorf("%w after %d attempts", ErrInvalidModelOutput, attempt+1)
		}
		a.emit(ctx, &AutoRetryEvent{baseEvent: newBase(EventAutoRetry), Attempt: int64(attempt + 1), MaxRetries: int64(maxRetries), Err: ErrInvalidModelOutput})
	}
}
