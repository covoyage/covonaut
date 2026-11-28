package acp

import (
	"crypto/sha256"
	"fmt"

	"github.com/covoyage/covonaut/agentcore"
)

func historyMessageID(sessionID string, position int, message agentcore.Message) string {
	if message.ID != "" {
		return message.ID
	}
	return fmt.Sprintf("history_%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%d", sessionID, position))))
}

func reasoningMessageID(messageID string, ordinal int) string {
	if messageID == "" {
		return ""
	}
	return fmt.Sprintf("%s:reasoning:%d", messageID, ordinal)
}

func restoreMessageIDs(sessionID string, agent AgentInstance) {
	messages := agent.Core().State().Messages()
	changed := false
	for i := range messages {
		if messages[i].ID == "" && (messages[i].Role == agentcore.RoleUser || messages[i].Role == agentcore.RoleAssistant) {
			messages[i].ID = historyMessageID(sessionID, i, messages[i])
			changed = true
		}
	}
	if changed {
		agent.Core().State().ReplaceMessages(messages)
	}
}
