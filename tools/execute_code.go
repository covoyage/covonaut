package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/covoyage/covonaut/agentcore"
)

// headTailBuffer bounds captured output during execution while retaining the
// beginning and end of oversized streams.
type headTailBuffer struct {
	headMax   int
	tailMax   int
	head      []byte
	tail      []byte
	truncated bool
}

func newHeadTailBuffer(totalMax int) *headTailBuffer {
	if totalMax <= 0 {
		totalMax = 50 * 1024
	}
	headMax := totalMax / 2
	tailMax := totalMax - headMax
	return &headTailBuffer{headMax: headMax, tailMax: tailMax}
}

func (b *headTailBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if len(b.head) < b.headMax {
		rem := b.headMax - len(b.head)
		if len(p) <= rem {
			b.head = append(b.head, p...)
			return origLen, nil
		}
		b.head = append(b.head, p[:rem]...)
		p = p[rem:]
	}
	if len(p) == 0 {
		return origLen, nil
	}
	if len(p) >= b.tailMax {
		b.truncated = true
		b.tail = append(b.tail[:0], p[len(p)-b.tailMax:]...)
		return origLen, nil
	}
	b.tail = append(b.tail, p...)
	if len(b.tail) > b.tailMax {
		b.truncated = true
		excess := len(b.tail) - b.tailMax
		b.tail = append([]byte(nil), b.tail[excess:]...)
	}
	return origLen, nil
}

func (b *headTailBuffer) String(marker string) string {
	if !b.truncated {
		return string(b.head) + string(b.tail)
	}
	head := trimValidUTF8End(string(b.head))
	tail := string(trimLeadingUTF8Continuation(b.tail))
	return head + marker + tail
}

func trimValidUTF8End(s string) string {
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func truncateUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

var blockedEnvPrefixes = []string{
	"KEY", "TOKEN", "SECRET", "PASSWORD", "CREDENTIAL", "AUTH",
}

var safeEnvPrefixes = []string{
	"PATH", "HOME", "USER", "LANG", "LC_", "TERM", "TMPDIR", "TMP", "TEMP",
	"SHELL", "LOGNAME", "XDG_", "PYTHON", "VIRTUAL_ENV", "CONDA",
}

func scrubEnv() []string {
	var cleaned []string
outer:
	for _, e := range os.Environ() {
		name, _, _ := strings.Cut(e, "=")
		upper := strings.ToUpper(name)

		for _, block := range blockedEnvPrefixes {
			if strings.Contains(upper, block) {
				continue outer
			}
		}

		safe := false
		for _, prefix := range safeEnvPrefixes {
			if strings.HasPrefix(upper, prefix) {
				safe = true
				break
			}
		}
		if safe {
			cleaned = append(cleaned, e)
		}
	}
	return cleaned
}

type ExecuteCodeToolConfig struct {
	// PythonCommand is the python interpreter path. Default: "python3".
	PythonCommand string
	// CommandTimeout is the max execution time per call. Default: 120s.
	CommandTimeout time.Duration
	// MaxOutputBytes is the max stdout bytes. Default: 50KB.
	MaxOutputBytes int64

	// ToolResolver, when set, enables Programmatic Tool Calling (PTC): the
	// executed script can call back into other agent tools via RPC without
	// their responses ever entering the LLM's context -- only the script's
	// own stdout does. Nil (default) disables PTC entirely; existing callers
	// that don't set this get identical behavior to before PTC existed.
	//
	// The invoker is expected to run the tool through the same hook
	// pipeline as normal model-issued tool calls (e.g.
	// agentcore.Agent.InvokeTool), so audit logging, guardrails, etc. still
	// apply to PTC calls.
	ToolInvoker func(ctx context.Context, name string, args json.RawMessage) (string, error)

	// AllowedTools restricts which tool names a script may call via PTC.
	// Ignored if ToolInvoker is nil. Empty means a conservative read-only
	// default set (see defaultPTCAllowedTools).
	AllowedTools []string

	// MaxToolCalls caps the number of PTC calls per script execution.
	// Default: 50. Ignored if ToolInvoker is nil.
	MaxToolCalls int
}

func resolvePython(pythonCommand string) (string, error) {
	if pythonCommand != "" {
		if _, err := exec.LookPath(pythonCommand); err == nil {
			return pythonCommand, nil
		}
	}
	for _, name := range []string{"python3", "python"} {
		if _, err := exec.LookPath(name); err == nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("no Python interpreter found (tried python3, python)")
}

func NewExecuteCodeTool(cfg *ExecuteCodeToolConfig) *agentcore.Tool {
	if cfg == nil {
		cfg = &ExecuteCodeToolConfig{}
	}
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = 120 * time.Second
	}
	if cfg.MaxOutputBytes <= 0 {
		cfg.MaxOutputBytes = 50 * 1024
	}

	return &agentcore.Tool{
		Name: "execute_code",
		Description: "Execute Python code in a subprocess and return the output. " +
			"The code runs in a clean environment (API keys and secrets are scrubbed). " +
			"Useful for data processing, analysis, computation, generating content, " +
			"or any task that benefits from programmatic logic. " +
			fmt.Sprintf("Timeout: %s. Output limit: %s.", cfg.CommandTimeout, FormatSize(cfg.MaxOutputBytes)) +
			ptcDescriptionSuffix(cfg),
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code": map[string]any{
					"type":        "string",
					"description": "Python code to execute. Use print() to output results to stdout.",
				},
				"timeout": map[string]any{
					"type":        "integer",
					"description": fmt.Sprintf("Timeout in seconds (default: %d, max: 300)", int(cfg.CommandTimeout.Seconds())),
				},
			},
			"required": []any{"code"},
		},
		Func: func(ctx context.Context, args json.RawMessage) (any, error) {
			var input struct {
				Code    string `json:"code"`
				Timeout int    `json:"timeout"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return nil, fmt.Errorf("invalid arguments: %w", err)
			}
			if input.Code == "" {
				return nil, fmt.Errorf("code is required")
			}

			python, err := resolvePython(cfg.PythonCommand)
			if err != nil {
				return nil, err
			}

			timeout := cfg.CommandTimeout
			if input.Timeout > 0 {
				timeout = time.Duration(input.Timeout) * time.Second
				if timeout > 300*time.Second {
					timeout = 300 * time.Second
				}
			}

			execCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			tmpDir, err := os.MkdirTemp("", "covo-exec-*")
			if err != nil {
				return nil, fmt.Errorf("failed to create temp dir: %w", err)
			}
			defer os.RemoveAll(tmpDir)

			scriptPath := filepath.Join(tmpDir, "script.py")
			if err := os.WriteFile(scriptPath, []byte(input.Code), 0644); err != nil {
				return nil, fmt.Errorf("failed to write script: %w", err)
			}

			// Programmatic Tool Calling (PTC): start an RPC server the script can
			// reach via the covo_tools.py stub, so it can call a whitelisted
			// subset of agent tools without those responses entering the LLM's
			// context.
			var ptc *ptcServer
			if cfg.ToolInvoker != nil {
				var ptcErr error
				ptc, ptcErr = newPTCServer(cfg.AllowedTools, cfg.ToolInvoker, cfg.MaxToolCalls)
				if ptcErr != nil {
					return nil, ptcErr
				}
				defer ptc.Close()
				go ptc.Serve(execCtx)

				stubPath := filepath.Join(tmpDir, "covo_tools.py")
				stub := generatePTCStub(ptc.allowedToolNames())
				if err := os.WriteFile(stubPath, []byte(stub), 0644); err != nil {
					return nil, fmt.Errorf("failed to write PTC stub: %w", err)
				}
			}

			cmd := exec.CommandContext(execCtx, python, scriptPath)
			cmd.Dir = tmpDir
			applySubprocessIsolation(cmd) // prevent /dev/tty access

			cleanEnv := scrubEnv()
			cleanEnv = append(cleanEnv,
				"PYTHONDONTWRITEBYTECODE=1",
				"PYTHONIOENCODING=utf-8",
				"PYTHONUNBUFFERED=1",
			)
			if ptc != nil {
				cleanEnv = append(cleanEnv,
					fmt.Sprintf("COVO_TOOLS_PORT=%d", ptc.port),
					"COVO_TOOLS_TOKEN="+ptc.token,
				)
			}
			cmd.Env = cleanEnv

			maxStdoutBytes := int(cfg.MaxOutputBytes)
			const maxStderrBytes = 10 * 1024
			stdout := newHeadTailBuffer(maxStdoutBytes)
			stderr := &limitedBuffer{limit: maxStderrBytes}
			cmd.Stdin = nil // prevent subprocess from consuming TUI stdin
			cmd.Stdout = stdout
			cmd.Stderr = stderr

			start := time.Now()
			runErr := cmd.Run()
			duration := time.Since(start)

			result := map[string]any{
				"duration_seconds": duration.Seconds(),
				"language":         "python",
				"python":           python,
			}

			if runErr != nil {
				if execCtx.Err() != nil {
					result["status"] = "timeout"
					result["error"] = fmt.Sprintf("execution timed out after %s", timeout)
				} else {
					result["status"] = "error"
					result["error"] = runErr.Error()
				}
			} else {
				result["status"] = "success"
			}

			stdoutMarker := fmt.Sprintf("\n\n... [output truncated at %d bytes] ...\n\n", cfg.MaxOutputBytes)
			stdoutStr := stdout.String(stdoutMarker)
			stderrStr := stderr.String()

			// Strip ANSI escape sequences to prevent terminal corruption.
			stdoutStr = ansiEscapeRe.ReplaceAllString(stdoutStr, "")
			stderrStr = ansiEscapeRe.ReplaceAllString(stderrStr, "")

			if int64(len(stdoutStr)) > cfg.MaxOutputBytes && !stdout.truncated {
				keep := int(cfg.MaxOutputBytes) / 2
				stdoutStr = truncateUTF8Prefix(stdoutStr, keep) +
					stdoutMarker +
					truncateStringToBytesFromEnd(stdoutStr, keep)
			}

			result["output"] = stdoutStr
			if stderrStr != "" {
				result["stderr"] = stderrStr
			}

			return result, nil
		},
	}
}
