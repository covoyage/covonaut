package acp

import (
	"encoding/json"

	"github.com/covoyage/covonaut/agentcore"
)

func permissionDiffContent(raw json.RawMessage) ([]ToolCallContent, error) {
	diffs, err := agentcore.DecodeFileDiffs(raw)
	if err != nil {
		return nil, err
	}
	var content []ToolCallContent
	for _, diff := range diffs {
		content = append(content, ToolCallContent{Type: "diff", Path: diff.Path, OldText: diff.OldText, NewText: &diff.NewText})
	}
	return content, nil
}
