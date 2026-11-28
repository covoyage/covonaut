package acp

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/covoyage/covonaut/agentcore"
)

func toolInputMap(input any) map[string]any {
	if args, ok := input.(map[string]any); ok {
		return args
	}
	data, err := json.Marshal(input)
	if err != nil {
		slog.Warn("decode ACP tool presentation input", "error", err)
		return nil
	}
	return parseToolArgs(string(data))
}

func toolStartUpdate(cwd string, call agentcore.ToolCall) SessionUpdate {
	args := parseToolArgs(call.Arguments)
	return SessionUpdate{
		SessionUpdate: "tool_call", ToolCallID: call.ID, Title: BuildToolTitle(call.Name, args),
		Kind: ToolKind(call.Name), Status: "in_progress", RawInput: args,
		Locations: toolLocations(cwd, call.Name, args),
	}
}

func toolResultUpdate(cwd string, call agentcore.ToolCall, message agentcore.Message, status, detail string) SessionUpdate {
	update := toolStartUpdate(cwd, call)
	update.SessionUpdate, update.Status = "tool_call_update", status
	output := message.Content
	if detail != "" && !strings.Contains(output, detail) {
		if output != "" {
			output += "\n"
		}
		output += detail
	}
	update.RawOutput = output
	content := make([]ToolCallContent, 0, len(message.Blocks)+1)
	var displayed strings.Builder
	publishMessageText("", message, func(_ string, params any) {
		block := params.(SessionNotification).Update.Content
		content = append(content, ToolCallContent{Type: "content", Content: block})
		if text, ok := block.(TextContentBlock); ok {
			displayed.WriteString(text.Text)
		}
	})
	if detail != "" && !strings.Contains(displayed.String(), detail) {
		content = append(content, ToolCallContent{Type: "content", Content: TextContentBlock{Type: "text", Text: detail}})
	}
	for _, diff := range message.ToolDiffs {
		newText := diff.NewText
		content = append(content, ToolCallContent{Type: "diff", Path: diff.Path, OldText: diff.OldText, NewText: &newText})
	}
	update.Content = content
	return update
}

func toolLocations(cwd, name string, args map[string]any) []ToolCallLocation {
	var paths []string
	addField := func(key string) {
		if path, ok := args[key].(string); ok && path != "" {
			paths = append(paths, path)
		}
	}
	switch name {
	case "read", "read_file", "read_image", "write", "write_file", "edit", "edit_block", "patch", "append_file", "delete", "delete_file":
		addField("path")
		if len(paths) == 0 {
			addField("file_path")
		}
		if name == "read" {
			if items, ok := args["paths"].([]any); ok {
				for _, item := range items {
					if path, ok := item.(string); ok {
						paths = append(paths, path)
					}
				}
			}
		}
	case "search_files", "grep", "glob":
		addField("path")
		if len(paths) == 0 && cwd != "" {
			paths = append(paths, cwd)
		}
	case "bash", "terminal":
		addField("workdir")
		if len(paths) == 0 {
			addField("cwd")
		}
		if len(paths) == 0 && cwd != "" {
			paths = append(paths, cwd)
		}
	case "apply_patch":
		patch, _ := args["patch"].(string)
		for _, line := range strings.Split(patch, "\n") {
			line = strings.TrimSpace(line)
			for _, prefix := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "} {
				if strings.HasPrefix(line, prefix) {
					paths = append(paths, strings.TrimSpace(strings.TrimPrefix(line, prefix)))
				}
			}
			if rest, ok := strings.CutPrefix(line, "*** Move File: "); ok {
				if from, to, ok := strings.Cut(rest, " -> "); ok {
					paths = append(paths, strings.TrimSpace(from), strings.TrimSpace(to))
				}
			}
		}
	case "move":
		addField("source")
		addField("dest")
		if len(paths) == 1 {
			addField("destination")
		}
	default:
		return nil
	}
	var locations []ToolCallLocation
	seen := make(map[string]bool)
	for _, path := range paths {
		if path == "" || validURI(path) {
			continue
		}
		if path == "~" || strings.HasPrefix(path, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				slog.Warn("resolve ACP tool location", "error", err)
				continue
			}
			path = filepath.Join(home, strings.TrimPrefix(path, "~"))
		}
		if !filepath.IsAbs(path) {
			if !filepath.IsAbs(cwd) {
				continue
			}
			path = filepath.Join(cwd, path)
		}
		path = filepath.Clean(path)
		if !seen[path] {
			locations = append(locations, ToolCallLocation{Path: path})
			seen[path] = true
		}
	}
	return locations
}
