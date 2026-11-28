package agentcore

import (
	"context"
	"reflect"
	"testing"
)

func TestRunWithMessagePersistsExactlyOneRichUserMessage(t *testing.T) {
	message := Message{Role: RoleUser, Blocks: []ContentBlock{
		{Kind: BlockKindText, Text: "question"},
		{Kind: BlockKindImage, URL: "data:image/png;base64,aW1hZ2U=", MediaType: "image/png"},
		{Kind: BlockKindResource, URI: "file:///file.txt", Text: "context", MediaType: "text/plain"},
		{Kind: BlockKindResourceLink, URI: "file:///unread.txt", Name: "unread"},
	}, Metadata: map[string]any{"nested": map[string]any{"value": "original"}}}
	provider := &richInputProvider{}
	agent := New(NewConfig(WithProvider(provider)))
	defer agent.Close()
	if _, err := agent.RunWithMessage(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	var users []Message
	for _, stored := range agent.State().Messages() {
		if stored.Role == RoleUser {
			users = append(users, stored)
		}
	}
	if len(users) != 1 || !reflect.DeepEqual(users[0], message) {
		t.Fatalf("rich input duplicated or changed: %#v", users)
	}
	if provider.request.Messages[0].Content != "question\n[file:///file.txt]\ncontext\n[unread](file:///unread.txt)" ||
		len(provider.request.Messages[0].Blocks) != 1 || provider.request.Messages[0].Blocks[0].Kind != BlockKindImage {
		t.Fatalf("provider-facing rich input: %#v", provider.request.Messages)
	}
	message.Blocks[0].Text = "mutated"
	message.Metadata["nested"].(map[string]any)["value"] = "mutated"
	if users[0].Blocks[0].Text != "question" || users[0].Metadata["nested"].(map[string]any)["value"] != "original" {
		t.Fatal("caller retained ownership of persisted input")
	}
}

type richInputProvider struct{ request *ProviderRequest }

func (p *richInputProvider) Complete(_ context.Context, req *ProviderRequest) (*ProviderResponse, error) {
	p.request = req
	return &ProviderResponse{Content: "answer"}, nil
}
func (*richInputProvider) Stream(context.Context, *ProviderRequest) (<-chan StreamDelta, error) {
	panic("not streaming")
}

func TestRunWithMessageRejectsNonUserBeforeMutatingState(t *testing.T) {
	agent := New(Config{})
	defer agent.Close()
	for _, role := range []Role{RoleSystem, RoleAssistant, RoleTool, ""} {
		if _, err := agent.RunWithMessage(context.Background(), Message{Role: role, Content: "no"}); err == nil {
			t.Fatalf("accepted %q", role)
		}
	}
	if len(agent.State().Messages()) != 0 || agent.State().Status() != StatusIdle {
		t.Fatal("invalid input changed state")
	}
}

func TestSnapshotForkCopiesInterruptMetadata(t *testing.T) {
	source := NewState()
	source.SetInterruptReason(&InterruptReason{Data: map[string]any{"nested": map[string]any{"value": "source"}}})
	target := NewState()
	snapshot := source.Snapshot()
	target.Restore(snapshot)
	snapshot.InterruptReason.Data["nested"].(map[string]any)["value"] = "mutated"
	if target.Snapshot().InterruptReason.Data["nested"].(map[string]any)["value"] != "source" ||
		source.Snapshot().InterruptReason.Data["nested"].(map[string]any)["value"] != "source" {
		t.Fatal("fork interrupt metadata aliases source")
	}
}
