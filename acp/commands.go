package acp

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/covoyage/covonaut/agentcore"
)

func (s *Server) publishCommands(state *sessionState) {
	commands := []AvailableCommand{}
	if agent, ok := state.Agent.(CommandAgent); ok {
		commands = append(commands, agent.AvailableCommands()...)
	}
	s.sendNotification(state.SessionID, "session/update", map[string]any{
		"sessionId": state.SessionID,
		"update":    map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": commands},
	})
}

func promptCommand(agent AgentInstance, message agentcore.Message) (CommandAgent, string, string, error) {
	commands, ok := agent.(CommandAgent)
	if !ok {
		return nil, "", "", nil
	}
	text := strings.TrimSpace(message.UserInputText())
	if !strings.HasPrefix(text, "/") {
		return nil, "", "", nil
	}
	name, args := text[1:], ""
	if end := strings.IndexFunc(name, unicode.IsSpace); end >= 0 {
		name, args = name[:end], strings.TrimSpace(name[end:])
	}
	for _, command := range commands.AvailableCommands() {
		if command.Name != name {
			continue
		}
		for _, block := range message.Blocks {
			if block.Kind != agentcore.BlockKindText || (block.AudienceOnly(agentcore.RoleAssistant) && block.Text != "") {
				return nil, "", "", fmt.Errorf("command /%s accepts visible text, not attachments or synthetic context", name)
			}
		}
		return commands, name, args, nil
	}
	return nil, "", "", nil
}
