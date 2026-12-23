// Package vertex implements GCP Vertex AI providers for Gemini and Anthropic models.
//
// Gemini on Vertex uses the standard Gemini REST API endpoint.
// Anthropic on Vertex uses Vertex's rawPredict / streamRawPredict endpoints
// with the Anthropic Messages API schema (anthropic_version required, model omitted).
package vertex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/covoyage/covonaut/pkg/util"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/covoyage/covonaut/agentcore"
	"github.com/covoyage/covonaut/provider/anthropic"
	"github.com/covoyage/covonaut/provider/gemini"
)

const (
	vertexAnthropicVersion = "vertex-2023-10-16"
	gcloudTokenTTL         = 50 * time.Minute
	gcloudCommandTimeout   = 15 * time.Second
	minThinkingBudget      = 1024
)

// ---- Config ----

type Config struct {
	Project     string // GCP project ID
	Region      string // e.g. "us-central1"
	AccessToken string // GCP access token; auto-detected if empty
	Client      *http.Client
}

// ---- Token resolution ----

type tokenSource struct {
	staticToken string
	dynamic     bool
	mu          sync.Mutex
	cachedToken string
	expiresAt   time.Time
	now         func() time.Time
	execGcloud  func(ctx context.Context) (string, error)
}

func newTokenSource(cfg Config) *tokenSource {
	return &tokenSource{
		staticToken: cfg.AccessToken,
		dynamic:     cfg.AccessToken == "",
		now:         time.Now,
		execGcloud:  runGcloudPrintAccessToken,
	}
}

func runGcloudPrintAccessToken(ctx context.Context) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, gcloudCommandTimeout)
	defer cancel()
	out, err := exec.CommandContext(cctx, "gcloud", "auth", "print-access-token").Output()
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(out))
	if token == "" {
		return "", fmt.Errorf("gcloud returned empty access token")
	}
	return token, nil
}

func (ts *tokenSource) token(ctx context.Context) (string, error) {
	if ts == nil {
		return "", fmt.Errorf("vertex: token source is nil")
	}
	if !ts.dynamic {
		return ts.staticToken, nil
	}
	if t := strings.TrimSpace(os.Getenv("VERTEX_ACCESS_TOKEN")); t != "" {
		return t, nil
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.cachedToken != "" && ts.now().Before(ts.expiresAt) {
		return ts.cachedToken, nil
	}
	tok, err := ts.execGcloud(ctx)
	if err != nil {
		if os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") != "" {
			return "", fmt.Errorf("vertex: no access token (GOOGLE_APPLICATION_CREDENTIALS service-account JSON exchange is not supported without an external token); set VERTEX_ACCESS_TOKEN or run 'gcloud auth login': %w", err)
		}
		return "", fmt.Errorf("vertex: no access token; set VERTEX_ACCESS_TOKEN or run 'gcloud auth login': %w", err)
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", fmt.Errorf("vertex: gcloud returned empty access token")
	}
	ts.cachedToken = tok
	ts.expiresAt = ts.now().Add(gcloudTokenTTL)
	return tok, nil
}

func (ts *tokenSource) invalidate(failed string) {
	if ts == nil || !ts.dynamic {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.cachedToken == failed {
		ts.cachedToken = ""
		ts.expiresAt = time.Time{}
	}
}

func resolveToken(cfg Config) (string, error) {
	return newTokenSource(cfg).token(context.Background())
}

type dynamicAuthTransport struct {
	base http.RoundTripper
	ts   *tokenSource
}

func (t *dynamicAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := t.ts.token(req.Context())
	if err != nil {
		return nil, err
	}
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+tok)
	resp, err := t.base.RoundTrip(clone)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || !t.ts.dynamic || req.GetBody == nil {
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

// ---- Gemini on Vertex ----

func NewGemini(cfg Config) (agentcore.Provider, error) {
	ts := newTokenSource(cfg)
	token, err := ts.token(context.Background())
	if err != nil {
		return nil, err
	}
	if cfg.Project == "" || cfg.Region == "" {
		return nil, fmt.Errorf("vertex: project and region are required")
	}
	baseURL := fmt.Sprintf("https://%s-aiplatform.googleapis.com/v1/projects/%s/locations/%s/publishers/google",
		url.PathEscape(cfg.Region), url.PathEscape(cfg.Project), url.PathEscape(cfg.Region))
	client := cfg.Client
	if client == nil {
		client = util.NewStreamHTTPClient(60 * time.Second)
	}
	if ts.dynamic {
		cp := *client
		base := cp.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		cp.Transport = &dynamicAuthTransport{base: base, ts: ts}
		client = &cp
	}
	return gemini.New(gemini.Config{
		APIKey:        token,
		BaseURL:       baseURL,
		UseBearerAuth: true,
		Client:        client,
	}), nil
}

// ---- Anthropic on Vertex ----

func NewAnthropic(cfg Config) (agentcore.Provider, error) {
	ts := newTokenSource(cfg)
	token, err := ts.token(context.Background())
	if err != nil {
		return nil, err
	}
	if cfg.Project == "" || cfg.Region == "" {
		return nil, fmt.Errorf("vertex: project and region are required")
	}
	client := cfg.Client
	if client == nil {
		client = util.NewStreamHTTPClient(60 * time.Second)
	}
	return &anthropicVertex{
		token:   token,
		ts:      ts,
		project: cfg.Project,
		region:  cfg.Region,
		client:  client,
	}, nil
}

type anthropicVertex struct {
	token   string
	ts      *tokenSource
	project string
	region  string
	client  *http.Client
}

func (p *anthropicVertex) currentToken(ctx context.Context) (string, error) {
	if p.ts != nil {
		return p.ts.token(ctx)
	}
	return p.token, nil
}

func (p *anthropicVertex) doAuthed(ctx context.Context, method, endpoint string, body []byte, accept string) (*http.Response, error) {
	tok, err := p.currentToken(ctx)
	if err != nil {
		return nil, err
	}
	makeReq := func(token string) (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("create http request: %w", err)
		}
		httpReq.Header.Set("Authorization", "Bearer "+token)
		httpReq.Header.Set("Content-Type", "application/json")
		if accept != "" {
			httpReq.Header.Set("Accept", accept)
		}
		return httpReq, nil
	}
	httpReq, err := makeReq(tok)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized && p.ts != nil && p.ts.dynamic {
		p.ts.invalidate(tok)
		if newTok, terr := p.ts.token(ctx); terr == nil && newTok != tok {
			_ = resp.Body.Close()
			retryReq, rerr := makeReq(newTok)
			if rerr != nil {
				return nil, rerr
			}
			return p.client.Do(retryReq)
		}
	}
	return resp, nil
}

func (p *anthropicVertex) Complete(ctx context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return p.call(ctx, req, false)
}

func (p *anthropicVertex) Stream(ctx context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	return p.callStream(ctx, req)
}

func (p *anthropicVertex) Close() error { return nil }

// ---- Anthropic Vertex HTTP ----

// vertexAnthropicRequest mirrors the Vertex AI Anthropic Messages API format.
// Vertex requires anthropic_version in the body and forbids the model field
// (the model ID is specified in the endpoint URL path).
type vertexAnthropicRequest struct {
	AnthropicVersion string          `json:"anthropic_version"`
	Messages         json.RawMessage `json:"messages"`
	System           any             `json:"system,omitempty"`
	Tools            json.RawMessage `json:"tools,omitempty"`
	MaxTokens        int64           `json:"max_tokens"`
	Temperature      *float64        `json:"temperature,omitempty"`
	Stream           bool            `json:"stream,omitempty"`
	Thinking         *vertexThinking `json:"thinking,omitempty"`
}

type vertexThinking struct {
	Type         string `json:"type"`
	BudgetTokens int64  `json:"budget_tokens,omitempty"`
}

type vertexAnthropicResponse struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Role    string `json:"role"`
	Content []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Thinking  string          `json:"thinking"`
		Signature string          `json:"signature"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
	} `json:"content"`
	StopReason string      `json:"stop_reason"`
	Usage      vertexUsage `json:"usage"`
}

func (p *anthropicVertex) call(ctx context.Context, req *agentcore.ProviderRequest, stream bool) (*agentcore.ProviderResponse, error) {
	body, err := p.buildRequest(req, stream)
	if err != nil {
		return nil, err
	}
	endpoint := p.endpointFor(req.Model, stream)
	resp, err := p.doAuthed(ctx, http.MethodPost, endpoint, body, "")
	if err != nil {
		return nil, fmt.Errorf("vertex: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, agentcore.NewHTTPProviderFailure("vertex", resp.StatusCode, b, resp.Header)
	}

	var vr vertexAnthropicResponse
	if err := json.NewDecoder(resp.Body).Decode(&vr); err != nil {
		return nil, fmt.Errorf("vertex decode: %w", err)
	}

	var textParts []string
	var blocks []agentcore.ContentBlock
	var toolCalls []agentcore.ToolCall
	for _, c := range vr.Content {
		switch c.Type {
		case "thinking":
			blocks = append(blocks, agentcore.ContentBlock{
				Kind:      agentcore.BlockKindThinking,
				Text:      c.Thinking,
				Signature: c.Signature,
			})
		case "text":
			if c.Text != "" {
				textParts = append(textParts, c.Text)
				blocks = append(blocks, agentcore.ContentBlock{
					Kind: agentcore.BlockKindText,
					Text: c.Text,
				})
			}
		case "tool_use":
			argsJSON := strings.TrimSpace(string(c.Input))
			if argsJSON == "" || argsJSON == "null" {
				argsJSON = "{}"
			}
			toolCalls = append(toolCalls, agentcore.ToolCall{
				ID:        c.ID,
				Name:      c.Name,
				Arguments: argsJSON,
			})
			blocks = append(blocks, agentcore.ContentBlock{
				Kind:       agentcore.BlockKindToolCall,
				ToolCallID: c.ID,
				Name:       c.Name,
				Arguments:  argsJSON,
			})
		}
	}

	content := strings.Join(textParts, "")
	return &agentcore.ProviderResponse{
		Content:      content,
		Blocks:       blocks,
		ToolCalls:    toolCalls,
		Structured:   agentcore.ExtractStructuredContent(content, req.ResponseFormat),
		Usage:        vr.Usage.tokenUsage(),
		FinishReason: anthropic.NormalizeStopReason(vr.StopReason),
	}, nil
}

func (p *anthropicVertex) endpoint(model string) string {
	return p.endpointFor(model, true)
}

func (p *anthropicVertex) endpointFor(model string, stream bool) string {
	action := "rawPredict"
	if stream {
		action = "streamRawPredict"
	}
	return fmt.Sprintf("https://%s-aiplatform.googleapis.com/v1/projects/%s/locations/%s/publishers/anthropic/models/%s:%s",
		url.PathEscape(p.region), url.PathEscape(p.project), url.PathEscape(p.region), url.PathEscape(model), action)
}

func (p *anthropicVertex) buildRequest(req *agentcore.ProviderRequest, stream bool) ([]byte, error) {
	extraSystem := ""
	if req.ResponseFormat != nil {
		extraSystem = req.ResponseFormat.PromptInstruction()
	}
	system, msgs := anthropic.ConvertMessagesWithSystem(req.Messages, extraSystem)
	msgsJSON, err := json.Marshal(msgs)
	if err != nil {
		return nil, fmt.Errorf("marshal vertex messages: %w", err)
	}

	vr := vertexAnthropicRequest{
		AnthropicVersion: vertexAnthropicVersion,
		Messages:         msgsJSON,
		System:           system,
		MaxTokens:        4096,
		Stream:           stream,
	}

	if tools := anthropic.ConvertTools(req.Tools); len(tools) > 0 {
		toolsJSON, err := json.Marshal(tools)
		if err != nil {
			return nil, fmt.Errorf("marshal vertex tools: %w", err)
		}
		vr.Tools = toolsJSON
	}

	if req.MaxTokens > 0 {
		vr.MaxTokens = req.MaxTokens
	}

	if req.Thinking != nil && (req.Thinking.Effort != "" || req.Thinking.Budget > 0) {
		budget := req.Thinking.Budget
		if budget > 0 {
			if budget < minThinkingBudget {
				budget = minThinkingBudget
			}
			if vr.MaxTokens <= budget {
				vr.MaxTokens = budget + minThinkingBudget
			}
		} else {
			switch req.Thinking.Effort {
			case agentcore.ThinkingEffortLow:
				budget = 1024
			case agentcore.ThinkingEffortMedium:
				budget = 2048
			case agentcore.ThinkingEffortHigh:
				budget = 4096
			case agentcore.ThinkingEffortMax:
				budget = 8192
			default:
				budget = minThinkingBudget
			}
			if vr.MaxTokens <= budget {
				if vr.MaxTokens > minThinkingBudget {
					budget = vr.MaxTokens - 1
				} else {
					vr.MaxTokens = budget + minThinkingBudget
				}
			}
		}
		vr.Thinking = &vertexThinking{
			Type:         "enabled",
			BudgetTokens: budget,
		}
	}

	if req.Temperature > 0 && (vr.Thinking == nil || req.Temperature == 1) {
		t := req.Temperature
		vr.Temperature = &t
	}

	return json.Marshal(vr)
}

// --- Anthropic Vertex SSE streaming types ---

type vertexAnthropicContentBlockStart struct {
	Type         string                      `json:"type"`
	Index        int64                       `json:"index"`
	ContentBlock vertexAnthropicContentBlock `json:"content_block"`
}

type vertexAnthropicContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

type vertexAnthropicContentBlockDelta struct {
	Type  string                    `json:"type"`
	Index int64                     `json:"index"`
	Delta vertexAnthropicBlockDelta `json:"delta"`
}

type vertexAnthropicBlockDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	PartialJSON string `json:"partial_json,omitempty"`
	Signature   string `json:"signature,omitempty"`
}

type vertexMessageDelta struct {
	Type  string           `json:"type"`
	Delta vertexDeltaField `json:"delta"`
	Usage vertexUsage      `json:"usage"`
}

type vertexDeltaField struct {
	StopReason   string `json:"stop_reason"`
	StopSequence string `json:"stop_sequence"`
}

type vertexUsage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_input_tokens"`
	CacheWriteTokens int64 `json:"cache_creation_input_tokens"`
}

func (u vertexUsage) tokenUsage() agentcore.TokenUsage {
	prompt := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
	return agentcore.TokenUsage{PromptTokens: prompt, CompletionTokens: u.OutputTokens, TotalTokens: prompt + u.OutputTokens, CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens}
}

func (p *anthropicVertex) callStream(ctx context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	body, err := p.buildRequest(req, true)
	if err != nil {
		return nil, err
	}
	endpoint := p.endpointFor(req.Model, true)
	resp, err := p.doAuthed(ctx, http.MethodPost, endpoint, body, "text/event-stream")
	if err != nil {
		return nil, fmt.Errorf("vertex stream: %w", err)
	}
	if resp.StatusCode != 200 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, agentcore.NewHTTPProviderFailure("vertex stream", resp.StatusCode, b, resp.Header)
	}

	ch := make(chan agentcore.StreamDelta, 64)

	go func() {
		defer resp.Body.Close()
		defer close(ch)

		send := func(sd agentcore.StreamDelta) bool {
			select {
			case ch <- sd:
				return true
			case <-ctx.Done():
				return false
			}
		}

		type blockInfo struct {
			id   string
			name string
		}
		blocks := map[int64]*blockInfo{}

		reader := util.NewReader(resp.Body, 0, 0)
		for {
			ev, err := reader.Next()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return
				}
				send(agentcore.StreamDelta{Err: fmt.Errorf("vertex stream: %w", err)})
				return
			}
			data := ev.Data
			eventType := ev.Event
			if eventType == "" {
				var peek struct {
					Type string `json:"type"`
				}
				if json.Unmarshal([]byte(data), &peek) == nil {
					eventType = peek.Type
				}
			}

			switch eventType {
			case "error":
				send(agentcore.StreamDelta{Err: agentcore.NewHTTPProviderFailure("vertex", 0, []byte(data), resp.Header)})
				return

			case "message_start":
				var msgEv struct {
					Message struct {
						Usage vertexUsage `json:"usage"`
					} `json:"message"`
				}
				if err := json.Unmarshal([]byte(data), &msgEv); err != nil {
					continue
				}
				usage := msgEv.Message.Usage.tokenUsage()
				if !send(agentcore.StreamDelta{Usage: &usage}) {
					return
				}

			case "content_block_start":
				var startEv vertexAnthropicContentBlockStart
				if err := json.Unmarshal([]byte(data), &startEv); err != nil {
					continue
				}
				blocks[startEv.Index] = &blockInfo{id: startEv.ContentBlock.ID, name: startEv.ContentBlock.Name}
				if startEv.ContentBlock.Type == "tool_use" {
					sd := agentcore.StreamDelta{
						ToolCalls: []agentcore.ToolCallDelta{{
							Index: startEv.Index,
							ID:    startEv.ContentBlock.ID,
							Name:  startEv.ContentBlock.Name,
						}},
						Blocks: []agentcore.ContentBlock{{
							Kind:       agentcore.BlockKindToolCall,
							ToolCallID: startEv.ContentBlock.ID,
							Name:       startEv.ContentBlock.Name,
						}},
					}
					if !send(sd) {
						return
					}
				}

			case "content_block_delta":
				var deltaEv vertexAnthropicContentBlockDelta
				if err := json.Unmarshal([]byte(data), &deltaEv); err != nil {
					continue
				}
				bi := blocks[deltaEv.Index]
				var sd agentcore.StreamDelta
				switch deltaEv.Delta.Type {
				case "text_delta":
					sd.Content = deltaEv.Delta.Text
					if deltaEv.Delta.Text != "" {
						sd.Blocks = []agentcore.ContentBlock{{
							Kind: agentcore.BlockKindText,
							Text: deltaEv.Delta.Text,
						}}
					}
				case "thinking_delta":
					if deltaEv.Delta.Thinking != "" {
						sd.Blocks = []agentcore.ContentBlock{{
							Kind: agentcore.BlockKindThinking,
							Text: deltaEv.Delta.Thinking,
						}}
					}
				case "input_json_delta":
					var id, name string
					if bi != nil {
						id, name = bi.id, bi.name
					}
					sd.ToolCalls = []agentcore.ToolCallDelta{{
						Index:     deltaEv.Index,
						ID:        id,
						Name:      name,
						Arguments: deltaEv.Delta.PartialJSON,
					}}
					sd.Blocks = []agentcore.ContentBlock{{
						Kind:       agentcore.BlockKindToolCall,
						ToolCallID: id,
						Name:       name,
						Arguments:  deltaEv.Delta.PartialJSON,
					}}
				case "signature_delta":
					if deltaEv.Delta.Signature != "" {
						sd.Blocks = []agentcore.ContentBlock{{
							Kind:      agentcore.BlockKindThinking,
							Signature: deltaEv.Delta.Signature,
						}}
					}
				default:
					continue
				}
				if !send(sd) {
					return
				}

			case "message_delta":
				var mdEv vertexMessageDelta
				if err := json.Unmarshal([]byte(data), &mdEv); err != nil {
					continue
				}
				usage := mdEv.Usage.tokenUsage()
				sd := agentcore.StreamDelta{
					Usage:        &usage,
					FinishReason: anthropic.NormalizeStopReason(mdEv.Delta.StopReason),
				}
				if !send(sd) {
					return
				}

			case "message_stop":
				send(agentcore.StreamDelta{Done: true})
				return
			}
		}
	}()

	return ch, nil
}

var _ agentcore.Provider = (*anthropicVertex)(nil)
