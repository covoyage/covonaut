package anthropic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/covoyage/covonaut/pkg/util"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

const (
	defaultBaseURL   = "https://api.anthropic.com"
	defaultVersion   = "2023-06-01"
	defaultMaxTokens = 4096
)

type Config struct {
	APIKey  string
	BaseURL string
	Version string       // API version header, defaults to "2023-06-01"
	Client  *http.Client // Optional: custom HTTP client, defaults to http.Client with 5m timeout

	// ExtraHeaders are additional HTTP headers merged into every request.
	// Keys override defaults when overlapping (except Content-Type).
	ExtraHeaders map[string]string
}

// Provider implements agentcore.Provider for the Anthropic Messages API.
type Provider struct {
	config Config
	client *http.Client
}

func New(cfg Config) *Provider {
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	if cfg.Version == "" {
		cfg.Version = defaultVersion
	}
	client := cfg.Client
	if client == nil {
		client = util.NewStreamHTTPClient(60 * time.Second)
	}
	return &Provider{config: cfg, client: client}
}

// --- Anthropic API wire types ---

type apiRequest struct {
	Model       string          `json:"model"`
	MaxTokens   int64           `json:"max_tokens"`
	System      any             `json:"system,omitempty"`
	Messages    []apiMessage    `json:"messages"`
	Tools       []apiTool       `json:"tools,omitempty"`
	Stream      bool            `json:"stream,omitempty"`
	Temperature *float64        `json:"temperature,omitempty"`
	Thinking    *thinkingConfig `json:"thinking,omitempty"`
}

// SystemBlock represents a structured system content block (used when prompt
// caching markers are attached to system messages).
type SystemBlock struct {
	Type         string                        `json:"type"`
	Text         string                        `json:"text"`
	CacheControl *agentcore.CacheControlMarker `json:"cache_control,omitempty"`
}

type thinkingConfig struct {
	Type    string `json:"type"`
	Display string `json:"display,omitempty"`
	Effort  string `json:"effort,omitempty"`
}

type apiMessage struct {
	Role    string         `json:"role"`
	Content []contentBlock `json:"content"`
}

type contentBlock struct {
	Type         string                        `json:"type"`
	Text         string                        `json:"text,omitempty"`        // text block
	Thinking     string                        `json:"thinking,omitempty"`    // thinking block
	Signature    string                        `json:"signature,omitempty"`   // thinking block integrity signature
	Source       *imageSource                  `json:"source,omitempty"`      // image block
	ID           string                        `json:"id,omitempty"`          // tool_use
	Name         string                        `json:"name,omitempty"`        // tool_use
	Input        json.RawMessage               `json:"input,omitempty"`       // tool_use
	ToolUseID    string                        `json:"tool_use_id,omitempty"` // tool_result
	Content      any                           `json:"content,omitempty"`     // tool_result body: string, or multipart parts when the result carries images
	CacheControl *agentcore.CacheControlMarker `json:"cache_control,omitempty"`
}

type imageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data"`
}

type apiTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

type apiResponse struct {
	ID         string         `json:"id"`
	Content    []contentBlock `json:"content"`
	StopReason string         `json:"stop_reason"`
	Usage      apiUsage       `json:"usage"`
}

type apiUsage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_input_tokens"`
	CacheWriteTokens int64 `json:"cache_creation_input_tokens"`
}

func (u apiUsage) tokenUsage() agentcore.TokenUsage {
	prompt := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
	return agentcore.TokenUsage{PromptTokens: prompt, CompletionTokens: u.OutputTokens, TotalTokens: prompt + u.OutputTokens, CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens}
}

// --- streaming wire types ---

type streamEventData struct {
	Type string `json:"type"`
}

type messageDeltaData struct {
	Type  string           `json:"type"`
	Delta messageDeltaBody `json:"delta"`
	Usage apiUsage         `json:"usage"`
}

type messageDeltaBody struct {
	StopReason   string `json:"stop_reason"`
	StopSequence string `json:"stop_sequence"`
}

type streamErrorData struct {
	Type  string `json:"type"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// NormalizeStopReason maps Anthropic stop_reason values to normalized
// FinishReason strings.
func NormalizeStopReason(raw string) string {
	switch raw {
	case "end_turn", "stop_sequence":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default:
		return raw
	}
}

type contentBlockStartData struct {
	Type         string       `json:"type"`
	Index        int64        `json:"index"`
	ContentBlock contentBlock `json:"content_block"`
}

type contentBlockDeltaData struct {
	Type  string     `json:"type"`
	Index int64      `json:"index"`
	Delta blockDelta `json:"delta"`
}

type blockDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	PartialJSON string `json:"partial_json,omitempty"`
	Signature   string `json:"signature,omitempty"`
}

// --- message conversion ---

const maxCacheBreakpoints = 4

// ConvertMessages converts agentcore messages into a joined system string and
// Anthropic wire messages. Use ConvertMessagesWithSystem for structured system
// prompt caching support.
func ConvertMessages(msgs []agentcore.Message) (string, []apiMessage) {
	system, out := ConvertMessagesWithSystem(msgs, "")
	switch s := system.(type) {
	case string:
		return s, out
	case []SystemBlock:
		var parts []string
		for _, sb := range s {
			if sb.Text != "" {
				parts = append(parts, sb.Text)
			}
		}
		return strings.Join(parts, "\n\n"), out
	default:
		return "", out
	}
}

// ConvertMessagesWithSystem converts agentcore messages into Anthropic wire
// format, joining multiple system messages with "\n\n" and preserving
// cache_control breakpoints (capped at 4 total across system and messages).
// extraSystem, if non-empty, is appended to the system prompt.
func ConvertMessagesWithSystem(msgs []agentcore.Message, extraSystem string) (any, []apiMessage) {
	var systemBlocks []SystemBlock
	hasSystemCache := false
	breakpoints := 0

	var out []apiMessage

	for _, m := range msgs {
		switch m.Role {
		case agentcore.RoleSystem:
			if m.Content == "" {
				continue
			}
			sb := SystemBlock{Type: "text", Text: m.Content}
			if m.CacheControl != nil && breakpoints < maxCacheBreakpoints {
				sb.CacheControl = m.CacheControl
				hasSystemCache = true
				breakpoints++
			}
			systemBlocks = append(systemBlocks, sb)

		case agentcore.RoleUser:
			blocks := BlocksFromUserMessage(m)
			blocks, breakpoints = applyCacheControl(blocks, m.CacheControl, breakpoints)
			out = append(out, apiMessage{
				Role:    "user",
				Content: blocks,
			})

		case agentcore.RoleAssistant:
			am := apiMessage{Role: "assistant"}
			if m.Content != "" {
				am.Content = append(am.Content, contentBlock{Type: "text", Text: m.Content})
			}
			for _, bl := range m.Blocks {
				switch bl.Kind {
				case agentcore.BlockKindText:
					if bl.Text != "" {
						am.Content = append(am.Content, contentBlock{Type: "text", Text: bl.Text})
					}
				case agentcore.BlockKindThinking:
					am.Content = append(am.Content, contentBlock{
						Type:      "thinking",
						Thinking:  bl.Text,
						Signature: bl.Signature,
					})
				}
			}
			for _, tc := range m.ToolCalls {
				am.Content = append(am.Content, contentBlock{
					Type:  "tool_use",
					ID:    tc.ID,
					Name:  tc.Name,
					Input: normalizeToolInput(tc.Arguments),
				})
			}
			if len(am.Content) == 0 {
				continue
			}
			am.Content, breakpoints = applyCacheControl(am.Content, m.CacheControl, breakpoints)
			out = append(out, am)

		case agentcore.RoleTool:
			// Multipart tool_result: when the tool attached image blocks,
			// send them alongside the textual body so native multimodal
			// providers see the actual pixels instead of a text summary.
			var images []contentBlock
			for _, bl := range m.Blocks {
				if bl.Kind == agentcore.BlockKindImage {
					if block, ok := ImageBlockFromContent(bl); ok {
						images = append(images, block)
					}
				}
			}
			var body any = m.Content
			if len(images) > 0 {
				parts := make([]any, 0, len(images)+1)
				if m.Content != "" {
					parts = append(parts, map[string]any{"type": "text", "text": m.Content})
				}
				for _, img := range images {
					parts = append(parts, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": img.Source.MediaType,
							"data":       img.Source.Data,
						},
					})
				}
				body = parts
			}
			result := contentBlock{
				Type:      "tool_result",
				ToolUseID: m.ToolCallID,
				Content:   body,
			}
			if m.CacheControl != nil && breakpoints < maxCacheBreakpoints {
				result.CacheControl = m.CacheControl
				breakpoints++
			}
			// Group consecutive tool results into a single user message.
			if n := len(out); n > 0 && out[n-1].Role == "user" && len(out[n-1].Content) > 0 && out[n-1].Content[0].Type == "tool_result" {
				out[n-1].Content = append(out[n-1].Content, result)
			} else {
				out = append(out, apiMessage{Role: "user", Content: []contentBlock{result}})
			}
		}
	}

	if extraSystem != "" {
		systemBlocks = append(systemBlocks, SystemBlock{Type: "text", Text: extraSystem})
	}

	var system any
	if hasSystemCache {
		system = systemBlocks
	} else if len(systemBlocks) > 0 {
		parts := make([]string, len(systemBlocks))
		for i, sb := range systemBlocks {
			parts[i] = sb.Text
		}
		system = strings.Join(parts, "\n\n")
	}
	return system, out
}

func normalizeToolInput(raw string) json.RawMessage {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || !json.Valid([]byte(trimmed)) {
		return json.RawMessage(`{}`)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return json.RawMessage(`{}`)
	}
	return json.RawMessage(trimmed)
}

func applyCacheControl(blocks []contentBlock, cc *agentcore.CacheControlMarker, used int) ([]contentBlock, int) {
	if cc == nil || len(blocks) == 0 || used >= maxCacheBreakpoints {
		return blocks, used
	}
	blocks[len(blocks)-1].CacheControl = cc
	return blocks, used + 1
}

func BlocksFromUserMessage(m agentcore.Message) []contentBlock {
	blocks := make([]contentBlock, 0, len(m.Blocks)+1)
	if m.Content != "" {
		blocks = append(blocks, contentBlock{Type: "text", Text: m.Content})
	}
	for _, bl := range m.Blocks {
		switch bl.Kind {
		case agentcore.BlockKindText:
			if bl.Text != "" {
				blocks = append(blocks, contentBlock{Type: "text", Text: bl.Text})
			}
		case agentcore.BlockKindImage:
			if block, ok := ImageBlockFromContent(bl); ok {
				blocks = append(blocks, block)
			} else if bl.URL != "" {
				blocks = append(blocks, contentBlock{Type: "text", Text: "[image] " + bl.URL})
			}
		}
	}
	if len(blocks) == 0 {
		return []contentBlock{{Type: "text", Text: ""}}
	}
	return blocks
}

func ImageBlockFromContent(bl agentcore.ContentBlock) (contentBlock, bool) {
	if bl.URL == "" {
		return contentBlock{}, false
	}
	data, mime, ok := ParseDataURL(bl.URL, bl.MediaType)
	if !ok {
		return contentBlock{}, false
	}
	return contentBlock{
		Type: "image",
		Source: &imageSource{
			Type:      "base64",
			MediaType: mime,
			Data:      data,
		},
	}, true
}

func ParseDataURL(raw string, fallbackMIME string) (data string, mime string, ok bool) {
	if len(raw) < 5 || !strings.EqualFold(raw[:5], "data:") {
		return "", "", false
	}
	rest := raw[5:]
	meta, encoded, found := strings.Cut(rest, ",")
	if !found {
		return "", "", false
	}
	params := strings.Split(meta, ";")
	if len(params) == 0 || !strings.EqualFold(strings.TrimSpace(params[len(params)-1]), "base64") {
		return "", "", false
	}
	mime = strings.TrimSpace(params[0])
	if mime == "" {
		mime = fallbackMIME
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", "", false
	}
	return base64.StdEncoding.EncodeToString(decoded), mime, true
}

func ConvertTools(defs []agentcore.ToolDefinition) []apiTool {
	if len(defs) == 0 {
		return nil
	}
	out := make([]apiTool, len(defs))
	for i, d := range defs {
		out[i] = apiTool{
			Name:        d.Name,
			Description: d.Description,
			InputSchema: d.Parameters,
		}
	}
	return out
}

// --- Provider implementation ---

func (p *Provider) Complete(ctx context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	ar := p.buildRequest(req, false)

	httpResp, err := p.doHTTP(ctx, ar)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		return nil, agentcore.NewHTTPProviderFailure("anthropic", httpResp.StatusCode, body, httpResp.Header)
	}

	var resp apiResponse
	if err := json.NewDecoder(httpResp.Body).Decode(&resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return p.parseResponse(resp, req.ResponseFormat), nil
}

func (p *Provider) Stream(ctx context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	ar := p.buildRequest(req, true)

	httpResp, err := p.doHTTP(ctx, ar)
	if err != nil {
		return nil, err
	}

	if httpResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		httpResp.Body.Close()
		return nil, agentcore.NewHTTPProviderFailure("anthropic", httpResp.StatusCode, body, httpResp.Header)
	}

	ch := make(chan agentcore.StreamDelta, 64)

	go func() {
		defer httpResp.Body.Close()
		defer close(ch)

		send := func(sd agentcore.StreamDelta) bool {
			select {
			case ch <- sd:
				return true
			case <-ctx.Done():
				return false
			}
		}

		// Track block types by index to distinguish text vs tool_use deltas.
		type blockInfo struct {
			kind string
			id   string
			name string
		}
		blocks := map[int64]*blockInfo{}

		reader := util.NewReader(httpResp.Body, 0, 0)
		for {
			ev, err := reader.Next()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return
				}
				send(agentcore.StreamDelta{Err: fmt.Errorf("anthropic stream: %w", err)})
				return
			}
			data := ev.Data
			eventType := ev.Event
			if eventType == "" {
				var peek streamEventData
				if json.Unmarshal([]byte(data), &peek) == nil {
					eventType = peek.Type
				}
			}

			switch eventType {
			case "error":
				send(agentcore.StreamDelta{Err: agentcore.NewHTTPProviderFailure("anthropic", 0, []byte(data), httpResp.Header)})
				return

			case "message_start":
				var msgEv struct {
					Message apiResponse `json:"message"`
				}
				if err := json.Unmarshal([]byte(data), &msgEv); err != nil {
					continue
				}
				usage := msgEv.Message.Usage.tokenUsage()
				if !send(agentcore.StreamDelta{Usage: &usage}) {
					return
				}

			case "content_block_start":
				var startEv contentBlockStartData
				if err := json.Unmarshal([]byte(data), &startEv); err != nil {
					continue
				}
				cb := startEv.ContentBlock
				blocks[startEv.Index] = &blockInfo{kind: cb.Type, id: cb.ID, name: cb.Name}
				if cb.Type == "tool_use" {
					sd := agentcore.StreamDelta{
						ToolCalls: []agentcore.ToolCallDelta{{
							Index: startEv.Index,
							ID:    cb.ID,
							Name:  cb.Name,
						}},
						Blocks: []agentcore.ContentBlock{{
							Kind:       agentcore.BlockKindToolCall,
							ToolCallID: cb.ID,
							Name:       cb.Name,
						}},
					}
					if !send(sd) {
						return
					}
				}

			case "content_block_delta":
				var deltaEv contentBlockDeltaData
				if err := json.Unmarshal([]byte(data), &deltaEv); err != nil {
					continue
				}
				bi := blocks[deltaEv.Index]
				if bi == nil {
					continue
				}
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
					sd.ToolCalls = []agentcore.ToolCallDelta{{
						Index:     deltaEv.Index,
						ID:        bi.id,
						Name:      bi.name,
						Arguments: deltaEv.Delta.PartialJSON,
					}}
					sd.Blocks = []agentcore.ContentBlock{{
						Kind:       agentcore.BlockKindToolCall,
						ToolCallID: bi.id,
						Name:       bi.name,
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
				var mdEv messageDeltaData
				if err := json.Unmarshal([]byte(data), &mdEv); err != nil {
					continue
				}
				usage := mdEv.Usage.tokenUsage()
				sd := agentcore.StreamDelta{
					Usage:        &usage,
					FinishReason: NormalizeStopReason(mdEv.Delta.StopReason),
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

// --- internal helpers ---

func (p *Provider) buildRequest(req *agentcore.ProviderRequest, stream bool) apiRequest {
	system, messages := ConvertMessagesWithSystem(req.Messages, structuredOutputInstruction(req.ResponseFormat))

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens
	}

	ar := apiRequest{
		Model:     req.Model,
		System:    system,
		Messages:  messages,
		Tools:     ConvertTools(req.Tools),
		Stream:    stream,
		MaxTokens: maxTokens,
	}
	if req.Thinking != nil {
		ar.Thinking = &thinkingConfig{
			Type:    "adaptive",
			Display: string(req.Thinking.NormalizedDisplay()),
			Effort:  string(req.Thinking.Effort),
		}
	}
	if req.Temperature > 0 && (ar.Thinking == nil || req.Temperature == 1) {
		t := req.Temperature
		ar.Temperature = &t
	}
	return ar
}

func (p *Provider) parseResponse(resp apiResponse, format *agentcore.ResponseFormat) *agentcore.ProviderResponse {
	pr := &agentcore.ProviderResponse{
		Usage:        resp.Usage.tokenUsage(),
		FinishReason: NormalizeStopReason(resp.StopReason),
	}

	var textParts []string
	var blocks []agentcore.ContentBlock
	for _, block := range resp.Content {
		switch block.Type {
		case "thinking":
			blocks = append(blocks, agentcore.ContentBlock{
				Kind:      agentcore.BlockKindThinking,
				Text:      block.Thinking,
				Signature: block.Signature,
			})
		case "text":
			textParts = append(textParts, block.Text)
			if block.Text != "" {
				blocks = append(blocks, agentcore.ContentBlock{
					Kind: agentcore.BlockKindText,
					Text: block.Text,
				})
			}
		case "tool_use":
			argsJSON := strings.TrimSpace(string(block.Input))
			if argsJSON == "" || argsJSON == "null" {
				argsJSON = "{}"
			}
			pr.ToolCalls = append(pr.ToolCalls, agentcore.ToolCall{
				ID:        block.ID,
				Name:      block.Name,
				Arguments: argsJSON,
			})
			blocks = append(blocks, agentcore.ContentBlock{
				Kind:       agentcore.BlockKindToolCall,
				ToolCallID: block.ID,
				Name:       block.Name,
				Arguments:  argsJSON,
			})
		}
	}
	pr.Content = strings.Join(textParts, "")
	pr.Blocks = blocks
	pr.Structured = agentcore.ExtractStructuredContent(pr.Content, format)
	return pr
}

func structuredOutputInstruction(format *agentcore.ResponseFormat) string {
	if format == nil {
		return ""
	}
	return format.PromptInstruction()
}

func (p *Provider) doHTTP(ctx context.Context, body any) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(
		ctx, http.MethodPost,
		p.config.BaseURL+"/v1/messages",
		bytes.NewReader(data),
	)
	if err != nil {
		return nil, fmt.Errorf("create http request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", p.config.APIKey)
	httpReq.Header.Set("anthropic-version", p.config.Version)
	for k, v := range p.config.ExtraHeaders {
		if strings.EqualFold(k, "Content-Type") {
			continue
		}
		httpReq.Header.Set(k, v)
	}

	return p.client.Do(httpReq)
}
