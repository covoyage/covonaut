package chat

import (
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

var (
	osc52WriterMu sync.RWMutex
	osc52Writer   io.Writer
)

// SetOSC52Writer configures the synchronized writer (typically *tui.TUI or
// terminal.Terminal) used for OSC 52 clipboard escape sequences.
func SetOSC52Writer(w io.Writer) {
	osc52WriterMu.Lock()
	osc52Writer = w
	osc52WriterMu.Unlock()
}

// CopyToClipboard writes text to the system clipboard.
// It tries native tools first (pbcopy/xclip/clip), then falls back to OSC 52
// for terminals that support it (iTerm2, Terminal.app, Kitty, WezTerm, Ghostty, VS Code, etc).
func CopyToClipboard(text string) error {
	return CopyToClipboardWithWriter(text, nil)
}

// CopyToClipboardWithWriter writes text using native tools first, falling back
// to OSC 52 written via w (or the configured OSC 52 writer).
func CopyToClipboardWithWriter(text string, w io.Writer) error {
	// Try native platform tools first.
	err := copyNative(text)
	if err == nil {
		return nil
	}

	// Fallback to OSC 52 terminal escape sequence.
	return copyOSC52(text, w)
}

func copyNative(text string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("pbcopy")
	case "linux":
		if p, _ := exec.LookPath("xclip"); p != "" {
			cmd = exec.Command("xclip", "-selection", "clipboard")
		} else if p, _ := exec.LookPath("xsel"); p != "" {
			cmd = exec.Command("xsel", "--clipboard", "--input")
		} else {
			return fmt.Errorf("no clipboard command found")
		}
	case "windows":
		cmd = exec.Command("clip.exe")
	default:
		return fmt.Errorf("unsupported platform: %s", runtime.GOOS)
	}
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}

// copyOSC52 writes text to clipboard using the OSC 52 terminal escape sequence.
// It works in terminals that implement OSC 52 clipboard writes; multiplexers may
// require escape-sequence passthrough to be enabled.
func copyOSC52(text string, w io.Writer) error {
	// OSC 52 format: ESC ] 52 ; c ; <base64> BEL (or ST)
	// 'c' = clipboard selection
	encoded := base64.StdEncoding.EncodeToString([]byte(text))

	// Reject payloads beyond the practical OSC 52 limit instead of truncating
	// and corrupting the base64 stream.
	const maxLen = 100_000
	if len(encoded) > maxLen {
		return fmt.Errorf("clipboard payload exceeds OSC 52 limit (%d > %d encoded bytes)", len(encoded), maxLen)
	}

	if w == nil {
		osc52WriterMu.RLock()
		w = osc52Writer
		osc52WriterMu.RUnlock()
	}
	if w == nil {
		w = os.Stdout
	}
	osc := fmt.Sprintf("\x1b]52;c;%s\x07", encoded)
	_, err := io.WriteString(w, osc)
	return err
}

// CopyToClipboardOSC52 forces OSC 52 copy (useful for SSH sessions or tmux).
func CopyToClipboardOSC52(text string) error {
	return copyOSC52(text, nil)
}
