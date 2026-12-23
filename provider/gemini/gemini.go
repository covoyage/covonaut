package gemini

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
	"net/url"
	"strings"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

const defaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"

type Config struct {
	APIKey  string
	BaseURL string
	Model   string       // e.g. "gemini-2.5-flash", "gemini-2.5-pro"
	Client  *http.Client // Optional: custom HTTP client, defaults to http.Client with 5m timeout

	// UseBearerAuth sends APIKey as "Authorization: Bearer <key>" instead of
	// "x-goog-api-key: <key>". Required for GCP Vertex AI endpoints which
	// expect an OAuth access token in the Authorization header.
	UseBearerAuth bool

	// ExtraHeaders are additional HTTP headers merged into every request.
	// Keys override defaults when overlapping (except Content-Type).
	ExtraHeaders map[string]string
}

// Provider implements agentcore.Provider for the Gemini native REST API.
type Provider struct {
	config Config
	client *http.Client
}

func New(cfg Config) *Provider {
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	client := cfg.Client
	if client == nil {
		client = util.NewStreamHTTPClient(60 * time.Second)
	}
	return &Provider{config: cfg, client: client}
}

// ---------------------------------------------------------------------------
// Gemini API wire types
// ---------------------------------------------------------------------------

type generateRequest struct {
	Contents          []content         `json:"contents"`
	Tools             []tool            `json:"tools,omitempty"`
	SystemInstruction *content          `json:"systemInstruction,omitempty"`
	GenerationConfig  *generationConfig `json:"generationConfig,omitempty"`
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

type part struct {
	Text             string            `json:"text,omitempty"`
	Thought          bool              `json:"thought,omitempty"`
	ThoughtSignature string            `json:"thoughtSignature,omitempty"`
	InlineData       *inlineData       `json:"inlineData,omitempty"`
	FileData         *fileData         `json:"fileData,omitempty"`
	FunctionCall     *functionCall     `json:"functionCall,omitempty"`
	FunctionResponse *functionResponse `json:"functionResponse,omitempty"`
}

type inlineData struct {
	MIMEType string `json:"mimeType,omitempty"`
	Data     string `json:"data"`
}

type fileData struct {
	MIMEType string `json:"mimeType,omitempty"`
	FileURI  string `json:"fileUri"`
}

type functionCall struct {
	Name string         `json:"name"`
	ID   string         `json:"id,omitempty"`
	Args map[string]any `json:"args,omitempty"`
}

type functionResponse struct {
	Name     string         `json:"name"`
	ID       string         `json:"id,omitempty"`
	Response map[string]any `json:"response"`
}

type tool struct {
	FunctionDeclarations []functionDeclaration `json:"functionDeclarations"`
}

type functionDeclaration struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type generationConfig struct {
	Temperature      *float64        `json:"temperature,omitempty"`
	MaxOutputTokens  *int64          `json:"maxOutputTokens,omitempty"`
	ResponseMIMEType string          `json:"responseMimeType,omitempty"`
	ResponseSchema   map[string]any  `json:"responseSchema,omitempty"`
	ThinkingConfig   *thinkingConfig `json:"thinkingConfig,omitempty"`
}

type thinkingConfig struct {
	IncludeThoughts bool   `json:"includeThoughts"`
	ThinkingBudget  *int64 `json:"thinkingBudget,omitempty"`
}

type generateResponse struct {
	Candidates    []candidate     `json:"candidates"`
	UsageMetadata *usageMetadata  `json:"usageMetadata,omitempty"`
	Error         json.RawMessage `json:"error,omitempty"`
}

type candidate struct {
	Content      content `json:"content"`
	FinishReason string  `json:"finishReason,omitempty"`
}

type usageMetadata struct {
	PromptTokenCount        int64 `json:"promptTokenCount"`
	CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
	ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
	TotalTokenCount         int64 `json:"totalTokenCount"`
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
}

func (u *usageMetadata) tokenUsage() agentcore.TokenUsage {
	completion := u.CandidatesTokenCount + u.ThoughtsTokenCount
	total := u.TotalTokenCount
	if sum := u.PromptTokenCount + completion; sum > total {
		total = sum
	}
	return agentcore.TokenUsage{
		PromptTokens:     u.PromptTokenCount,
		CacheReadTokens:  u.CachedContentTokenCount,
		CompletionTokens: completion,
		TotalTokens:      total,
	}
}

func normalizeFinishReason(raw string, hasToolCalls bool) string {
	switch raw {
	case "STOP":
		if hasToolCalls {
			return "tool_calls"
		}
		return "stop"
	case "MAX_TOKENS":
		return "length"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY":
		return "content_filter"
	default:
		return raw
	}
}

// ---------------------------------------------------------------------------
// Message conversion
// ---------------------------------------------------------------------------

func ConvertMessages(msgs []agentcore.Message) (*content, []content) {
	var systemParts []part
	var out []content

	appendContent := func(role string, parts []part) {
		if len(parts) == 0 {
			return
		}
		// Merge consecutive same-role messages to preserve strict user/model alternation.
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Parts = append(out[n-1].Parts, parts...)
			return
		}
		out = append(out, content{Role: role, Parts: parts})
	}

	for _, m := range msgs {
		switch m.Role {
		case agentcore.RoleSystem:
			parts := PartsFromMessage(m)
			if len(parts) == 1 && parts[0].Text == "" && parts[0].InlineData == nil && parts[0].FileData == nil {
				continue
			}
			if len(systemParts) > 0 && len(parts) > 0 {
				last := &systemParts[len(systemParts)-1]
				if last.Text != "" && parts[0].Text != "" && last.InlineData == nil && last.FileData == nil && parts[0].InlineData == nil && parts[0].FileData == nil {
					last.Text += "\n\n" + parts[0].Text
					parts = parts[1:]
				}
			}
			systemParts = append(systemParts, parts...)

		case agentcore.RoleUser:
			appendContent("user", PartsFromMessage(m))

		case agentcore.RoleAssistant:
			parts := PartsFromMessage(m)
			// Skip placeholder empty text part if tool calls will be appended.
			if len(m.ToolCalls) > 0 && len(parts) == 1 && parts[0].Text == "" && !parts[0].Thought && parts[0].InlineData == nil && parts[0].FileData == nil {
				parts = nil
			}
			sigByID := map[string]string{}
			sigByIdx := []string{}
			for _, bl := range m.Blocks {
				if bl.Kind == agentcore.BlockKindToolCall && bl.Signature != "" {
					if bl.ToolCallID != "" {
						sigByID[bl.ToolCallID] = bl.Signature
					}
					sigByIdx = append(sigByIdx, bl.Signature)
				} else if bl.Kind == agentcore.BlockKindToolCall {
					sigByIdx = append(sigByIdx, "")
				}
			}
			for i, tc := range m.ToolCalls {
				var args map[string]any
				_ = json.Unmarshal([]byte(tc.Arguments), &args)
				sig := sigByID[tc.ID]
				if sig == "" && i < len(sigByIdx) {
					sig = sigByIdx[i]
				}
				parts = append(parts, part{
					ThoughtSignature: sig,
					FunctionCall: &functionCall{
						Name: tc.Name,
						ID:   tc.ID,
						Args: args,
					},
				})
			}
			if len(parts) == 0 {
				parts = []part{{Text: ""}}
			}
			appendContent("model", parts)

		case agentcore.RoleTool:
			var respData map[string]any
			if err := json.Unmarshal([]byte(m.Content), &respData); err != nil || respData == nil {
				if strings.TrimSpace(m.Content) == "null" {
					respData = map[string]any{"result": nil}
				} else {
					respData = map[string]any{"result": m.Content}
				}
			}
			parts := []part{{
				FunctionResponse: &functionResponse{
					Name:     m.Name,
					ID:       m.ToolCallID,
					Response: respData,
				},
			}}
			for _, bl := range m.Blocks {
				if bl.Kind == agentcore.BlockKindImage {
					if imgPart, ok := ImagePartFromBlock(bl); ok {
						parts = append(parts, imgPart)
					}
				}
			}
			// Vertex Gemini requires role "user" for functionResponse parts;
			// Gemini v1beta accepts "user" as well.
			appendContent("user", parts)
		}
	}

	var system *content
	if len(systemParts) > 0 {
		system = &content{Parts: systemParts}
	}
	return system, out
}

func PartsFromMessage(m agentcore.Message) []part {
	parts := make([]part, 0, len(m.Blocks)+1)
	if m.Content != "" {
		parts = append(parts, part{Text: m.Content})
	}
	for _, bl := range m.Blocks {
		switch bl.Kind {
		case agentcore.BlockKindText:
			if bl.Text != "" {
				parts = append(parts, part{Text: bl.Text})
			}
		case agentcore.BlockKindThinking:
			if bl.Text != "" || bl.Signature != "" {
				parts = append(parts, part{
					Text:             bl.Text,
					Thought:          true,
					ThoughtSignature: bl.Signature,
				})
			}
		case agentcore.BlockKindImage:
			if p, ok := ImagePartFromBlock(bl); ok {
				parts = append(parts, p)
			} else if bl.URL != "" {
				parts = append(parts, part{Text: "[image] " + bl.URL})
			}
		}
	}
	if len(parts) == 0 {
		return []part{{Text: ""}}
	}
	return parts
}

func ImagePartFromBlock(bl agentcore.ContentBlock) (part, bool) {
	if bl.URL == "" {
		return part{}, false
	}
	if data, mime, ok := ParseDataURL(bl.URL, bl.MediaType); ok {
		return part{
			InlineData: &inlineData{
				MIMEType: mime,
				Data:     data,
			},
		}, true
	}
	if strings.HasPrefix(bl.URL, "gs://") || strings.HasPrefix(bl.URL, "file://") {
		return part{
			FileData: &fileData{
				MIMEType: bl.MediaType,
				FileURI:  bl.URL,
			},
		}, true
	}
	return part{}, false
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

func ConvertTools(defs []agentcore.ToolDefinition) []tool {
	if len(defs) == 0 {
		return nil
	}
	fds := make([]functionDeclaration, len(defs))
	for i, d := range defs {
		fds[i] = functionDeclaration{
			Name:        d.Name,
			Description: d.Description,
			Parameters:  d.Parameters,
		}
	}
	return []tool{{FunctionDeclarations: fds}}
}

// ---------------------------------------------------------------------------
// Provider implementation
// ---------------------------------------------------------------------------

func (p *Provider) Complete(ctx context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	gr := p.buildRequest(req)

	model := p.resolveModel(req.Model)
	endpoint := fmt.Sprintf("%s/models/%s:generateContent", p.config.BaseURL, url.PathEscape(model))

	httpResp, err := p.doHTTP(ctx, endpoint, gr)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		return nil, agentcore.NewHTTPProviderFailure("gemini", httpResp.StatusCode, body, httpResp.Header)
	}

	rawBody, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	var resp generateResponse
	if err := json.Unmarshal(rawBody, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if len(resp.Error) > 0 && string(bytes.TrimSpace(resp.Error)) != "null" {
		return nil, agentcore.NewHTTPProviderFailure("gemini", 0, rawBody, httpResp.Header)
	}

	return p.parseResponse(resp, req.ResponseFormat), nil
}

func (p *Provider) Stream(ctx context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	gr := p.buildRequest(req)

	model := p.resolveModel(req.Model)
	endpoint := fmt.Sprintf("%s/models/%s:streamGenerateContent?alt=sse", p.config.BaseURL, url.PathEscape(model))

	httpResp, err := p.doHTTP(ctx, endpoint, gr)
	if err != nil {
		return nil, err
	}

	if httpResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		httpResp.Body.Close()
		return nil, agentcore.NewHTTPProviderFailure("gemini", httpResp.StatusCode, body, httpResp.Header)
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

		var toolCallIndex int64
		sawToolCalls := false
		reader := util.NewReader(httpResp.Body, 0, 0)

		for {
			ev, err := reader.Next()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return
				}
				send(agentcore.StreamDelta{Err: fmt.Errorf("gemini stream: %w", err)})
				return
			}
			data := strings.TrimSpace(ev.Data)
			if data == "" {
				continue
			}

			var chunk generateResponse
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				continue
			}
			if len(chunk.Error) > 0 && string(bytes.TrimSpace(chunk.Error)) != "null" {
				send(agentcore.StreamDelta{Err: agentcore.NewHTTPProviderFailure("gemini", 0, []byte(data), httpResp.Header)})
				return
			}

			if len(chunk.Candidates) == 0 {
				if chunk.UsageMetadata != nil {
					usage := chunk.UsageMetadata.tokenUsage()
					if !send(agentcore.StreamDelta{Usage: &usage}) {
						return
					}
				}
				continue
			}

			cand := chunk.Candidates[0]
			var sd agentcore.StreamDelta

			for _, pt := range cand.Content.Parts {
				if pt.Thought {
					if pt.Text != "" || pt.ThoughtSignature != "" {
						sd.Blocks = agentcore.MergeContentBlocks(sd.Blocks, agentcore.ContentBlock{
							Kind:      agentcore.BlockKindThinking,
							Text:      pt.Text,
							Signature: pt.ThoughtSignature,
						})
					}
				} else if pt.Text != "" {
					sd.Content += pt.Text
					sd.Blocks = agentcore.MergeContentBlocks(sd.Blocks, agentcore.ContentBlock{
						Kind: agentcore.BlockKindText,
						Text: pt.Text,
					})
				}
				if pt.FunctionCall != nil {
					sawToolCalls = true
					argsJSON, _ := json.Marshal(pt.FunctionCall.Args)
					if len(argsJSON) == 0 || string(argsJSON) == "null" {
						argsJSON = []byte("{}")
					}
					id := pt.FunctionCall.ID
					if id == "" {
						id = fmt.Sprintf("call_%s_%d", pt.FunctionCall.Name, toolCallIndex)
					}
					sd.ToolCalls = append(sd.ToolCalls, agentcore.ToolCallDelta{
						Index:     toolCallIndex,
						ID:        id,
						Name:      pt.FunctionCall.Name,
						Arguments: string(argsJSON),
					})
					sd.Blocks = agentcore.MergeContentBlocks(sd.Blocks, agentcore.ContentBlock{
						Kind:       agentcore.BlockKindToolCall,
						ToolCallID: id,
						Name:       pt.FunctionCall.Name,
						Arguments:  string(argsJSON),
						Signature:  pt.ThoughtSignature,
					})
					toolCallIndex++
				}
			}

			if chunk.UsageMetadata != nil {
				usage := chunk.UsageMetadata.tokenUsage()
				sd.Usage = &usage
			}

			if cand.FinishReason != "" {
				sd.FinishReason = normalizeFinishReason(cand.FinishReason, sawToolCalls)
				sd.Done = true
			}

			if !send(sd) {
				return
			}
		}
	}()

	return ch, nil
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

func (p *Provider) buildRequest(req *agentcore.ProviderRequest) generateRequest {
	system, contents := ConvertMessages(req.Messages)

	gr := generateRequest{
		Contents:          contents,
		Tools:             ConvertTools(req.Tools),
		SystemInstruction: system,
	}

	if req.Temperature > 0 || req.MaxTokens > 0 {
		gc := &generationConfig{}
		if req.Temperature > 0 {
			t := req.Temperature
			gc.Temperature = &t
		}
		if req.MaxTokens > 0 {
			m := req.MaxTokens
			gc.MaxOutputTokens = &m
		}
		gr.GenerationConfig = gc
	}
	if req.ResponseFormat != nil {
		if gr.GenerationConfig == nil {
			gr.GenerationConfig = &generationConfig{}
		}
		switch req.ResponseFormat.Type {
		case agentcore.ResponseFormatJSONObject:
			gr.GenerationConfig.ResponseMIMEType = "application/json"
		case agentcore.ResponseFormatJSONSchema:
			gr.GenerationConfig.ResponseMIMEType = "application/json"
			if req.ResponseFormat.JSONSchema != nil {
				gr.GenerationConfig.ResponseSchema = req.ResponseFormat.JSONSchema.Schema
			}
		}
	}
	if req.Thinking != nil {
		if gr.GenerationConfig == nil {
			gr.GenerationConfig = &generationConfig{}
		}
		tc := &thinkingConfig{
			IncludeThoughts: req.Thinking.VisibleThoughtsEnabled(),
		}
		if req.Thinking.Budget != 0 {
			b := req.Thinking.Budget
			tc.ThinkingBudget = &b
		}
		gr.GenerationConfig.ThinkingConfig = tc
	}

	return gr
}

func (p *Provider) resolveModel(reqModel string) string {
	if reqModel != "" {
		return reqModel
	}
	if p.config.Model != "" {
		return p.config.Model
	}
	return "gemini-2.5-flash"
}

func (p *Provider) parseResponse(resp generateResponse, format *agentcore.ResponseFormat) *agentcore.ProviderResponse {
	pr := &agentcore.ProviderResponse{}

	if resp.UsageMetadata != nil {
		pr.Usage = resp.UsageMetadata.tokenUsage()
	}

	if len(resp.Candidates) == 0 {
		return pr
	}

	cand := resp.Candidates[0]
	var textParts []string
	var blocks []agentcore.ContentBlock
	var callIdx int

	for _, pt := range cand.Content.Parts {
		if pt.Thought {
			if pt.Text != "" || pt.ThoughtSignature != "" {
				blocks = append(blocks, agentcore.ContentBlock{
					Kind:      agentcore.BlockKindThinking,
					Text:      pt.Text,
					Signature: pt.ThoughtSignature,
				})
			}
		} else if pt.Text != "" {
			textParts = append(textParts, pt.Text)
			blocks = append(blocks, agentcore.ContentBlock{
				Kind: agentcore.BlockKindText,
				Text: pt.Text,
			})
		}
		if pt.FunctionCall != nil {
			argsJSON, _ := json.Marshal(pt.FunctionCall.Args)
			if len(argsJSON) == 0 || string(argsJSON) == "null" {
				argsJSON = []byte("{}")
			}
			id := pt.FunctionCall.ID
			if id == "" {
				id = fmt.Sprintf("call_%s_%d", pt.FunctionCall.Name, callIdx)
			}
			callIdx++
			pr.ToolCalls = append(pr.ToolCalls, agentcore.ToolCall{
				ID:        id,
				Name:      pt.FunctionCall.Name,
				Arguments: string(argsJSON),
			})
			blocks = append(blocks, agentcore.ContentBlock{
				Kind:       agentcore.BlockKindToolCall,
				ToolCallID: id,
				Name:       pt.FunctionCall.Name,
				Arguments:  string(argsJSON),
				Signature:  pt.ThoughtSignature,
			})
		}
	}

	pr.Content = strings.Join(textParts, "")
	pr.Blocks = blocks
	pr.FinishReason = normalizeFinishReason(cand.FinishReason, len(pr.ToolCalls) > 0)
	pr.Structured = agentcore.ExtractStructuredContent(pr.Content, format)
	return pr
}

func (p *Provider) doHTTP(ctx context.Context, url string, body any) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("create http request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	if p.config.UseBearerAuth {
		httpReq.Header.Set("Authorization", "Bearer "+p.config.APIKey)
	} else {
		httpReq.Header.Set("x-goog-api-key", p.config.APIKey)
	}
	for k, v := range p.config.ExtraHeaders {
		if strings.EqualFold(k, "Content-Type") {
			continue
		}
		httpReq.Header.Set(k, v)
	}

	return p.client.Do(httpReq)
}
