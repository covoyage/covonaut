package acp

import (
	"fmt"

	"github.com/covoyage/covonaut/agentcore"
)

func replayToolStatus(message agentcore.Message) (string, error) {
	if message.ToolOutcome == nil {
		// Older histories do not record an outcome; retain their existing replay.
		return "completed", nil
	}
	switch message.ToolOutcome.Status {
	case agentcore.ToolOutcomeCompleted:
		return "completed", nil
	case agentcore.ToolOutcomeFailed, agentcore.ToolOutcomeCancelled:
		return "failed", nil
	default:
		return "", fmt.Errorf("invalid stored outcome %q for tool call %q", message.ToolOutcome.Status, message.ToolCallID)
	}
}

func validateReplayToolOutcomes(messages []agentcore.Message) error {
	for _, message := range messages {
		if err := agentcore.ValidateToolDiffs(message); err != nil {
			return err
		}
		if message.Role == agentcore.RoleTool {
			if _, err := replayToolStatus(message); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) replaySession(state *sessionState) error {
	messages := agentcore.NormalizeToolCallHistory(state.Agent.Core().State().Messages())
	if err := validateReplayToolOutcomes(messages); err != nil {
		return err
	}
	if err := validateReplayCompactions(messages); err != nil {
		return err
	}
	calls := make(map[string]agentcore.ToolCall)
	for position, message := range messages {
		if message.Type == agentcore.MessageTypeCompactionSummary {
			if record := message.Compaction; record != nil {
				s.publishCompaction(state.SessionID, record.ID, "completed", record.Reason, record.Summary, "")
			}
			continue
		}
		if message.Role == agentcore.RoleUser && !publicUserMessage(message) {
			continue
		}
		switch message.Role {
		case agentcore.RoleUser, agentcore.RoleAssistant:
			message.ID = historyMessageID(state.SessionID, position, message)
			publishMessageText(state.SessionID, message, s.writeNotification)
			for _, call := range message.ToolCalls {
				calls[call.ID] = call
				s.writeNotification("session/update", SessionNotification{SessionID: state.SessionID, Update: toolStartUpdate(state.CWD, call)})
			}
		case agentcore.RoleTool:
			status, _ := replayToolStatus(message)
			detail := ""
			if outcome := message.ToolOutcome; outcome != nil {
				detail = outcome.Error
			}
			call, found := calls[message.ToolCallID]
			if !found {
				call = agentcore.ToolCall{ID: message.ToolCallID, Name: message.Name}
			}
			delete(calls, message.ToolCallID)
			s.writeNotification("session/update", SessionNotification{SessionID: state.SessionID, Update: toolResultUpdate(state.CWD, call, message, status, detail)})
		}
	}
	return nil
}
