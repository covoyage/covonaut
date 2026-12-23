package chatcompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestProviderStream_NormalizesCumulativeSnapshots(t *testing.T) {
	const first = "Let me inspect the runtime resolve flow carefully."
	const second = first + " Next I will check the sentinel mechanism."

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ordinary \"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"stream\",\"reasoning_content\":\"" + first + "\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"" + second + "\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	provider := New(Config{APIKey: "test-key", BaseURL: srv.URL, Client: srv.Client()})
	ch, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{
		Model:    "test-model",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "inspect"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var content strings.Builder
	var reasoning strings.Builder
	for delta := range ch {
		content.WriteString(delta.Content)
		for _, block := range delta.Blocks {
			if block.Kind == agentcore.BlockKindThinking {
				reasoning.WriteString(block.Text)
			}
		}
	}

	if got := content.String(); got != "ordinary stream" {
		t.Fatalf("content = %q", got)
	}
	if got := reasoning.String(); got != second {
		t.Fatalf("reasoning = %q, want one cumulative snapshot %q", got, second)
	}
}

func TestChatCacheUsage(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			payload := `{"choices":[{"message":{"role":"assistant","content":"ok"},"delta":{"content":"ok"}}],"usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23,"prompt_tokens_details":{"cached_tokens":10,"cache_write_tokens":4}}}`
			if streaming {
				payload = "data: " + payload + "\n\ndata: [DONE]\n\n"
			}
			_, _ = w.Write([]byte(payload))
		}))
		provider := New(Config{APIKey: "test", BaseURL: srv.URL, Client: srv.Client()})
		var usage agentcore.TokenUsage
		if streaming {
			stream, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{Model: "test"})
			if err != nil {
				t.Fatal(err)
			}
			for delta := range stream {
				if delta.Usage != nil {
					usage.Merge(*delta.Usage)
				}
			}
		} else {
			resp, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{Model: "test"})
			if err != nil {
				t.Fatal(err)
			}
			usage = resp.Usage
		}
		srv.Close()
		if usage.CacheReadTokens != 10 || usage.CacheWriteTokens != 4 || usage.TotalTokens != 23 {
			t.Fatalf("streaming=%t usage=%#v", streaming, usage)
		}
	}
}

func TestProviderStream_DropsMirroredReasoningContent(t *testing.T) {
	const narration = "Let me inspect the two relevant files."
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"" + narration + "\",\"reasoning_content\":\"" + narration + "\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	provider := New(Config{APIKey: "test-key", BaseURL: srv.URL, Client: srv.Client()})
	ch, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{
		Model:    "test-model",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "inspect"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var content strings.Builder
	var thinkingBlocks int
	for delta := range ch {
		content.WriteString(delta.Content)
		for _, block := range delta.Blocks {
			if block.Kind == agentcore.BlockKindThinking && block.Text != "" {
				thinkingBlocks++
			}
		}
	}
	if got := content.String(); got != narration {
		t.Fatalf("content = %q", got)
	}
	if thinkingBlocks != 0 {
		t.Fatalf("mirrored reasoning blocks = %d", thinkingBlocks)
	}
}

func TestProviderComplete_SendsStructuredOutputRequest(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_123",
			"choices":[{"message":{"role":"assistant","content":"{\"answer\":\"ok\"}"}}],
			"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})

	resp, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model: "gpt-5.6",
		Messages: []agentcore.Message{
			{Role: agentcore.RoleUser, Content: "return json"},
		},
		ResponseFormat: &agentcore.ResponseFormat{
			Type: agentcore.ResponseFormatJSONSchema,
			JSONSchema: &agentcore.ResponseFormatJSONSchemaConfig{
				Name: "answer",
				Schema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"answer": map[string]any{"type": "string"},
					},
					"required": []string{"answer"},
				},
				Strict: true,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Structured) != `{"answer":"ok"}` {
		t.Fatalf("structured = %s", string(resp.Structured))
	}
	if len(resp.Blocks) != 1 || resp.Blocks[0].Kind != agentcore.BlockKindText {
		t.Fatalf("blocks = %#v", resp.Blocks)
	}

	rf, ok := gotBody["response_format"].(map[string]any)
	if !ok {
		t.Fatalf("missing response_format: %#v", gotBody)
	}
	if rf["type"] != string(agentcore.ResponseFormatJSONSchema) {
		t.Fatalf("type = %#v", rf["type"])
	}
	jsonSchema, ok := rf["json_schema"].(map[string]any)
	if !ok {
		t.Fatalf("missing json_schema: %#v", rf)
	}
	if jsonSchema["name"] != "answer" {
		t.Fatalf("name = %#v", jsonSchema["name"])
	}
}

func TestProviderComplete_SendsImageBlocksAsMultipartContent(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_456",
			"choices":[{"message":{"role":"assistant","content":"looks good"}}],
			"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model: "gpt-5.6",
		Messages: []agentcore.Message{
			{
				Role:    agentcore.RoleUser,
				Content: "describe this",
				Blocks: []agentcore.ContentBlock{
					{Kind: agentcore.BlockKindImage, URL: "https://example.com/cat.png", Detail: "high"},
				},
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
	parts, ok := msg["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("content = %#v", msg["content"])
	}
	imagePart, ok := parts[1].(map[string]any)
	if !ok {
		t.Fatalf("image part = %#v", parts[1])
	}
	if imagePart["type"] != "image_url" {
		t.Fatalf("type = %#v", imagePart["type"])
	}
	imageURL, ok := imagePart["image_url"].(map[string]any)
	if !ok {
		t.Fatalf("image_url = %#v", imagePart["image_url"])
	}
	if imageURL["url"] != "https://example.com/cat.png" {
		t.Fatalf("url = %#v", imageURL["url"])
	}
	if imageURL["detail"] != "high" {
		t.Fatalf("detail = %#v", imageURL["detail"])
	}
}

func TestProviderComplete_PreservesToolCallBlocks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_789",
			"choices":[{
				"message":{
					"role":"assistant",
					"content":"",
					"tool_calls":[
						{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"tokyo\"}"}}
					]
				}
			}],
			"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})

	resp, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "gpt-5.6",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "call a tool"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Blocks) != 1 {
		t.Fatalf("blocks len = %d", len(resp.Blocks))
	}
	if resp.Blocks[0].Kind != agentcore.BlockKindToolCall {
		t.Fatalf("block kind = %q", resp.Blocks[0].Kind)
	}
	if resp.Blocks[0].ToolCallID != "call_1" || resp.Blocks[0].Name != "lookup" {
		t.Fatalf("block = %#v", resp.Blocks[0])
	}
}

func TestProviderComplete_EndpointPathOverride(t *testing.T) {
	var gotPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_ep",
			"choices":[{"message":{"role":"assistant","content":"ok"}}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:       "test-key",
		BaseURL:      srv.URL,
		EndpointPath: "/v1/chat",
		Client:       srv.Client(),
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "test-model",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/chat" {
		t.Fatalf("path = %q, want /v1/chat", gotPath)
	}
}

func TestProviderFinishReasonNormalization(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"model_context_window_exceeded", "length"},
		{"sensitive", "content_filter"},
		{"end", "stop"},
		{"tool_calls", "tool_calls"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Stream bool `json:"stream"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body.Stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(`data: {"id":"1","choices":[{"delta":{"content":"hi"},"finish_reason":"` + tc.raw + `"}]}` + "\n\n" + "data: [DONE]\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"1","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"` + tc.raw + `"}]}`))
			}))
			defer srv.Close()

			provider := New(Config{APIKey: "test-key", BaseURL: srv.URL, Client: srv.Client()})
			resp, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
				Model:    "test-model",
				Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if resp.FinishReason != tc.want {
				t.Fatalf("Complete FinishReason = %q, want %q", resp.FinishReason, tc.want)
			}
			stream, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{
				Model:    "test-model",
				Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var gotStreamReason string
			for delta := range stream {
				if delta.FinishReason != "" {
					gotStreamReason = delta.FinishReason
				}
			}
			if gotStreamReason != tc.want {
				t.Fatalf("Stream FinishReason = %q, want %q", gotStreamReason, tc.want)
			}
		})
	}
}

func TestProviderComplete_ExtraHeaders(t *testing.T) {
	var gotCustom string
	var gotAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCustom = r.Header.Get("X-Custom-Header")
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_hdr",
			"choices":[{"message":{"role":"assistant","content":"ok"}}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		ExtraHeaders: map[string]string{
			"X-Custom-Header": "custom-value",
		},
		Client: srv.Client(),
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "test-model",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotCustom != "custom-value" {
		t.Fatalf("custom header = %q", gotCustom)
	}
	if gotAuth != "Bearer test-key" {
		t.Fatalf("auth = %q", gotAuth)
	}
}

func TestProviderComplete_PrepareMessages(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_pm",
			"choices":[{"message":{"role":"assistant","content":"ok"}}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		PrepareMessages: func(msgs []agentcore.Message) []agentcore.Message {
			out := make([]agentcore.Message, len(msgs))
			copy(out, msgs)
			for i := range out {
				if out[i].Role == agentcore.RoleUser {
					out[i].Content = "[prefix] " + out[i].Content
				}
			}
			return out
		},
		Client: srv.Client(),
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "test-model",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hello"}},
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
	content, ok := msg["content"].(string)
	if !ok {
		t.Fatalf("content = %#v", msg["content"])
	}
	if content != "[prefix] hello" {
		t.Fatalf("content = %q, want [prefix] hello", content)
	}
}

func TestProviderComplete_BuildExtraBody(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_eb",
			"choices":[{"message":{"role":"assistant","content":"ok"}}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		BuildExtraBody: func(req *agentcore.ProviderRequest) map[string]any {
			return map[string]any{
				"reasoning": map[string]any{"effort": "high"},
			}
		},
		Client: srv.Client(),
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "test-model",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "think"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	reasoning, ok := gotBody["reasoning"].(map[string]any)
	if !ok {
		t.Fatalf("missing reasoning: %#v", gotBody)
	}
	if reasoning["effort"] != "high" {
		t.Fatalf("effort = %#v", reasoning["effort"])
	}
}

func TestProviderStream_InterleavedParallelToolCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(strings.Join([]string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c0","type":"function","function":{"name":"f0","arguments":"{\"a\":"}}]}}]}`,
			``,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c1","type":"function","function":{"name":"f1","arguments":"{\"b\":2}"}}]}}]}`,
			``,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
			``,
			`data: [DONE]`,
			``,
		}, "\n")))
	}))
	defer srv.Close()

	provider := New(Config{APIKey: "k", BaseURL: srv.URL, Client: srv.Client()})
	ch, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var blocks []agentcore.ContentBlock
	for sd := range ch {
		if sd.Err != nil {
			t.Fatal(sd.Err)
		}
		blocks = agentcore.MergeContentBlocks(blocks, sd.Blocks...)
	}
	if len(blocks) != 3 {
		t.Fatalf("expected 3 separate tool call blocks for interleaved deltas, got %+v", blocks)
	}
	if blocks[0].ToolCallID != "c0" || blocks[0].Name != "f0" || blocks[0].Arguments != `{"a":` {
		t.Fatalf("blocks[0] = %+v", blocks[0])
	}
	if blocks[1].ToolCallID != "c1" || blocks[1].Name != "f1" || blocks[1].Arguments != `{"b":2}` {
		t.Fatalf("blocks[1] = %+v", blocks[1])
	}
	if blocks[2].ToolCallID != "c0" || blocks[2].Name != "f0" || blocks[2].Arguments != `1}` {
		t.Fatalf("blocks[2] = %+v", blocks[2])
	}
}

func TestToMessages_MovesToolImagesToUserMessage(t *testing.T) {
	msgs := ToMessages([]agentcore.Message{
		{Role: agentcore.RoleAssistant, ToolCalls: []agentcore.ToolCall{{ID: "c1", Name: "shot", Arguments: "{}"}, {ID: "c2", Name: "txt", Arguments: "{}"}}},
		{
			Role:       agentcore.RoleTool,
			ToolCallID: "c1",
			Content:    "captured",
			Blocks:     []agentcore.ContentBlock{{Kind: agentcore.BlockKindImage, URL: "data:image/png;base64,aGVsbG8="}},
		},
		{Role: agentcore.RoleTool, ToolCallID: "c2", Content: "done"},
		{Role: agentcore.RoleUser, Content: "next"},
	})
	if len(msgs) != 5 {
		t.Fatalf("len = %d, want 5: %+v", len(msgs), msgs)
	}
	if msgs[1].Role != "tool" || msgs[1].Content != "captured" {
		t.Fatalf("msgs[1] = %+v", msgs[1])
	}
	if msgs[2].Role != "tool" || msgs[2].Content != "done" {
		t.Fatalf("msgs[2] = %+v", msgs[2])
	}
	if msgs[3].Role != "user" {
		t.Fatalf("msgs[3] = %+v", msgs[3])
	}
	parts, ok := msgs[3].Content.([]chatContentPart)
	if !ok || len(parts) != 1 || parts[0].Type != "image_url" {
		t.Fatalf("msgs[3].Content = %#v", msgs[3].Content)
	}
}

func TestProviderComplete_HeadersAndMidStreamError(t *testing.T) {
	var gotAuth, gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"slow down\"}}\n\n"))
	}))
	defer srv.Close()

	provider := New(Config{
		BaseURL:      srv.URL,
		Client:       srv.Client(),
		ExtraHeaders: map[string]string{"content-type": "text/plain"},
	})
	ch, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	for sd := range ch {
		if sd.Err != nil {
			gotErr = sd.Err
		}
	}
	if gotAuth != "" {
		t.Fatalf("expected empty Authorization header when APIKey is empty, got %q", gotAuth)
	}
	if gotCT != "application/json" {
		t.Fatalf("Content-Type overridden to %q", gotCT)
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "slow down") {
		t.Fatalf("gotErr = %v", gotErr)
	}
}
