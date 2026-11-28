package agentcore

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestOutputRecoveryBoundedEmptyAttemptsPreserveUsageAndHistory(t *testing.T) {
	for _, success := range []bool{false, true} {
		t.Run(map[bool]string{false: "exhausted", true: "recovered"}[success], func(t *testing.T) {
			calls := 0
			provider := registrationProvider{complete: func(context.Context, *ProviderRequest) (*ProviderResponse, error) {
				calls++
				response := &ProviderResponse{Usage: TokenUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12},
					Blocks: []ContentBlock{{Kind: BlockKindThinking, Text: "thinking only"}}}
				if success && calls == 3 {
					response.Content = "final answer"
				}
				return response, nil
			}}
			agent := New(Config{ModelConfig: ModelConfig{Provider: provider}})
			if err := agent.SetOutputRecoveryRetries(2); err != nil {
				t.Fatal(err)
			}
			output, err := agent.Run(context.Background(), "human task")
			if calls != 3 || agent.State().TotalUsage().TotalTokens != 36 {
				t.Fatalf("wrong attempt or usage accounting: calls=%d usage=%+v", calls, agent.State().TotalUsage())
			}
			if success {
				if err != nil || output != "final answer" {
					t.Fatal(output, err)
				}
			} else if !errors.Is(err, ErrInvalidModelOutput) {
				t.Fatal("empty exhaustion was reported as success", err)
			}
			assistantMessages := 0
			for _, message := range agent.State().Messages() {
				if message.Role == RoleAssistant {
					assistantMessages++
					if strings.TrimSpace(message.Content) == "" {
						t.Fatal("empty attempt entered accepted history")
					}
				}
			}
			if success && assistantMessages != 1 || !success && assistantMessages != 0 {
				t.Fatal("invalid attempts created conversation boundaries")
			}
		})
	}
}

func TestOutputRecoveryDoesNotReplayToolsOrUnsafeResponses(t *testing.T) {
	toolCalls, requests := 0, 0
	provider := registrationProvider{complete: func(context.Context, *ProviderRequest) (*ProviderResponse, error) {
		requests++
		if requests == 1 {
			return &ProviderResponse{ToolCalls: []ToolCall{{ID: "once", Name: "side_effect", Arguments: "{}"}}}, nil
		}
		if requests < 4 {
			return &ProviderResponse{}, nil
		}
		return &ProviderResponse{Content: "done"}, nil
	}}
	agent := New(Config{ModelConfig: ModelConfig{Provider: provider}})
	agent.RegisterTools(&Tool{Name: "side_effect", Func: func(context.Context, json.RawMessage) (any, error) { toolCalls++; return "effect completed", nil }})
	if err := agent.SetOutputRecoveryRetries(2); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Run(context.Background(), "task"); err != nil || toolCalls != 1 || requests != 4 {
		t.Fatalf("empty recovery replayed prior tools: tools=%d requests=%d error=%v", toolCalls, requests, err)
	}
	unsafeCalls := 0
	unsafe := New(Config{ModelConfig: ModelConfig{Provider: registrationProvider{complete: func(context.Context, *ProviderRequest) (*ProviderResponse, error) {
		unsafeCalls++
		return &ProviderResponse{RetryUnsafe: true}, nil
	}}}})
	if err := unsafe.SetOutputRecoveryRetries(2); err != nil {
		t.Fatal(err)
	}
	if _, err := unsafe.Run(context.Background(), "task"); !errors.Is(err, ErrInvalidModelOutput) || unsafeCalls != 1 {
		t.Fatal("provider-owned effects were replayed", err)
	}
}

func TestOutputRecoveryAcceptsExplicitControlAndStructuredPayloads(t *testing.T) {
	for _, response := range []*ProviderResponse{
		{SuppressPersist: true},
		{Structured: json.RawMessage(`{}`)},
		{Blocks: []ContentBlock{{Kind: BlockKindText, Text: "visible text"}}},
		{Blocks: []ContentBlock{{Kind: BlockKindImage, URL: "data:image/png;base64,abc"}}},
	} {
		calls := 0
		agent := New(Config{ModelConfig: ModelConfig{Provider: registrationProvider{complete: func(context.Context, *ProviderRequest) (*ProviderResponse, error) { calls++; return response, nil }}}})
		if err := agent.SetOutputRecoveryRetries(2); err != nil {
			t.Fatal(err)
		}
		if _, err := agent.Run(context.Background(), "task"); err != nil || calls != 1 {
			t.Fatal("valid response retried", err)
		}
	}
}

type recoveryStreamProvider struct {
	calls int
}

func (*recoveryStreamProvider) Complete(context.Context, *ProviderRequest) (*ProviderResponse, error) {
	return nil, errors.New("unexpected completion")
}
func (provider *recoveryStreamProvider) Stream(context.Context, *ProviderRequest) (<-chan StreamDelta, error) {
	provider.calls++
	out := make(chan StreamDelta, 1)
	if provider.calls == 1 {
		out <- StreamDelta{Blocks: []ContentBlock{{Kind: BlockKindThinking, Text: "thinking only"}}, Usage: &TokenUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}, Done: true}
	} else {
		out <- StreamDelta{Content: "answer", Usage: &TokenUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}, Done: true}
	}
	close(out)
	return out, nil
}

func TestOutputRecoveryStreamingCountsUsageAndRejectsThinkingOnly(t *testing.T) {
	provider := &recoveryStreamProvider{}
	agent := New(Config{ModelConfig: ModelConfig{Provider: provider, Streaming: true}})
	if err := agent.SetOutputRecoveryRetries(2); err != nil {
		t.Fatal(err)
	}
	output, err := agent.Run(context.Background(), "task")
	if err != nil || output != "answer" || provider.calls != 2 || agent.State().TotalUsage().TotalTokens != 24 {
		t.Fatal("streaming empty recovery failed or lost observed usage", output, err, agent.State().TotalUsage())
	}
}

func TestOutputRecoveryCancellationDoesNotRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	agent := New(Config{ModelConfig: ModelConfig{Provider: registrationProvider{complete: func(context.Context, *ProviderRequest) (*ProviderResponse, error) {
		calls++
		cancel()
		return &ProviderResponse{}, nil
	}}}})
	if err := agent.SetOutputRecoveryRetries(2); err != nil {
		t.Fatal(err)
	}
	_, _ = agent.Run(ctx, "task")
	if calls != 1 {
		t.Fatal("cancelled empty output retried")
	}
}

func TestOutputRecoveryBoundsAlternatingErrorToolAndEmptyTurns(t *testing.T) {
	calls := 0
	provider := registrationProvider{complete: func(context.Context, *ProviderRequest) (*ProviderResponse, error) {
		calls++
		// Alternate between empty responses and a failing tool call:
		// without progress-gated reset, empty retries would reset every turn forever.
		if calls%2 == 1 {
			return &ProviderResponse{}, nil
		}
		return &ProviderResponse{ToolCalls: []ToolCall{{ID: "bad", Name: "always_fails", Arguments: "{}"}}}, nil
	}}
	agent := New(NewConfig(WithProvider(provider), WithMaxTurns(20)))
	agent.RegisterTools(&Tool{Name: "always_fails", Func: func(context.Context, json.RawMessage) (any, error) {
		return nil, errors.New("rejected")
	}})
	if err := agent.SetOutputRecoveryRetries(2); err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Run(context.Background(), "task"); !errors.Is(err, ErrInvalidModelOutput) {
		t.Fatalf("expected ErrInvalidModelOutput when alternating error tools and empty responses, got %v (calls=%d)", err, calls)
	}
	if calls > 10 {
		t.Fatalf("alternating error-tool/empty loop ran too many calls: %d", calls)
	}
}
