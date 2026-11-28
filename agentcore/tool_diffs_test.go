package agentcore

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

type diffFixtureResult struct {
	text any
	raw  json.RawMessage
}

func (r diffFixtureResult) ToolDiffsJSON() json.RawMessage { return r.raw }
func (r diffFixtureResult) ToolResultValue() any           { return r.text }

type diffFixtureProvider struct {
	calls int
	t     *testing.T
}

func (p *diffFixtureProvider) Complete(_ context.Context, request *ProviderRequest) (*ProviderResponse, error) {
	p.calls++
	if p.calls == 1 {
		return &ProviderResponse{ToolCalls: []ToolCall{{ID: "diff-call", Name: "edit", Arguments: `{}`}}}, nil
	}
	for _, message := range request.Messages {
		if len(message.ToolDiffs) > 0 || strings.Contains(message.Content, "private before snapshot") {
			p.t.Error("presentation diff entered model context")
		}
	}
	return &ProviderResponse{Content: "done"}, nil
}
func (*diffFixtureProvider) Stream(context.Context, *ProviderRequest) (<-chan StreamDelta, error) {
	return nil, errors.New("unused stream")
}

func TestCommittedDiffsSurviveAcceptanceAndCloneWithoutEnteringModelContext(t *testing.T) {
	before := "private before snapshot"
	diffs := []FileDiff{{Path: filepath.Join(t.TempDir(), "file.txt"), OldText: &before, NewText: strings.Repeat("new text\n", 10000)}}
	raw, err := json.Marshal(diffs)
	if err != nil {
		t.Fatal(err)
	}
	cfg := NewConfig(WithProvider(&diffFixtureProvider{t: t}), WithModel("fixture"))
	cfg.Middleware = []Middleware{func(next ExecuteFunc) ExecuteFunc {
		return func(ctx context.Context, call ToolCall) (string, error) {
			value, err := next(ctx, call)
			return value + " transformed", err
		}
	}}
	core := New(cfg)
	defer core.Close()
	core.RegisterTools(&Tool{Name: "edit", Func: func(context.Context, json.RawMessage) (any, error) {
		return diffFixtureResult{text: "edited", raw: raw}, nil
	}})
	var accepted Message
	core.On(EventToolResultAccepted, func(event Event) { accepted = event.(*ToolResultAcceptedEvent).Message })
	if _, err := core.Run(t.Context(), "edit"); err != nil {
		t.Fatal(err)
	}
	core.FlushEvents()
	if accepted.Content != "edited transformed" || len(accepted.ToolDiffs) != 1 || accepted.ToolDiffs[0].NewText != diffs[0].NewText {
		t.Fatal("accepted output lost or truncated the full diff")
	}
	clone := accepted.Clone()
	*clone.ToolDiffs[0].OldText = "changed"
	if *accepted.ToolDiffs[0].OldText != before {
		t.Fatal("clone aliases committed before-image")
	}
	encoded, err := json.Marshal(accepted)
	if err != nil {
		t.Fatal(err)
	}
	var restored Message
	if err := json.Unmarshal(encoded, &restored); err != nil || len(restored.ToolDiffs) != 1 ||
		*restored.ToolDiffs[0].OldText != before || restored.ToolDiffs[0].NewText != diffs[0].NewText {
		t.Fatal("persisted diff lost its full text")
	}
}

func TestMalformedDiffCarrierFailsExplicitlyWithoutAdmittingInvalidDiffs(t *testing.T) {
	for _, raw := range []json.RawMessage{json.RawMessage(`invalid`), json.RawMessage(`[{"path":"relative","newText":"new"}]`),
		json.RawMessage(`[{"path":"/absolute","oldText":null}]`),
		json.RawMessage(`[{"path":"/absolute","newText":"new"}]`),
		json.RawMessage(`[{"path":"/absolute","oldText":null,"newText":"\u0000"}]`)} {
		core := New(Config{})
		core.RegisterTools(&Tool{Name: "edit", Func: func(context.Context, json.RawMessage) (any, error) {
			return diffFixtureResult{text: "edited", raw: raw}, nil
		}})
		result := core.executor.Execute(t.Context(), ToolCall{ID: "call", Name: "edit", Arguments: `{}`}, core.State())
		core.Close()
		if result.Err == nil || len(result.ToolDiffs) != 0 {
			t.Fatalf("invalid committed diff became successful output: %s %+v", raw, result)
		}
	}
}

type invalidDiffHook struct{ BaseLifecycleHook }

func (*invalidDiffHook) BeforeMessagePersist(_ context.Context, _ *AgentRunContext, message *Message) error {
	message.ToolDiffs = []FileDiff{{Path: "relative", NewText: "invalid"}}
	return nil
}

func TestDiffValidationRunsAfterPersistenceHooks(t *testing.T) {
	core := New(NewConfig(WithLifecycle(&invalidDiffHook{})))
	defer core.Close()
	if err := core.persistMessage(t.Context(), Message{Role: RoleTool, Content: "edited"}); err == nil || len(core.State().Messages()) != 0 {
		t.Fatal("persistence hook admitted invalid presentation metadata")
	}
}

func TestDiffsAreExcludedBeforeCustomModelTransforms(t *testing.T) {
	cfg := NewConfig(WithTransformContext(func(_ context.Context, messages []Message) []Message {
		for _, message := range messages {
			if len(message.ToolDiffs) != 0 {
				t.Error("presentation snapshots reached model transform")
			}
		}

		return messages
	}), WithConvertToLLM(func(messages []Message) []Message {
		for _, message := range messages {
			if len(message.ToolDiffs) != 0 {
				t.Error("presentation snapshots reached custom model conversion")
			}
		}
		return messages
	}))
	core := New(cfg)
	defer core.Close()
	before := "private before"
	if _, err := core.PreviewModelRequest(t.Context(), []Message{{Role: RoleTool, Content: "ordinary", ToolDiffs: []FileDiff{{Path: "/absolute", OldText: &before, NewText: "after"}}}}); err != nil {
		t.Fatal(err)
	}
}

type diffFixtureBlocks struct{}

func (diffFixtureBlocks) ToolText() string { return "visible result" }
func (diffFixtureBlocks) ToolBlocks() []ContentBlock {
	return []ContentBlock{{Kind: BlockKindImage, URL: "data:image/png;base64,aGVsbG8=", MediaType: "image/png"}}
}

func TestDiffWrapperPreservesDualAndImageToolResults(t *testing.T) {
	for _, value := range []any{&DualToolOutput{ForLLM: "model result", ForUser: "visible result"}, diffFixtureBlocks{}} {
		core := New(Config{})
		core.RegisterTools(&Tool{Name: "edit", Func: func(context.Context, json.RawMessage) (any, error) {
			return diffFixtureResult{text: value, raw: json.RawMessage(`[{"path":"/absolute","oldText":null,"newText":"full text"}]`)}, nil
		}})
		core.RegisterTools(&Tool{Name: "baseline", Func: func(context.Context, json.RawMessage) (any, error) { return value, nil }})
		result := core.executor.Execute(t.Context(), ToolCall{ID: "call", Name: "edit", Arguments: `{}`}, core.State())
		baseline := core.executor.Execute(t.Context(), ToolCall{ID: "baseline", Name: "baseline", Arguments: `{}`}, core.State())
		core.Close()
		if result.Err != nil || len(result.ToolDiffs) != 1 {
			t.Fatalf("wrapper lost committed diff: %+v", result)
		}
		if _, ok := value.(*DualToolOutput); ok {
			if result.ForLLM != baseline.ForLLM || result.ForUser != baseline.ForUser || result.Result != baseline.Result {
				t.Fatal("wrapper lost dual outputs")
			}
		} else if len(result.Blocks) != 1 || result.Blocks[0].URL != "data:image/png;base64,aGVsbG8=" || result.Result != "visible result" {
			t.Fatal("wrapper lost image or textual result")
		}
	}
}
