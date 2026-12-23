// Package mistral implements the Mistral Conversations API provider adapter.
//
// Mistral's Conversations API is wire-compatible with the Chat Completions
// protocol (same request/response schema, SSE streaming format,
// and /v1/models endpoint). This adapter delegates to the chatcompat
// provider with Mistral-specific defaults.
package mistral

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/covoyage/covonaut/agentcore"
	"github.com/covoyage/covonaut/provider/chatcompat"
)

const defaultBaseURL = "https://api.mistral.ai/v1"

// Config holds Mistral-specific provider configuration.
type Config struct {
	APIKey       string            // required
	BaseURL      string            // optional; defaults to api.mistral.ai
	Client       *http.Client      // optional HTTP client
	ExtraHeaders map[string]string // optional extra HTTP headers
}

type errorProvider struct {
	err error
}

func (p errorProvider) Complete(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return nil, p.err
}

func (p errorProvider) Stream(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	return nil, p.err
}

// New creates a Mistral Conversations API provider.
func New(cfg Config) agentcore.Provider {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return errorProvider{err: fmt.Errorf("mistral: API key is required")}
	}
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return chatcompat.New(chatcompat.Config{
		APIKey:       cfg.APIKey,
		BaseURL:      baseURL,
		Client:       cfg.Client,
		ExtraHeaders: cfg.ExtraHeaders,
	})
}
