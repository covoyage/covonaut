package agentadapter

import (
	"github.com/covoyage/covonaut/agentcore"
	"github.com/covoyage/covonaut/tui/chat"
	"sync"
)

// BindAgent subscribes the chat subscriber to agent events and returns a
// cleanup function that unregisters every installed handler.
func BindAgent(sub chat.Subscriber, agent *agentcore.Agent) func() {
	adapter := &subscriberAdapter{agent: agent}
	sub.Subscribe(adapter)
	return adapter.unsubscribe
}

type subscriberAdapter struct {
	agent *agentcore.Agent
	mu    sync.Mutex
	unsub []func()
}

func (s *subscriberAdapter) track(unsub func()) {
	s.mu.Lock()
	s.unsub = append(s.unsub, unsub)
	s.mu.Unlock()
}

func (s *subscriberAdapter) unsubscribe() {
	s.mu.Lock()
	unsubs := s.unsub
	s.unsub = nil
	s.mu.Unlock()
	for _, fn := range unsubs {
		if fn != nil {
			fn()
		}
	}
}

func (s *subscriberAdapter) On(eventType chat.ChatEventType, handler func(chat.ChatEvent)) {
	switch eventType {
	case chat.ChatEventAgentStart:
		s.track(s.agent.On(agentcore.EventAgentStart, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.AgentStartEvent)
			if !ok {
				return
			}
			handler(chat.AgentStartChatEvent{AgentName: ev.AgentName, Input: ev.Input})
		}))
	case chat.ChatEventAgentEnd:
		s.track(s.agent.On(agentcore.EventAgentEnd, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.AgentEndEvent)
			if !ok {
				return
			}
			handler(chat.AgentEndChatEvent{AgentName: ev.AgentName, Output: ev.Output})
		}))
	case chat.ChatEventAgentError:
		s.track(s.agent.On(agentcore.EventAgentError, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.AgentErrorEvent)
			if !ok {
				return
			}
			handler(chat.AgentErrorChatEvent{Err: ev.Err})
		}))
	case chat.ChatEventTurnStart:
		s.track(s.agent.On(agentcore.EventTurnStart, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.TurnStartEvent)
			if !ok {
				return
			}
			handler(chat.TurnStartChatEvent{Turn: ev.Turn})
		}))
	case chat.ChatEventTurnEnd:
		s.track(s.agent.On(agentcore.EventTurnEnd, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.TurnEndEvent)
			if !ok {
				return
			}
			handler(chat.TurnEndChatEvent{Turn: ev.Turn, Usage: convertUsage(ev.Usage)})
		}))
	case chat.ChatEventMessageDelta:
		s.track(s.agent.On(agentcore.EventMessageDelta, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.MessageDeltaEvent)
			if !ok {
				return
			}
			handler(chat.MessageDeltaChatEvent{Delta: ev.Delta, Kind: string(ev.Kind), AttemptID: ev.AttemptID})
		}))
	case chat.ChatEventMessageReset:
		s.track(s.agent.On(agentcore.EventMessageReset, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.MessageResetEvent)
			if !ok {
				return
			}
			handler(chat.MessageResetChatEvent{AttemptID: ev.AttemptID, Reason: ev.Reason})
		}))
	case chat.ChatEventToolCallStart:
		s.track(s.agent.On(agentcore.EventToolCallStart, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.ToolCallStartEvent)
			if !ok {
				return
			}
			handler(chat.ToolCallStartChatEvent{ToolCall: chat.ToolCallInfo{
				ID: ev.ToolCall.ID, Name: ev.ToolCall.Name, Arguments: ev.ToolCall.Arguments,
			}})
		}))
	case chat.ChatEventToolCallEnd:
		s.track(s.agent.On(agentcore.EventToolCallEnd, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.ToolCallEndEvent)
			if !ok {
				return
			}
			handler(chat.ToolCallEndChatEvent{
				ToolCallID: ev.ToolCallID, ToolName: ev.ToolName,
				Result: ev.Result, Err: ev.Err, Duration: ev.Duration,
			})
		}))
	case chat.ChatEventHandoffStart:
		s.track(s.agent.On(agentcore.EventHandoffStart, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.HandoffStartEvent)
			if !ok {
				return
			}
			handler(chat.HandoffStartChatEvent{
				SourceAgent: ev.SourceAgent, TargetAgent: ev.TargetAgent,
				Mode: ev.Mode, Context: ev.Context,
			})
		}))
	case chat.ChatEventHandoffEnd:
		s.track(s.agent.On(agentcore.EventHandoffEnd, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.HandoffEndEvent)
			if !ok {
				return
			}
			handler(chat.HandoffEndChatEvent{
				TargetAgent: ev.TargetAgent, Output: ev.Output,
				Duration: ev.Duration, Err: ev.Err,
			})
		}))
	case chat.ChatEventCompactionStart:
		s.track(s.agent.On(agentcore.EventCompactionStart, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.CompactionStartEvent)
			if !ok {
				return
			}
			handler(chat.CompactionStartChatEvent{
				TokensBefore: ev.TokensBefore, ContextWindow: ev.ContextWindow,
			})
		}))
	case chat.ChatEventCompactionEnd:
		s.track(s.agent.On(agentcore.EventCompactionEnd, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.CompactionEndEvent)
			if !ok {
				return
			}
			handler(chat.CompactionEndChatEvent{
				TokensBefore: ev.TokensBefore, TokensAfter: ev.TokensAfter,
				MessagesCut: ev.MessagesCut, Duration: ev.Duration,
			})
		}))
	case chat.ChatEventAutoRetry:
		s.track(s.agent.On(agentcore.EventAutoRetry, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.AutoRetryEvent)
			if !ok {
				return
			}
			handler(chat.AutoRetryChatEvent{
				Attempt: ev.Attempt, MaxRetries: ev.MaxRetries,
				Delay: ev.Delay, Err: ev.Err,
			})
		}))
	case chat.ChatEventRepetitionRecovery:
		s.track(s.agent.On(agentcore.EventRepetitionRecovery, func(e agentcore.Event) {
			ev, ok := e.(*agentcore.RepetitionRecoveryEvent)
			if !ok {
				return
			}
			handler(chat.RepetitionRecoveryChatEvent{
				Kind: string(ev.Kind), Attempt: ev.Attempt, MaxAttempts: ev.MaxAttempts,
			})
		}))
	}
}

func convertUsage(u agentcore.TokenUsage) chat.TokenUsage {
	return chat.TokenUsage{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
	}
}
