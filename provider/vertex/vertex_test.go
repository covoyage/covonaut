package vertex

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

func TestNewGemini_Validation(t *testing.T) {
	_, err := NewGemini(Config{})
	if err == nil {
		t.Fatal("expected error without project")
	}
	_, err = NewGemini(Config{Project: "my-project"})
	if err == nil {
		t.Fatal("expected error without region")
	}
}

func TestNewAnthropic_Validation(t *testing.T) {
	_, err := NewAnthropic(Config{})
	if err == nil {
		t.Fatal("expected error without project")
	}
	_, err = NewAnthropic(Config{Project: "my-project"})
	if err == nil {
		t.Fatal("expected error without region")
	}
}

func TestNewAnthropic_WithAccessToken(t *testing.T) {
	provider, err := NewAnthropic(Config{
		Project:     "my-project",
		Region:      "us-central1",
		AccessToken: "test-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	if provider == nil {
		t.Fatal("expected non-nil provider")
	}
}

func TestNewGemini_WithAccessToken(t *testing.T) {
	provider, err := NewGemini(Config{
		Project:     "my-project",
		Region:      "us-central1",
		AccessToken: "test-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	if provider == nil {
		t.Fatal("expected non-nil provider")
	}
}

func TestEndpoint(t *testing.T) {
	p := &anthropicVertex{
		project: "my-project",
		region:  "us-central1",
	}
	ep := p.endpoint("claude-3-sonnet")
	expected := "https://us-central1-aiplatform.googleapis.com/v1/projects/my-project/locations/us-central1/publishers/anthropic/models/claude-3-sonnet:streamRawPredict"
	if ep != expected {
		t.Fatalf("endpoint = %q, want %q", ep, expected)
	}
	raw := p.endpointFor("claude-3-sonnet@20240229", false)
	wantRaw := "https://us-central1-aiplatform.googleapis.com/v1/projects/my-project/locations/us-central1/publishers/anthropic/models/claude-3-sonnet@20240229:rawPredict"
	if raw != wantRaw {
		t.Fatalf("endpointFor(rawPredict) = %q, want %q", raw, wantRaw)
	}
	escaped := p.endpointFor("claude-3-sonnet/bad model", false)
	wantEscaped := "https://us-central1-aiplatform.googleapis.com/v1/projects/my-project/locations/us-central1/publishers/anthropic/models/claude-3-sonnet%2Fbad%20model:rawPredict"
	if escaped != wantEscaped {
		t.Fatalf("endpointFor(escaped) = %q, want %q", escaped, wantEscaped)
	}
}

func TestBuildRequest(t *testing.T) {
	p := &anthropicVertex{}
	body, err := p.buildRequest(&agentcore.ProviderRequest{
		Model: "claude-3-sonnet",
		Messages: []agentcore.Message{
			{Role: agentcore.RoleSystem, Content: "be helpful"},
			{Role: agentcore.RoleSystem, Content: "be concise"},
			{Role: agentcore.RoleUser, Content: "hello"},
			{Role: agentcore.RoleAssistant, Content: "hi", ToolCalls: []agentcore.ToolCall{{ID: "tu_1", Name: "lookup", Arguments: `{"q":"a"}`}}},
			{Role: agentcore.RoleTool, ToolCallID: "tu_1", Content: "ok"},
		},
		Tools: []agentcore.ToolDefinition{
			{Name: "lookup", Description: "Look up info", Parameters: map[string]any{"type": "object"}},
		},
		MaxTokens:   2000,
		Temperature: 0.5,
		Thinking: &agentcore.ThinkingConfig{
			Effort: "medium",
		},
	}, false)
	if err != nil {
		t.Fatal(err)
	}

	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	if _, hasModel := raw["model"]; hasModel {
		t.Fatalf("Vertex Anthropic request must omit model field, got %#v", raw["model"])
	}
	if raw["anthropic_version"] != "vertex-2023-10-16" {
		t.Fatalf("anthropic_version = %#v", raw["anthropic_version"])
	}
	if _, hasTemp := raw["temperature"]; hasTemp {
		t.Fatalf("non-1.0 temperature must be omitted when thinking is enabled, got %#v", raw["temperature"])
	}

	var parsed vertexAnthropicRequest
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.MaxTokens != 2000 {
		t.Fatalf("max_tokens = %d", parsed.MaxTokens)
	}
	if parsed.System != "be helpful\n\nbe concise" {
		t.Fatalf("system = %#v", parsed.System)
	}
	if len(parsed.Tools) == 0 {
		t.Fatal("expected tools in request body")
	}
	var msgs []map[string]any
	if err := json.Unmarshal(parsed.Messages, &msgs); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("messages count = %d, got %#v", len(msgs), msgs)
	}
	if msgs[0]["role"] != "user" || msgs[1]["role"] != "assistant" || msgs[2]["role"] != "user" {
		t.Fatalf("roles = %+v", msgs)
	}
	if parsed.Stream != false {
		t.Fatalf("stream should be false")
	}
	if parsed.Thinking == nil || parsed.Thinking.Type != "enabled" || parsed.Thinking.BudgetTokens < 1024 || parsed.Thinking.BudgetTokens >= parsed.MaxTokens {
		t.Fatalf("thinking = %+v (max_tokens=%d)", parsed.Thinking, parsed.MaxTokens)
	}
}

func TestBuildRequest_Stream(t *testing.T) {
	p := &anthropicVertex{}
	body, err := p.buildRequest(&agentcore.ProviderRequest{
		Model: "claude-3-haiku",
		Messages: []agentcore.Message{
			{Role: agentcore.RoleUser, Content: "hi"},
		},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	var parsed vertexAnthropicRequest
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Stream != true {
		t.Fatalf("stream should be true")
	}
}

func TestInterface(t *testing.T) {
	var _ agentcore.Provider = (*anthropicVertex)(nil)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAnthropicVertex_CompleteUsesRawPredictAndParsesBlocks(t *testing.T) {
	var gotPath string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		return &http.Response{
			StatusCode: 200,
			Header:     make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{
				"id":"msg_1",
				"content":[
					{"type":"thinking","thinking":"plan","signature":"sig1"},
					{"type":"text","text":"{\"ok\":true}"},
					{"type":"tool_use","id":"tu_1","name":"lookup","input":{"q":"x"}}
				],
				"stop_reason":"tool_use",
				"usage":{"input_tokens":4,"output_tokens":6,"cache_read_input_tokens":2}
			}`)),
		}, nil
	})}
	p, err := NewAnthropic(Config{Project: "proj", Region: "us-central1", AccessToken: "tok", Client: client})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:          "claude-3-5-sonnet",
		Messages:       []agentcore.Message{{Role: agentcore.RoleUser, Content: "go"}},
		ResponseFormat: agentcore.NewJSONObjectResponseFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(gotPath, ":rawPredict") {
		t.Fatalf("expected :rawPredict, got %s", gotPath)
	}
	if resp.FinishReason != "tool_calls" {
		t.Fatalf("FinishReason = %q", resp.FinishReason)
	}
	if string(resp.Structured) != `{"ok":true}` {
		t.Fatalf("Structured = %s", resp.Structured)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "tu_1" || resp.ToolCalls[0].Arguments != `{"q":"x"}` {
		t.Fatalf("ToolCalls = %+v", resp.ToolCalls)
	}
	if len(resp.Blocks) != 3 || resp.Blocks[0].Kind != agentcore.BlockKindThinking || resp.Blocks[0].Signature != "sig1" {
		t.Fatalf("Blocks = %+v", resp.Blocks)
	}
}

func TestAnthropicVertex_StreamToolIDsErrorAndFinishReason(t *testing.T) {
	sseBody := strings.Join([]string{
		`event: message_start`,
		`data: {"message":{"usage":{"input_tokens":10}}}`,
		``,
		`event: content_block_start`,
		`data: {"index":0,"content_block":{"type":"tool_use","id":"tu_1","name":"search"}}`,
		``,
		`event: content_block_delta`,
		`data: {"index":0,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"hi\"}"}}`,
		``,
		`event: message_delta`,
		`data: {"delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":0}}`,
		``,
		`event: message_stop`,
		`data: {}`,
		``,
	}, "\n")
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sseBody)),
		}, nil
	})}
	p, err := NewAnthropic(Config{Project: "proj", Region: "us-central1", AccessToken: "tok", Client: client})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := p.Stream(context.Background(), &agentcore.ProviderRequest{Model: "claude-3-5-sonnet"})
	if err != nil {
		t.Fatal(err)
	}
	var blocks []agentcore.ContentBlock
	var finishReason string
	var usageCount int
	for sd := range ch {
		if sd.Err != nil {
			t.Fatal(sd.Err)
		}
		blocks = agentcore.MergeContentBlocks(blocks, sd.Blocks...)
		if sd.FinishReason != "" {
			finishReason = sd.FinishReason
		}
		if sd.Usage != nil {
			usageCount++
		}
	}
	if len(blocks) != 1 || blocks[0].ToolCallID != "tu_1" || blocks[0].Name != "search" || blocks[0].Arguments != `{"q":"hi"}` {
		t.Fatalf("blocks = %+v", blocks)
	}
	if finishReason != "length" {
		t.Fatalf("finishReason = %q, want length", finishReason)
	}
	if usageCount != 2 {
		t.Fatalf("expected usage update even when output_tokens == 0, got %d updates", usageCount)
	}

	// Mid-stream event: error
	errClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("event: error\ndata: {\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n")),
		}, nil
	})}
	pErr, _ := NewAnthropic(Config{Project: "proj", Region: "us-central1", AccessToken: "tok", Client: errClient})
	chErr, err := pErr.Stream(context.Background(), &agentcore.ProviderRequest{Model: "claude-3-5-sonnet"})
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	for sd := range chErr {
		if sd.Err != nil {
			gotErr = sd.Err
		}
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "busy") {
		t.Fatalf("gotErr = %v", gotErr)
	}
}

func TestTokenSource_CacheRefreshAndEmptyRejection(t *testing.T) {
	t.Setenv("VERTEX_ACCESS_TOKEN", "")
	var calls int32
	now := time.Now()
	ts := &tokenSource{
		dynamic: true,
		now:     func() time.Time { return now },
		execGcloud: func(ctx context.Context) (string, error) {
			n := atomic.AddInt32(&calls, 1)
			if n == 1 {
				return "tok1\n", nil
			}
			return "tok2\n", nil
		},
	}
	tok, err := ts.token(context.Background())
	if err != nil || tok != "tok1" {
		t.Fatalf("tok=%q err=%v", tok, err)
	}
	tok, err = ts.token(context.Background())
	if err != nil || tok != "tok1" || atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("expected cached token, tok=%q calls=%d err=%v", tok, calls, err)
	}
	now = now.Add(gcloudTokenTTL + time.Minute)
	tok, err = ts.token(context.Background())
	if err != nil || tok != "tok2" || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("expected refreshed token, tok=%q calls=%d err=%v", tok, calls, err)
	}

	emptyTS := &tokenSource{
		dynamic:    true,
		now:        time.Now,
		execGcloud: func(ctx context.Context) (string, error) { return "   \n", nil },
	}
	if _, err := emptyTS.token(context.Background()); err == nil {
		t.Fatal("expected error for empty gcloud token")
	}

	// Retry once on 401 with dynamic token.
	var auths []string
	var reqCalls int32
	retryTS := &tokenSource{
		dynamic: true,
		now:     time.Now,
		execGcloud: func(ctx context.Context) (string, error) {
			if atomic.AddInt32(&reqCalls, 1) == 1 {
				return "expired", nil
			}
			return "fresh", nil
		},
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		auths = append(auths, r.Header.Get("Authorization"))
		if len(auths) == 1 {
			return &http.Response{StatusCode: 401, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("unauthorized"))}, nil
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader([]byte(`{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)))}, nil
	})}
	pv := &anthropicVertex{ts: retryTS, project: "p", region: "r", client: client}
	resp, err := pv.Complete(context.Background(), &agentcore.ProviderRequest{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "ok" || len(auths) != 2 || auths[0] != "Bearer expired" || auths[1] != "Bearer fresh" {
		t.Fatalf("auths=%v resp=%+v", auths, resp)
	}
}

func TestNewGemini_ForwardsClient(t *testing.T) {
	var called bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		return &http.Response{
			StatusCode: 200,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}]}`)),
		}, nil
	})}
	p, err := NewGemini(Config{Project: "p", Region: "us-central1", AccessToken: "tok", Client: client})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Complete(context.Background(), &agentcore.ProviderRequest{Model: "gemini-2.5-flash"})
	if err != nil {
		t.Fatal(err)
	}
	if !called || resp.Content != "hi" {
		t.Fatalf("called=%v resp=%+v", called, resp)
	}
}
