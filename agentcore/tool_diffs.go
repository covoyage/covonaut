package agentcore

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// FileDiff is committed, presentation-only tool output, not model context.
type FileDiff struct {
	Path    string  `json:"path"`
	OldText *string `json:"oldText"`
	NewText string  `json:"newText"`
}

// ToolDiffCarrier exposes snapshots without changing the textual tool result.
type ToolDiffCarrier interface{ ToolDiffsJSON() json.RawMessage }
type ToolResultUnwrapper interface{ ToolResultValue() any }

type toolPresentation struct{ diffs []FileDiff }
type toolPresentationKey struct{}

func cloneFileDiffs(diffs []FileDiff) []FileDiff {
	if diffs == nil {
		return nil
	}
	cloned := append([]FileDiff{}, diffs...)
	for i := range cloned {
		if cloned[i].OldText != nil {
			old := *cloned[i].OldText
			cloned[i].OldText = &old
		}
	}
	return cloned
}

func ValidateToolDiffs(message Message) error {
	if len(message.ToolDiffs) > 0 && message.Role != RoleTool {
		return fmt.Errorf("file diffs must belong to a tool result")
	}
	for _, diff := range message.ToolDiffs {
		if !filepath.IsAbs(diff.Path) || strings.ContainsRune(diff.Path, 0) || !utf8.ValidString(diff.NewText) ||
			strings.ContainsRune(diff.NewText, 0) || diff.OldText != nil && (!utf8.ValidString(*diff.OldText) || strings.ContainsRune(*diff.OldText, 0)) {
			return fmt.Errorf("invalid committed file diff for %q", diff.Path)
		}
	}
	return nil
}

func collectToolDiffs(presentation *toolPresentation, value any) error {
	carrier, ok := value.(ToolDiffCarrier)
	if !ok {
		return nil
	}
	decoded, err := DecodeFileDiffs(carrier.ToolDiffsJSON())
	if err != nil {
		return err
	}
	presentation.diffs = append(presentation.diffs, decoded...)
	return nil
}

// DecodeFileDiffs validates the common JSON format for planned and committed snapshots.
func DecodeFileDiffs(raw json.RawMessage) ([]FileDiff, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("file diffs require valid UTF-8 JSON")
	}
	var diffs []struct {
		Path    string          `json:"path"`
		OldText json.RawMessage `json:"oldText"`
		NewText *string         `json:"newText"`
	}
	if err := json.Unmarshal(raw, &diffs); err != nil {
		return nil, fmt.Errorf("decode file diffs: %w", err)
	}
	var decoded []FileDiff
	for _, diff := range diffs {
		if diff.NewText == nil || len(diff.OldText) == 0 {
			return nil, fmt.Errorf("file diff requires oldText and newText")
		}
		var old *string
		if err := json.Unmarshal(diff.OldText, &old); err != nil {
			return nil, fmt.Errorf("decode before-image: %w", err)
		}
		decoded = append(decoded, FileDiff{Path: diff.Path, OldText: old, NewText: *diff.NewText})
	}
	if err := ValidateToolDiffs(Message{Role: RoleTool, ToolDiffs: decoded}); err != nil {
		return nil, err
	}
	return decoded, nil
}
