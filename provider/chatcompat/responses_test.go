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

func TestResponsesAPI_Complete_SimpleText(t *testing.T) {
	var gotPath string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		defer r.Body.Close()
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_001",
			"object":"response",
			"status":"completed",
			"output":[
				{
					"type":"message",
					"id":"msg_001",
					"status":"completed",
					"role":"assistant",
					"content":[
						{"type":"output_text","text":"Hello from responses!"}
					]
				}
			],
			"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":1}}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:   "test-key",
		BaseURL:  srv.URL,
		Protocol: APIProtocolResponses,
		Client:   srv.Client(),
	})

	resp, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "gpt-4o",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "Hello from responses!" {
		t.Fatalf("content = %q", resp.Content)
	}
	if gotPath != "/responses" {
		t.Fatalf("path = %q, want /responses", gotPath)
	}
	if gotBody["model"] != "gpt-4o" {
		t.Fatalf("model = %#v", gotBody["model"])
	}
	if resp.Usage.TotalTokens != 8 {
		t.Fatalf("total_tokens = %d", resp.Usage.TotalTokens)
	}
	if resp.Usage.CacheReadTokens != 2 || resp.Usage.CacheWriteTokens != 1 {
		t.Fatalf("cache usage = %#v", resp.Usage)
	}
}

func TestResponsesAPI_Complete_FunctionCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_002",
			"object":"response",
			"status":"completed",
			"output":[
				{
					"type":"function_call",
					"id":"fc_001",
					"call_id":"call_abc",
					"name":"get_weather",
					"arguments":"{\"city\":\"Tokyo\"}",
					"status":"completed"
				}
			],
			"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:   "test-key",
		BaseURL:  srv.URL,
		Protocol: APIProtocolResponses,
		Client:   srv.Client(),
	})

	resp, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "gpt-4o",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "weather"}},
		Tools: []agentcore.ToolDefinition{
			{Name: "get_weather", Description: "Get weather", Parameters: map[string]any{"type": "object"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool_calls = %#v", resp.ToolCalls)
	}
	if resp.ToolCalls[0].Name != "get_weather" || resp.ToolCalls[0].ID != "call_abc" {
		t.Fatalf("tool_call = %#v", resp.ToolCalls[0])
	}
	if resp.ToolCalls[0].Arguments != `{"city":"Tokyo"}` {
		t.Fatalf("arguments = %q", resp.ToolCalls[0].Arguments)
	}
}

func TestResponsesAPI_Complete_SystemInstructions(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_003",
			"object":"response",
			"status":"completed",
			"output":[
				{
					"type":"message",
					"id":"msg_003",
					"status":"completed",
					"role":"assistant",
					"content":[{"type":"output_text","text":"ok"}]
				}
			],
			"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:   "test-key",
		BaseURL:  srv.URL,
		Protocol: APIProtocolResponses,
		Client:   srv.Client(),
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model: "gpt-4o",
		Messages: []agentcore.Message{
			{Role: agentcore.RoleSystem, Content: "You are helpful"},
			{Role: agentcore.RoleUser, Content: "hi"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotBody["instructions"] != "You are helpful" {
		t.Fatalf("instructions = %#v", gotBody["instructions"])
	}
}

func TestResponsesAPI_Complete_StructuredOutput(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_004",
			"object":"response",
			"status":"completed",
			"output":[
				{
					"type":"message",
					"id":"msg_004",
					"status":"completed",
					"role":"assistant",
					"content":[{"type":"output_text","text":"{\"answer\":42}"}]
				}
			],
			"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:   "test-key",
		BaseURL:  srv.URL,
		Protocol: APIProtocolResponses,
		Client:   srv.Client(),
	})

	resp, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "gpt-4o",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "answer"}},
		ResponseFormat: &agentcore.ResponseFormat{
			Type: agentcore.ResponseFormatJSONSchema,
			JSONSchema: &agentcore.ResponseFormatJSONSchemaConfig{
				Name:   "answer",
				Strict: true,
				Schema: map[string]any{"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "number"}}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Structured) != `{"answer":42}` {
		t.Fatalf("structured = %s", string(resp.Structured))
	}
	textCfg, ok := gotBody["text"].(map[string]any)
	if !ok {
		t.Fatalf("missing text config: %#v", gotBody)
	}
	fmt, ok := textCfg["format"].(map[string]any)
	if !ok {
		t.Fatalf("missing text.format: %#v", textCfg)
	}
	if fmt["type"] != "json_schema" {
		t.Fatalf("format type = %#v", fmt["type"])
	}
}

func TestResponsesAPI_Complete_ToolResult(t *testing.T) {
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_005",
			"object":"response",
			"status":"completed",
			"output":[
				{
					"type":"message",
					"id":"msg_005",
					"status":"completed",
					"role":"assistant",
					"content":[{"type":"output_text","text":"The weather is sunny"}]
				}
			],
			"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:   "test-key",
		BaseURL:  srv.URL,
		Protocol: APIProtocolResponses,
		Client:   srv.Client(),
	})

	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model: "gpt-4o",
		Messages: []agentcore.Message{
			{Role: agentcore.RoleUser, Content: "weather"},
			{Role: agentcore.RoleAssistant, ToolCalls: []agentcore.ToolCall{{ID: "call_1", Name: "get_weather", Arguments: `{"city":"Tokyo"}`}}},
			{Role: agentcore.RoleTool, ToolCallID: "call_1", Content: `{"temp":25}`},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	input, ok := gotBody["input"].([]any)
	if !ok || len(input) < 3 {
		t.Fatalf("input = %#v", gotBody["input"])
	}
	toolResult, ok := input[2].(map[string]any)
	if !ok {
		t.Fatalf("tool result = %#v", input[2])
	}
	if toolResult["type"] != "function_call_output" {
		t.Fatalf("type = %#v", toolResult["type"])
	}
	if toolResult["call_id"] != "call_1" {
		t.Fatalf("call_id = %#v", toolResult["call_id"])
	}
}

func TestResponsesAPI_Stream_TextDelta(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"event: response.created\ndata: {\"id\":\"resp_s1\",\"type\":\"response.created\"}\n\n" +
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Hel\"}\n\n" +
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"lo\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":2,\"total_tokens\":3,\"input_tokens_details\":{\"cached_tokens\":1}}}}\n\n",
		))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:   "test-key",
		BaseURL:  srv.URL,
		Protocol: APIProtocolResponses,
		Client:   srv.Client(),
	})

	ch, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{
		Model:    "gpt-4o",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var content string
	var gotUsage bool
	for sd := range ch {
		content += sd.Content
		if sd.Usage != nil {
			gotUsage = true
			if sd.Usage.TotalTokens != 3 {
				t.Fatalf("total_tokens = %d", sd.Usage.TotalTokens)
			}
			if sd.Usage.CacheReadTokens != 1 {
				t.Fatalf("cache usage=%#v", sd.Usage)
			}
		}
	}
	if content != "Hello" {
		t.Fatalf("content = %q", content)
	}
	if !gotUsage {
		t.Fatal("missing usage in stream")
	}
}

func TestResponsesAPI_Stream_FunctionCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_xyz\",\"name\":\"search\",\"status\":\"in_progress\"}}\n\n" +
				"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"{\\\"q\\\":\"}\n\n" +
				"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"\\\"test\\\"}\"}\n\n" +
				"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_xyz\",\"name\":\"search\",\"arguments\":\"{\\\"q\\\":\\\"test\\\"}\",\"status\":\"completed\"}}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}\n\n",
		))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:   "test-key",
		BaseURL:  srv.URL,
		Protocol: APIProtocolResponses,
		Client:   srv.Client(),
	})

	ch, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{
		Model:    "gpt-4o",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "search"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var toolCalls []agentcore.ToolCallDelta
	for sd := range ch {
		toolCalls = append(toolCalls, sd.ToolCalls...)
	}
	if len(toolCalls) != 1 {
		t.Fatalf("tool_calls = %#v", toolCalls)
	}
	if toolCalls[0].Name != "search" || toolCalls[0].ID != "call_xyz" {
		t.Fatalf("tool_call = %#v", toolCalls[0])
	}
	if !strings.Contains(toolCalls[0].Arguments, "test") {
		t.Fatalf("arguments = %q", toolCalls[0].Arguments)
	}
}

func TestToResponsesInput_SimpleString(t *testing.T) {
	result := ToResponsesInput([]agentcore.Message{
		{Role: agentcore.RoleUser, Content: "hello"},
	})
	str, ok := result.(string)
	if !ok || str != "hello" {
		t.Fatalf("result = %#v", result)
	}
}

func TestToResponsesInput_MultiTurn(t *testing.T) {
	result := ToResponsesInput([]agentcore.Message{
		{Role: agentcore.RoleSystem, Content: "be helpful"},
		{Role: agentcore.RoleUser, Content: "hi"},
		{Role: agentcore.RoleAssistant, ToolCalls: []agentcore.ToolCall{{ID: "c1", Name: "f", Arguments: "{}"}}},
		{Role: agentcore.RoleTool, ToolCallID: "c1", Content: "result"},
	})
	items, ok := result.([]any)
	if !ok || len(items) != 4 {
		t.Fatalf("items = %#v", result)
	}
	msg0, ok := items[0].(responsesInputMessage)
	if !ok || msg0.Role != "developer" {
		t.Fatalf("item[0] = %#v", items[0])
	}
	msg1, ok := items[1].(responsesInputMessage)
	if !ok || msg1.Role != "user" {
		t.Fatalf("item[1] = %#v", items[1])
	}
	fc, ok := items[2].(map[string]any)
	if !ok || fc["type"] != "function_call" {
		t.Fatalf("item[2] = %#v", items[2])
	}
	fo, ok := items[3].(responsesFunctionCallOutput)
	if !ok || fo.CallID != "c1" {
		t.Fatalf("item[3] = %#v", items[3])
	}
}

func TestToResponsesInput_ImageBlocks(t *testing.T) {
	result := ToResponsesInput([]agentcore.Message{
		{
			Role:    agentcore.RoleUser,
			Content: "describe",
			Blocks: []agentcore.ContentBlock{
				{Kind: agentcore.BlockKindImage, URL: "https://example.com/img.png", Detail: "high"},
			},
		},
	})
	items, ok := result.([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("items = %#v", result)
	}
	msg, ok := items[0].(responsesInputMessage)
	if !ok || msg.Role != "user" {
		t.Fatalf("msg = %#v", items[0])
	}
	parts, ok := msg.Content.([]responsesInputContent)
	if !ok || len(parts) != 2 {
		t.Fatalf("content = %#v", msg.Content)
	}
	if parts[1].Type != "input_image" || parts[1].ImageURL != "https://example.com/img.png" {
		t.Fatalf("image part = %#v", parts[1])
	}
}

func TestResponsesAPI_FlatToolSchemaAndRequestOptions(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"resp_flat",
			"status":"incomplete",
			"incomplete_details":{"reason":"max_output_tokens"},
			"output":[{"type":"message","content":[{"type":"output_text","text":"{\"a\":1}"}]}]
		}`))
	}))
	defer srv.Close()

	provider := New(Config{
		APIKey:              "k",
		BaseURL:             srv.URL,
		Protocol:            APIProtocolResponses,
		Client:              srv.Client(),
		DisableSystemPrompt: true,
		BuildExtraBody: func(req *agentcore.ProviderRequest) map[string]any {
			return map[string]any{"metadata": map[string]any{"env": "test"}}
		},
	})
	resp, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model: "gpt-4o",
		Messages: []agentcore.Message{
			{Role: agentcore.RoleSystem, Content: "drop me"},
			{Role: agentcore.RoleUser, Content: "hi"},
			{Role: agentcore.RoleAssistant, Content: "calling tool", ToolCalls: []agentcore.ToolCall{{ID: "c1", Name: "f", Arguments: "{}"}}},
			{Role: agentcore.RoleTool, ToolCallID: "c1", Content: "ok"},
		},
		Tools: []agentcore.ToolDefinition{
			{Name: "get_weather", Description: "Get weather", Parameters: map[string]any{"type": "object"}},
		},
		ResponseFormat: agentcore.NewJSONObjectResponseFormat(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.FinishReason != "length" {
		t.Fatalf("FinishReason = %q, want length", resp.FinishReason)
	}
	tools, ok := gotBody["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools = %#v", gotBody["tools"])
	}
	tool := tools[0].(map[string]any)
	if tool["type"] != "function" || tool["name"] != "get_weather" || tool["description"] != "Get weather" {
		t.Fatalf("expected flat tool schema, got %#v", tool)
	}
	if _, nested := tool["function"]; nested {
		t.Fatalf("unexpected nested function key in tool: %#v", tool)
	}
	if _, hasInst := gotBody["instructions"]; hasInst {
		t.Fatalf("DisableSystemPrompt should omit instructions, got %#v", gotBody["instructions"])
	}
	textCfg := gotBody["text"].(map[string]any)["format"].(map[string]any)
	if textCfg["type"] != "json_object" {
		t.Fatalf("text.format = %#v", textCfg)
	}
	if gotBody["metadata"].(map[string]any)["env"] != "test" {
		t.Fatalf("extra body missing: %#v", gotBody["metadata"])
	}
	// Assistant content should be preserved alongside function_call.
	input := gotBody["input"].([]any)
	foundAssistantMsg := false
	for _, it := range input {
		m := it.(map[string]any)
		if m["role"] == "assistant" && m["content"] == "calling tool" {
			foundAssistantMsg = true
		}
	}
	if !foundAssistantMsg {
		t.Fatalf("assistant content lost when ToolCalls present: %#v", input)
	}
}

func TestResponsesAPI_SystemPromptNotDuplicated(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"r","status":"completed","output":[]}`))
	}))
	defer srv.Close()

	provider := New(Config{APIKey: "k", BaseURL: srv.URL, Protocol: APIProtocolResponses, Client: srv.Client()})
	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model: "gpt-4o",
		Messages: []agentcore.Message{
			{Role: agentcore.RoleSystem, Content: "primary"},
			{Role: agentcore.RoleUser, Content: "hi"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotBody["instructions"] != "primary" {
		t.Fatalf("instructions = %#v", gotBody["instructions"])
	}
	if gotBody["input"] != "hi" {
		t.Fatalf("first system message duplicated in input: %#v", gotBody["input"])
	}
}

func TestResponsesAPI_Stream_ParallelAndSequentialTools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// Data-only events (no event: line) interleaved by item_id/output_index, plus comment and blank lines.
		_, _ = w.Write([]byte(strings.Join([]string{
			`: keepalive`,
			`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"alpha"}}`,
			``,
			`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","name":"beta"}}`,
			``,
			`data: {"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":0,"delta":"{\"k\":"}`,
			``,
			`data: {"type":"response.function_call_arguments.delta","item_id":"fc_b","output_index":1,"delta":"{\"x\":2}"}`,
			``,
			`data: {"type":"response.function_call_arguments.delta","item_id":"fc_a","output_index":0,"delta":"1}"}`,
			``,
			`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"alpha"}}`,
			``,
			`data: {"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","name":"beta"}}`,
			``,
			`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":5,"output_tokens":7,"total_tokens":12}}}`,
			``,
		}, "\n")))
	}))
	defer srv.Close()

	provider := New(Config{APIKey: "k", BaseURL: srv.URL, Protocol: APIProtocolResponses, Client: srv.Client()})
	ch, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{
		Model:    "gpt-4o",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "go"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var tcs []agentcore.ToolCallDelta
	var blocks []agentcore.ContentBlock
	var finishReason string
	for sd := range ch {
		if sd.Err != nil {
			t.Fatalf("unexpected error: %v", sd.Err)
		}
		tcs = append(tcs, sd.ToolCalls...)
		blocks = agentcore.MergeContentBlocks(blocks, sd.Blocks...)
		if sd.FinishReason != "" {
			finishReason = sd.FinishReason
		}
	}
	if len(tcs) != 2 {
		t.Fatalf("toolCalls = %+v", tcs)
	}
	if tcs[0].Index == tcs[1].Index {
		t.Fatalf("expected distinct indices, got %+v", tcs)
	}
	if tcs[0].ID != "call_a" || tcs[0].Name != "alpha" || tcs[0].Arguments != `{"k":1}` {
		t.Fatalf("tcs[0] = %+v", tcs[0])
	}
	if tcs[1].ID != "call_b" || tcs[1].Name != "beta" || tcs[1].Arguments != `{"x":2}` {
		t.Fatalf("tcs[1] = %+v", tcs[1])
	}
	if len(blocks) != 2 || blocks[0].ToolCallID != "call_a" || blocks[1].ToolCallID != "call_b" {
		t.Fatalf("blocks = %+v", blocks)
	}
	if finishReason != "tool_calls" {
		t.Fatalf("finishReason = %q, want tool_calls", finishReason)
	}
}

func TestResponsesAPI_Stream_ResponseFailed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"upstream died\"}}}\n\n"))
	}))
	defer srv.Close()

	provider := New(Config{APIKey: "k", BaseURL: srv.URL, Protocol: APIProtocolResponses, Client: srv.Client()})
	ch, err := provider.Stream(context.Background(), &agentcore.ProviderRequest{
		Model:    "gpt-4o",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	for sd := range ch {
		if sd.Err != nil {
			gotErr = sd.Err
		}
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "upstream died") {
		t.Fatalf("gotErr = %v", gotErr)
	}
	if strings.Contains(gotErr.Error(), "status 200") {
		t.Fatalf("error should not report status 200: %v", gotErr)
	}
}

func TestResponsesAPI_Complete_HTTP200ErrorDoesNotReport200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"r","error":{"code":"bad_input","message":"invalid payload"}}`))
	}))
	defer srv.Close()

	provider := New(Config{APIKey: "k", BaseURL: srv.URL, Protocol: APIProtocolResponses, Client: srv.Client()})
	_, err := provider.Complete(context.Background(), &agentcore.ProviderRequest{
		Model:    "gpt-4o",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}},
	})
	if err == nil || !strings.Contains(err.Error(), "invalid payload") || strings.Contains(err.Error(), "status 200") {
		t.Fatalf("err = %v", err)
	}
}
