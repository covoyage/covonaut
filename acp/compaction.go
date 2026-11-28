package acp

import (
	"fmt"
	"sync"

	"github.com/covoyage/covonaut/agentcore"
)

func (s *Server) supportsCompaction() bool {
	s.clientCapsMu.RLock()
	defer s.clientCapsMu.RUnlock()
	return s.clientCaps != nil && s.clientCaps.Session != nil && s.clientCaps.Session.Compaction != nil
}

func (s *Server) publishCompaction(sessionID, id, status, reason, summary, detail string) {
	if !s.supportsCompaction() {
		marker := map[string]any{"compactionId": id, "status": status, "reason": reason}
		if detail != "" {
			marker["error"] = detail
		}
		s.sendNotification(sessionID, "session/update", SessionNotification{SessionID: sessionID, Update: SessionUpdate{
			SessionUpdate: "session_info_update", Meta: map[string]any{"io.covoyage/compaction": marker},
		}})
		return
	}
	update := SessionUpdate{SessionUpdate: "compaction_update", CompactionID: id, Status: status}
	if status != "in_progress" {
		var blocks []TextContentBlock
		if status == "completed" && summary != "" {
			blocks = []TextContentBlock{{Type: "text", Text: summary}}
		}
		update.Summary = &blocks
	}
	if status == "failed" {
		update.Error = detail
	}
	s.sendNotification(sessionID, "session/update", SessionNotification{SessionID: sessionID, Update: update})
}

func (s *Server) registerCompactionEvents(state *sessionState) func() {
	core := state.Agent.Core()
	unsubs := []func(){
		core.On(agentcore.EventCompactionStart, func(event agentcore.Event) {
			if started, ok := event.(*agentcore.CompactionStartEvent); ok {
				s.publishCompaction(state.SessionID, started.CompactionID, "in_progress", started.Reason, "", "")
			}
		}),
		core.On(agentcore.EventCompactionEnd, func(event agentcore.Event) {
			if ended, ok := event.(*agentcore.CompactionEndEvent); ok {
				s.publishCompaction(state.SessionID, ended.CompactionID, "completed", ended.Reason, ended.Summary, "")
			}
		}),
		core.On(agentcore.EventCompactionFailed, func(event agentcore.Event) {
			if failed, ok := event.(*agentcore.CompactionFailedEvent); ok {
				status := "failed"
				if failed.Cancelled {
					status = "cancelled"
				}
				s.publishCompaction(state.SessionID, failed.CompactionID, status, failed.Reason, "", failed.Error)
			}
		}),
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			for _, unsubscribe := range unsubs {
				unsubscribe()
			}
		})
	}
}

func validateReplayCompactions(messages []agentcore.Message) error {
	for _, message := range messages {
		record := message.Compaction
		if record == nil {
			continue
		}
		if message.Type != agentcore.MessageTypeCompactionSummary || message.Role != agentcore.RoleSystem ||
			record.ID == "" || message.ID != record.ID || (record.Reason != "auto" && record.Reason != "manual") {
			return fmt.Errorf("invalid persisted compaction record for message %q", message.ID)
		}
	}
	return nil
}
