package chatcompat

import (
	"encoding/json"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

func TestThinkingEffortReachesBothRequestProtocols(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, effort := range []agentcore.ThinkingEffort{agentcore.ThinkingEffortDefault, agentcore.ThinkingEffortLow, agentcore.ThinkingEffortHigh, agentcore.ThinkingEffortMax} {
			request := &agentcore.ProviderRequest{
				Model: "gpt-5.6", Messages: []agentcore.Message{{Role: agentcore.RoleUser, Content: "think"}},
				Thinking: &agentcore.ThinkingConfig{Effort: effort},
			}
			provider := New(Config{})
			chat, _ := provider.buildRequest(request, streaming)
			want := string(effort)
			if effort == agentcore.ThinkingEffortMax {
				want = "xhigh"
			}
			if chat.ReasoningEffort != want {
				t.Fatalf("chat effort = %q, want %q", chat.ReasoningEffort, want)
			}
			responses := provider.buildResponsesRequest(request, request.Messages, streaming)
			if want == "" {
				if responses.Reasoning != nil {
					t.Fatal("default effort emitted reasoning overrides")
				}
			} else if responses.Reasoning == nil || responses.Reasoning.Effort != want {
				t.Fatalf("responses effort = %+v, want %q", responses.Reasoning, want)
			}
			data, err := json.Marshal(chat)
			if err != nil {
				t.Fatal(err)
			}
			var wire map[string]json.RawMessage
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			if _, present := wire["reasoning_effort"]; present != (want != "") {
				t.Fatalf("incorrect serialized effort: %s", data)
			}
		}
	}
}

func TestResponsesThinkingSummaryIsExplicit(t *testing.T) {
	provider := New(Config{})
	for _, visible := range []bool{false, true} {
		request := &agentcore.ProviderRequest{Thinking: &agentcore.ThinkingConfig{IncludeThoughts: visible}}
		wire := provider.buildResponsesRequest(request, nil, false)
		if visible && (wire.Reasoning == nil || wire.Reasoning.Summary != "auto") {
			t.Fatal("requested thought summary was omitted")
		}
		if !visible && wire.Reasoning != nil {
			t.Fatal("unrequested thought summary was enabled")
		}
	}
}
