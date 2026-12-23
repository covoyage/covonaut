package bedrock

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/covoyage/covonaut/pkg/util"
	"hash/crc32"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/covoyage/covonaut/agentcore"
)

const maxEventStreamFrameSize = 16 << 20 // 16 MiB

// Config holds Bedrock-specific configuration.
type Config struct {
	AccessKey    string
	SecretKey    string
	SessionToken string
	Region       string
	Client       *http.Client
}

// New creates a Bedrock Converse API provider.
func New(cfg Config) (agentcore.Provider, error) {
	if cfg.Region == "" {
		return nil, fmt.Errorf("bedrock: region is required")
	}
	if cfg.AccessKey == "" {
		return nil, fmt.Errorf("bedrock: AWS credentials required")
	}
	client := cfg.Client
	if client == nil {
		client = util.NewStreamHTTPClient(60 * time.Second)
	}
	return &bedrockProvider{
		accessKey:    cfg.AccessKey,
		secretKey:    cfg.SecretKey,
		sessionToken: cfg.SessionToken,
		region:       cfg.Region,
		client:       client,
	}, nil
}

type bedrockProvider struct {
	accessKey, secretKey, sessionToken, region string
	client                                     *http.Client
}

func (p *bedrockProvider) Complete(ctx context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return p.converse(ctx, req)
}

func (p *bedrockProvider) Stream(ctx context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	return p.converseStream(ctx, req)
}

func (p *bedrockProvider) Close() error { return nil }

// ---- Converse (non-streaming) ----

type converseResponse struct {
	Output struct {
		Message struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	} `json:"output"`
	StopReason string        `json:"stopReason"`
	Usage      converseUsage `json:"usage"`
}

type converseUsage struct {
	InputTokens      int64 `json:"inputTokens"`
	OutputTokens     int64 `json:"outputTokens"`
	TotalTokens      int64 `json:"totalTokens"`
	CacheReadTokens  int64 `json:"cacheReadInputTokens"`
	CacheWriteTokens int64 `json:"cacheWriteInputTokens"`
}

func (u converseUsage) tokenUsage() agentcore.TokenUsage {
	prompt := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
	total := u.TotalTokens
	if sum := prompt + u.OutputTokens; sum > total {
		total = sum
	}
	return agentcore.TokenUsage{
		PromptTokens:     prompt,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      total,
		CacheReadTokens:  u.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens,
	}
}

func normalizeStopReason(raw string) string {
	switch raw {
	case "end_turn", "stop_sequence":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "content_filtered", "guardrail_intervened":
		return "content_filter"
	default:
		return raw
	}
}

func (p *bedrockProvider) converse(ctx context.Context, req *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	body, err := buildBody(req)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com/model/%s/converse", p.region, awsEncode(req.Model))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create http request: %w", err)
	}
	resp, err := signedDo(httpReq, body, p.accessKey, p.secretKey, p.sessionToken, p.region, p.client)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, agentcore.NewHTTPProviderFailure("bedrock", resp.StatusCode, b, resp.Header)
	}
	var cr converseResponse
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	content, blocks, toolCalls := extractResponseFull(cr.Output.Message.Content)
	return &agentcore.ProviderResponse{
		Content:      content,
		Blocks:       blocks,
		ToolCalls:    toolCalls,
		Usage:        cr.Usage.tokenUsage(),
		FinishReason: normalizeStopReason(cr.StopReason),
	}, nil
}

// ---- Converse Stream (AWS binary EventStream) ----

type eventStreamFrame struct {
	headers map[string]string
	payload []byte
}

func readEventStreamFrame(r io.Reader) (eventStreamFrame, error) {
	var prelude [12]byte
	if _, err := io.ReadFull(r, prelude[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return eventStreamFrame{}, io.EOF
		}
		return eventStreamFrame{}, fmt.Errorf("read eventstream prelude: %w", err)
	}
	totalLen := binary.BigEndian.Uint32(prelude[0:4])
	headersLen := binary.BigEndian.Uint32(prelude[4:8])
	preludeCRC := binary.BigEndian.Uint32(prelude[8:12])

	if totalLen < 16 || totalLen > maxEventStreamFrameSize {
		return eventStreamFrame{}, fmt.Errorf("invalid eventstream frame length: %d", totalLen)
	}
	if headersLen > totalLen-16 {
		return eventStreamFrame{}, fmt.Errorf("invalid eventstream headers length: %d (total %d)", headersLen, totalLen)
	}
	if got := crc32.ChecksumIEEE(prelude[0:8]); got != preludeCRC {
		return eventStreamFrame{}, fmt.Errorf("eventstream prelude crc mismatch: got %#x want %#x", got, preludeCRC)
	}

	rest := make([]byte, totalLen-12)
	if _, err := io.ReadFull(r, rest); err != nil {
		return eventStreamFrame{}, fmt.Errorf("read eventstream frame body: %w", err)
	}

	msgCRC := binary.BigEndian.Uint32(rest[len(rest)-4:])
	h := crc32.NewIEEE()
	_, _ = h.Write(prelude[:])
	_, _ = h.Write(rest[:len(rest)-4])
	if got := h.Sum32(); got != msgCRC {
		return eventStreamFrame{}, fmt.Errorf("eventstream message crc mismatch: got %#x want %#x", got, msgCRC)
	}

	headers, err := parseEventStreamHeaders(rest[:headersLen])
	if err != nil {
		return eventStreamFrame{}, err
	}
	payloadEnd := uint32(len(rest)) - 4
	payload := append([]byte(nil), rest[headersLen:payloadEnd]...)
	return eventStreamFrame{headers: headers, payload: payload}, nil
}

func parseEventStreamHeaders(raw []byte) (map[string]string, error) {
	headers := make(map[string]string)
	off := 0
	for off < len(raw) {
		nameLen := int(raw[off])
		off++
		if off+nameLen+1 > len(raw) {
			return nil, fmt.Errorf("truncated eventstream header name")
		}
		name := string(raw[off : off+nameLen])
		off += nameLen
		typ := raw[off]
		off++
		switch typ {
		case 0, 1: // bool true / false (no value bytes)
		case 2: // byte
			if off+1 > len(raw) {
				return nil, fmt.Errorf("truncated eventstream header byte value")
			}
			off++
		case 3: // short
			if off+2 > len(raw) {
				return nil, fmt.Errorf("truncated eventstream header short value")
			}
			off += 2
		case 4: // int
			if off+4 > len(raw) {
				return nil, fmt.Errorf("truncated eventstream header int value")
			}
			off += 4
		case 5, 8: // long, timestamp
			if off+8 > len(raw) {
				return nil, fmt.Errorf("truncated eventstream header 8-byte value")
			}
			off += 8
		case 6: // byte array
			if off+2 > len(raw) {
				return nil, fmt.Errorf("truncated eventstream header bytes length")
			}
			n := int(binary.BigEndian.Uint16(raw[off : off+2]))
			off += 2
			if off+n > len(raw) {
				return nil, fmt.Errorf("truncated eventstream header bytes value")
			}
			off += n
		case 7: // string
			if off+2 > len(raw) {
				return nil, fmt.Errorf("truncated eventstream header string length")
			}
			n := int(binary.BigEndian.Uint16(raw[off : off+2]))
			off += 2
			if off+n > len(raw) {
				return nil, fmt.Errorf("truncated eventstream header string value")
			}
			headers[name] = string(raw[off : off+n])
			off += n
		case 9: // uuid
			if off+16 > len(raw) {
				return nil, fmt.Errorf("truncated eventstream header uuid value")
			}
			off += 16
		default:
			return nil, fmt.Errorf("unknown eventstream header value type: %d", typ)
		}
	}
	return headers, nil
}

type eventStartPayload struct {
	ContentBlockIndex int64 `json:"contentBlockIndex"`
	Start             struct {
		ToolUse *struct {
			ToolUseID string `json:"toolUseId"`
			Name      string `json:"name"`
		} `json:"toolUse"`
	} `json:"start"`
}

type eventDeltaPayload struct {
	ContentBlockIndex int64 `json:"contentBlockIndex"`
	Delta             struct {
		Text             string `json:"text"`
		ReasoningContent *struct {
			Text      string `json:"text"`
			Signature string `json:"signature"`
		} `json:"reasoningContent"`
		ToolUse *struct {
			Input string `json:"input"`
		} `json:"toolUse"`
	} `json:"delta"`
}

type eventStopPayload struct {
	ContentBlockIndex int64 `json:"contentBlockIndex"`
}

type eventMessageStopPayload struct {
	StopReason string `json:"stopReason"`
}

type eventMetadataPayload struct {
	Usage converseUsage `json:"usage"`
}

func sendDelta(ctx context.Context, ch chan<- agentcore.StreamDelta, sd agentcore.StreamDelta) bool {
	select {
	case ch <- sd:
		return true
	case <-ctx.Done():
		return false
	}
}

func (p *bedrockProvider) converseStream(ctx context.Context, req *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	body, err := buildBody(req)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com/model/%s/converse-stream", p.region, awsEncode(req.Model))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create http request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/vnd.amazon.eventstream")
	resp, err := signedDo(httpReq, body, p.accessKey, p.secretKey, p.sessionToken, p.region, p.client)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, agentcore.NewHTTPProviderFailure("bedrock stream", resp.StatusCode, b, resp.Header)
	}
	ch := make(chan agentcore.StreamDelta, 10)
	go func() {
		defer resp.Body.Close()
		defer close(ch)

		type toolUseInfo struct {
			id   string
			name string
		}
		activeTools := map[int64]toolUseInfo{}
		var finishReason string
		sentDone := false

		for {
			frame, err := readEventStreamFrame(resp.Body)
			if err != nil {
				if errors.Is(err, io.EOF) {
					if !sentDone && finishReason != "" {
						sendDelta(ctx, ch, agentcore.StreamDelta{Done: true, FinishReason: finishReason})
					}
					return
				}
				sendDelta(ctx, ch, agentcore.StreamDelta{Err: fmt.Errorf("bedrock stream: %w", err)})
				return
			}

			msgType := frame.headers[":message-type"]
			eventType := frame.headers[":event-type"]
			if msgType == "exception" || msgType == "error" {
				label := frame.headers[":exception-type"]
				if label == "" {
					label = frame.headers[":error-code"]
				}
				if label == "" {
					label = eventType
				}
				msg := frame.headers[":error-message"]
				if msg == "" {
					var errObj struct {
						Message string `json:"message"`
					}
					if json.Unmarshal(frame.payload, &errObj) == nil && errObj.Message != "" {
						msg = errObj.Message
					} else {
						msg = strings.TrimSpace(string(frame.payload))
					}
				}
				if label != "" {
					sendDelta(ctx, ch, agentcore.StreamDelta{Err: fmt.Errorf("bedrock stream %s: %s", label, msg)})
				} else {
					sendDelta(ctx, ch, agentcore.StreamDelta{Err: fmt.Errorf("bedrock stream error: %s", msg)})
				}
				return
			}

			switch eventType {
			case "contentBlockStart":
				var ev eventStartPayload
				if err := json.Unmarshal(frame.payload, &ev); err != nil {
					sendDelta(ctx, ch, agentcore.StreamDelta{Err: fmt.Errorf("bedrock stream decode contentBlockStart: %w", err)})
					return
				}
				if ev.Start.ToolUse != nil {
					tu := toolUseInfo{id: ev.Start.ToolUse.ToolUseID, name: ev.Start.ToolUse.Name}
					activeTools[ev.ContentBlockIndex] = tu
					sd := agentcore.StreamDelta{
						ToolCalls: []agentcore.ToolCallDelta{{
							Index: ev.ContentBlockIndex,
							ID:    tu.id,
							Name:  tu.name,
						}},
						Blocks: []agentcore.ContentBlock{{
							Kind:       agentcore.BlockKindToolCall,
							ToolCallID: tu.id,
							Name:       tu.name,
						}},
					}
					if !sendDelta(ctx, ch, sd) {
						return
					}
				}

			case "contentBlockDelta":
				var ev eventDeltaPayload
				if err := json.Unmarshal(frame.payload, &ev); err != nil {
					sendDelta(ctx, ch, agentcore.StreamDelta{Err: fmt.Errorf("bedrock stream decode contentBlockDelta: %w", err)})
					return
				}
				var sd agentcore.StreamDelta
				if ev.Delta.ReasoningContent != nil && (ev.Delta.ReasoningContent.Text != "" || ev.Delta.ReasoningContent.Signature != "") {
					sd.Blocks = append(sd.Blocks, agentcore.ContentBlock{
						Kind:      agentcore.BlockKindThinking,
						Text:      ev.Delta.ReasoningContent.Text,
						Signature: ev.Delta.ReasoningContent.Signature,
					})
				}
				if ev.Delta.Text != "" {
					sd.Content = ev.Delta.Text
					sd.Blocks = append(sd.Blocks, agentcore.ContentBlock{
						Kind: agentcore.BlockKindText,
						Text: ev.Delta.Text,
					})
				}
				if ev.Delta.ToolUse != nil && ev.Delta.ToolUse.Input != "" {
					tu := activeTools[ev.ContentBlockIndex]
					sd.ToolCalls = append(sd.ToolCalls, agentcore.ToolCallDelta{
						Index:     ev.ContentBlockIndex,
						ID:        tu.id,
						Name:      tu.name,
						Arguments: ev.Delta.ToolUse.Input,
					})
					sd.Blocks = append(sd.Blocks, agentcore.ContentBlock{
						Kind:       agentcore.BlockKindToolCall,
						ToolCallID: tu.id,
						Name:       tu.name,
						Arguments:  ev.Delta.ToolUse.Input,
					})
				}
				if sd.Content != "" || len(sd.Blocks) > 0 || len(sd.ToolCalls) > 0 {
					if !sendDelta(ctx, ch, sd) {
						return
					}
				}

			case "contentBlockStop":
				var ev eventStopPayload
				if json.Unmarshal(frame.payload, &ev) == nil {
					delete(activeTools, ev.ContentBlockIndex)
				}

			case "messageStop":
				var ev eventMessageStopPayload
				if err := json.Unmarshal(frame.payload, &ev); err != nil {
					sendDelta(ctx, ch, agentcore.StreamDelta{Err: fmt.Errorf("bedrock stream decode messageStop: %w", err)})
					return
				}
				finishReason = normalizeStopReason(ev.StopReason)

			case "metadata":
				var ev eventMetadataPayload
				if err := json.Unmarshal(frame.payload, &ev); err != nil {
					sendDelta(ctx, ch, agentcore.StreamDelta{Err: fmt.Errorf("bedrock stream decode metadata: %w", err)})
					return
				}
				usage := ev.Usage.tokenUsage()
				sentDone = true
				if !sendDelta(ctx, ch, agentcore.StreamDelta{
					Done:         true,
					FinishReason: finishReason,
					Usage:        &usage,
				}) {
					return
				}
			}
		}
	}()
	return ch, nil
}

// ---- Request building ----

func buildBody(req *agentcore.ProviderRequest) ([]byte, error) {
	msgs, system := convertMessages(req.Messages)
	body := map[string]any{"messages": msgs}
	if len(system) > 0 {
		body["system"] = system
	}
	if ic := buildInferenceConfig(req); len(ic) > 0 {
		body["inferenceConfig"] = ic
	}
	return json.Marshal(body)
}

func convertMessages(msgs []agentcore.Message) (converseMsgs []map[string]any, system []map[string]any) {
	for _, msg := range msgs {
		if msg.Role == agentcore.RoleSystem && msg.Content != "" {
			system = append(system, map[string]any{"text": msg.Content})
			continue
		}
		role := "user"
		if msg.Role == agentcore.RoleAssistant {
			role = "assistant"
		}
		converseMsgs = append(converseMsgs, map[string]any{
			"role":    role,
			"content": []map[string]any{{"text": msg.Content}},
		})
	}
	return
}

func buildInferenceConfig(req *agentcore.ProviderRequest) map[string]any {
	ic := map[string]any{}
	if req.MaxTokens > 0 {
		ic["maxTokens"] = req.MaxTokens
	}
	if req.Temperature > 0 {
		ic["temperature"] = req.Temperature
	}
	return ic
}

// ---- Response extraction ----

type contentBlock struct {
	Text             string `json:"text"`
	ReasoningContent *struct {
		Text      string `json:"text"`
		Signature string `json:"signature"`
	} `json:"reasoningContent"`
	ToolUse *struct {
		ToolUseID string          `json:"toolUseId"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
	} `json:"toolUse"`
}

func extractResponse(raw json.RawMessage) (text string, blocks []agentcore.ContentBlock) {
	text, blocks, _ = extractResponseFull(raw)
	return text, blocks
}

func extractResponseFull(raw json.RawMessage) (text string, blocks []agentcore.ContentBlock, toolCalls []agentcore.ToolCall) {
	if len(raw) == 0 {
		return
	}
	var cbs []contentBlock
	if json.Unmarshal(raw, &cbs) != nil {
		return
	}
	hasNonText := false
	for _, b := range cbs {
		if (b.ReasoningContent != nil && (b.ReasoningContent.Text != "" || b.ReasoningContent.Signature != "")) || b.ToolUse != nil {
			hasNonText = true
			break
		}
	}
	var parts []string
	for _, b := range cbs {
		if b.ReasoningContent != nil && (b.ReasoningContent.Text != "" || b.ReasoningContent.Signature != "") {
			blocks = append(blocks, agentcore.ContentBlock{
				Kind:      agentcore.BlockKindThinking,
				Text:      b.ReasoningContent.Text,
				Signature: b.ReasoningContent.Signature,
			})
		}
		if b.Text != "" {
			parts = append(parts, b.Text)
			if hasNonText {
				blocks = append(blocks, agentcore.ContentBlock{
					Kind: agentcore.BlockKindText,
					Text: b.Text,
				})
			}
		}
		if b.ToolUse != nil {
			args := string(b.ToolUse.Input)
			if args == "" {
				args = "{}"
			}
			toolCalls = append(toolCalls, agentcore.ToolCall{
				ID:        b.ToolUse.ToolUseID,
				Name:      b.ToolUse.Name,
				Arguments: args,
			})
			blocks = append(blocks, agentcore.ContentBlock{
				Kind:       agentcore.BlockKindToolCall,
				ToolCallID: b.ToolUse.ToolUseID,
				Name:       b.ToolUse.Name,
				Arguments:  args,
			})
		}
	}
	text = strings.Join(parts, "")
	return
}

var _ agentcore.Provider = (*bedrockProvider)(nil)
