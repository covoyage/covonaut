//go:build darwin

package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func trashPathPlatform(ctx context.Context, abs string, info os.FileInfo) error {
	_ = info
	if !forceTrashMove() {
		if err := finderTrash(ctx, abs); err == nil {
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home directory: %w", err)
	}
	return moveToDir(abs, filepath.Join(home, ".Trash"))
}

func finderTrash(ctx context.Context, abs string) error {
	const script = `on run argv
tell application "Finder" to delete POSIX file (item 1 of argv)
end run`
	cmd := exec.CommandContext(ctx, "osascript", "-e", script, "--", abs)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("finder trash: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func applescriptString(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
