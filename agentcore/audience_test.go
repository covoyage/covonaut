package agentcore

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestAudienceSeparatesModelContentFromUserTaskAndSummary(t *testing.T) {
	message := Message{Role: RoleUser, Blocks: []ContentBlock{
		{Kind: BlockKindText, Text: "human task"},
		{Kind: BlockKindText, Text: "synthetic context", Audience: []Role{RoleAssistant}},
		{Kind: BlockKindText, Text: "display-only data", Audience: []Role{RoleUser}},
		{Kind: BlockKindText, Text: "shared context", Audience: []Role{RoleUser, RoleAssistant}},
	}}
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	var restored Message
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if got := restored.UserInputText(); got != "human task\nshared context" {
		t.Fatalf("synthetic/display text became user task: %q", got)
	}
	provider := &richInputProvider{}
	agent := New(NewConfig(WithProvider(provider)))
	defer agent.Close()
	if _, err := agent.RunWithMessage(context.Background(), restored); err != nil {
		t.Fatal(err)
	}
	content := provider.request.Messages[0].Content
	if content != "human task\nsynthetic context\nshared context" {
		t.Fatalf("incorrect model projection: %q", content)
	}
	summary := MessageStringForSummary(restored)
	if strings.Contains(summary, "display-only data") || !strings.Contains(summary, "synthetic context") {
		t.Fatalf("summary reintroduced UI-only data: %q", summary)
	}
	restored.Content = textBlockContent(restored.Blocks)
	projected := MessageCollapseForLLM(restored, false)
	if projected.Content != content || restored.UserInputText() != "human task\nshared context" {
		t.Fatal("mirrored legacy Content bypassed audience projection")
	}
	clone := restored.Clone()
	clone.Blocks[1].Audience[0] = RoleUser
	if restored.Blocks[1].Audience[0] != RoleAssistant {
		t.Fatal("audience aliases caller/clone")
	}
}

func TestDisplayOnlyHistoryDoesNotBecomeModelInput(t *testing.T) {
	ui := Message{Role: RoleUser, Blocks: []ContentBlock{{Kind: BlockKindText, Text: "display only", Audience: []Role{RoleUser}}}}
	sent := DefaultConvertToLLM([]Message{ui, {Role: RoleUser, Content: "new task"}})
	if len(sent) != 1 || sent[0].Content != "new task" {
		t.Fatalf("UI-only history leaked: %#v", sent)
	}
	agent := New(NewConfig(WithProvider(&richInputProvider{})))
	defer agent.Close()
	if _, err := agent.RunWithMessage(context.Background(), ui); err == nil || len(agent.State().Messages()) != 0 {
		t.Fatal("display-only prompt started a model run or mutated history")
	}
}
