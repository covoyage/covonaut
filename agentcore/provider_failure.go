package agentcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type ProviderFailure struct {
	cause      error
	reason     string
	status     int
	retryable  bool
	retryAfter time.Duration
	code       string
	kind       string
	message    string
}

func (failure *ProviderFailure) Error() string                     { return failure.cause.Error() }
func (failure *ProviderFailure) Unwrap() error                     { return failure.cause }
func (failure *ProviderFailure) ProviderFailureReason() string     { return failure.reason }
func (failure *ProviderFailure) ProviderStatusCode() int           { return failure.status }
func (failure *ProviderFailure) ProviderRetryable() bool           { return failure.retryable }
func (failure *ProviderFailure) ProviderRetryAfter() time.Duration { return failure.retryAfter }
func (failure *ProviderFailure) ProviderErrorCode() string         { return failure.code }
func (failure *ProviderFailure) ProviderErrorType() string         { return failure.kind }

func (*Agent) NormalizeProviderFailure(err error, status int) error {
	return NormalizeProviderFailure(err, status)
}

var providerStatusPattern = regexp.MustCompile(`(?i)\b(?:status|http)\s*[:=]?\s*(\d{3})\b`)
var providerBillingPattern = regexp.MustCompile(`(?i)insufficient[_ ](?:quota|credits|balance)|credits (?:have been )?exhausted|credit balance|billing hard limit|exceeded your current quota|payment required|balance_depleted|out of funds|run out of funds`)

func NewHTTPProviderFailure(label string, status int, body []byte, headers http.Header) error {
	code, kind, message := providerBodySignals(body)
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	prefix := ""
	if label != "" {
		prefix = label + " "
	}
	detail := message
	if code != "" {
		if detail != "" {
			detail = fmt.Sprintf("[%s] %s", code, detail)
		} else {
			detail = code
		}
	}
	failure := &ProviderFailure{cause: fmt.Errorf("%sapi error (status %d): %s", prefix, status, detail),
		status: status, code: code, kind: kind, message: message, retryAfter: providerRetryAfter(headers, time.Now())}
	classifyProviderFailure(failure)
	return failure
}

func NormalizeProviderFailure(err error, status int) error {
	if err == nil {
		return nil
	}
	var known *ProviderFailure
	if errors.As(err, &known) {
		return err
	}
	failure := &ProviderFailure{cause: err, status: status, message: err.Error()}
	if failure.status == 0 {
		if match := providerStatusPattern.FindStringSubmatch(err.Error()); len(match) == 2 {
			failure.status, _ = strconv.Atoi(match[1])
		}
	}
	if index := strings.IndexByte(err.Error(), '{'); index >= 0 {
		code, kind, message := providerBodySignals([]byte(err.Error()[index:]))
		if code != "" || kind != "" {
			failure.code, failure.kind = code, kind
			if message != "" {
				failure.message = message
			}
		} else if message != "" {
			failure.message = message
		}
	}
	classifyProviderFailure(failure)
	return failure
}

func providerBodySignals(body []byte) (string, string, string) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil {
		return "", "", ""
	}
	switch errField := value["error"].(type) {
	case map[string]any:
		value = errField
	case string:
		return "", "", errField
	}
	text := func(key string) string {
		switch item := value[key].(type) {
		case string:
			return item
		case json.Number:
			return item.String()
		default:
			return ""
		}
	}
	kind := text("type")
	if kind == "" {
		kind = text("status")
	}
	return text("code"), kind, text("message")
}

func classifyProviderFailure(failure *ProviderFailure) {
	failure.reason, failure.retryable = "unknown", false
	code, kind := strings.ToLower(failure.code), strings.ToLower(failure.kind)
	message := strings.ToLower(strings.TrimSpace(failure.message))
	if errors.Is(failure.cause, context.Canceled) ||
		IsInterrupt(failure.cause) || IsRepetitionLoopError(failure.cause) {
		return
	}
	if errors.Is(failure.cause, context.DeadlineExceeded) {
		failure.reason, failure.retryable = "timeout", true
		return
	}
	quota := failure.status == 429 && code == "429" && kind == "limitation" && message == "quota exhausted"
	billingCode := code == "insufficient_quota" || code == "billing_hard_limit_reached" || code == "quota_exhausted" ||
		code == "balance_depleted" || code == "freeusagelimiterror" || code == "subscriptionusagelimiterror"
	// Structured subtype wins over the generic HTTP status. Ambiguous
	// "resource_exhausted" remains transient, not a billing conclusion.
	// providerBillingPattern intentionally matches Anthropic's HTTP 400
	// "credit balance is too low" even when type is "invalid_request_error".
	if quota || billingCode || failure.status == 402 || providerBillingPattern.MatchString(message) {
		failure.reason = "billing"
		return
	}
	if failure.status == 401 || failure.status == 403 {
		failure.reason = "auth"
		return
	}
	for _, pattern := range contextOverflowPatterns {
		if pattern.MatchString(message) || pattern.MatchString(code) {
			failure.reason = "context_overflow"
			return
		}
	}
	if failure.status == 429 || strings.Contains(code, "rate_limit") || strings.Contains(kind, "rate_limit") ||
		kind == "resource_exhausted" || strings.Contains(message, "rate limit") || strings.Contains(message, "too many requests") {
		failure.reason, failure.retryable = "rate_limit", true
		return
	}
	if failure.status == 501 || failure.status == 505 {
		return
	}
	if failure.status >= 500 && failure.status < 600 {
		failure.reason, failure.retryable = "server_error", true
		return
	}
	if failure.status != 0 && failure.status != 408 && failure.status != 409 && failure.status != 425 && failure.status != 429 && failure.status < 500 {
		return
	}
	for _, pattern := range retryablePatterns {
		if pattern.MatchString(failure.cause.Error()) {
			failure.reason, failure.retryable = "transient", true
			return
		}
	}
}

func providerRetryAfter(headers http.Header, now time.Time) time.Duration {
	for _, item := range []struct {
		key   string
		scale time.Duration
	}{
		{"Retry-After-Ms", time.Millisecond}, {"Retry-After", time.Second},
	} {
		value := strings.TrimSpace(headers.Get(item.key))
		if value == "" {
			continue
		}
		if number, err := strconv.ParseFloat(value, 64); err == nil && number >= 0 {
			seconds := number * item.scale.Seconds()
			if seconds >= float64(time.Duration(1<<63-1).Seconds()) {
				return time.Duration(1<<63 - 1)
			}
			return time.Duration(seconds * float64(time.Second))
		}
		if item.key == "Retry-After" {
			if deadline, err := http.ParseTime(value); err == nil && deadline.After(now) {
				return deadline.Sub(now)
			}
		}
	}
	return 0
}
