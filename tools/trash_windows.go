//go:build windows

package tools

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func trashPathPlatform(ctx context.Context, abs string, info os.FileInfo) error {
	method := "DeleteFile"
	if info.IsDir() {
		method = "DeleteDirectory"
	}
	script := fmt.Sprintf(
		`Add-Type -AssemblyName Microsoft.VisualBasic; [Microsoft.VisualBasic.FileIO.FileSystem]::%s(%s, 'OnlyErrorDialogs', 'SendToRecycleBin')`,
		method, powershellString(abs),
	)
	ps := resolvePowerShell()
	if ps == "" {
		return fmt.Errorf("powershell is required to send files to the Recycle Bin")
	}
	cmd := exec.CommandContext(ctx, ps, "-NoProfile", "-NoLogo", "-NonInteractive", "-Command", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("recycle bin: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func powershellString(s string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(s))
	return fmt.Sprintf("[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s'))", encoded)
}
