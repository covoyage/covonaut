package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/covoyage/covonaut/agentcore"
)

type commandFixtureAgent struct {
	*coreAgentInstance
	commands          []AvailableCommand
	runs, commandRuns int
	name, args        string
	err               error
}

func (a *commandFixtureAgent) AvailableCommands() []AvailableCommand { return a.commands }
func (a *commandFixtureAgent) RunCommand(_ context.Context, name, args string) error {
	a.commandRuns++
	a.name, a.args = name, args
	return a.err
}
func (a *commandFixtureAgent) Run(context.Context, string) (string, error) {
	a.runs++
	return "ordinary task output", nil
}

type commandFixtureFactory struct{ agent AgentInstance }

func (f commandFixtureFactory) CreateAgent(context.Context, string, string, string, string) (AgentInstance, error) {
	return f.agent, nil
}
func (commandFixtureFactory) DefaultModel() string          { return "fixture" }
func (commandFixtureFactory) DefaultMode() string           { return "general" }
func (commandFixtureFactory) AvailableModes() []SessionMode { return nil }

func TestAdvertisedCommandRoutesWithoutAnOrdinaryTaskOrEcho(t *testing.T) {
	for _, scenario := range []string{"command", "unknown", "failure", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			agent := &commandFixtureAgent{
				coreAgentInstance: &coreAgentInstance{core: agentcore.New(agentcore.Config{})},
				commands:          []AvailableCommand{{Name: "compact", Description: "Compact", InputHint: "Focus"}},
			}
			defer agent.core.Close()
			text := "/compact preserve this focus"
			if scenario == "unknown" {
				text = "/unadvertised"
			} else if scenario == "failure" {
				agent.err = errors.New("explicit command failure")
			} else if scenario == "cancelled" {
				agent.err = context.Canceled
			}
			manager := NewSessionManager(SessionManagerConfig{AgentFactory: commandFixtureFactory{agent: agent}})
			defer manager.Cleanup()
			if _, err := manager.CreateSession(t.TempDir(), "session"); err != nil {
				t.Fatal(err)
			}
			output := &lockedBuffer{}
			server := NewServer(ServerConfig{SessionManager: manager, Writer: output})
			params, err := json.Marshal(map[string]any{"sessionId": "session", "prompt": []any{map[string]string{"type": "text", "text": text}}})
			if err != nil {
				t.Fatal(err)
			}
			server.handlePrompt(context.Background(), &JSONRPCRequest{ID: 1, Params: params})
			server.prompts.Wait()
			wire := output.Bytes()
			if scenario == "unknown" {
				if agent.runs != 1 || agent.commandRuns != 0 || !bytes.Contains(wire, []byte("ordinary task output")) {
					t.Fatalf("unknown slash input was intercepted: %s", wire)
				}
			} else {
				if agent.runs != 0 || agent.commandRuns != 1 || agent.name != "compact" || agent.args != "preserve this focus" ||
					bytes.Contains(wire, []byte("user_message_chunk")) || bytes.Contains(wire, []byte("agent_message_chunk")) {
					t.Fatalf("command ran as or fabricated a task: %s %+v", wire, agent)
				}
			}
			if scenario == "failure" && !bytes.Contains(wire, []byte("explicit command failure")) {
				t.Fatal("command failure became success")
			}
			if scenario == "cancelled" && !bytes.Contains(wire, []byte(`"stopReason":"cancelled"`)) {
				t.Fatal("command cancellation became ordinary completion")
			}
		})
	}
}

func TestCommandsUseHumanTextAndNeverDiscardAttachments(t *testing.T) {
	core := agentcore.New(agentcore.Config{})
	defer core.Close()
	agent := &commandFixtureAgent{coreAgentInstance: &coreAgentInstance{core: core}, commands: []AvailableCommand{{Name: "compact"}}}
	for _, test := range []struct {
		payload           string
		command, rejected bool
	}{
		{`[{"type":"text","text":"/compact focus"}]`, true, false},
		{`[{"type":"text","text":"/compact hidden","annotations":{"audience":["assistant"]}}]`, false, false},
		{`[{"type":"text","text":"/compact hidden","annotations":{"audience":["user"]}},{"type":"text","text":"ordinary"}]`, false, false},
		{`[{"type":"text","text":"/compact"},{"type":"image","mimeType":"image/png","data":"aGk="}]`, false, true},
		{`[{"type":"text","text":"/compact"},{"type":"text","text":"synthetic context","annotations":{"audience":["assistant"]}}]`, false, true},
	} {
		var content []json.RawMessage
		if err := json.Unmarshal([]byte(test.payload), &content); err != nil {
			t.Fatal(err)
		}
		message, err := parsePrompt(content, func(string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		selected, _, _, err := promptCommand(agent, message)
		if (selected != nil) != test.command || (err != nil) != test.rejected {
			t.Fatalf("wrong command selection: %s selected=%v err=%v", test.payload, selected != nil, err)
		}
	}
}

func TestCommandCatalogUsesStandardInputAndEmptyArray(t *testing.T) {
	core := agentcore.New(agentcore.Config{})
	defer core.Close()
	agent := &commandFixtureAgent{coreAgentInstance: &coreAgentInstance{core: core}}
	output := &lockedBuffer{}
	server := NewServer(ServerConfig{Writer: output})
	state := &sessionState{SessionID: "session", Agent: agent}
	server.publishCommands(state)
	if !bytes.Contains(output.Bytes(), []byte(`"availableCommands":[]`)) {
		t.Fatalf("empty command list omitted its required array: %s", output.Bytes())
	}
	agent.commands = []AvailableCommand{{Name: "compact", Description: "Compact", InputHint: "Focus"}}
	output = &lockedBuffer{}
	server.writer = output
	server.publishCommands(state)
	if !bytes.Contains(output.Bytes(), []byte(`"input":{"hint":"Focus"}`)) || bytes.Contains(output.Bytes(), []byte("inputHint")) {
		t.Fatalf("command hint used a nonstandard shape: %s", output.Bytes())
	}
	output = &lockedBuffer{}
	server.writer = output
	state.Agent = agent.coreAgentInstance
	server.publishCommands(state)
	if !bytes.Contains(output.Bytes(), []byte(`"availableCommands":[]`)) {
		t.Fatal("replacement without commands left a stale catalog")
	}
}

func assertOnlyCommandCatalogUpdates(t *testing.T, wire []byte) {
	t.Helper()
	for _, update := range outputUpdates(t, wire) {
		if update.SessionUpdate != "available_commands_update" {
			t.Fatalf("resume replayed history instead of only refreshing commands: %s", wire)
		}
	}
}
