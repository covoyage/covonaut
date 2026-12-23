package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/covoyage/covonaut/agentcore"
)

// FindOperations defines pluggable operations for the find tool.
type FindOperations interface {
	Exists(path string) bool
	Glob(pattern string, cwd string, ignore []string, limit int) ([]string, error)
}

// DefaultFindOperations uses the local filesystem.
type DefaultFindOperations struct{}

func (d DefaultFindOperations) Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
func (d DefaultFindOperations) Glob(pattern string, cwd string, ignore []string, limit int) ([]string, error) {
	var results []string
	err := filepath.WalkDir(cwd, func(path string, info os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			for _, i := range ignore {
				if matched, _ := filepath.Match(i, filepath.Base(path)); matched {
					return filepath.SkipDir
				}
			}
			return nil
		}
		matched, _ := filepath.Match(pattern, filepath.Base(path))
		if !matched {
			// Try doublestar-style matching for **/ patterns.
			if strings.Contains(pattern, "**") {
				matched, _ = filepath.Match(pattern, path)
			}
		}
		if matched {
			results = append(results, path)
			if len(results) >= limit {
				return filepath.SkipAll
			}
		}
		return nil
	})
	return results, err
}

// FindToolConfig configures the find tool.
type FindToolConfig struct {
	Operations FindOperations
	MaxBytes   int64
	Limit      int
}

func (c *FindToolConfig) defaults() {
	if c.Operations == nil {
		c.Operations = DefaultFindOperations{}
	}
	if c.MaxBytes <= 0 {
		c.MaxBytes = 50 * 1024
	}
	if c.Limit <= 0 {
		c.Limit = 1000
	}
}

// FindToolInput is the JSON arguments for the find tool.
type FindToolInput struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path,omitempty"`
	Limit   *int   `json:"limit,omitempty"`
}

// FindToolDetails carries truncation metadata.
type FindToolDetails struct {
	Truncation         *TruncationResult `json:"truncation,omitempty"`
	ResultLimitReached *int              `json:"result_limit_reached,omitempty"`
}

// NewFindTool creates a file search tool.
func NewFindTool(cwd string, cfg *FindToolConfig) *agentcore.Tool {
	if cfg == nil {
		cfg = &FindToolConfig{}
	}
	cfg.defaults()

	return &agentcore.Tool{
		Name: "find",
		Description: fmt.Sprintf("Search for files by glob pattern. Returns matching file paths relative to the search directory. "+
			"Respects .gitignore. Output is truncated to %d results or %s (whichever is hit first).", cfg.Limit, FormatSize(cfg.MaxBytes)),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "Glob pattern to match files, e.g. '*.ts', '**/*.json', or 'src/**/*.spec.ts'"},
				"path":    map[string]any{"type": "string", "description": "Directory to search in (default: current directory)"},
				"limit":   map[string]any{"type": "integer", "description": fmt.Sprintf("Maximum number of results (default: %d)", cfg.Limit)},
			},
			"required": []any{"pattern"},
		},
		Func: func(ctx context.Context, args json.RawMessage) (any, error) {
			var input FindToolInput
			if err := json.Unmarshal(args, &input); err != nil {
				return resultErrf("invalid arguments: %w", err)
			}

			searchPath := resolveReadPath(input.Path, cwd)
			if searchPath == "" {
				searchPath = cwd
			}

			if !cfg.Operations.Exists(searchPath) {
				return resultErrf("path not found: %s", input.Path)
			}

			limit := cfg.Limit
			if input.Limit != nil && *input.Limit > 0 {
				limit = *input.Limit
			}

			// Honor custom FindOperations (e.g. remote/mocked backends) by only
			// using the local fd binary with DefaultFindOperations.
			if _, isDefault := cfg.Operations.(DefaultFindOperations); isDefault {
				if fdPath, err := exec.LookPath("fd"); err == nil {
					return runFd(ctx, fdPath, searchPath, input.Pattern, limit, cfg)
				}
			}

			// Fallback to filepath.Glob.
			return runGlob(ctx, searchPath, input.Pattern, limit, cfg)
		},
	}
}

const (
	maxFdIgnoreFiles = 64
	maxFdOutputLines = 50000
)

func runFd(ctx context.Context, fdPath, searchPath, pattern string, limit int, cfg *FindToolConfig) (any, error) {
	args := []string{"--glob", "--color=never", "--hidden"}

	// Collect up to maxFdIgnoreFiles .gitignore files, avoiding E2BIG argv overflow.
	gitignoreCount := 0
	filepath.WalkDir(searchPath, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return filepath.SkipAll
		}
		if d.IsDir() {
			base := filepath.Base(path)
			if base == ".git" || base == "node_modules" || base == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Base(path) == ".gitignore" {
			args = append(args, "--ignore-file", path)
			gitignoreCount++
			if gitignoreCount >= maxFdIgnoreFiles {
				return filepath.SkipAll
			}
		}
		return nil
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args = append(args, "--", pattern, searchPath)

	cmd := exec.CommandContext(ctx, fdPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return runGlob(ctx, searchPath, pattern, limit, cfg)
	}
	if err := cmd.Start(); err != nil {
		return runGlob(ctx, searchPath, pattern, limit, cfg)
	}

	var lines []string
	maxLines := maxFdOutputLines
	if limit > 0 && limit*4 > maxLines {
		maxLines = limit * 4
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	capped := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		lines = append(lines, line)
		if len(lines) >= maxLines {
			capped = true
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			break
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !capped {
		if waitErr != nil {
			if stderr.Len() > 0 {
				return resultErrf("fd error: %s", strings.TrimSpace(stderr.String()))
			}
			return runGlob(ctx, searchPath, pattern, limit, cfg)
		}
		if scanErr != nil {
			return runGlob(ctx, searchPath, pattern, limit, cfg)
		}
	}

	if len(lines) == 0 {
		return result("No files found matching pattern", nil)
	}
	return formatFindResults(lines, searchPath, limit, cfg)
}

func runGlob(ctx context.Context, searchPath, pattern string, limit int, cfg *FindToolConfig) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, isDefault := cfg.Operations.(DefaultFindOperations); isDefault {
		var results []string
		ignore := []string{"node_modules", ".git"}
		err := filepath.WalkDir(searchPath, func(path string, info os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if ctx.Err() != nil {
				return filepath.SkipAll
			}
			if info.IsDir() {
				for _, i := range ignore {
					if matched, _ := filepath.Match(i, filepath.Base(path)); matched {
						return filepath.SkipDir
					}
				}
				return nil
			}
			matched, _ := filepath.Match(pattern, filepath.Base(path))
			if !matched && strings.Contains(pattern, "**") {
				matched, _ = filepath.Match(pattern, path)
			}
			if matched {
				results = append(results, path)
				if len(results) >= limit {
					return filepath.SkipAll
				}
			}
			return nil
		})
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return resultErrf("search failed: %w", err)
		}
		return formatFindResults(results, searchPath, limit, cfg)
	}
	results, err := cfg.Operations.Glob(pattern, searchPath, []string{"node_modules", ".git"}, limit)
	if err != nil {
		return resultErrf("search failed: %w", err)
	}
	return formatFindResults(results, searchPath, limit, cfg)
}

func formatFindResults(results []string, searchPath string, limit int, cfg *FindToolConfig) (any, error) {
	if len(results) == 0 {
		return result("No files found matching pattern", nil)
	}

	cleanSearch := filepath.Clean(searchPath)
	sep := string(filepath.Separator)
	searchPrefix := cleanSearch
	if !strings.HasSuffix(searchPrefix, sep) {
		searchPrefix += sep
	}

	var relativized []string
	for _, line := range results {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		hadTrailingSlash := strings.HasSuffix(line, "/") || strings.HasSuffix(line, sep)
		cleanLine := filepath.Clean(line)
		if cleanLine == cleanSearch {
			continue
		}
		relPath := cleanLine
		if strings.HasPrefix(cleanLine, searchPrefix) {
			relPath = cleanLine[len(searchPrefix):]
		} else if rel, err := filepath.Rel(cleanSearch, cleanLine); err == nil {
			relPath = rel
		}
		if hadTrailingSlash && !strings.HasSuffix(relPath, "/") {
			relPath += "/"
		}
		relativized = append(relativized, filepath.ToSlash(relPath))
	}
	if len(relativized) == 0 {
		return result("No files found matching pattern", nil)
	}

	sort.Strings(relativized)
	if len(relativized) > limit {
		relativized = relativized[:limit]
	}
	rawOutput := strings.Join(relativized, "\n")
	truncation := TruncateHead(rawOutput, TruncationOptions{MaxBytes: int(cfg.MaxBytes), MaxLines: 1<<31 - 1})
	output := truncation.Content

	var details FindToolDetails
	var notices []string
	if len(results) >= limit {
		notices = append(notices, fmt.Sprintf("%d results limit reached", limit))
		details.ResultLimitReached = &limit
	}
	if truncation.Truncated {
		notices = append(notices, fmt.Sprintf("%s limit reached", FormatSize(cfg.MaxBytes)))
		details.Truncation = &truncation
	}
	if len(notices) > 0 {
		output += fmt.Sprintf("\n\n[%s]", strings.Join(notices, ". "))
	}

	return result(output, details)
}
