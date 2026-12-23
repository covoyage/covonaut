// Package copilot implements an OAuth-authenticated chat API provider.
//
// It uses a compatible chat completions endpoint, resolves a GitHub token, and
// exchanges GitHub OAuth tokens for short-lived Copilot session tokens.
package copilot

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/covoyage/covonaut/pkg/util"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/covoyage/covonaut/agentcore"
	"github.com/covoyage/covonaut/provider/chatcompat"
)

const (
	defaultBaseURL     = "https://api.githubcopilot.com"
	defaultTokenURL    = "https://api.github.com/copilot_internal/v2/token"
	defaultTokenTTL    = 25 * time.Minute
	tokenRefreshSkew   = 60 * time.Second
	ghCommandTimeout   = 15 * time.Second
	defaultIntegration = "vscode-chat"
	defaultEditorVer   = "vscode/1.95.0"
)

// Config holds provider configuration.
type Config struct {
	Token        string            // GitHub OAuth token or Copilot session token; auto-detected if empty
	BaseURL      string            // optional API base URL override
	TokenURL     string            // optional token exchange URL override
	Client       *http.Client      // optional HTTP client
	ExtraHeaders map[string]string // optional extra HTTP headers
}

// resolveToken attempts to get a token from config, environment, or the gh CLI.
func resolveToken(cfg Config) (string, error) {
	if t := strings.TrimSpace(cfg.Token); t != "" {
		return t, nil
	}
	if t := strings.TrimSpace(os.Getenv("COPILOT_GITHUB_TOKEN")); t != "" {
		return t, nil
	}
	if t := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); t != "" {
		return t, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), ghCommandTimeout)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "gh", "auth", "token").Output(); err == nil {
		if t := strings.TrimSpace(string(out)); t != "" {
			return t, nil
		}
		return "", fmt.Errorf("copilot: 'gh auth token' returned an empty token")
	}
	return "", fmt.Errorf("copilot: no GitHub token; set COPILOT_GITHUB_TOKEN, GITHUB_TOKEN, or run 'gh auth login'")
}

func isGitHubOAuthToken(tok string) bool {
	return strings.HasPrefix(tok, "ghu_") ||
		strings.HasPrefix(tok, "gho_") ||
		strings.HasPrefix(tok, "ghp_") ||
		strings.HasPrefix(tok, "github_pat_")
}

type copilotTokenSource struct {
	githubToken string
	tokenURL    string
	client      *http.Client
	now         func() time.Time

	mu          sync.Mutex
	cachedToken string
	expiresAt   time.Time
}

func (s *copilotTokenSource) token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachedToken != "" && s.now().Before(s.expiresAt.Add(-tokenRefreshSkew)) {
		return s.cachedToken, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.tokenURL, nil)
	if err != nil {
		return "", fmt.Errorf("copilot token exchange request: %w", err)
	}
	req.Header.Set("Authorization", "token "+s.githubToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Copilot-Integration-Id", defaultIntegration)
	req.Header.Set("Editor-Version", defaultEditorVer)

	resp, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("copilot token exchange: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", agentcore.NewHTTPProviderFailure("copilot token", resp.StatusCode, body, resp.Header)
	}
	var payload struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode copilot token response: %w", err)
	}
	tok := strings.TrimSpace(payload.Token)
	if tok == "" {
		return "", fmt.Errorf("copilot token exchange returned empty token")
	}
	exp := s.now().Add(defaultTokenTTL)
	if payload.ExpiresAt > 0 {
		exp = time.Unix(payload.ExpiresAt, 0)
	}
	s.cachedToken = tok
	s.expiresAt = exp
	return tok, nil
}

func (s *copilotTokenSource) invalidate(failed string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachedToken == failed {
		s.cachedToken = ""
		s.expiresAt = time.Time{}
	}
}

type copilotAuthTransport struct {
	base http.RoundTripper
	ts   *copilotTokenSource
}

func (t *copilotAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := t.ts.token(req.Context())
	if err != nil {
		return nil, err
	}
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+tok)
	resp, err := t.base.RoundTrip(clone)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || req.GetBody == nil {
		return resp, err
	}
	t.ts.invalidate(tok)
	newTok, terr := t.ts.token(req.Context())
	if terr != nil || newTok == tok {
		return resp, nil
	}
	_ = resp.Body.Close()
	body, berr := req.GetBody()
	if berr != nil {
		return nil, berr
	}
	retry := req.Clone(req.Context())
	retry.Body = body
	retry.Header.Set("Authorization", "Bearer "+newTok)
	return t.base.RoundTrip(retry)
}

// New creates an authenticated provider.
func New(cfg Config) (agentcore.Provider, error) {
	token, err := resolveToken(cfg)
	if err != nil {
		return nil, err
	}
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	tokenURL := cfg.TokenURL
	if tokenURL == "" {
		tokenURL = defaultTokenURL
	}
	client := cfg.Client
	if client == nil {
		client = util.NewStreamHTTPClient(60 * time.Second)
	}
	if isGitHubOAuthToken(token) || cfg.TokenURL != "" {
		base := client.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		exchangeClient := &http.Client{
			Transport:     base,
			Timeout:       30 * time.Second,
			CheckRedirect: util.StripAuthOnCrossHostRedirect,
		}
		ts := &copilotTokenSource{
			githubToken: token,
			tokenURL:    tokenURL,
			client:      exchangeClient,
			now:         time.Now,
		}
		cp := *client
		cp.Transport = &copilotAuthTransport{base: base, ts: ts}
		client = &cp
	}

	headers := map[string]string{
		"Copilot-Integration-Id": defaultIntegration,
		"Editor-Version":         defaultEditorVer,
	}
	for k, v := range cfg.ExtraHeaders {
		headers[k] = v
	}

	return chatcompat.New(chatcompat.Config{
		APIKey:       token,
		BaseURL:      baseURL,
		Client:       client,
		ExtraHeaders: headers,
	}), nil
}
