package copilot

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

func TestResolveToken_FromConfig(t *testing.T) {
	token, err := resolveToken(Config{Token: "gh_token_123"})
	if err != nil {
		t.Fatal(err)
	}
	if token != "gh_token_123" {
		t.Fatalf("token = %q", token)
	}
}

func TestResolveToken_FromEnv(t *testing.T) {
	os.Setenv("GITHUB_TOKEN", "env_token")
	defer os.Unsetenv("GITHUB_TOKEN")

	token, err := resolveToken(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if token != "env_token" {
		t.Fatalf("token = %q", token)
	}
}

func TestResolveToken_FromCopilotEnv(t *testing.T) {
	os.Setenv("COPILOT_GITHUB_TOKEN", "copilot_token")
	defer os.Unsetenv("COPILOT_GITHUB_TOKEN")

	token, err := resolveToken(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if token != "copilot_token" {
		t.Fatalf("token = %q", token)
	}
}

func TestNew_NoToken(t *testing.T) {
	os.Unsetenv("GITHUB_TOKEN")
	os.Unsetenv("COPILOT_GITHUB_TOKEN")

	_, err := New(Config{})
	if err == nil {
		t.Fatal("expected error without token")
	}
}

func TestNew_WithToken(t *testing.T) {
	provider, err := New(Config{Token: "test_token"})
	if err != nil {
		t.Fatal(err)
	}
	if provider == nil {
		t.Fatal("expected non-nil provider")
	}
}

func TestDefaultBaseURL(t *testing.T) {
	if defaultBaseURL != "https://api.githubcopilot.com" {
		t.Fatalf("unexpected default URL: %s", defaultBaseURL)
	}
}

func TestResolveToken_PrefersCopilotEnvOverGitHubEnv(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "github_tok")
	t.Setenv("COPILOT_GITHUB_TOKEN", "copilot_tok")
	tok, err := resolveToken(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if tok != "copilot_tok" {
		t.Fatalf("got %q, want copilot_tok", tok)
	}
}

func TestCopilot_TokenExchangeCacheRefreshAndExtraHeaders(t *testing.T) {
	var exchanges int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token gho_oauth123" {
			t.Errorf("unexpected token exchange auth: %q", r.Header.Get("Authorization"))
		}
		n := atomic.AddInt32(&exchanges, 1)
		w.Header().Set("Content-Type", "application/json")
		exp := time.Now().Add(10 * time.Minute).Unix()
		fmt.Fprintf(w, `{"token":"session_tok_%d","expires_at":%d}`, n, exp)
	}))
	defer tokenSrv.Close()

	var auths []string
	var gotCustom string
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		gotCustom = r.Header.Get("X-Custom")
		if len(auths) == 2 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"expired"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer apiSrv.Close()

	p, err := New(Config{
		Token:        "gho_oauth123",
		BaseURL:      apiSrv.URL,
		TokenURL:     tokenSrv.URL,
		Client:       apiSrv.Client(),
		ExtraHeaders: map[string]string{"X-Custom": "yes"},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := &agentcore.ProviderRequest{Model: "gpt-4o", Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}}}
	resp, err := p.Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "ok" || gotCustom != "yes" {
		t.Fatalf("resp=%+v gotCustom=%q", resp, gotCustom)
	}
	// Second call gets 401 on cached token -> refreshes and succeeds on retry.
	resp, err = p.Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "ok" {
		t.Fatalf("resp=%+v", resp)
	}
	if got := atomic.LoadInt32(&exchanges); got != 2 {
		t.Fatalf("exchanges = %d, want 2", got)
	}
	if len(auths) != 3 || auths[0] != "Bearer session_tok_1" || auths[1] != "Bearer session_tok_1" || auths[2] != "Bearer session_tok_2" {
		t.Fatalf("auths = %v", auths)
	}
}
