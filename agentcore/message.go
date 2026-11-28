package agentcore

import (
	"context"
	"errors"
	"fmt"
)

// Role represents the sender of a message in a conversation.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// MessageType distinguishes internal message variants from standard LLM messages.
// Standard messages have Type == "" and are sent directly to the provider.
// Custom types are converted via ConvertToLLM before reaching the provider.
type MessageType string

const (
	MessageTypeStandard          MessageType = ""
	MessageTypeCompactionSummary MessageType = "compaction_summary"
	MessageTypeBranchSummary     MessageType = "branch_summary"
	MessageTypeCustom            MessageType = "custom"
)

// CacheControlMarker represents an Anthropic cache_control breakpoint for prompt caching.
// It is placed on messages to mark them as cacheable, which can reduce token costs by ~75%.
type CacheControlMarker struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

// ToolCall represents a function call requested by the model.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolOutcomeStatus string

const (
	ToolOutcomeCompleted ToolOutcomeStatus = "completed"
	ToolOutcomeFailed    ToolOutcomeStatus = "failed"
	ToolOutcomeCancelled ToolOutcomeStatus = "cancelled"
)

type ToolOutcome struct {
	Status ToolOutcomeStatus `json:"status"`
	Error  string            `json:"error,omitempty"`
}

type CompactionRecord struct {
	ID      string `json:"id"`
	Reason  string `json:"reason"`
	Summary string `json:"summary"`
}

func ToolOutcomeForError(err error) *ToolOutcome {
	outcome := &ToolOutcome{Status: ToolOutcomeCompleted}
	if err != nil {
		outcome.Status = ToolOutcomeFailed
		outcome.Error = err.Error()
		if errors.Is(err, context.Canceled) {
			outcome.Status = ToolOutcomeCancelled
		}
	}
	return outcome
}

// Message represents a single message in the conversation history.
type Message struct {
	// ID optional stable id for merge semantics: AddMessage replaces an existing
	// message with the same non-empty ID instead of appending (LangGraph add_messages style).
	ID          string            `json:"id,omitempty"`
	Role        Role              `json:"role"`
	Content     string            `json:"content,omitempty"`
	ToolCalls   []ToolCall        `json:"tool_calls,omitempty"`
	ToolCallID  string            `json:"tool_call_id,omitempty"`
	ToolOutcome *ToolOutcome      `json:"tool_outcome,omitempty"`
	ToolDiffs   []FileDiff        `json:"tool_diffs,omitempty"`
	Compaction  *CompactionRecord `json:"compaction,omitempty"`
	Name        string            `json:"name,omitempty"`
	Type        MessageType       `json:"type,omitempty"`
	Metadata    map[string]any    `json:"metadata,omitempty"`
	// CacheControl is an optional Anthropic cache_control marker for prompt caching.
	// When set, providers that support caching (e.g. Anthropic) will add cache_control
	// breakpoints to the corresponding content blocks.
	CacheControl *CacheControlMarker `json:"cache_control,omitempty"`
	// Blocks optional multi-segment body (for example text, thinking, images).
	// DefaultConvertToLLM collapses text/thinking into Content and preserves any
	// richer blocks for providers that support multipart content.
	Blocks []ContentBlock `json:"blocks,omitempty"`
	// InvocationID optionally correlates this message with one provider call.
	InvocationID string `json:"invocation_id,omitempty"`
}

// IsStandard returns true if the message is a standard LLM message (no custom type).
func (m Message) IsStandard() bool {
	return m.Type == "" || m.Type == MessageTypeStandard
}

// Clone returns a deep copy of the message. All reference-type fields (ToolCalls,
// Blocks, Metadata) are independently copied so that mutations to the clone never
// affect the original.
func (m Message) Clone() Message {
	cp := m
	cp.ToolDiffs = cloneFileDiffs(m.ToolDiffs)
	if m.ToolOutcome != nil {
		outcome := *m.ToolOutcome
		cp.ToolOutcome = &outcome
	}
	if m.Compaction != nil {
		record := *m.Compaction
		cp.Compaction = &record
	}
	if m.CacheControl != nil {
		marker := *m.CacheControl
		cp.CacheControl = &marker
	}
	if len(m.ToolCalls) > 0 {
		cp.ToolCalls = make([]ToolCall, len(m.ToolCalls))
		copy(cp.ToolCalls, m.ToolCalls)
	}
	if len(m.Blocks) > 0 {
		cp.Blocks = make([]ContentBlock, len(m.Blocks))
		copy(cp.Blocks, m.Blocks)
		for i := range cp.Blocks {
			cp.Blocks[i].Audience = append([]Role(nil), m.Blocks[i].Audience...)
		}
	}
	if len(m.Metadata) > 0 {
		cp.Metadata = deepCopyMap(m.Metadata)
	}
	return cp
}

func deepCopyMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = deepCopyAny(v)
	}
	return dst
}

func deepCopyAny(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return deepCopyMap(val)
	case []any:
		cp := make([]any, len(val))
		for i, elem := range val {
			cp[i] = deepCopyAny(elem)
		}
		return cp
	case []string:
		return append([]string(nil), val...)
	case []byte:
		return append([]byte(nil), val...)
	default:
		return v
	}
}

// ConvertToLLMFunc transforms internal messages into the format expected by the provider.
// It should filter out UI-only messages, convert custom types to standard roles, etc.
type ConvertToLLMFunc func(msgs []Message) []Message

// DefaultConvertToLLM keeps standard messages as-is and strips custom types
// down to their basic role + content.
func DefaultConvertToLLM(msgs []Message) []Message {
	out := make([]Message, 0, len(msgs))
	for _, msg := range msgs {
		msg.ToolDiffs = nil
		projected := forModelAudience(msg)
		if len(msg.Blocks) != len(projected.Blocks) && projected.Content == "" && len(projected.Blocks) == 0 && len(projected.ToolCalls) == 0 {
			continue
		}
		msg = projected
		if msg.IsStandard() {
			if len(msg.Blocks) > 0 {
				msg = MessageCollapseForLLM(msg, false)
			}
			out = append(out, msg)
			continue
		}
		switch msg.Type {
		case MessageTypeCompactionSummary, MessageTypeBranchSummary:
			out = append(out, Message{
				Role:       msg.Role,
				Content:    msg.Content,
				ToolCalls:  msg.ToolCalls,
				ToolCallID: msg.ToolCallID,
				Name:       msg.Name,
			})
		case MessageTypeCustom:
			// Skip custom-only messages by default
		default:
			out = append(out, Message{
				Role:    msg.Role,
				Content: msg.Content,
			})
		}
	}
	return out
}

// NormalizeToolCallHistory inserts synthetic tool results for assistant tool
// calls that do not have a matching result in the immediately following tool
// message group. The returned slice is safe to send to providers that require
// every tool call to have a corresponding result.
func NormalizeToolCallHistory(msgs []Message) []Message {
	if len(msgs) == 0 {
		return nil
	}

	out := make([]Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		msg := msgs[i]
		out = append(out, msg)
		if msg.Role != RoleAssistant || len(msg.ToolCalls) == 0 {
			continue
		}

		matched := make(map[string]bool, len(msg.ToolCalls))
		for i+1 < len(msgs) && msgs[i+1].Role == RoleTool {
			i++
			toolMsg := msgs[i]
			matched[toolMsg.ToolCallID] = true
			out = append(out, toolMsg)
		}
		for _, call := range msg.ToolCalls {
			if call.ID == "" || matched[call.ID] {
				continue
			}
			out = append(out, Message{
				Role:        RoleTool,
				ToolCallID:  call.ID,
				Name:        call.Name,
				Content:     fmt.Sprintf("Tool call %s was interrupted before it produced a result.", call.Name),
				ToolOutcome: &ToolOutcome{Status: ToolOutcomeCancelled},
			})
		}
	}
	return out
}
