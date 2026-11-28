package chatcompat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestResponsesStatelessReasoningRoundTripAndGrouping(t *testing.T) {
	var seenReq responsesRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&seenReq); err != nil {
			t.Error(err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id": "resp_1",
			"object": "response",
			"status": "completed",
			"output": [
				{
					"type": "reasoning",
					"id": "rs_1",
					"summary": [{"type": "summary_text", "text": "plan step"}],
					"encrypted_content": "enc_blob_1"
				},
				{
					"type": "function_call",
					"call_id": "call_1",
					"name": "read",
					"arguments": "{\"path\":\"a.go\"}"
				}
			]
		}`)
	}))
	defer server.Close()

	p := New(Config{
		BaseURL:  server.URL,
		APIKey:   "test-key",
		Protocol: APIProtocolResponses,
		Client:   server.Client(),
	})

	req := &agentcore.ProviderRequest{
		Model:    "gpt-5.4",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "inspect a.go"}},
		Thinking: &agentcore.ThinkingConfig{Effort: agentcore.ThinkingEffortHigh, IncludeThoughts: true},
	}
	resp, err := p.Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if seenReq.Store == nil || *seenReq.Store != false || !reflect.DeepEqual(seenReq.Include, []string{"reasoning.encrypted_content"}) {
		t.Fatalf("stateless reasoning request missing include: store=%v include=%v", seenReq.Store, seenReq.Include)
	}
	if len(resp.Blocks) != 2 || resp.Blocks[0].Kind != agentcore.BlockKindThinking ||
		resp.Blocks[0].ItemID != "rs_1" || resp.Blocks[0].Signature != "enc_blob_1" || resp.Blocks[0].Text != "plan step" {
		t.Fatalf("unexpected parsed reasoning blocks: %+v", resp.Blocks)
	}

	// Simulate next-turn history after DefaultConvertToLLM (includeThinking=false):
	// encrypted reasoning survives on Blocks and replays grouped right before function_call.
	history := agentcore.DefaultConvertToLLM([]agentcore.Message{
		{Role: agentcore.RoleUser, Content: "inspect a.go"},
		{Role: agentcore.RoleAssistant, Blocks: resp.Blocks, ToolCalls: resp.ToolCalls},
		{Role: agentcore.RoleTool, ToolCallID: "call_1", Content: "package main"},
	})
	input, ok := ToResponsesInput(history).([]any)
	if !ok || len(input) != 4 {
		t.Fatalf("unexpected responses input: %#v", ToResponsesInput(history))
	}
	reasoningItem, ok := input[1].(map[string]any)
	if !ok || reasoningItem["type"] != "reasoning" || reasoningItem["id"] != "rs_1" || reasoningItem["encrypted_content"] != "enc_blob_1" {
		t.Fatalf("expected grouped reasoning item before function_call, got %#v", input[1])
	}
	callItem, ok := input[2].(map[string]any)
	if !ok || callItem["type"] != "function_call" || callItem["call_id"] != "call_1" {
		t.Fatalf("expected function_call right after reasoning item, got %#v", input[2])
	}
}

func TestResponsesStreamReasoningSummaryDoesNotDuplicateText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.output_item.added\n"+
			"data: {\"item\":{\"type\":\"reasoning\",\"id\":\"rs_stream\"}}\n\n"+
			"event: response.reasoning_summary_text.delta\n"+
			"data: {\"delta\":\"step one\"}\n\n"+
			"event: response.output_item.done\n"+
			"data: {\"item\":{\"type\":\"reasoning\",\"id\":\"rs_stream\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"step one\"}],\"encrypted_content\":\"enc_stream\"}}\n\n"+
			"event: response.output_text.delta\n"+
			"data: {\"delta\":\"answer\"}\n\n"+
			"event: response.completed\n"+
			"data: {\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n")
	}))
	defer server.Close()

	p := New(Config{
		BaseURL:  server.URL,
		APIKey:   "test-key",
		Protocol: APIProtocolResponses,
		Client:   server.Client(),
	})
	ch, err := p.Stream(context.Background(), &agentcore.ProviderRequest{
		Model:    "gpt-5.4",
		Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var merged []agentcore.ContentBlock
	for delta := range ch {
		merged = agentcore.MergeContentBlocks(merged, delta.Blocks...)
	}
	if len(merged) != 2 || merged[0].Kind != agentcore.BlockKindThinking ||
		merged[0].Text != "step one" || merged[0].Signature != "enc_stream" || merged[0].ItemID != "rs_stream" {
		t.Fatalf("streamed reasoning merged incorrectly: %+v", merged)
	}
}
