package gemini

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestProviderComplete_SendsStructuredOutputConfig(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates":[{"content":{"parts":[{"text":"{\"answer\":\"ok\"}"}]}}],
			"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":3,"totalTokenCount":7,"cachedContentTokenCount":2}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Model:   "gemini-2.5-flash",
		Client:  srv.Client(),
	})

	resp, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model: "gemini-2.5-flash",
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
	if resp.Usage.CacheReadTokens != 2 || resp.Usage.TotalTokens != 7 {
		t.Fatalf("usage=%#v", resp.Usage)
	}

	gc, ok := gotBody["generationConfig"].(map[string]any)
	if !ok {
		t.Fatalf("missing generationConfig: %#v", gotBody)
	}
	if gc["responseMimeType"] != "application/json" {
		t.Fatalf("responseMimeType = %#v", gc["responseMimeType"])
	}
	if _, ok := gc["responseSchema"].(map[string]any); !ok {
		t.Fatalf("missing responseSchema: %#v", gc)
	}
}

func TestProviderComplete_SendsImageBlocksAsInlineData(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates":[{"content":{"parts":[{"text":"cat"}]}}],
			"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":1,"totalTokenCount":5}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Model:   "gemini-2.5-flash",
		Client:  srv.Client(),
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model: "gemini-2.5-flash",
		Messages: []agentcore.Message{
			{
				Role:    agentcore.RoleUser,
				Content: "describe this",
				Blocks: []agentcore.ContentBlock{
					{
						Kind:      agentcore.BlockKindImage,
						URL:       "data:image/png;base64,aGVsbG8=",
						MediaType: "image/png",
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	contents, ok := gotBody["contents"].([]any)
	if !ok || len(contents) != 1 {
		t.Fatalf("contents = %#v", gotBody["contents"])
	}
	content, ok := contents[0].(map[string]any)
	if !ok {
		t.Fatalf("content = %#v", contents[0])
	}
	parts, ok := content["parts"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("parts = %#v", content["parts"])
	}
	inlinePart, ok := parts[1].(map[string]any)
	if !ok {
		t.Fatalf("inline part = %#v", parts[1])
	}
	inlineData, ok := inlinePart["inlineData"].(map[string]any)
	if !ok {
		t.Fatalf("inlineData = %#v", inlinePart)
	}
	if inlineData["mimeType"] != "image/png" {
		t.Fatalf("mimeType = %#v", inlineData["mimeType"])
	}
	if inlineData["data"] != "aGVsbG8=" {
		t.Fatalf("data = %#v", inlineData["data"])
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
			"candidates":[{"content":{"parts":[{"text":"ok"}]}}],
			"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":1,"totalTokenCount":5}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Model:   "gemini-2.5-flash",
		Client:  srv.Client(),
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model: "gemini-2.5-flash",
		Messages: []agentcore.Message{
			{Role: agentcore.RoleUser, Content: "think first"},
		},
		Thinking: &agentcore.ThinkingConfig{
			IncludeThoughts: true,
			Display:         agentcore.ThinkingDisplayOmitted,
			Budget:          -1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	gc, ok := gotBody["generationConfig"].(map[string]any)
	if !ok {
		t.Fatalf("generationConfig = %#v", gotBody["generationConfig"])
	}
	tc, ok := gc["thinkingConfig"].(map[string]any)
	if !ok {
		t.Fatalf("thinkingConfig = %#v", gc["thinkingConfig"])
	}
	if tc["includeThoughts"] != false {
		t.Fatalf("includeThoughts = %#v", tc["includeThoughts"])
	}
	if tc["thinkingBudget"] != float64(-1) {
		t.Fatalf("thinkingBudget = %#v", tc["thinkingBudget"])
	}
}

func TestProviderComplete_PreservesThinkingAndToolCallBlocks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates":[{
				"content":{"parts":[
					{"text":"draft plan","thought":true,"thoughtSignature":"sig_1"},
					{"text":"final answer"},
					{"functionCall":{"name":"lookup","id":"call_1","args":{"q":"tokyo"}}}
				]}
			}],
			"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":3,"totalTokenCount":7}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Model:   "gemini-2.5-flash",
		Client:  srv.Client(),
	})

	resp, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "gemini-2.5-flash",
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
			`data: {"candidates":[{"content":{"parts":[{"text":"draft plan","thought":true,"thoughtSignature":"sig_1"},{"text":"final answer"},{"functionCall":{"name":"lookup","id":"call_1","args":{"q":"tokyo"}}}]}}]}`,
			``,
			`data: {"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":3,"totalTokenCount":7}}`,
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
		Model:   "gemini-2.5-flash",
		Client:  srv.Client(),
	})

	ch, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{
		Model:    "gemini-2.5-flash",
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
			"candidates":[{"content":{"parts":[{"text":"ok"}]}}],
			"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":3,"totalTokenCount":7}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:  "test-key",
		BaseURL: srv.URL,
		Model:   "gemini-2.5-flash",
		Client:  srv.Client(),
		ExtraHeaders: map[string]string{
			"User-Agent": "covo-agent/0.0.1",
		},
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "gemini-2.5-flash",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	if gotHeaders.Get("User-Agent") != "covo-agent/0.0.1" {
		t.Fatalf("User-Agent = %q", gotHeaders.Get("User-Agent"))
	}
}

func TestConvertMessages_MultiSystemToolUserRoleNullAndThoughtSignature(t *testing.T) {
	system, contents := ConvertMessages([]agentcore.Message{
		{Role: agentcore.RoleSystem, Content: "sys1"},
		{Role: agentcore.RoleSystem, Content: "sys2"},
		{Role: agentcore.RoleUser, Content: "u1"},
		{Role: agentcore.RoleUser, Content: "u2"},
		{
			Role: agentcore.RoleAssistant,
			Blocks: []agentcore.ContentBlock{
				{Kind: agentcore.BlockKindThinking, Signature: "thought_sig_only"},
				{Kind: agentcore.BlockKindToolCall, ToolCallID: "c1", Name: "lookup", Signature: "fc_sig"},
			},
			ToolCalls: []agentcore.ToolCall{{ID: "c1", Name: "lookup", Arguments: `{"q":"a"}`}},
		},
		{
			Role:       agentcore.RoleTool,
			ToolCallID: "c1",
			Name:       "lookup",
			Content:    "null",
			Blocks:     []agentcore.ContentBlock{{Kind: agentcore.BlockKindImage, URL: "DATA:image/png;charset=utf-8;BASE64,aGVsbG8="}},
		},
	})
	if system == nil || len(system.Parts) != 1 || system.Parts[0].Text != "sys1\n\nsys2" {
		t.Fatalf("system = %+v", system)
	}
	if len(contents) != 3 {
		t.Fatalf("expected consecutive user messages merged (3 contents), got %d: %+v", len(contents), contents)
	}
	if contents[0].Role != "user" || len(contents[0].Parts) != 2 {
		t.Fatalf("contents[0] = %+v", contents[0])
	}
	if contents[1].Role != "model" || len(contents[1].Parts) != 2 {
		t.Fatalf("contents[1] = %+v", contents[1])
	}
	if !contents[1].Parts[0].Thought || contents[1].Parts[0].ThoughtSignature != "thought_sig_only" {
		t.Fatalf("empty-text thought signature lost: %+v", contents[1].Parts[0])
	}
	if contents[1].Parts[1].FunctionCall == nil || contents[1].Parts[1].ThoughtSignature != "fc_sig" {
		t.Fatalf("functionCall signature lost: %+v", contents[1].Parts[1])
	}
	if contents[2].Role != "user" || len(contents[2].Parts) != 2 {
		t.Fatalf("expected tool role=user with functionResponse + inlineData, got %+v", contents[2])
	}
	fr := contents[2].Parts[0].FunctionResponse
	if fr == nil || fr.Response == nil {
		t.Fatalf("expected non-nil response map for JSON null, got %+v", fr)
	}
	if _, exists := fr.Response["result"]; !exists || fr.Response["result"] != nil {
		t.Fatalf("expected {result:nil}, got %#v", fr.Response)
	}
	if contents[2].Parts[1].InlineData == nil || contents[2].Parts[1].InlineData.MIMEType != "image/png" {
		t.Fatalf("expected inline image part, got %+v", contents[2].Parts[1])
	}
}

func TestProvider_ThoughtsUsageFallbackIDsFinishReasonAndStreamError(t *testing.T) {
	var gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"candidates":[{
				"finishReason":"MAX_TOKENS",
				"content":{"parts":[
					{"text":"","thought":true,"thoughtSignature":"sig_empty"},
					{"functionCall":{"name":"dup","args":{}}},
					{"functionCall":{"name":"dup","args":{}}}
				]}
			}],
			"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":6,"totalTokenCount":20}
		}`))
	}))
	defer srv.Close()

	p := New(Config{
		APIKey:       "k",
		BaseURL:      srv.URL,
		Client:       srv.Client(),
		ExtraHeaders: map[string]string{"content-type": "text/plain"},
	})
	resp, err := p.Complete(context.Background(), &agentcore.ProviderRequest{Model: "gemini-2.5-flash"})
	if err != nil {
		t.Fatal(err)
	}
	if gotCT != "application/json" {
		t.Fatalf("Content-Type overridden to %q", gotCT)
	}
	if resp.FinishReason != "length" {
		t.Fatalf("FinishReason = %q, want length", resp.FinishReason)
	}
	if resp.Usage.CompletionTokens != 10 || resp.Usage.TotalTokens != 20 {
		t.Fatalf("usage = %+v (expected thoughtsTokenCount included)", resp.Usage)
	}
	if len(resp.ToolCalls) != 2 || resp.ToolCalls[0].ID == resp.ToolCalls[1].ID {
		t.Fatalf("expected unique fallback call IDs, got %+v", resp.ToolCalls)
	}
	if resp.Blocks[0].Kind != agentcore.BlockKindThinking || resp.Blocks[0].Signature != "sig_empty" {
		t.Fatalf("expected empty-text thought signature preserved, got %+v", resp.Blocks[0])
	}

	// Stream: unique IDs, empty-text thought signature, finishReason=tool_calls on STOP, and mid-stream error.
	streamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(strings.Join([]string{
			`data: {"candidates":[{"content":{"parts":[{"text":"","thought":true,"thoughtSignature":"s1"},{"functionCall":{"name":"dup","args":{}}},{"functionCall":{"name":"dup","args":{}}}]},"finishReason":"STOP"}]}`,
			``,
			`data: {"error":{"code":500,"status":"INTERNAL","message":"stream broke"}}`,
			``,
		}, "\n")))
	}))
	defer streamSrv.Close()

	ps := New(Config{APIKey: "k", BaseURL: streamSrv.URL, Client: streamSrv.Client()})
	ch, err := ps.Stream(context.Background(), &agentcore.ProviderRequest{Model: "gemini-2.5-flash"})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	var finishReason string
	var gotErr error
	var sawSig bool
	for sd := range ch {
		if sd.Err != nil {
			gotErr = sd.Err
		}
		for _, tc := range sd.ToolCalls {
			ids = append(ids, tc.ID)
		}
		for _, b := range sd.Blocks {
			if b.Kind == agentcore.BlockKindThinking && b.Signature == "s1" {
				sawSig = true
			}
		}
		if sd.FinishReason != "" {
			finishReason = sd.FinishReason
		}
	}
	if !sawSig {
		t.Fatal("missing empty-text thought signature in stream")
	}
	if len(ids) != 2 || ids[0] == "" || ids[0] == ids[1] {
		t.Fatalf("expected unique stream fallback IDs, got %v", ids)
	}
	if finishReason != "tool_calls" {
		t.Fatalf("finishReason = %q, want tool_calls", finishReason)
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "stream broke") {
		t.Fatalf("gotErr = %v", gotErr)
	}
}
