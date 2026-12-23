package anthropic

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestProviderComplete_UsesStructuredOutputInstruction(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"msg_123",
			"content":[{"type":"text","text":"{\"answer\":\"ok\"}"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":4,"output_tokens":3}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})

	resp, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model: "claude-sonnet",
		Messages: []agentcore.Message{
			{Role: agentcore.RoleUser, Content: "return json"},
		},
		ResponseFormat: agentcore.NewJSONSchemaResponseFormat("answer", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"answer": map[string]any{"type": "string"},
			},
			"required": []string{"answer"},
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Structured) != `{"answer":"ok"}` {
		t.Fatalf("structured = %s", string(resp.Structured))
	}

	system, _ := gotBody["system"].(string)
	if !strings.Contains(system, "JSON Schema") {
		t.Fatalf("expected structured instruction in system prompt, got %q", system)
	}
}

func TestProviderCacheUsage(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "complete"
		if streaming {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":4,\"cache_read_input_tokens\":10,\"cache_creation_input_tokens\":6}}}\n\nevent: message_delta\ndata: {\"usage\":{\"output_tokens\":3}}\n\nevent: message_stop\ndata: {}\n\n"))
					return
				}
				_, _ = w.Write([]byte(`{"content":[],"usage":{"input_tokens":4,"output_tokens":3,"cache_read_input_tokens":10,"cache_creation_input_tokens":6}}`))
			}))
			defer srv.Close()
			provider := New(Config{APIKey: "test", BaseURL: srv.URL, Client: srv.Client()})
			req := &agentcore.ProviderRequest{Model: "test"}
			var usage agentcore.TokenUsage
			if streaming {
				stream, err := provider.Stream(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				for delta := range stream {
					if delta.Err != nil {
						t.Fatal(delta.Err)
					}
					if delta.Usage != nil {
						usage.Merge(*delta.Usage)
					}
				}
			} else {
				resp, err := provider.Complete(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				usage = resp.Usage
			}
			want := agentcore.TokenUsage{PromptTokens: 20, CompletionTokens: 3, TotalTokens: 23, CacheReadTokens: 10, CacheWriteTokens: 6}
			if usage != want {
				t.Fatalf("usage=%#v, want %#v", usage, want)
			}
		})
	}
}

func TestProviderComplete_SendsImageBlocks(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"msg_456",
			"content":[{"type":"text","text":"cat"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":4,"output_tokens":1}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model: "claude-sonnet",
		Messages: []agentcore.Message{
			{
				Role:    agentcore.RoleUser,
				Content: "describe this",
				Blocks: []agentcore.ContentBlock{{
					Kind:      agentcore.BlockKindImage,
					URL:       "data:image/png;base64,aGVsbG8=",
					MediaType: "image/png",
				}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	msgs, ok := gotBody["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("messages = %#v", gotBody["messages"])
	}
	msg, ok := msgs[0].(map[string]any)
	if !ok {
		t.Fatalf("message = %#v", msgs[0])
	}
	blocks, ok := msg["content"].([]any)
	if !ok || len(blocks) != 2 {
		t.Fatalf("content = %#v", msg["content"])
	}
	imageBlock, ok := blocks[1].(map[string]any)
	if !ok {
		t.Fatalf("image block = %#v", blocks[1])
	}
	if imageBlock["type"] != "image" {
		t.Fatalf("type = %#v", imageBlock["type"])
	}
	source, ok := imageBlock["source"].(map[string]any)
	if !ok {
		t.Fatalf("source = %#v", imageBlock["source"])
	}
	if source["type"] != "base64" {
		t.Fatalf("source.type = %#v", source["type"])
	}
	if source["media_type"] != "image/png" {
		t.Fatalf("source.media_type = %#v", source["media_type"])
	}
	if source["data"] != "aGVsbG8=" {
		t.Fatalf("source.data = %#v", source["data"])
	}
}

func TestProviderComplete_SendsThinkingConfig(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"msg_777",
			"content":[{"type":"text","text":"ok"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":4,"output_tokens":1}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model: "claude-sonnet",
		Messages: []agentcore.Message{
			{Role: agentcore.RoleUser, Content: "think first"},
		},
		Thinking: &agentcore.ThinkingConfig{
			IncludeThoughts: true,
			Display:         agentcore.ThinkingDisplaySummarized,
			Effort:          agentcore.ThinkingEffortHigh,
			Budget:          4096,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	cfg, ok := gotBody["thinking"].(map[string]any)
	if !ok {
		t.Fatalf("thinking = %#v", gotBody["thinking"])
	}
	if cfg["type"] != "adaptive" {
		t.Fatalf("type = %#v", cfg["type"])
	}
	if cfg["display"] != "summarized" {
		t.Fatalf("display = %#v", cfg["display"])
	}
	if cfg["effort"] != "high" {
		t.Fatalf("effort = %#v", cfg["effort"])
	}
}

func TestProviderComplete_PreservesThinkingAndToolCallBlocks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"msg_789",
			"content":[
				{"type":"thinking","thinking":"let me reason","signature":"sig_1"},
				{"type":"text","text":"final answer"},
				{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"tokyo"}}
			],
			"stop_reason":"tool_use",
			"usage":{"input_tokens":4,"output_tokens":3}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})

	resp, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "claude-sonnet",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "do it"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "final answer" {
		t.Fatalf("content = %q", resp.Content)
	}
	if len(resp.Blocks) != 3 {
		t.Fatalf("blocks len = %d", len(resp.Blocks))
	}
	if resp.Blocks[0].Kind != agentcore.BlockKindThinking || resp.Blocks[0].Signature != "sig_1" {
		t.Fatalf("thinking block = %#v", resp.Blocks[0])
	}
	if resp.Blocks[1].Kind != agentcore.BlockKindText || resp.Blocks[1].Text != "final answer" {
		t.Fatalf("text block = %#v", resp.Blocks[1])
	}
	if resp.Blocks[2].Kind != agentcore.BlockKindToolCall || resp.Blocks[2].Name != "lookup" {
		t.Fatalf("tool block = %#v", resp.Blocks[2])
	}
}

func TestProviderStream_EmitsThinkingBlocks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(strings.Join([]string{
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"let me reason"}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_1"}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"final answer"}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"tokyo\"}"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","usage":{"input_tokens":4,"output_tokens":3}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
		}, "\n")))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})

	ch, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{
		Model:    "claude-sonnet",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "do it"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var content strings.Builder
	var blocks []agentcore.ContentBlock
	var args string
	for delta := range ch {
		content.WriteString(delta.Content)
		blocks = agentcore.MergeContentBlocks(blocks, delta.Blocks...)
		for _, tc := range delta.ToolCalls {
			args += tc.Arguments
		}
	}

	if content.String() != "final answer" {
		t.Fatalf("content = %q", content.String())
	}
	if len(blocks) != 3 {
		t.Fatalf("blocks len = %d", len(blocks))
	}
	if blocks[0].Kind != agentcore.BlockKindThinking || blocks[0].Signature != "sig_1" {
		t.Fatalf("thinking block = %#v", blocks[0])
	}
	if blocks[1].Kind != agentcore.BlockKindText || blocks[1].Text != "final answer" {
		t.Fatalf("text block = %#v", blocks[1])
	}
	if blocks[2].Kind != agentcore.BlockKindToolCall || blocks[2].Arguments != `{"q":"tokyo"}` {
		t.Fatalf("tool block = %#v", blocks[2])
	}
	if args != `{"q":"tokyo"}` {
		t.Fatalf("tool args = %q", args)
	}
}

func TestProviderComplete_MergesExtraHeaders(t *testing.T) {
	var gotHeaders http.Header

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"msg_123",
			"content":[{"type":"text","text":"ok"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":4,"output_tokens":3}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Client:  srv.Client(),
		ExtraHeaders: map[string]string{
			"User-Agent": "covo-agent/0.0.1",
			"X-App-Name": "covo-agent",
			"x-api-key":  "overridden", // ExtraHeaders take precedence over defaults
		},
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "claude-sonnet",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	if gotHeaders.Get("User-Agent") != "covo-agent/0.0.1" {
		t.Fatalf("User-Agent = %q", gotHeaders.Get("User-Agent"))
	}
	if gotHeaders.Get("X-App-Name") != "covo-agent" {
		t.Fatalf("X-App-Name = %q", gotHeaders.Get("X-App-Name"))
	}
	if gotHeaders.Get("x-api-key") != "overridden" {
		t.Fatalf("x-api-key = %q (ExtraHeaders should override defaults)", gotHeaders.Get("x-api-key"))
	}
}

func TestConvertMessages_MultiSystemCachingAndToolDefaults(t *testing.T) {
	cc := &agentcore.CacheControlMarker{Type: "ephemeral"}
	sys, msgs := ConvertMessagesWithSystem([]agentcore.Message{
		{Role: agentcore.RoleSystem, Content: "sys1", CacheControl: cc},
		{Role: agentcore.RoleSystem, Content: "sys2"},
		{
			Role:         agentcore.RoleUser,
			Content:      "first",
			Blocks:       []agentcore.ContentBlock{{Kind: agentcore.BlockKindText, Text: "second"}},
			CacheControl: cc,
		},
		{Role: agentcore.RoleAssistant}, // empty assistant message should be skipped
		{
			Role:         agentcore.RoleAssistant,
			ToolCalls:    []agentcore.ToolCall{{ID: "t1", Name: "fn", Arguments: ""}},
			CacheControl: cc,
		},
		{Role: agentcore.RoleTool, ToolCallID: "t1", Content: "res1", CacheControl: cc},
		{Role: agentcore.RoleUser, Content: "extra", CacheControl: cc}, // 5th breakpoint must be capped
	}, "")

	sysBlocks, ok := sys.([]SystemBlock)
	if !ok || len(sysBlocks) != 2 || sysBlocks[0].CacheControl == nil || sysBlocks[1].CacheControl != nil {
		t.Fatalf("sysBlocks = %#v", sys)
	}
	if len(msgs) != 4 {
		t.Fatalf("expected empty assistant skipped (4 msgs), got %d: %#v", len(msgs), msgs)
	}
	// User message has 2 blocks; only the last block gets cache_control.
	if msgs[0].Content[0].CacheControl != nil || msgs[0].Content[1].CacheControl == nil {
		t.Fatalf("expected cache_control only on last user block, got %#v", msgs[0].Content)
	}
	// tool_use with empty args must marshal input: {}.
	raw, err := json.Marshal(msgs[1])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"input":{}`) {
		t.Fatalf("expected empty input object in tool_use, got %s", raw)
	}
	// Tool result got 4th breakpoint; 5th on trailing user message was capped.
	if msgs[2].Content[0].CacheControl == nil {
		t.Fatalf("expected cache_control on tool_result, got %#v", msgs[2].Content[0])
	}
	if msgs[3].Content[0].CacheControl != nil {
		t.Fatalf("expected breakpoint cap at 4, got %#v", msgs[3].Content[0])
	}

	// Without system CacheControl, system joins with \n\n as a plain string.
	joined, _ := ConvertMessagesWithSystem([]agentcore.Message{
		{Role: agentcore.RoleSystem, Content: "a"},
		{Role: agentcore.RoleSystem, Content: "b"},
	}, "c")
	if joined != "a\n\nb\n\nc" {
		t.Fatalf("joined = %#v", joined)
	}
}

func TestProvider_FinishReasonTemperatureAndStreamErrors(t *testing.T) {
	var gotBody map[string]any
	var gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		defer r.Body.Close()
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"hi"}],"stop_reason":"max_tokens","usage":{"input_tokens":2,"output_tokens":3}}`))
	}))
	defer srv.Close()

	p := New(Config{
		APIKey:       "k",
		BaseURL:      srv.URL,
		Client:       srv.Client(),
		ExtraHeaders: map[string]string{"content-type": "text/plain"},
	})
	resp, err := p.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:       "claude-sonnet",
		Temperature: 0.5,
		Thinking:    &agentcore.ThinkingConfig{Effort: agentcore.ThinkingEffortLow},
		Messages:    []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.FinishReason != "length" {
		t.Fatalf("FinishReason = %q, want length", resp.FinishReason)
	}
	if _, hasTemp := gotBody["temperature"]; hasTemp {
		t.Fatalf("non-1.0 temperature must be omitted with thinking: %#v", gotBody)
	}
	if gotCT != "application/json" {
		t.Fatalf("Content-Type overridden to %q", gotCT)
	}

	// Stream: input_json_delta carries ToolCallID/Name, message_delta with OutputTokens==0 emits usage & FinishReason.
	streamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(strings.Join([]string{
			`event: message_start`,
			`data: {"message":{"usage":{"input_tokens":5}}}`,
			``,
			`event: content_block_start`,
			`data: {"index":0,"content_block":{"type":"tool_use","id":"tu_9","name":"calc"}}`,
			``,
			`event: content_block_delta`,
			`data: {"index":0,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}`,
			``,
			`event: message_delta`,
			`data: {"delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":0}}`,
			``,
			`event: message_stop`,
			`data: {}`,
			``,
		}, "\n")))
	}))
	defer streamSrv.Close()

	ps := New(Config{APIKey: "k", BaseURL: streamSrv.URL, Client: streamSrv.Client()})
	ch, err := ps.Stream(context.Background(), &agentcore.ProviderRequest{Model: "claude-sonnet"})
	if err != nil {
		t.Fatal(err)
	}
	var blocks []agentcore.ContentBlock
	var finishReason string
	var usageEvents int
	for sd := range ch {
		if sd.Err != nil {
			t.Fatal(sd.Err)
		}
		blocks = agentcore.MergeContentBlocks(blocks, sd.Blocks...)
		if sd.FinishReason != "" {
			finishReason = sd.FinishReason
		}
		if sd.Usage != nil {
			usageEvents++
		}
	}
	if len(blocks) != 1 || blocks[0].ToolCallID != "tu_9" || blocks[0].Name != "calc" || blocks[0].Arguments != `{"x":1}` {
		t.Fatalf("blocks = %+v", blocks)
	}
	if finishReason != "tool_calls" || usageEvents != 2 {
		t.Fatalf("finishReason=%q usageEvents=%d", finishReason, usageEvents)
	}

	// Mid-stream event: error.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: error\ndata: {\"error\":{\"type\":\"overloaded_error\",\"message\":\"down\"}}\n\n"))
	}))
	defer errSrv.Close()
	pe := New(Config{APIKey: "k", BaseURL: errSrv.URL, Client: errSrv.Client()})
	chErr, err := pe.Stream(context.Background(), &agentcore.ProviderRequest{Model: "claude-sonnet"})
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	for sd := range chErr {
		if sd.Err != nil {
			gotErr = sd.Err
		}
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "down") {
		t.Fatalf("gotErr = %v", gotErr)
	}
}

func TestParseDataURL_CaseInsensitiveAndStripsParams(t *testing.T) {
	data, mime, ok := ParseDataURL("DATA:image/png;charset=utf-8;BASE64,aGVsbG8=", "")
	if !ok {
		t.Fatal("expected ok=true")
	}
	if mime != "image/png" || data != "aGVsbG8=" {
		t.Fatalf("got mime=%q data=%q", mime, data)
	}
}
