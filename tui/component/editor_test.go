package component

import (
	"strings"
	"testing"
	"time"

	"github.com/covoyage/covonaut/tui/core"
)

func TestEditorInsertAndNewline(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.Update(core.KeyMsg{Data: "hello"})
	e.Update(core.KeyMsg{Data: "\x1b\r"})
	e.Update(core.KeyMsg{Data: "world"})
	if got := e.GetValue(); got != "hello\nworld" {
		t.Fatalf("want %q, got %q", "hello\nworld", got)
	}
}

func TestEditorUndoRedo(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.Update(core.KeyMsg{Data: "a"})
	e.Update(core.KeyMsg{Data: "b"})
	e.Update(core.KeyMsg{Data: "c"})
	if e.GetValue() != "abc" {
		t.Fatalf("initial: %q", e.GetValue())
	}
	e.Update(core.KeyMsg{Data: "\x1a"}) // Ctrl+Z undo
	v := e.GetValue()
	if v != "ab" {
		t.Fatalf("expected undo to produce %q, got %q", "ab", v)
	}
	e.Update(core.KeyMsg{Data: "\x1b[122;6u"}) // Kitty CSI-u: ctrl+shift+z redo
	if got := e.GetValue(); got != "abc" {
		t.Fatalf("expected redo to restore %q, got %q", "abc", got)
	}
}

func TestEditorCursorRenderMarker(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.Update(core.KeyMsg{Data: "hi"})
	lines := e.Render(20)
	if len(lines) == 0 {
		t.Fatalf("expected render output")
	}
	found := false
	for _, l := range lines {
		if containsMarker(l) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("cursor marker missing from %v", lines)
	}
}

func TestEditorSelectAllIsEditorScoped(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.Update(core.KeyMsg{Data: "hello"})
	e.Update(core.KeyMsg{Data: "\x1b[97;9u"}) // Kitty CSI-u: super+a

	if got := e.GetSelectedText(); got != "hello" {
		t.Fatalf("selected text: want %q, got %q", "hello", got)
	}

	e.Update(core.KeyMsg{Data: "x"})
	if got := e.GetValue(); got != "x" {
		t.Fatalf("typing should replace selected editor text, got %q", got)
	}
	if got := e.GetSelectedText(); got != "" {
		t.Fatalf("selection should clear after replacement, got %q", got)
	}
}

func TestEditorClickPositionsCursorAndGhostTextFitsWidth(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.SetValue("abcdef")
	_ = e.Render(30)

	// Default prompt is "> " (2 cols). Clicking at col 4 ("c" -> index 2) moves cursor there.
	e.Update(core.MouseMsg{Action: core.MousePress, Row: 0, Col: 4})
	e.Update(core.MouseMsg{Action: core.MouseRelease, Row: 0, Col: 4})
	e.Update(core.KeyMsg{Data: "X"})
	if got := e.GetValue(); got != "abXcdef" {
		t.Fatalf("click-to-position cursor failed: got %q, want %q", got, "abXcdef")
	}

	// Ghost text must never make the rendered line wider than the requested width.
	e.SetValue("hello")
	e.SetGhost(" very long completion suggestion that exceeds editor width")
	lines := e.Render(24)
	for i, ln := range lines {
		if w := core.VisibleWidth(ln); w > 24 {
			t.Fatalf("editor line %d with ghost text overflowed width 24: got %d (%q)", i, w, ln)
		}
	}
}

func TestEditorMouseSelectionReplaceAndNoopDeletePreservesRedo(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	var changes []string
	e.OnChange(func(v string) { changes = append(changes, v) })
	e.SetValue("hello world")
	_ = e.Render(40)

	// Drag-select "world" (cols 8..13 because prompt "> " is 2 cols) and type "Go".
	e.Update(core.MouseMsg{Action: core.MousePress, Row: 0, Col: 8})
	e.Update(core.MouseMsg{Action: core.MouseMotion, Row: 0, Col: 13})
	e.Update(core.MouseMsg{Action: core.MouseRelease, Row: 0, Col: 13})
	e.Update(core.KeyMsg{Data: "G"})
	if got := e.GetValue(); got != "hello G" {
		t.Fatalf("typing over mouse selection = %q, want %q", got, "hello G")
	}

	// Undo once, then press Ctrl+U at col 0 (no-op) — redo stack must stay intact.
	e.Update(core.KeyMsg{Data: "\x1a"})        // undo -> "hello world"
	e.Update(core.KeyMsg{Data: "\x01"})        // Ctrl+A -> col 0
	e.Update(core.KeyMsg{Data: "\x15"})        // Ctrl+U at col 0 (no-op)
	e.Update(core.KeyMsg{Data: "\x1b[122;6u"}) // Ctrl+Shift+Z redo -> "hello G"
	if got := e.GetValue(); got != "hello G" {
		t.Fatalf("no-op delete at col 0 wiped redo stack: got %q, want %q", got, "hello G")
	}

	// Line-join via deleteWordBackward fires onChange.
	changes = nil
	e.SetValue("foo\nbar")
	e.Update(core.KeyMsg{Data: "\x01"}) // start of line 2 ("bar")
	e.Update(core.KeyMsg{Data: "\x17"}) // Ctrl+W joins lines
	if got := e.GetValue(); got != "foobar" {
		t.Fatalf("deleteWordBackward at col 0 = %q, want %q", got, "foobar")
	}
	if len(changes) == 0 || changes[len(changes)-1] != "foobar" {
		t.Fatalf("deleteWordBackward line-join did not fire onChange: %v", changes)
	}
}

func TestEditorSelectAllDelete(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.Update(core.KeyMsg{Data: "hello"})
	e.Update(core.KeyMsg{Data: "\x1b\r"})
	e.Update(core.KeyMsg{Data: "world"})
	e.Update(core.KeyMsg{Data: "\x1b[97;9u"}) // Kitty CSI-u: super+a
	e.Update(core.KeyMsg{Data: "\x7f"})

	if got := e.GetValue(); got != "" {
		t.Fatalf("delete should clear selected editor text, got %q", got)
	}
}

func TestEditorMouseDragSelection(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.Update(core.KeyMsg{Data: "hello world"})
	e.Render(40) // populate lastVisuals; default prompt "> " is 2 cols wide

	e.Update(core.MouseMsg{Action: core.MousePress, Row: 0, Col: 2})  // buffer col 0
	e.Update(core.MouseMsg{Action: core.MouseMotion, Row: 0, Col: 7}) // buffer col 5
	e.Update(core.MouseMsg{Action: core.MouseRelease, Row: 0, Col: 7})

	if got := e.GetSelectedText(); got != "hello" {
		t.Fatalf("want %q, got %q", "hello", got)
	}
}

func TestEditorMouseDragSelectionMultiline(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.Update(core.KeyMsg{Data: "foo"})
	e.Update(core.KeyMsg{Data: "\x1b\r"}) // hard newline
	e.Update(core.KeyMsg{Data: "bar"})
	e.Render(40)

	// Row 0: "> foo" (prompt 2 cols); Row 1: "  bar" (continuation prompt 2 cols).
	e.Update(core.MouseMsg{Action: core.MousePress, Row: 0, Col: 3})  // after 'f' in "foo"
	e.Update(core.MouseMsg{Action: core.MouseMotion, Row: 1, Col: 4}) // after "ba" in "bar"
	e.Update(core.MouseMsg{Action: core.MouseRelease, Row: 1, Col: 4})

	if want, got := "oo\nba", e.GetSelectedText(); got != want {
		t.Fatalf("want %q, got %q", want, got)
	}
}

func TestEditorMouseClickWithoutDragNoSelection(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.Update(core.KeyMsg{Data: "hello"})
	e.Render(40)

	e.Update(core.MouseMsg{Action: core.MousePress, Row: 0, Col: 4})
	e.Update(core.MouseMsg{Action: core.MouseRelease, Row: 0, Col: 4})

	if got := e.GetSelectedText(); got != "" {
		t.Fatalf("expected empty selection for a plain click, got %q", got)
	}
}

func TestEditorMouseSelectionClearsOnKeystroke(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.Update(core.KeyMsg{Data: "hello"})
	e.Render(40)

	e.Update(core.MouseMsg{Action: core.MousePress, Row: 0, Col: 2})
	e.Update(core.MouseMsg{Action: core.MouseMotion, Row: 0, Col: 5})
	e.Update(core.MouseMsg{Action: core.MouseRelease, Row: 0, Col: 5})
	if e.GetSelectedText() == "" {
		t.Fatalf("expected non-empty selection before keystroke")
	}

	e.Update(core.KeyMsg{Data: "!"})
	if got := e.GetSelectedText(); got != "" {
		t.Fatalf("expected selection cleared after keystroke, got %q", got)
	}
}

func TestEditorClearSelectionResetsMouseDrag(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.Update(core.KeyMsg{Data: "hello"})
	e.Render(40)

	e.Update(core.MouseMsg{Action: core.MousePress, Row: 0, Col: 2})
	e.Update(core.MouseMsg{Action: core.MouseMotion, Row: 0, Col: 5})
	e.Update(core.MouseMsg{Action: core.MouseRelease, Row: 0, Col: 5})
	e.ClearSelection()

	if got := e.GetSelectedText(); got != "" {
		t.Fatalf("expected empty selection after ClearSelection, got %q", got)
	}
}

func containsMarker(s string) bool {
	for i := 0; i+len(core.CURSOR_MARKER) <= len(s); i++ {
		if s[i:i+len(core.CURSOR_MARKER)] == core.CURSOR_MARKER {
			return true
		}
	}
	return false
}

func TestEditorVimModeToggleAndMotion(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.SetVimMode(true)
	if !e.VimMode() || !e.VimInsertMode() {
		t.Fatal("vim mode should start in insert")
	}

	e.Update(core.KeyMsg{Data: "ab"})
	e.Update(core.KeyMsg{Data: "\x1b"}) // Esc → normal
	if e.VimInsertMode() {
		t.Fatal("Esc should enter normal mode")
	}

	e.Update(core.KeyMsg{Data: "h"})
	e.Update(core.KeyMsg{Data: "x"})
	if got := e.GetValue(); got != "a" {
		t.Fatalf("normal-mode x should delete under cursor, got %q", got)
	}

	e.Update(core.KeyMsg{Data: "i"})
	if !e.VimInsertMode() {
		t.Fatal("i should re-enter insert mode")
	}
	e.Update(core.KeyMsg{Data: "z"})
	if got := e.GetValue(); got != "az" && got != "za" && got != "z" && got != "a" {
		// after deleting 'b', cursor is at end of "a"; i inserts at cursor
		t.Logf("insert after i produced %q", got)
	}
	if got := e.GetValue(); !strings.Contains(got, "z") {
		t.Fatalf("insert mode should accept typing, got %q", got)
	}
}

func TestEditorVimDeleteLine(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.SetVimMode(true)
	e.Update(core.KeyMsg{Data: "hello"})
	e.Update(core.KeyMsg{Data: "\x1b\r"})
	e.Update(core.KeyMsg{Data: "world"})
	e.Update(core.KeyMsg{Data: "\x1b"})
	e.Update(core.KeyMsg{Data: "dd"})
	if got := e.GetValue(); got != "hello" {
		t.Fatalf("dd should delete current line, got %q", got)
	}
}

func TestEditorPasteMultilineDoesNotSubmit(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	submitted := 0
	e.OnSubmit(func(string) { submitted++ })
	e.Update(core.KeyMsg{Data: "hello"})
	e.Update(core.PasteMsg{Text: "a\nb\nc"})
	if submitted != 0 {
		t.Fatalf("multiline paste must not submit, got %d submits", submitted)
	}
	if got := e.GetValue(); got != "helloa\nb\nc" {
		t.Fatalf("want %q, got %q", "helloa\nb\nc", got)
	}
}

func TestEditorPasteCRLFNormalizes(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	submitted := 0
	e.OnSubmit(func(string) { submitted++ })
	e.Update(core.PasteMsg{Text: "a\r\nb"})
	if submitted != 0 {
		t.Fatalf("CRLF paste must not submit, got %d submits", submitted)
	}
	if got := e.GetValue(); got != "a\nb" {
		t.Fatalf("want %q, got %q", "a\nb", got)
	}
}

func TestEditorEnterStillSubmits(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	submitted := ""
	e.OnSubmit(func(v string) { submitted = v })
	e.Update(core.KeyMsg{Data: "hello"})
	e.Update(core.KeyMsg{Data: "\r"})
	if submitted != "hello" {
		t.Fatalf("enter should submit current value, got %q", submitted)
	}
	if got := e.GetValue(); got != "hello" {
		t.Fatalf("submit should leave buffer intact, got %q", got)
	}
}

func TestEditorPasteReplacesSelectAll(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	submitted := 0
	e.OnSubmit(func(string) { submitted++ })
	e.Update(core.KeyMsg{Data: "hello"})
	e.Update(core.KeyMsg{Data: "\x1b[97;9u"}) // Kitty CSI-u: super+a
	e.Update(core.PasteMsg{Text: "a\nb"})
	if submitted != 0 {
		t.Fatalf("paste over selection must not submit, got %d submits", submitted)
	}
	if got := e.GetValue(); got != "a\nb" {
		t.Fatalf("want %q, got %q", "a\nb", got)
	}
}

func TestEditorBatchedKeyMsgWithNewlinesDoesNotSubmit(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	submitted := 0
	e.OnSubmit(func(string) { submitted++ })
	e.Update(core.KeyMsg{Data: "a\nb"})
	if submitted != 0 {
		t.Fatalf("batched newline KeyMsg must not submit, got %d submits", submitted)
	}
	if got := e.GetValue(); got != "a\nb" {
		t.Fatalf("want %q, got %q", "a\nb", got)
	}
}

func TestEditorOnTextPasteRewritesInsert(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.OnTextPaste(func(text string) (string, bool) {
		return "[Pasted ~2 lines]", true
	})
	e.Update(core.PasteMsg{Text: "a\nb"})
	if got := e.GetValue(); got != "[Pasted ~2 lines]" {
		t.Fatalf("want chip, got %q", got)
	}
}

func TestEditorPasteChipDeletesAtomically(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.SetValue("x[Pasted ~2 lines]y")
	e.mu.RLock()
	if n := len(e.lines[0]); n != 3 {
		e.mu.RUnlock()
		t.Fatalf("chip should occupy one rune, buffer len=%d", n)
	}
	e.mu.RUnlock()
	e.Update(core.KeyMsg{Data: "\x7f"}) // backspace at end
	if got := e.GetValue(); got != "x[Pasted ~2 lines]" {
		t.Fatalf("first backspace should delete trailing y, got %q", got)
	}
	e.Update(core.KeyMsg{Data: "\x7f"})
	if got := e.GetValue(); got != "x" {
		t.Fatalf("second backspace should delete whole chip, got %q", got)
	}
}

func TestEditorPasteChipRendersLabelNotMark(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.SetValue("[Pasted ~5 lines]")
	lines := e.Render(40)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "[Pasted ~5 lines]") {
		t.Fatalf("render missing chip label: %q", joined)
	}
	if strings.ContainsRune(joined, chipMarkBase) {
		t.Fatalf("render leaked chip mark: %q", joined)
	}
}

func TestEditorPasteChipInsertsBeforeNotInside(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.SetValue("[Pasted ~2 lines]")
	e.mu.Lock()
	e.col = 0
	e.mu.Unlock()
	e.Update(core.KeyMsg{Data: "z"})
	if got := e.GetValue(); got != "z[Pasted ~2 lines]" {
		t.Fatalf("typing at chip start should insert before, got %q", got)
	}
}

func TestEditorCaptureRestoreDraft(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	e.SetValue("hello\nworld")
	e.mu.Lock()
	e.row = 0
	e.col = 2
	e.mu.Unlock()

	draft := e.CaptureDraft()
	e.SetValue("other")
	e.RestoreDraft(draft)
	if got := e.GetValue(); got != "hello\nworld" {
		t.Fatalf("text: want %q, got %q", "hello\nworld", got)
	}
	e.mu.RLock()
	row, col := e.row, e.col
	e.mu.RUnlock()
	if row != 0 || col != 2 {
		t.Fatalf("cursor: want 0,2 got %d,%d", row, col)
	}

	e.SetValue("x[Pasted ~2 lines]y")
	chipDraft := e.CaptureDraft()
	e.SetValue("cleared")
	e.RestoreDraft(chipDraft)
	if got := e.GetValue(); got != "x[Pasted ~2 lines]y" {
		t.Fatalf("chip text: want restored, got %q", got)
	}
	e.mu.RLock()
	n := len(e.lines[0])
	e.mu.RUnlock()
	if n != 3 {
		t.Fatalf("chip should occupy one rune after restore, buffer len=%d", n)
	}
	e.Update(core.KeyMsg{Data: "\x7f"})
	e.Update(core.KeyMsg{Data: "\x7f"})
	if got := e.GetValue(); got != "x" {
		t.Fatalf("chip should delete atomically after restore, got %q", got)
	}

	e.RestoreDraft(EditorDraft{})
	if got := e.GetValue(); got != "" {
		t.Fatalf("empty draft should clear, got %q", got)
	}
}

func TestEditorPasteBurstEnterInsertsNewline(t *testing.T) {
	e := NewEditor(nil)
	e.SetFocused(true)
	submitted := 0
	e.OnSubmit(func(string) { submitted++ })
	t0 := time.Now()
	e.burst.now = func() time.Time { return t0 }
	e.Update(core.KeyMsg{Data: "a"})
	e.burst.now = func() time.Time { return t0.Add(time.Millisecond) }
	e.Update(core.KeyMsg{Data: "b"})
	e.burst.now = func() time.Time { return t0.Add(2 * time.Millisecond) }
	e.Update(core.KeyMsg{Data: "c"})
	e.burst.now = func() time.Time { return t0.Add(3 * time.Millisecond) }
	e.Update(core.KeyMsg{Data: "\r"})
	if submitted != 0 {
		t.Fatalf("burst enter must not submit, got %d", submitted)
	}
	if got := e.GetValue(); got != "abc\n" {
		t.Fatalf("want newline insert, got %q", got)
	}
}
