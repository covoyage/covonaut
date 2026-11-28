package agentcore

import "context"

type toolCallIDContextKey struct{}

func (a *Agent) ToolCallIDForContext(ctx context.Context) string {
	id, _ := ctx.Value(toolCallIDContextKey{}).(string)
	return id
}
