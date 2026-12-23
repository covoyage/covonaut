package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/covoyage/covonaut/agentcore"
)

// DeleteOperations defines pluggable operations for the delete tool.
type DeleteOperations interface {
	Stat(path string) (os.FileInfo, error)
	Remove(path string) error
	RemoveAll(path string) error
}

// DefaultDeleteOperations uses the local filesystem.
type DefaultDeleteOperations struct{}

func (d DefaultDeleteOperations) Stat(path string) (os.FileInfo, error) { return os.Stat(path) }
func (d DefaultDeleteOperations) Remove(path string) error              { return TrashPath(path) }
func (d DefaultDeleteOperations) RemoveAll(path string) error           { return TrashPath(path) }

// DeleteToolConfig configures the delete tool.
type DeleteToolConfig struct {
	Operations DeleteOperations
	// ProtectedPaths are paths that cannot be deleted (exact match or prefix).
	ProtectedPaths []string
}

func (c *DeleteToolConfig) defaults() {
	if c.Operations == nil {
		c.Operations = DefaultDeleteOperations{}
	}
}

// DeleteToolInput is the JSON arguments for the delete tool.
type DeleteToolInput struct {
	Path    string `json:"path"`
	Confirm bool   `json:"confirm,omitempty"`
}

// isProtected checks if a path is protected from deletion.
func isProtected(path string, protected []string) bool {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return true
	}
	absPath = filepath.Clean(absPath)
	resolvedPath := resolveComparablePath(absPath, false)
	for _, p := range protected {
		absP, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		absP = filepath.Clean(absP)
		resolvedP := resolveComparablePath(absP, false)
		if matchesProtectedPrefix(absPath, absP) || matchesProtectedPrefix(resolvedPath, resolvedP) ||
			matchesProtectedPrefix(absPath, resolvedP) || matchesProtectedPrefix(resolvedPath, absP) {
			return true
		}
	}
	return false
}

func matchesProtectedPrefix(path, prefix string) bool {
	if path == prefix {
		return true
	}
	sep := string(filepath.Separator)
	if strings.HasSuffix(prefix, sep) {
		return strings.HasPrefix(path, prefix)
	}
	return strings.HasPrefix(path, prefix+sep)
}

// NewDeleteTool creates a file/directory deletion tool.
func NewDeleteTool(cwd string, cfg *DeleteToolConfig) *agentcore.Tool {
	if cfg == nil {
		cfg = &DeleteToolConfig{}
	}
	cfg.defaults()

	return &agentcore.Tool{
		Name: "delete",
		Description: "Delete a file or directory. Files and directories are moved to the platform trash so they can be restored. " +
			"Requires explicit confirmation for directories. " +
			"Protected paths (e.g. system directories) cannot be deleted.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "Path to file or directory to delete",
				},
				"confirm": map[string]any{
					"type":        "boolean",
					"description": "Must be true to confirm deletion of directories",
				},
			},
			"required": []any{"path"},
		},
		Func: func(ctx context.Context, args json.RawMessage) (any, error) {
			var input DeleteToolInput
			if err := json.Unmarshal(args, &input); err != nil {
				return resultErrf("invalid arguments: %w", err)
			}

			if input.Path == "" {
				return resultErrf("path is required")
			}

			resolved := resolvePath(input.Path, cwd)

			// Check if protected (cannot be bypassed with confirm=true).
			if isProtected(resolved, cfg.ProtectedPaths) {
				return resultErrf("path '%s' is protected and cannot be deleted", input.Path)
			}

			info, err := cfg.Operations.Stat(resolved)
			if err != nil {
				if os.IsNotExist(err) {
					return resultErrf("path not found: %s", input.Path)
				}
				return resultErrf("cannot stat path: %w", err)
			}

			isDir := info.IsDir()

			// Directories require confirmation.
			if isDir && !input.Confirm {
				return resultErrf("'%s' is a directory. Set confirm=true to delete it and all contents.", input.Path)
			}

			// Perform deletion.
			if _, isDefault := cfg.Operations.(DefaultDeleteOperations); isDefault {
				err = TrashPathContext(ctx, resolved)
			} else if isDir {
				err = cfg.Operations.RemoveAll(resolved)
			} else {
				err = cfg.Operations.Remove(resolved)
			}
			if err != nil {
				return resultErrf("failed to delete: %w", err)
			}

			itemType := "file"
			if isDir {
				itemType = "directory"
			}
			return result(fmt.Sprintf("Moved %s to trash: %s", itemType, input.Path), nil)
		},
	}
}
