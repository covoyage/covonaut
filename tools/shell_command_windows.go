//go:build windows

package tools

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// resolvePowerShell finds a native PowerShell executable once: pwsh
// (PowerShell 7+) first, then the built-in Windows PowerShell 5.1.
var (
	shellPwshOnce sync.Once
	shellPwshPath string
)

func resolvePowerShell() string {
	shellPwshOnce.Do(func() {
		for _, name := range []string{"pwsh", "powershell"} {
			if p, err := exec.LookPath(name); err == nil {
				shellPwshPath = p
				return
			}
		}
	})
	return shellPwshPath
}

// newShellCommand prefers native PowerShell over cmd.exe: modern Windows
// setups standardize on PowerShell, and POSIX-flavored commands the model
// emits (ls, rm, cat, env vars) map to PowerShell far better than to
// cmd.exe. Falls back to COMSPEC/cmd.exe when no PowerShell is installed.
func newShellCommand(command string) *exec.Cmd {
	if ps := resolvePowerShell(); ps != "" {
		return exec.Command(ps, "-NoProfile", "-NoLogo", "-NonInteractive", "-Command", command)
	}
	shell := os.Getenv("COMSPEC")
	if shell == "" {
		shell = "cmd.exe"
	}
	return exec.Command(shell, "/D", "/S", "/C", command)
}

// platformCommandAllowed rejects PowerShell/cmd.exe metacharacters and dynamic
// execution constructs that the POSIX bash parser does not model when an
// allow-list or block-list is configured on Windows.
func platformCommandAllowed(command string, allow, block []string) error {
	if len(allow) == 0 && len(block) == 0 {
		return nil
	}
	lower := strings.ToLower(command)
	// Backtick is PowerShell's escape character; % is cmd.exe expansion;
	// @() / $() / ${} / & / . invoke subexpressions or call operators.
	for _, token := range []string{"`", "%", "$(", "${", "@(", "^"} {
		if strings.Contains(command, token) {
			return fmt.Errorf("Windows shell metacharacter %q is not allowed with command filtering enabled", token)
		}
	}
	for _, kw := range []string{"invoke-expression", "iex ", "iex;", "iex|", "-encodedcommand", "-enc ", "start-process", "invoke-command", "icm "} {
		if strings.Contains(lower, kw) {
			return fmt.Errorf("PowerShell construct %q is not allowed with command filtering enabled", strings.TrimSpace(kw))
		}
	}
	if len(allow) > 0 {
		// Reject call operator and dot-sourcing that cannot be validated by the POSIX AST.
		trimmed := strings.TrimSpace(command)
		if strings.HasPrefix(trimmed, "&") || strings.HasPrefix(trimmed, ". ") {
			return fmt.Errorf("PowerShell call/dot-source operator is not allowed with allow-list")
		}
	}
	return nil
}
