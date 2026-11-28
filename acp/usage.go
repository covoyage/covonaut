package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/covoyage/covonaut/agentcore"
)

// ContextUsageProvider estimates current request input, not cumulative billed tokens.
// A non-positive size means that a context window is not known.
type ContextUsageProvider interface {
	ContextUsage(context.Context) (used, size int64, err error)
}

func contextUsage(ctx context.Context, agent AgentInstance) (used, size int64, err error) {
	if provider, ok := agent.(ContextUsageProvider); ok {
		return provider.ContextUsage(ctx)
	}
	core := agent.Core()
	size = core.Config().ContextWindow
	if size <= 0 {
		return 0, 0, nil
	}
	request, err := core.PreviewModelRequest(ctx, core.State().Messages())
	if err != nil {
		return 0, 0, err
	}
	for _, tool := range request.Tools {
		if _, err := json.Marshal(tool.Parameters); err != nil {
			return 0, 0, fmt.Errorf("estimate tool %q: %w", tool.Name, err)
		}
	}
	return agentcore.EstimateMessagesTokens(request.Messages) + agentcore.EstimateToolDefinitionsTokens(request.Tools), size, nil
}

func (s *Server) publishContextUsage(ctx context.Context, state *sessionState) {
	used, size, err := contextUsage(ctx, state.Agent)
	if err == nil && used < 0 {
		err = fmt.Errorf("invalid estimated context usage: %d", used)
	}
	if err != nil {
		s.logger.Warn("report ACP context usage", "session_id", state.SessionID, "error", err)
		return
	}
	if size <= 0 {
		return
	}
	s.writeNotification("session/update", SessionNotification{SessionID: state.SessionID, Update: SessionUpdate{
		SessionUpdate: "usage_update", Used: &used, Size: &size,
		Meta: map[string]any{"io.covoyage/contextUsage": map[string]any{"estimated": true}},
	}})
}

type promptUsage struct {
	mu      sync.Mutex
	agent   AgentInstance
	byModel map[string]agentcore.TokenUsage
}

func newPromptUsage(agent AgentInstance) *promptUsage {
	return &promptUsage{agent: agent, byModel: make(map[string]agentcore.TokenUsage)}
}

func (p *promptUsage) observe(event agentcore.Event) {
	ev, ok := event.(*agentcore.ObservedUsageEvent)
	if !ok {
		return
	}
	model := ev.Model
	if resolver, ok := p.agent.(interface{ UsageModelID(string) string }); ok {
		model = resolver.UsageModelID(model)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	total := p.byModel[model]
	total.PromptTokens += ev.Usage.PromptTokens
	total.CompletionTokens += ev.Usage.CompletionTokens
	total.CacheReadTokens += ev.Usage.CacheReadTokens
	total.CacheWriteTokens += ev.Usage.CacheWriteTokens
	total.TotalTokens += ev.Usage.TotalTokens
	p.byModel[model] = total
}

func acpUsage(value agentcore.TokenUsage) *Usage {
	return &Usage{
		InputTokens: int(value.PromptTokens), OutputTokens: int(value.CompletionTokens),
		TotalTokens: int(value.TotalTokens),
		Meta: map[string]any{"io.covoyage/cacheTokens": map[string]int64{
			"read": value.CacheReadTokens, "write": value.CacheWriteTokens,
		}},
	}
}

func (p *promptUsage) result() (*Usage, map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.byModel) == 0 {
		return nil, nil
	}
	var total agentcore.TokenUsage
	byModel := make(map[string]*Usage, len(p.byModel))
	for model, value := range p.byModel {
		byModel[model] = acpUsage(value)
		total.PromptTokens += value.PromptTokens
		total.CompletionTokens += value.CompletionTokens
		total.CacheReadTokens += value.CacheReadTokens
		total.CacheWriteTokens += value.CacheWriteTokens
		total.TotalTokens += value.TotalTokens
	}
	return acpUsage(total), map[string]any{"modelId": p.agent.Model(), "covo": map[string]any{"usageByModel": byModel}}
}
