//go:build !darwin && !linux && !windows

package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

func trashPathPlatform(ctx context.Context, abs string, info os.FileInfo) error {
	_ = ctx
	_ = info
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home directory: %w", err)
	}
	return moveToDir(abs, filepath.Join(home, ".Trash"))
}
