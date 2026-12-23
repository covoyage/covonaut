package chatcompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/covoyage/covonaut/pkg/util"
	"io"
	"net/http"
	"strings"

	"github.com/covoyage/covonaut/agentcore"
)

type APIProtocol string

const (
	APIProtocolChat      APIProtocol = ""
	APIProtocolResponses APIProtocol = "responses"
)

type responsesRequest struct {
	Model              string               `json:"model"`
	Input              any                  `json:"input"`
	Instructions       string               `json:"instructions,omitempty"`
	Tools              []responsesTool      `json:"tools,omitempty"`
	Stream             bool                 `json:"stream,omitempty"`
	Temperature        *float64             `json:"temperature,omitempty"`
	MaxOutputTokens    *int64               `json:"max_output_tokens,omitempty"`
	Text               *responsesTextConfig `json:"text,omitempty"`
	PreviousResponseID string               `json:"previous_response_id,omitempty"`
	Store              *bool                `json:"store,omitempty"`
	Reasoning          *responsesReasoning  `json:"reasoning,omitempty"`
	Include            []string             `json:"include,omitempty"`
}

type responsesTextConfig struct {
	Format *responsesTextFormat `json:"format,omitempty"`
}

type responsesTextFormat struct {
	Type   string         `json:"type"`
	Name   string         `json:"name,omitempty"`
	Strict bool           `json:"strict,omitempty"`
	Schema map[string]any `json:"schema,omitempty"`
}

type responsesReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

func reasoningEffort(config *agentcore.ThinkingConfig) string {
	if config == nil {
		return ""
	}
	if config.Effort == agentcore.ThinkingEffortMax {
		return "xhigh"
	}
	return string(config.Effort)
}

type responsesTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type responsesInputMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type responsesInputContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

type responsesFunctionCallOutput struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output any    `json:"output"`
}

type responsesIncompleteDetails struct {
	Reason string `json:"reason"`
}

type responsesResponse struct {
	ID                string                      `json:"id"`
	Object            string                      `json:"object"`
	Status            string                      `json:"status"`
	Output            []responsesOutputItem       `json:"output"`
	Usage             *responsesUsage             `json:"usage,omitempty"`
	Error             *responsesError             `json:"error,omitempty"`
	IncompleteDetails *responsesIncompleteDetails `json:"incomplete_details,omitempty"`
}

type responsesError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type responsesOutputItem struct {
	Type             string                   `json:"type"`
	ID               string                   `json:"id,omitempty"`
	Status           string                   `json:"status,omitempty"`
	Role             string                   `json:"role,omitempty"`
	Content          []responsesOutputContent `json:"content,omitempty"`
	Summary          []responsesOutputContent `json:"summary,omitempty"`
	EncryptedContent string                   `json:"encrypted_content,omitempty"`
	Name             string                   `json:"name,omitempty"`
	CallID           string                   `json:"call_id,omitempty"`
	Arguments        string                   `json:"arguments,omitempty"`
}

func reasoningSummaryText(summary []responsesOutputContent) string {
	var parts []string
	for _, s := range summary {
		if s.Text != "" {
			parts = append(parts, s.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func responsesReasoningInputItem(bl agentcore.ContentBlock) map[string]any {
	summary := []map[string]string{}
	if bl.Text != "" {
		summary = append(summary, map[string]string{
			"type": "summary_text",
			"text": bl.Text,
		})
	}
	item := map[string]any{
		"type":              "reasoning",
		"summary":           summary,
		"encrypted_content": bl.Signature,
	}
	if bl.ItemID != "" {
		item["id"] = bl.ItemID
	}
	return item
}

type responsesOutputContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type responsesUsage struct {
	InputTokens        int64 `json:"input_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	TotalTokens        int64 `json:"total_tokens"`
	InputTokensDetails struct {
		CachedTokens     int64 `json:"cached_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
}

type responsesStreamEvent struct {
	Type        string             `json:"type"`
	Response    *responsesResponse `json:"response,omitempty"`
	Delta       string             `json:"delta,omitempty"`
	Item        json.RawMessage    `json:"item,omitempty"`
	ItemID      string             `json:"item_id,omitempty"`
	OutputIndex *int64             `json:"output_index,omitempty"`
	Output      json.RawMessage    `json:"output,omitempty"`
	Usage       *responsesUsage    `json:"usage,omitempty"`
	Error       *responsesError    `json:"error,omitempty"`
	Code        string             `json:"code,omitempty"`
	Message     string             `json:"message,omitempty"`
}

func ToResponsesInput(msgs []agentcore.Message) any {
	if len(msgs) == 1 && msgs[0].Role == agentcore.RoleUser && msgs[0].ToolCallID == "" && len(msgs[0].ToolCalls) == 0 {
		if len(msgs[0].Blocks) == 0 {
			return msgs[0].Content
		}
	}

	items := make([]any, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case agentcore.RoleSystem:
			items = append(items, responsesInputMessage{
				Role:    "developer",
				Content: m.Content,
			})

		case agentcore.RoleUser:
			if len(m.Blocks) == 0 {
				items = append(items, responsesInputMessage{
					Role:    "user",
					Content: m.Content,
				})
			} else {
				parts := make([]responsesInputContent, 0, len(m.Blocks)+1)
				if m.Content != "" {
					parts = append(parts, responsesInputContent{
						Type: "input_text",
						Text: m.Content,
					})
				}
				for _, bl := range m.Blocks {
					switch bl.Kind {
					case agentcore.BlockKindText:
						if bl.Text != "" {
							parts = append(parts, responsesInputContent{
								Type: "input_text",
								Text: bl.Text,
							})
						}
					case agentcore.BlockKindImage:
						if bl.URL != "" {
							parts = append(parts, responsesInputContent{
								Type:     "input_image",
								ImageURL: bl.URL,
								Detail:   bl.Detail,
							})
						}
					}
				}
				items = append(items, responsesInputMessage{
					Role:    "user",
					Content: parts,
				})
			}

		case agentcore.RoleAssistant:
			// Replay stateless encrypted reasoning items grouped right before
			// the assistant tool calls or message they produced.
			for _, bl := range m.Blocks {
				if bl.Kind == agentcore.BlockKindThinking && bl.Signature != "" {
					items = append(items, responsesReasoningInputItem(bl))
				}
			}
			if m.Content != "" || len(m.ToolCalls) == 0 {
				items = append(items, responsesInputMessage{
					Role:    "assistant",
					Content: m.Content,
				})
			}
			for _, tc := range m.ToolCalls {
				items = append(items, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Name,
					"arguments": tc.Arguments,
				})
			}

		case agentcore.RoleTool:
			var output any = m.Content
			if len(m.Blocks) > 0 {
				var parts []responsesInputContent
				hasImage := false
				for _, bl := range m.Blocks {
					if bl.Kind == agentcore.BlockKindImage && bl.URL != "" {
						hasImage = true
						break
					}
				}
				if hasImage {
					if m.Content != "" {
						parts = append(parts, responsesInputContent{Type: "input_text", Text: m.Content})
					}
					for _, bl := range m.Blocks {
						switch bl.Kind {
						case agentcore.BlockKindText:
							if bl.Text != "" {
								parts = append(parts, responsesInputContent{Type: "input_text", Text: bl.Text})
							}
						case agentcore.BlockKindImage:
							if bl.URL != "" {
								parts = append(parts, responsesInputContent{
									Type:     "input_image",
									ImageURL: bl.URL,
									Detail:   bl.Detail,
								})
							}
						}
					}
					output = parts
				}
			}
			items = append(items, responsesFunctionCallOutput{
				Type:   "function_call_output",
				CallID: m.ToolCallID,
				Output: output,
			})
		}
	}
	return items
}

func ToResponsesTools(defs []agentcore.ToolDefinition) []responsesTool {
	if len(defs) == 0 {
		return nil
	}
	out := make([]responsesTool, len(defs))
	for i, d := range defs {
		out[i] = responsesTool{
			Type:        "function",
			Name:        d.Name,
			Description: d.Description,
			Parameters:  d.Parameters,
		}
	}
	return out
}

func ToResponsesTextFormat(format *agentcore.ResponseFormat) *responsesTextConfig {
	if format == nil {
		return nil
	}
	switch format.Type {
	case agentcore.ResponseFormatJSONObject:
		return &responsesTextConfig{
			Format: &responsesTextFormat{
				Type: "json_object",
			},
		}
	case agentcore.ResponseFormatJSONSchema:
		if format.JSONSchema != nil {
			return &responsesTextConfig{
				Format: &responsesTextFormat{
					Type:   "json_schema",
					Name:   format.JSONSchema.Name,
					Strict: format.JSONSchema.Strict,
					Schema: format.JSONSchema.Schema,
				},
			}
		}
	}
	return nil
}

func responsesFinishReason(resp *responsesResponse, hasToolCalls bool) string {
	if resp == nil {
		if hasToolCalls {
			return "tool_calls"
		}
		return ""
	}
	switch resp.Status {
	case "incomplete":
		if resp.IncompleteDetails != nil {
			switch resp.IncompleteDetails.Reason {
			case "max_output_tokens":
				return "length"
			case "content_filter":
				return "content_filter"
			default:
				return resp.IncompleteDetails.Reason
			}
		}
		return "incomplete"
	case "completed":
		if hasToolCalls {
			return "tool_calls"
		}
		return "stop"
	default:
		if hasToolCalls {
			return "tool_calls"
		}
		return ""
	}
}

func (p *Provider) responsesExtraBody(req *agentcore.ProviderRequest) map[string]any {
	if p.config.BuildExtraBody != nil {
		return p.config.BuildExtraBody(req)
	}
	return nil
}

func (p *Provider) completeResponses(ctx context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	msgs := req.Messages
	if p.config.PrepareMessages != nil {
		msgs = p.config.PrepareMessages(msgs)
	}

	rr := p.buildResponsesRequest(req, msgs, false)

	httpResp, err := p.doHTTP(ctx, rr, p.responsesExtraBody(req))
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		return nil, agentcore.NewHTTPProviderFailure("responses", httpResp.StatusCode, body, httpResp.Header)
	}

	var resp responsesResponse
	if err := json.NewDecoder(httpResp.Body).Decode(&resp); err != nil {
		return nil, fmt.Errorf("decode responses api response: %w", err)
	}

	if resp.Error != nil {
		body, err := json.Marshal(map[string]any{"error": resp.Error})
		if err != nil {
			return nil, fmt.Errorf("encode responses api error: %w", err)
		}
		return nil, agentcore.NewHTTPProviderFailure("responses", 0, body, httpResp.Header)
	}

	return p.convertResponsesOutput(&resp, req)
}

func (p *Provider) streamResponses(ctx context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	msgs := req.Messages
	if p.config.PrepareMessages != nil {
		msgs = p.config.PrepareMessages(msgs)
	}

	rr := p.buildResponsesRequest(req, msgs, true)

	httpResp, err := p.doHTTP(ctx, rr, p.responsesExtraBody(req))
	if err != nil {
		return nil, err
	}

	if httpResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		httpResp.Body.Close()
		return nil, agentcore.NewHTTPProviderFailure("responses", httpResp.StatusCode, body, httpResp.Header)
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

		type activeFunctionCall struct {
			index     int64
			itemID    string
			outputIdx *int64
			callID    string
			name      string
			argsBuf   strings.Builder
		}

		callsByItemID := map[string]*activeFunctionCall{}
		callsByOutputIdx := map[int64]*activeFunctionCall{}
		var lastCall *activeFunctionCall
		var nextCallIndex int64
		hasToolCalls := false

		streamedReasoningByItem := map[string]bool{}
		streamedReasoningFallback := false
		var lastReasoningItemID string

		lookupCall := func(itemID string, outputIdx *int64) *activeFunctionCall {
			if itemID != "" {
				if fc, ok := callsByItemID[itemID]; ok {
					return fc
				}
			}
			if outputIdx != nil {
				if fc, ok := callsByOutputIdx[*outputIdx]; ok {
					return fc
				}
			}
			if itemID == "" && outputIdx == nil {
				return lastCall
			}
			return nil
		}

		registerCall := func(itemID string, outputIdx *int64, callID, name string) *activeFunctionCall {
			fc := &activeFunctionCall{
				index:     nextCallIndex,
				itemID:    itemID,
				outputIdx: outputIdx,
				callID:    callID,
				name:      name,
			}
			nextCallIndex++
			if itemID != "" {
				callsByItemID[itemID] = fc
			}
			if outputIdx != nil {
				callsByOutputIdx[*outputIdx] = fc
			}
			lastCall = fc
			return fc
		}

		reader := util.NewReader(httpResp.Body, 0, 0)
		for {
			ev, err := reader.Next()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return
				}
				send(agentcore.StreamDelta{Err: fmt.Errorf("responses stream: %w", err)})
				return
			}
			if ev.Data == "[DONE]" {
				return
			}

			var evt responsesStreamEvent
			if err := json.Unmarshal([]byte(ev.Data), &evt); err != nil {
				continue
			}
			eventType := ev.Event
			if eventType == "" {
				eventType = evt.Type
			}

			switch eventType {
			case "error":
				errPayload := []byte(ev.Data)
				if evt.Error != nil {
					if b, merr := json.Marshal(map[string]any{"error": evt.Error}); merr == nil {
						errPayload = b
					}
				} else if evt.Message != "" || evt.Code != "" {
					if b, merr := json.Marshal(map[string]any{"error": map[string]string{"code": evt.Code, "message": evt.Message}}); merr == nil {
						errPayload = b
					}
				}
				send(agentcore.StreamDelta{Err: agentcore.NewHTTPProviderFailure("responses", 0, errPayload, httpResp.Header)})
				return

			case "response.failed":
				errPayload := []byte(ev.Data)
				if evt.Response != nil && evt.Response.Error != nil {
					if b, merr := json.Marshal(map[string]any{"error": evt.Response.Error}); merr == nil {
						errPayload = b
					}
				} else if evt.Error != nil {
					if b, merr := json.Marshal(map[string]any{"error": evt.Error}); merr == nil {
						errPayload = b
					}
				}
				send(agentcore.StreamDelta{Err: agentcore.NewHTTPProviderFailure("responses", 0, errPayload, httpResp.Header)})
				return

			case "response.output_text.delta":
				sd := agentcore.StreamDelta{Content: evt.Delta}
				if evt.Delta != "" {
					sd.Blocks = TextBlocks(evt.Delta)
				}
				if !send(sd) {
					return
				}

			case "response.reasoning_summary_text.delta":
				if evt.Delta != "" {
					rID := evt.ItemID
					if rID == "" {
						rID = lastReasoningItemID
					}
					if rID != "" {
						streamedReasoningByItem[rID] = true
					} else {
						streamedReasoningFallback = true
					}
					sd := agentcore.StreamDelta{
						Blocks: []agentcore.ContentBlock{{
							Kind:   agentcore.BlockKindThinking,
							Text:   evt.Delta,
							ItemID: rID,
						}},
					}
					if !send(sd) {
						return
					}
				}

			case "response.function_call_arguments.delta":
				fc := lookupCall(evt.ItemID, evt.OutputIndex)
				if fc == nil {
					fc = registerCall(evt.ItemID, evt.OutputIndex, "", "")
				}
				fc.argsBuf.WriteString(evt.Delta)

			case "response.output_item.added":
				var item responsesOutputItem
				if err := json.Unmarshal(evt.Item, &item); err == nil {
					if item.Type == "reasoning" {
						if item.ID != "" {
							lastReasoningItemID = item.ID
							streamedReasoningByItem[item.ID] = false
						} else {
							streamedReasoningFallback = false
						}
					} else if item.Type == "function_call" {
						itemID := item.ID
						if itemID == "" {
							itemID = evt.ItemID
						}
						registerCall(itemID, evt.OutputIndex, item.CallID, item.Name)
					}
				}

			case "response.output_item.done":
				var item responsesOutputItem
				if err := json.Unmarshal(evt.Item, &item); err == nil {
					if item.Type == "reasoning" && (item.EncryptedContent != "" || len(item.Summary) > 0) {
						streamed := false
						if item.ID != "" {
							if v, ok := streamedReasoningByItem[item.ID]; ok {
								streamed = v
								delete(streamedReasoningByItem, item.ID)
							}
							if lastReasoningItemID == item.ID {
								lastReasoningItemID = ""
							}
						}
						if !streamed && streamedReasoningFallback {
							streamed = true
							streamedReasoningFallback = false
						}
						summary := ""
						if !streamed {
							summary = reasoningSummaryText(item.Summary)
						}
						sd := agentcore.StreamDelta{
							Blocks: []agentcore.ContentBlock{{
								Kind:      agentcore.BlockKindThinking,
								Text:      summary,
								Signature: item.EncryptedContent,
								ItemID:    item.ID,
							}},
						}
						if !send(sd) {
							return
						}
					} else if item.Type == "function_call" {
						itemID := item.ID
						if itemID == "" {
							itemID = evt.ItemID
						}
						fc := lookupCall(itemID, evt.OutputIndex)
						callID := item.CallID
						name := item.Name
						var idx int64
						var args string
						if fc != nil {
							idx = fc.index
							if callID == "" {
								callID = fc.callID
							}
							if name == "" {
								name = fc.name
							}
							args = fc.argsBuf.String()
							if fc.itemID != "" {
								delete(callsByItemID, fc.itemID)
							}
							if fc.outputIdx != nil {
								delete(callsByOutputIdx, *fc.outputIdx)
							}
							if lastCall == fc {
								lastCall = nil
							}
						} else {
							idx = nextCallIndex
							nextCallIndex++
						}
						if args == "" {
							args = item.Arguments
						}
						if callID != "" {
							hasToolCalls = true
							sd := agentcore.StreamDelta{
								ToolCalls: []agentcore.ToolCallDelta{{
									Index:     idx,
									ID:        callID,
									Name:      name,
									Arguments: args,
								}},
								Blocks: []agentcore.ContentBlock{{
									Kind:       agentcore.BlockKindToolCall,
									ToolCallID: callID,
									Name:       name,
									Arguments:  args,
								}},
							}
							if !send(sd) {
								return
							}
						}
					}
				}

			case "response.completed", "response.incomplete":
				if evt.Usage == nil && evt.Response != nil {
					evt.Usage = evt.Response.Usage
				}
				respObj := evt.Response
				if respObj == nil && eventType == "response.incomplete" {
					respObj = &responsesResponse{Status: "incomplete"}
				} else if respObj == nil {
					respObj = &responsesResponse{Status: "completed"}
				}
				sd := agentcore.StreamDelta{
					Done:         true,
					FinishReason: responsesFinishReason(respObj, hasToolCalls),
				}
				if evt.Usage != nil {
					sd.Usage = &agentcore.TokenUsage{
						PromptTokens:     evt.Usage.InputTokens,
						CompletionTokens: evt.Usage.OutputTokens,
						TotalTokens:      evt.Usage.TotalTokens,
						CacheReadTokens:  evt.Usage.InputTokensDetails.CachedTokens,
						CacheWriteTokens: evt.Usage.InputTokensDetails.CacheWriteTokens,
					}
				}
				send(sd)
				return
			}
		}
	}()

	return ch, nil
}

func (p *Provider) buildResponsesRequest(req *agentcore.ProviderRequest, msgs []agentcore.Message, stream bool) responsesRequest {
	if p.config.DisableSystemPrompt {
		filtered := make([]agentcore.Message, 0, len(msgs))
		for _, m := range msgs {
			if m.Role != agentcore.RoleSystem {
				filtered = append(filtered, m)
			}
		}
		msgs = filtered
	}

	var instructions string
	inputMsgs := make([]agentcore.Message, 0, len(msgs))
	extractedSystem := false
	for _, m := range msgs {
		if m.Role == agentcore.RoleSystem && !extractedSystem {
			instructions = m.Content
			extractedSystem = true
			continue
		}
		inputMsgs = append(inputMsgs, m)
	}

	rr := responsesRequest{
		Model:        req.Model,
		Input:        ToResponsesInput(inputMsgs),
		Instructions: instructions,
		Tools:        ToResponsesTools(req.Tools),
		Stream:       stream,
		Text:         ToResponsesTextFormat(req.ResponseFormat),
	}

	if req.Temperature > 0 {
		t := req.Temperature
		rr.Temperature = &t
	}
	if req.MaxTokens > 0 {
		m := req.MaxTokens
		rr.MaxOutputTokens = &m
	}

	store := false
	rr.Store = &store
	if req.Thinking != nil {
		reasoning := &responsesReasoning{Effort: reasoningEffort(req.Thinking)}
		if req.Thinking.VisibleThoughtsEnabled() {
			reasoning.Summary = "auto"
		}
		if reasoning.Effort != "" || reasoning.Summary != "" {
			rr.Reasoning = reasoning
			rr.Include = []string{"reasoning.encrypted_content"}
		}
	}

	return rr
}

func (p *Provider) convertResponsesOutput(resp *responsesResponse, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	out := &agentcore.ProviderResponse{}

	if resp.Usage != nil {
		out.Usage = agentcore.TokenUsage{
			PromptTokens:     resp.Usage.InputTokens,
			CompletionTokens: resp.Usage.OutputTokens,
			TotalTokens:      resp.Usage.TotalTokens,
			CacheReadTokens:  resp.Usage.InputTokensDetails.CachedTokens,
			CacheWriteTokens: resp.Usage.InputTokensDetails.CacheWriteTokens,
		}
	}

	for _, item := range resp.Output {
		switch item.Type {
		case "reasoning":
			summary := reasoningSummaryText(item.Summary)
			if summary != "" || item.EncryptedContent != "" {
				out.Blocks = append(out.Blocks, agentcore.ContentBlock{
					Kind:      agentcore.BlockKindThinking,
					Text:      summary,
					Signature: item.EncryptedContent,
					ItemID:    item.ID,
				})
			}
		case "message":
			for _, c := range item.Content {
				if c.Type == "output_text" {
					out.Content += c.Text
					out.Blocks = append(out.Blocks, agentcore.ContentBlock{
						Kind: agentcore.BlockKindText,
						Text: c.Text,
					})
				}
			}
		case "function_call":
			out.ToolCalls = append(out.ToolCalls, agentcore.ToolCall{
				ID:        item.CallID,
				Name:      item.Name,
				Arguments: item.Arguments,
			})
			out.Blocks = append(out.Blocks, agentcore.ContentBlock{
				Kind:       agentcore.BlockKindToolCall,
				ToolCallID: item.CallID,
				Name:       item.Name,
				Arguments:  item.Arguments,
			})
		}
	}

	out.FinishReason = responsesFinishReason(resp, len(out.ToolCalls) > 0)
	out.Structured = agentcore.ExtractStructuredContent(out.Content, req.ResponseFormat)
	return out, nil
}
