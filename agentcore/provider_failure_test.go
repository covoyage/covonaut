package agentcore

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestProviderFailureQuotaClassificationIsStructuredAndTerminal(t *testing.T) {
	for _, test := range []struct {
		name    string
		status  int
		body    string
		billing bool
	}{
		{"quota", 429, `{"error":{"code":"429","type":"limitation","message":"quota exhausted"}}`, true},
		{"numeric-code", 429, `{"error":{"code":429,"type":"limitation","message":"quota exhausted"}}`, true},
		{"insufficient-quota", 429, `{"error":{"code":"insufficient_quota","message":"fund account"}}`, true},
		{"payment", 402, `{"error":{"message":"payment required"}}`, true},
		{"ordinary-limit", 429, `{"error":{"code":"429","type":"limitation","message":"Too many requests"}}`, false},
		{"resource-limit", 429, `{"error":{"code":"RESOURCE_EXHAUSTED","message":"try later"}}`, false},
		{"wrong-subtype", 429, `{"error":{"code":"429","type":"rate_limit_error","message":"quota exhausted"}}`, false},
		{"wrong-status", 503, `{"error":{"code":"429","type":"limitation","message":"quota exhausted"}}`, false},
		{"html", 429, `<html>quota exhausted</html>`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := NewHTTPProviderFailure("test", test.status, []byte(test.body), nil)
			var failure *ProviderFailure
			if !errors.As(err, &failure) || (failure.reason == "billing") != test.billing || IsRetryableError(err) == test.billing {
				t.Fatalf("incorrect quota classification: reason=%s retry=%v", failure.reason, IsRetryableError(err))
			}
			if test.billing {
				called := false
				config := &ModelFailoverConfig{ShouldFailover: func(context.Context, ModelFailoverContext) bool { called = true; return true }}
				if config.shouldFailover(context.Background(), ModelFailoverContext{LastErr: err}) || called || IsContextOverflowError(err) {
					t.Fatal("billing error retried, failed over or triggered compaction")
				}
			}
		})
	}
}

func TestProviderFailureRetryAfterParsing(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, test := range []struct {
		headers http.Header
		want    time.Duration
	}{
		{http.Header{"Retry-After": []string{"5"}}, 5 * time.Second},
		{http.Header{"Retry-After-Ms": []string{"1250"}}, 1250 * time.Millisecond},
		{http.Header{"Retry-After": []string{now.Add(8 * time.Second).Format(http.TimeFormat)}}, 8 * time.Second},
		{http.Header{"Retry-After": []string{"invalid"}}, 0},
		{http.Header{"Retry-After": []string{"-5"}}, 0},
	} {
		if got := providerRetryAfter(test.headers, now); got != test.want {
			t.Fatalf("retry-after=%v got=%s want=%s", test.headers, got, test.want)
		}
	}
}

func TestProviderFailureRejectsRetryAfterBeyondTotalWaitBudget(t *testing.T) {
	calls := 0
	provider := registrationProvider{complete: func(context.Context, *ProviderRequest) (*ProviderResponse, error) {
		calls++
		return nil, NewHTTPProviderFailure("test", 429, []byte(`{"error":{"message":"slow down"}}`), http.Header{"Retry-After": []string{"120"}})
	}}
	cfg := Config{ModelConfig: ModelConfig{Provider: provider}}
	cfg.RetryConfig = &RetryConfig{MaxRetries: 3, MaxWaitMs: 60000}
	agent := New(cfg)
	_, err := agent.Run(context.Background(), "test")
	var failure *ProviderFailure
	if calls != 1 || !errors.As(err, &failure) || failure.reason != "retry_budget_exhausted" || IsRetryableError(err) ||
		!strings.Contains(err.Error(), "budget exhausted") {
		t.Fatalf("over-budget wait was ignored or clamped into an early retry: calls=%d error=%v", calls, err)
	}
}

func TestProviderFailureRetryBudgetSpansFailoverTargets(t *testing.T) {
	calls := 0
	failed := registrationProvider{complete: func(context.Context, *ProviderRequest) (*ProviderResponse, error) {
		calls++
		return nil, errors.New("HTTP 503 unavailable")
	}}
	cfg := Config{ModelConfig: ModelConfig{Provider: failed}}
	cfg.RetryConfig = &RetryConfig{MaxRetries: 3, BaseDelayMs: 1, MaxDelayMs: 1}
	cfg.Failover = &ModelFailoverConfig{Targets: []ModelTarget{{Name: "second", Provider: failed}, {Name: "third", Provider: failed}}}
	agent := New(cfg)
	if _, err := agent.Run(context.Background(), "test"); err == nil || calls != 4 {
		t.Fatalf("target changes reset the logical request retry budget: calls=%d error=%v", calls, err)
	}
}

func TestNewHTTPProviderFailureIncludesCodeAndClassifies4xx(t *testing.T) {
	qwenErr := NewHTTPProviderFailure("", 400, []byte(`{"code":"InvalidParameter","message":"invalid model"}`), nil)
	if !strings.Contains(qwenErr.Error(), "InvalidParameter") {
		t.Fatalf("expected vendor code in error string, got %q", qwenErr.Error())
	}

	anthropicBilling := NewHTTPProviderFailure("anthropic", 400, []byte(`{"error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`), nil)
	var failure *ProviderFailure
	if !errors.As(anthropicBilling, &failure) || failure.reason != "billing" || failure.retryable {
		t.Fatalf("expected billing non-retryable, got %+v", failure)
	}

	badReq := NewHTTPProviderFailure("", 400, []byte(`{"error":{"message":"invalid connection parameter"}}`), nil)
	if IsRetryableError(badReq) {
		t.Fatalf("expected HTTP 400 not to match retryablePatterns: %v", badReq)
	}

	unprocessable := NewHTTPProviderFailure("", 422, []byte(`{"error":"timeout field must be positive"}`), nil)
	if IsRetryableError(unprocessable) {
		t.Fatalf("expected HTTP 422 not to match retryablePatterns: %v", unprocessable)
	}
	var pf *ProviderFailure
	if !errors.As(unprocessable, &pf) || pf.message != "timeout field must be positive" {
		t.Fatalf("expected string error body parsed, got %+v", pf)
	}
}
