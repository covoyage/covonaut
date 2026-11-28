package agentcore

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

type identityProvider struct{ response ProviderResponse }

func (p *identityProvider) Complete(context.Context, *ProviderRequest) (*ProviderResponse, error) {
	return &p.response, nil
}

func (*identityProvider) Stream(context.Context, *ProviderRequest) (<-chan StreamDelta, error) {
	ch := make(chan StreamDelta, 4)
	ch <- StreamDelta{Blocks: []ContentBlock{{Kind: BlockKindThinking, Text: "first thought"}}}
	ch <- StreamDelta{Content: "first "}
	ch <- StreamDelta{Blocks: []ContentBlock{{Kind: BlockKindThinking, Text: "second thought"}}}
	ch <- StreamDelta{Content: "answer"}
	close(ch)
	return ch, nil
}

type identityPersistHook struct{ BaseLifecycleHook }

func (*identityPersistHook) BeforeMessagePersist(_ context.Context, _ *AgentRunContext, message *Message) error {
	if message.Role == RoleAssistant {
		message.Name = "persisted assistant"
		message.Metadata = map[string]any{"persisted": true}
	}
	return nil
}

func (*identityPersistHook) AfterMessagePersist(_ context.Context, _ *AgentRunContext, message Message) {
	if message.Role == RoleAssistant {
		message.Metadata["persisted"] = false
		if len(message.Blocks) > 0 {
			message.Blocks[0].Text = "observer mutation"
		}
	}
}

type changingIdentityHook struct{ BaseLifecycleHook }

func (*changingIdentityHook) BeforeMessagePersist(_ context.Context, _ *AgentRunContext, message *Message) error {
	message.ID = "replacement"
	return nil
}

func TestAssignedIdentityCannotChangeBeforePersistence(t *testing.T) {
	core := New(NewConfig(WithLifecycle(&changingIdentityHook{})))
	defer core.Close()
	if err := core.persistMessage(context.Background(), Message{ID: "published", Role: RoleUser, Content: "input"}); err == nil {
		t.Fatal("a published identity was silently replaced")
	}
	if len(core.State().Messages()) != 0 {
		t.Fatal("identity failure mutated history")
	}
}

func TestAssistantIdentityMatchesDeltasPersistenceAndAcceptedOutput(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "stream"}[streaming], func(t *testing.T) {
			provider := &identityProvider{response: ProviderResponse{Content: "answer"}}
			core := New(NewConfig(WithProvider(provider), WithStreaming(streaming), WithLifecycle(&identityPersistHook{})))
			defer core.Close()
			var accepted []Message
			var deltas []*MessageDeltaEvent
			core.On(EventModelOutputAccepted, func(event Event) { accepted = append(accepted, event.(*ModelOutputAcceptedEvent).Message.Clone()) })
			core.On(EventMessageDelta, func(event Event) { deltas = append(deltas, event.(*MessageDeltaEvent)) })
			for i := 0; i < 2; i++ {
				if _, err := core.Run(context.Background(), "run"); err != nil {
					t.Fatal(err)
				}
				messages := core.State().Messages()
				stored := messages[len(messages)-1]
				if stored.ID == "" || len(accepted) != i+1 || !reflect.DeepEqual(stored, accepted[i]) {
					t.Fatalf("accepted output differs from durable message: stored=%+v accepted=%+v", stored, accepted)
				}
				if stored.Metadata["persisted"] != true {
					t.Fatal("an after-persist observer mutated accepted metadata")
				}
			}
			if accepted[0].ID == accepted[1].ID {
				t.Fatal("reused provider response replaced a distinct assistant message")
			}
			if provider.response.messageID != "" {
				t.Fatal("core mutated a provider-owned cached response identity")
			}
			if streaming {
				if len(deltas) != 8 {
					t.Fatalf("unexpected delta count: %d", len(deltas))
				}
				for i, delta := range deltas {
					if delta.MessageID != accepted[i/4].ID || delta.MessageID == delta.AttemptID {
						t.Fatalf("stream identity is missing, unstable or an attempt ID: %+v", delta)
					}
					if delta.Kind == BlockKindThinking && delta.BlockIndex != (i%4)/2 {
						t.Fatalf("reasoning blocks lost their ordinal: %+v", delta)
					}
				}
			}
		})
	}
}

func TestToolEndEventRoundTripsRichBlocksAndOutcome(t *testing.T) {
	event := ToolCallEndEvent{
		ToolCallID: "call", ToolName: "read", Result: "partial image",
		Blocks: []ContentBlock{{Kind: BlockKindImage, URL: "data:image/png;base64,aGk="}},
		Err:    context.Canceled,
	}
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	var restored ToolCallEndEvent
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(event.Blocks, restored.Blocks) || ToolOutcomeForError(restored.Err).Status != ToolOutcomeCancelled {
		t.Fatalf("rich tool event or cancellation lost: %s", data)
	}
}
