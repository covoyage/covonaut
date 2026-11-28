package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

type outputProvider struct{ calls int }

func (*outputProvider) Complete(context.Context, *agentcore.ProviderRequest) (*agentcore.ProviderResponse, error) {
	return nil, errors.New("stream only")
}

func (p *outputProvider) Stream(context.Context, *agentcore.ProviderRequest) (<-chan agentcore.StreamDelta, error) {
	p.calls++
	ch := make(chan agentcore.StreamDelta, 4)
	if p.calls == 1 {
		for i, call := range []agentcore.ToolCall{
			{ID: "image", Name: "read", Arguments: `{"path":"image.png"}`},
			{ID: "failed", Name: "read", Arguments: `{"path":"missing"}`},
			{ID: "shell", Name: "bash", Arguments: `{"command":"echo ok","workdir":"subdir"}`},
		} {
			ch <- agentcore.StreamDelta{ToolCalls: []agentcore.ToolCallDelta{{Index: int64(i), ID: call.ID, Name: call.Name, Arguments: call.Arguments}}}
		}
	} else {
		ch <- agentcore.StreamDelta{Blocks: []agentcore.ContentBlock{{Kind: agentcore.BlockKindThinking, Text: "first thought"}}}
		ch <- agentcore.StreamDelta{Content: "first "}
		ch <- agentcore.StreamDelta{Blocks: []agentcore.ContentBlock{{Kind: agentcore.BlockKindThinking, Text: "second thought"}}}
		ch <- agentcore.StreamDelta{Content: "answer"}
	}
	close(ch)
	return ch, nil
}

type outputImage struct{ blocks []agentcore.ContentBlock }

func (i *outputImage) ToolBlocks() []agentcore.ContentBlock { return i.blocks }
func (*outputImage) ToolText() string                       { return "loaded image" }

func outputUpdates(t *testing.T, wire []byte) []SessionUpdate {
	t.Helper()
	var updates []SessionUpdate
	for _, line := range bytes.Split(bytes.TrimSpace(wire), []byte("\n")) {
		var frame struct {
			Method string              `json:"method"`
			Params SessionNotification `json:"params"`
		}
		if err := json.Unmarshal(line, &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Method == "session/update" {
			updates = append(updates, frame.Params.Update)
		}
	}
	return updates
}

func groupedOutput(t *testing.T, updates []SessionUpdate) map[string]string {
	t.Helper()
	grouped := map[string]string{}
	for _, update := range updates {
		if update.SessionUpdate != "user_message_chunk" && update.SessionUpdate != "agent_message_chunk" && update.SessionUpdate != "agent_thought_chunk" {
			continue
		}
		if update.MessageID == "" {
			t.Fatal("missing standard messageId")
		}
		data, err := json.Marshal(update.Content)
		if err != nil {
			t.Fatal(err)
		}
		var content TextContentBlock
		if err := json.Unmarshal(data, &content); err != nil {
			t.Fatal(err)
		}
		grouped[update.SessionUpdate+":"+update.MessageID] += content.Text
	}
	return grouped
}

func TestOutputIdentitiesAndRichToolPresentationMatchReplay(t *testing.T) {
	provider := &outputProvider{}
	image := &outputImage{blocks: []agentcore.ContentBlock{{Kind: agentcore.BlockKindImage, URL: "data:image/png;base64,aGk="}}}
	core := agentcore.New(agentcore.NewConfig(agentcore.WithProvider(provider), agentcore.WithStreaming(true),
		agentcore.WithTools(
			&agentcore.Tool{Name: "read", Func: func(_ context.Context, args json.RawMessage) (any, error) {
				if bytes.Contains(args, []byte("missing")) {
					return nil, errors.New("missing fixture file")
				}
				return image, nil
			}},
			&agentcore.Tool{Name: "bash", Func: func(context.Context, json.RawMessage) (any, error) { return "ok", nil }},
		)))
	defer core.Close()
	cwd := t.TempDir()
	state := &sessionState{SessionID: "session", CWD: cwd, Agent: &coreAgentInstance{core: core}}
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{Writer: output})
	unregister := registerEventListeners(state.SessionID, core, cwd, server.writeNotification)
	defer unregister()
	user, err := parsePrompt([]json.RawMessage{json.RawMessage(`{"type":"text","text":"run"}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	publishPrompt(state.SessionID, user, server.writeNotification)
	if _, err := core.RunWithMessage(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	live := outputUpdates(t, output.Bytes())
	output = &lockedBuffer{}
	server.writer = output
	if err := server.replaySession(state); err != nil {
		t.Fatal(err)
	}
	replay := outputUpdates(t, output.Bytes())
	if !reflect.DeepEqual(groupedOutput(t, live), groupedOutput(t, replay)) {
		t.Fatalf("live/replay identity or content mismatch: live=%+v replay=%+v", live, replay)
	}
	completions := func(updates []SessionUpdate) map[string]SessionUpdate {
		result := map[string]SessionUpdate{}
		for _, update := range updates {
			if update.SessionUpdate == "tool_call_update" {
				result[update.ToolCallID] = update
			}
		}
		return result
	}
	results := completions(live)
	if !reflect.DeepEqual(results, completions(replay)) {
		t.Fatalf("tool presentation changed on replay: live=%+v replay=%+v", results, completions(replay))
	}
	for id, path := range map[string]string{"image": "image.png", "failed": "missing", "shell": "subdir"} {
		update := results[id]
		if len(update.Locations) != 1 || update.Locations[0].Path != filepath.Join(cwd, path) || update.Kind == "other" {
			t.Fatalf("missing actual tool kind/location: %+v", update)
		}
	}
	if results["failed"].Status != "failed" {
		t.Fatal("failed tool became completed")
	}
	wire, err := json.Marshal(results["image"].Content)
	if err != nil || !bytes.Contains(wire, []byte(`"type":"image"`)) || !bytes.Contains(wire, []byte(`"data":"aGk="`)) {
		t.Fatalf("rich image tool result lost: %s %v", wire, err)
	}
	if core.State().Messages()[0].ID != user.ID {
		t.Fatal("echoed user identity differs from durable input")
	}
}

func TestLegacyReplayIDsAreDeterministicAndDistinctWithoutMutation(t *testing.T) {
	core := agentcore.New(agentcore.Config{})
	defer core.Close()
	messages := []agentcore.Message{{Role: agentcore.RoleUser, Content: "same"}, {Role: agentcore.RoleUser, Content: "same"}}
	core.State().ReplaceMessages(messages)
	state := &sessionState{SessionID: "session", Agent: &coreAgentInstance{core: core}}
	var previous []SessionUpdate
	for i := 0; i < 2; i++ {
		output := &lockedBuffer{}
		if err := NewServer(ServerConfig{Writer: output}).replaySession(state); err != nil {
			t.Fatal(err)
		}
		updates := outputUpdates(t, output.Bytes())
		if len(updates) != 2 || updates[0].MessageID == "" || updates[0].MessageID == updates[1].MessageID {
			t.Fatalf("identical legacy messages collided: %+v", updates)
		}
		if i != 0 && !reflect.DeepEqual(previous, updates) {
			t.Fatal("legacy IDs changed across replay")
		}
		previous = updates
	}
	if !reflect.DeepEqual(core.State().Messages(), messages) {
		t.Fatal("replay mutated source history")
	}
}

func TestToolLocationsDoNotInventPathsForUnknownToolsOrRemoteResources(t *testing.T) {
	cwd := t.TempDir()
	for _, name := range []string{"unknown", "web_search"} {
		if len(toolLocations(cwd, name, map[string]any{"path": "secret"})) != 0 {
			t.Fatal("invented file location for unknown/non-file tool")
		}
	}
	if len(toolLocations(cwd, "read", map[string]any{"path": "https://example.com/image.png"})) != 0 {
		t.Fatal("remote URI became a local file")
	}
	locations := toolLocations(cwd, "apply_patch", map[string]any{"patch": "*** Update File: a.txt\n*** Move to: b.txt\n*** Delete File: a.txt"})
	if len(locations) != 2 || locations[0].Path != filepath.Join(cwd, "a.txt") || locations[1].Path != filepath.Join(cwd, "b.txt") {
		t.Fatalf("patch locations missing or duplicated: %+v", locations)
	}
	if strings.Contains(BuildToolTitle("bash", map[string]any{"command": "echo ok"}), "<nil>") {
		t.Fatal("malformed shell title")
	}
	multi := parseToolArgs(`{"paths":["a.png","https://example.com/b.png","c.png"]}`)
	multiLocations := toolLocations(cwd, "read", multi)
	if len(multiLocations) != 2 || multiLocations[0].Path != filepath.Join(cwd, "a.png") || multiLocations[1].Path != filepath.Join(cwd, "c.png") {
		t.Fatalf("multi-image local locations missing: %+v", multiLocations)
	}
	if BuildToolTitle("read", multi) != "read: a.png, https://example.com/b.png, c.png" {
		t.Fatal("paths-only image read lost its title")
	}
}

func TestContextUsageMeasuresCurrentProjectedInputNotConsumption(t *testing.T) {
	core := agentcore.New(agentcore.NewConfig(agentcore.WithContextWindow(100)))
	defer core.Close()
	core.State().ReplaceMessages([]agentcore.Message{{Role: agentcore.RoleUser, Content: strings.Repeat("x", 272)}})
	agent := &coreAgentInstance{core: core}
	used, size, err := contextUsage(context.Background(), agent)
	if err != nil || used != 75 || size != 100 {
		t.Fatalf("wrong context threshold: used=%d size=%d err=%v", used, size, err)
	}

	before := core.State().Snapshot()
	output := &lockedBuffer{}
	NewServer(ServerConfig{Writer: output}).publishContextUsage(context.Background(), &sessionState{SessionID: "session", Agent: agent})
	updates := outputUpdates(t, output.Bytes())
	if len(updates) != 1 || updates[0].Used == nil || *updates[0].Used != 75 || updates[0].Size == nil || *updates[0].Size != 100 {
		t.Fatalf("incorrect standard usage shape: %s", output.Bytes())
	}
	if bytes.Contains(output.Bytes(), []byte(`"cost"`)) || !bytes.Contains(output.Bytes(), []byte(`"estimated":true`)) || !reflect.DeepEqual(before, core.State().Snapshot()) {
		t.Fatal("usage invented cost, hid its estimate or mutated history")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := contextUsage(ctx, agent); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled usage request was evaluated")
	}
}

type outputUsageAgent struct {
	*coreAgentInstance
}

func (*outputUsageAgent) ContextUsage(context.Context) (int64, int64, error) {
	return 0, 100, nil
}

func TestContextUsageIncludesToolSchemasAndRetainsRequiredZero(t *testing.T) {
	tool := &agentcore.Tool{Name: "tool", Parameters: map[string]any{"type": "object"}}
	core := agentcore.New(agentcore.NewConfig(agentcore.WithContextWindow(100), agentcore.WithTools(tool)))
	defer core.Close()
	core.State().ReplaceMessages([]agentcore.Message{{Role: agentcore.RoleUser, Content: strings.Repeat("x", 272)}})
	agent := &coreAgentInstance{core: core}
	used, size, err := contextUsage(context.Background(), agent)
	if err != nil || used != 91 || size != 100 {
		t.Fatalf("tool schema budget omitted: used=%d size=%d err=%v", used, size, err)
	}
	tool.Parameters["invalid"] = make(chan int)
	if _, _, err := contextUsage(context.Background(), agent); err == nil {
		t.Fatal("invalid tool schema silently lowered context pressure")
	}
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{Writer: output})
	server.publishContextUsage(context.Background(), &sessionState{SessionID: "session", Agent: &outputUsageAgent{coreAgentInstance: agent}})
	updates := outputUpdates(t, output.Bytes())
	if len(updates) != 1 || updates[0].Used == nil || *updates[0].Used != 0 || updates[0].Size == nil || *updates[0].Size != 100 {
		t.Fatalf("host-reported zero was dropped or overridden: %s", output.Bytes())
	}
	unknown := agentcore.New(agentcore.Config{})
	defer unknown.Close()
	output = &lockedBuffer{}
	server.writer = output
	server.publishContextUsage(context.Background(), &sessionState{SessionID: "unknown", Agent: &coreAgentInstance{core: unknown}})
	if len(output.Bytes()) != 0 {
		t.Fatal("invented an unknown context window")
	}
}
