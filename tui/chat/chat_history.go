package chat

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/covoyage/covonaut/tui/component"
	"github.com/covoyage/covonaut/tui/core"
	"github.com/covoyage/covonaut/tui/theme"
)

// messageIDCounter seeds message IDs. time.UnixNano() on macOS is quantized,
// so two calls inside the same clock quantum used to collide — Finalize/Patch
// by ID then silently targeted the wrong message (the reason stream-finalize
// tests flaked). A monotonic counter disambiguates without changing the
// "msg-…" prefix.
var messageIDCounter atomic.Uint64

func newMessageID() string {
	return fmt.Sprintf("msg-%d-%d", time.Now().UnixNano(), messageIDCounter.Add(1))
}

// ---------------------------------------------------------------------------
// ChatHistory — a virtualized list of chat messages.
//
// Each entry is a ChatMessage with a role, optional ID (for streaming
// updates), a body rendered as Markdown, and metadata. Append/Update are
// thread-safe and invalidate the per-message line cache.
//
// Layout:
//   - Per-message wrapped lines are cached independently (cachedLines).
//   - Render walks the layout index and copies only the visible window.
//   - Native scrollback remains an optional archive path; it is not the
//     default display strategy.
//
// Viewport behaviour:
//   - The caller sets MaxRows (typically recomputed on resize by ChatLayout).
//   - FollowTail=true (default) auto-scrolls to the bottom on every Append.
//   - The user can scroll manually with PgUp/PgDn/↑↓ when focused.
// ---------------------------------------------------------------------------

// ChatRole tags a message's origin.
type ChatRole int64

const (
	RoleUser ChatRole = iota + 1
	RoleAssistant
	RoleSystem
	RoleTool
	RoleError
	RoleDivider
)

// ChatMessage is one item in the chat transcript.
type ChatMessage struct {
	ID        string        // optional — non-empty enables in-place updates.
	Role      ChatRole      // governs default styling & prefix.
	Text      string        // markdown source for user and assistant bubbles.
	Pending   bool          // the message is still streaming; a cursor may be shown.
	Meta      string        // e.g. tool name, duration.
	At        time.Time     // emission time (for display).
	Duration  time.Duration // optional — displayed after Meta.
	Collapsed bool          // when true, tool output shows summary; click to expand.

	// ArgPreview is the distilled primary argument of a tool call, shown
	// dimmed after the tool name (e.g. "bash(grep -rn TODO)"). Stored
	// un-truncated; the renderer fits it to the terminal width.
	ArgPreview string
	// Detail holds the full tool result body, shown on click or in verbose
	// mode (ctrl+r); the head always shows the status line.
	Detail string
	// DetailVisible marks a tool message whose result body is expanded
	// (toggled by clicking the tool row).
	DetailVisible bool

	// Thinking blocks (structured content).
	ThinkingSegments []ThinkingSegment

	// FooterChip is an optional dim summary under a completed assistant
	// reply, e.g. "code · gpt-4.1 · 5.5s". Empty means no chip.
	FooterChip string

	// Internal: checkpoint render memo for streaming markdown. Mutated only
	// under ChatHistory.mu (see renderMessage / mdLines).
	mdCheckpoint *component.MarkdownState
	// Internal: last wrapped lines for this message at cachedWidth. Mutated
	// only under ChatHistory.mu by ensureLayoutLocked / renderMessage.
	cachedLines []string
}

// mdLines renders markdown through the per-message checkpoint memo so a
// frame never re-parses completed blocks of a message whose checkpoint
// prefix is unchanged. rev invalidates the memo on palette/theme swaps.
func (m *ChatMessage) mdLines(src string, width int64, theme component.MarkdownTheme, rev uint64) []string {
	if m.mdCheckpoint == nil {
		m.mdCheckpoint = &component.MarkdownState{}
	}
	return m.mdCheckpoint.Render(src, width, theme, rev)
}

func currentPaletteRevision() uint64 { return theme.PaletteRevision() }

// ThinkingSegment holds a chunk of thinking text.
type ThinkingSegment struct {
	Text      string
	Collapsed bool
}

// ChatHistoryTheme customizes prefix / styling for each role.
type ChatHistoryTheme struct {
	UserPrefix       string
	UserStyle        theme.Style
	AssistantPrefix  string
	AssistantStyle   theme.Style
	SystemPrefix     string
	SystemStyle      theme.Style
	ToolPrefix       string
	ToolStyle        theme.Style
	ToolBorder       theme.Style
	SuccessStyle     theme.Style
	ErrorPrefix      string
	ErrorStyle       theme.Style
	DividerChar      string
	DimStyle         theme.Style
	TurnDividerStyle theme.Style // turn 间隔分割线（似有非有：BorderMuted 向背景混色 + faint）；零值回退 DimStyle
	ThinkingStyle    theme.Style
	SelectedBg       string // ANSI background for selection
	MarkdownTheme    component.MarkdownTheme
}

// DefaultChatHistoryTheme returns a theme built from the current palette.
func DefaultChatHistoryTheme() ChatHistoryTheme {
	pal := theme.CurrentPalette()
	return ChatHistoryTheme{
		UserPrefix:      "> ",
		UserStyle:       pal.User,
		AssistantPrefix: "",
		AssistantStyle:  pal.Assistant,
		SystemPrefix:    "",
		SystemStyle:     pal.System,
		ToolPrefix:      theme.SymbolArrow + " ",
		ToolStyle:       pal.Dim,
		ToolBorder:      pal.BorderMuted,
		SuccessStyle:    pal.Success,
		ErrorPrefix:     theme.SymbolCross + " ",
		ErrorStyle:      pal.Error,
		DividerChar:     "─",
		DimStyle:        pal.Dim,
		TurnDividerStyle: theme.SemStyle(
			theme.FaintHairline(pal.Semantic.BorderMuted, pal.Semantic.Text), pal.Mode).Dim(),
		ThinkingStyle: pal.Thinking,
		SelectedBg:    "\x1b[48;5;33m",
		MarkdownTheme: component.DefaultMarkdownTheme(),
	}
}

// ChatHistory is a Component that renders ChatMessages inside a scrollable
// viewport.
type msgRange struct {
	startLine   int
	endLine     int
	msgIndex    int
	toolGroup   bool // true if this is a collapsed tool group
	groupFrom   int  // first message index in the group
	groupTo     int  // last message index in the group
	groupHeader bool // true if this is the header line of an expanded tool group
}

type selectionPos struct {
	line int64 // absolute line index in the virtual layout
	col  int64 // visible column within the line
}

type ChatHistory struct {
	mu       sync.Mutex
	messages []ChatMessage
	theme    ChatHistoryTheme
	maxRows  int64
	offset   int64 // lines scrolled up from the bottom (0 = tail)
	follow   bool

	reasoningRenderer ReasoningRenderer

	// layout cache keyed on width + invalidation counter.
	// cachedAll holds the current viewport window (absolute startLine..),
	// not the full transcript. cachedTotal is the virtual line count.
	cachedWidth     int64 // 内容区宽度（不含左右边距）
	fullW           int64 // 屏幕全宽：rail 贴此右缘，内容宽 = fullW - 2*hMargin
	hMargin         int64 // 内容区左右边距（列），0 = 贴边
	cachedAll       []string
	cachedMsgRanges []msgRange
	layoutLines     [][]string // per-span lines parallel to cachedMsgRanges
	cachedTotal     int64
	startLine       int64
	dirty           bool
	toolLineClick   ToolLineClickHandler // optional host hook: tool-row click action
	expandedGroups  map[int]bool         // group message indices that are expanded
	verbose         bool                 // legacy: true when VerboseLevel=="full"
	verboseLevel    string               // off | on | full; empty means "on"
	revealUntil     int                  // temporarily expand hidden tools through this message index; -1 = none
	limits          DisplayLimits
	// themeRev ticks on every SetTheme so per-message checkpoint render memos
	// are invalidated even when the palette revision is unchanged.
	themeRev uint64

	// optional invalidate callback (usually TUI.RequestRender).
	onInvalidate func()

	// callback invoked when a message is copied
	onCopy func(text string)

	// turn footer chip 的「复制」按钮点击反馈：最近复制的消息 ID 与时刻，
	// 2s 内该 chip 的按钮显示「已复制」。
	copiedID string
	copiedAt time.Time

	// chip 复制按钮的格式选择菜单：点「复制」后原位展开为
	// 「⧉ Markdown │ ⧉ 解析后」，选择格式后复制并收起。
	chipMenuID string
	chipMenuAt time.Time

	// Scrollback mode: previous turns' user/assistant messages are written
	// to native terminal scrollback via emitFn and excluded from subsequent
	// renders. The live area keeps the current turn (prompt, tools, and the
	// just-finished reply) so the answer does not vanish into off-screen
	// history the moment it finalizes. Older turns are archived when the
	// next user prompt arrives.
	scrollback bool
	emitFn     func(lines []string)
	emittedIDs map[string]bool

	// text selection state — stored as absolute line indices in the layout
	selActive   bool
	selStart    selectionPos
	selEnd      selectionPos
	selDragging bool

	// When a left-click follows a wheel event within a short window, the entire
	// gesture (press-motion-release) is suppressed. This prevents accidental text
	// selection when the user switches from two-finger scroll to single-finger
	// slide on a trackpad.
	lastWheelAt     time.Time
	suppressGesture bool

	// pendingJump is an absolute layout line to reveal on the next Render
	// when the cache was empty at JumpToAbsoluteLine time.
	pendingJump int64
	hasJump     bool

	// Active search query highlighted in visible transcript rows.
	searchQuery string

	// Input rail (right-edge tick rail); see chat_rail.go.
	rail railState
}

// NewChatHistory returns an empty history using the default theme.
// Reasoning display defaults to hidden; set a ReasoningRenderer via
// SetReasoningRenderer to enable it.
func NewChatHistory() *ChatHistory {
	return &ChatHistory{
		theme:             DefaultChatHistoryTheme(),
		follow:            true,
		dirty:             true,
		expandedGroups:    make(map[int]bool),
		revealUntil:       -1,
		limits:            DisplayLimits{}.withDefaults(),
		reasoningRenderer: HiddenReasoningRenderer{},
	}
}

// SetTheme overrides the styling theme.
func (h *ChatHistory) SetTheme(t ChatHistoryTheme) {
	h.mu.Lock()
	h.theme = t
	h.dirty = true
	h.themeRev++
	h.clearLineCacheLocked()
	h.mu.Unlock()
	h.invalidate()
}

// SetReasoningRenderer installs the renderer used to display thinking
// segments. Pass nil to hide reasoning entirely (HiddenReasoningRenderer).
// Passing a *DefaultReasoningRenderer restores the legacy Show/Mode policy.
func (h *ChatHistory) SetReasoningRenderer(r ReasoningRenderer) {
	h.mu.Lock()
	if r == nil {
		r = HiddenReasoningRenderer{}
	}
	h.reasoningRenderer = r
	h.dirty = true
	h.clearLineCacheLocked()
	h.mu.Unlock()
	h.invalidate()
}

// ReasoningRenderer returns the current thinking renderer.
func (h *ChatHistory) ReasoningRenderer() ReasoningRenderer {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reasoningRenderer
}

// SetOnInvalidate wires a callback invoked on any mutation (typically
// TUI.RequestRender).
func (h *ChatHistory) SetOnInvalidate(fn func()) {
	h.mu.Lock()
	h.onInvalidate = fn
	h.mu.Unlock()
}

func (h *ChatHistory) SetOnCopy(fn func(text string)) {
	h.mu.Lock()
	h.onCopy = fn
	h.mu.Unlock()
}

// SetScrollback enables or disables scrollback mode. When enabled, completed
// turns are archived to terminal scrollback when the next user prompt arrives.
// The live area keeps the current turn visible.
func (h *ChatHistory) SetScrollback(on bool, emitFn func(lines []string)) {
	h.mu.Lock()
	h.scrollback = on
	h.emitFn = emitFn
	if !on {
		h.emittedIDs = nil
	} else if h.emittedIDs == nil {
		h.emittedIDs = make(map[string]bool)
	}
	h.dirty = true
	h.mu.Unlock()
}

// SetMaxRows clamps the visible viewport.
func (h *ChatHistory) SetMaxRows(n int64) {
	h.mu.Lock()
	if h.maxRows == n {
		h.mu.Unlock()
		return
	}
	h.maxRows = n
	h.mu.Unlock()
	h.invalidate()
}

// SetMaxRowsDirect sets the viewport height without triggering invalidation.
// Use this from within Render to avoid re-entrant RequestRender calls.
func (h *ChatHistory) SetMaxRowsDirect(n int64) {
	h.mu.Lock()
	h.maxRows = n
	h.mu.Unlock()
}

// SetHorizontalMargin 设置内容区左右边距（列）。内容按 width-2*m 渲染并
// 左右补空白；rail 与浮层仍按全宽贴窗口右缘。m<=0 恢复贴边。
func (h *ChatHistory) SetHorizontalMargin(m int64) {
	if m < 0 {
		m = 0
	}
	h.mu.Lock()
	if h.hMargin == m {
		h.mu.Unlock()
		return
	}
	h.hMargin = m
	h.clearLineCacheLocked()
	h.dirty = true
	h.mu.Unlock()
	h.invalidate()
}

// SetDisplayLimits updates the transcript rendering caps (zero values fall
// back to library defaults).
func (h *ChatHistory) SetDisplayLimits(l DisplayLimits) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.limits = l.withDefaults()
	h.clearLineCacheLocked()
	h.dirty = true
}

func normalizeVerboseLevel(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "off":
		return "off"
	case "full":
		return "full"
	default:
		return "on"
	}
}

func (h *ChatHistory) verboseLevelLocked() string {
	if h.verboseLevel == "" {
		if h.verbose {
			return "full"
		}
		return "on"
	}
	return h.verboseLevel
}

func (h *ChatHistory) toolsHiddenLocked() bool {
	return h.verboseLevelLocked() == "off"
}

func (h *ChatHistory) toolsFullLocked() bool {
	return h.verboseLevelLocked() == "full"
}

// ToggleVerbose cycles on ↔ full (the high-frequency Ctrl+R path).
// Off is only reachable via SetVerboseLevel.
func (h *ChatHistory) ToggleVerbose() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.verboseLevelLocked() == "full" {
		h.verboseLevel = "on"
		h.verbose = false
	} else {
		h.verboseLevel = "full"
		h.verbose = true
	}
	h.clearLineCacheLocked()
	h.dirty = true
	return h.verbose
}

// SetVerboseLevel sets the global tool-output policy: off, on, or full.
func (h *ChatHistory) SetVerboseLevel(level string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.verboseLevel = normalizeVerboseLevel(level)
	h.verbose = h.verboseLevel == "full"
	h.clearLineCacheLocked()
	h.dirty = true
	return h.verboseLevel
}

// VerboseLevel reports off, on, or full.
func (h *ChatHistory) VerboseLevel() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.verboseLevelLocked()
}

// Verbose reports whether full tool output is shown.
func (h *ChatHistory) Verbose() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.toolsFullLocked()
}

// CollapseConsecutiveTools collapses consecutive tool/system messages
// at the end when there are 2+ of them (called on turn end).
func (h *ChatHistory) CollapseConsecutiveTools() {
	h.mu.Lock()
	defer h.mu.Unlock()

	// Find the last run of consecutive tool/system messages.
	runStart := -1
	for i := len(h.messages) - 1; i >= 0; i-- {
		r := h.messages[i].Role
		if r == RoleTool || r == RoleSystem {
			runStart = i
		} else {
			break
		}
	}
	if runStart < 0 {
		return
	}
	// Check that we have at least 2
	if len(h.messages)-runStart < 2 {
		return
	}
	// Ensure expandedGroups map exists and mark this group as collapsed
	// by setting the key to false (default is now expanded).
	if h.expandedGroups == nil {
		h.expandedGroups = make(map[int]bool)
	}
	h.expandedGroups[runStart] = false
	h.dirty = true
}

func sanitizeChatMessage(m *ChatMessage) {
	m.Text = core.SanitizePreserveSGR(m.Text)
	m.Detail = core.SanitizePreserveSGR(m.Detail)
	m.Meta = core.SanitizePreserveSGR(m.Meta)
	m.ArgPreview = core.SanitizePreserveSGR(m.ArgPreview)
	for i := range m.ThinkingSegments {
		m.ThinkingSegments[i].Text = core.SanitizePreserveSGR(m.ThinkingSegments[i].Text)
	}
}

// Append adds a new message, auto-scrolling to the bottom when follow-tail
// is enabled. If m.ID is empty, a new unique ID is generated and returned.
func (h *ChatHistory) Append(m ChatMessage) string {
	h.mu.Lock()
	var emitLines []string
	emitFn := h.emitFn
	// Archive the previous turn before a new prompt takes over the live area.
	if h.scrollback && emitFn != nil && m.Role == RoleUser && len(h.messages) > 0 {
		emitLines = h.emitTurnLocked(len(h.messages) - 1)
	}
	if m.ID == "" {
		m.ID = newMessageID()
	}
	if m.At.IsZero() {
		m.At = time.Now()
	}
	sanitizeChatMessage(&m)
	h.messages = append(h.messages, m)
	h.dirty = true
	// Clear selection since content changed invalidates absolute indices
	h.selActive = false
	h.selDragging = false
	if h.follow {
		h.offset = 0
	}
	id := m.ID
	h.mu.Unlock()
	if len(emitLines) > 0 && emitFn != nil {
		emitFn(emitLines)
	}
	h.invalidate()
	return id
}

// PatchMessage patches the text / pending / meta fields of a message identified
// by id. No-op if id is unknown.
func (h *ChatHistory) PatchMessage(id string, fn func(m *ChatMessage)) bool {
	if fn == nil {
		return false
	}
	h.mu.Lock()
	for i := range h.messages {
		if h.messages[i].ID == id {
			fn(&h.messages[i])
			sanitizeChatMessage(&h.messages[i])
			h.messages[i].cachedLines = nil
			h.dirty = true
			h.selActive = false
			h.selDragging = false
			h.mu.Unlock()
			h.invalidate()
			return true
		}
	}
	h.mu.Unlock()
	return false
}

// PatchLastAssistantReply patches the most recent assistant message that has
// visible text. Used to attach a completion chip after a run; the chip stays
// hidden until the message is no longer pending.
func (h *ChatHistory) PatchLastAssistantReply(fn func(m *ChatMessage)) bool {
	if fn == nil {
		return false
	}
	h.mu.Lock()
	for i := len(h.messages) - 1; i >= 0; i-- {
		m := &h.messages[i]
		if m.Role != RoleAssistant || m.Collapsed {
			continue
		}
		if strings.TrimSpace(m.Text) == "" {
			continue
		}
		fn(m)
		sanitizeChatMessage(m)
		m.cachedLines = nil
		h.dirty = true
		h.mu.Unlock()
		h.invalidate()
		return true
	}
	h.mu.Unlock()
	return false
}

// AppendDelta appends text to an existing assistant message, or creates a
// new one if `id` is empty or unknown. Returns the effective message ID.
func (h *ChatHistory) AppendDelta(id, delta string) string {
	return h.AppendDeltaWithKind(id, delta, "")
}

// AppendDeltaWithKind appends text to an existing assistant message, routing
// to thinking or text segments based on `kind` ("thinking" or "text"/"").
func (h *ChatHistory) AppendDeltaWithKind(id, delta, kind string) string {
	if delta == "" {
		return id
	}
	delta = core.SanitizePreserveSGR(delta)

	h.mu.Lock()

	if id != "" {
		for i := range h.messages {
			if h.messages[i].ID == id {
				if kind == "thinking" {
					if len(h.messages[i].ThinkingSegments) == 0 {
						h.messages[i].ThinkingSegments = append(h.messages[i].ThinkingSegments, ThinkingSegment{})
					}
					last := &h.messages[i].ThinkingSegments[len(h.messages[i].ThinkingSegments)-1]
					last.Text += delta
				} else {
					h.messages[i].Text += delta
				}
				h.messages[i].Pending = true
				h.messages[i].cachedLines = nil
				h.dirty = true
				h.selActive = false
				h.selDragging = false
				if h.follow {
					h.offset = 0
				}
				h.mu.Unlock()
				h.invalidate()
				return id
			}
		}
	}
	newID := newMessageID()
	msg := ChatMessage{
		ID:      newID,
		Role:    RoleAssistant,
		Pending: true,
		At:      time.Now(),
	}
	if kind == "thinking" {
		msg.ThinkingSegments = []ThinkingSegment{{Text: delta}}
	} else {
		msg.Text = delta
	}
	h.messages = append(h.messages, msg)
	h.dirty = true
	h.selActive = false
	h.selDragging = false
	if h.follow {
		h.offset = 0
	}
	h.mu.Unlock()
	h.invalidate()
	return newID
}

// Finalize clears the Pending flag on the given id. An assistant bubble
// with no text and no thinking is dropped so the streaming placeholder
// does not linger after tools start.
//
// The current turn stays in the live viewport after finalize so the reply
// remains on screen. Native scrollback archival happens when the next user
// prompt arrives (see Append), not here — emitting immediately would drop
// the answer from live while the live region still fills the terminal.
func (h *ChatHistory) Finalize(id string) {
	if id == "" {
		return
	}
	h.mu.Lock()
	for i := range h.messages {
		if h.messages[i].ID != id {
			continue
		}
		m := &h.messages[i]
		m.Pending = false

		if m.Role == RoleAssistant && strings.TrimSpace(m.Text) == "" && !thinkingHasText(m.ThinkingSegments) {
			h.messages = append(h.messages[:i], h.messages[i+1:]...)
		} else {
			m.cachedLines = nil
		}
		h.dirty = true
		h.selActive = false
		h.selDragging = false
		h.mu.Unlock()
		h.invalidate()
		return
	}
	h.mu.Unlock()
}

// emitTurnLocked renders every un-emitted user prompt and assistant message
// at or before index `through` into a single batch for native scrollback
// emission, preserving message order (prompts before their answers), and marks
// each emitted so the live viewport stops rendering them. Returns nil when
// there is nothing new to emit. Caller holds h.mu.
func (h *ChatHistory) emitTurnLocked(through int) []string {
	if h.emitFn == nil || len(h.messages) == 0 {
		return nil
	}
	if through >= len(h.messages) {
		through = len(h.messages) - 1
	}
	if through < 0 {
		return nil
	}
	if h.emittedIDs == nil {
		h.emittedIDs = make(map[string]bool)
	}
	width := h.cachedWidth
	if width <= 0 {
		width = 80
	}
	var lines []string
	for i := 0; i <= through; i++ {
		m := h.messages[i]
		if h.emittedIDs[m.ID] {
			continue
		}
		if m.Role != RoleUser && m.Role != RoleAssistant {
			continue
		}
		rendered := trimBlankEdges(h.renderMessage(&m, h.theme, width))
		if len(rendered) == 0 {
			continue
		}
		lines = append(lines, rendered...)
		h.emittedIDs[m.ID] = true
	}
	return lines
}

// emitPendingTurn archives completed turns before the latest user prompt.
// The current turn stays in the live viewport until the next prompt arrives.
func (h *ChatHistory) emitPendingTurn() {
	h.mu.Lock()
	if !h.scrollback || h.emitFn == nil {
		h.mu.Unlock()
		return
	}
	emitFn := h.emitFn
	if lines := h.emitPreviousTurnsLocked(); len(lines) > 0 {
		h.dirty = true
		h.mu.Unlock()
		emitFn(lines)
		h.mu.Lock()
	}
	h.mu.Unlock()
	h.invalidate()
}

// emitPreviousTurnsLocked emits un-emitted user+assistant messages that
// belong to turns before the latest user prompt. Caller holds h.mu.
func (h *ChatHistory) emitPreviousTurnsLocked() []string {
	if h.emitFn == nil || len(h.messages) == 0 {
		return nil
	}
	lastUser := -1
	for i := len(h.messages) - 1; i >= 0; i-- {
		if h.messages[i].Role == RoleUser {
			lastUser = i
			break
		}
	}
	if lastUser < 1 {
		return nil
	}
	return h.emitTurnLocked(lastUser - 1)
}

func thinkingHasText(segs []ThinkingSegment) bool {
	for _, s := range segs {
		if strings.TrimSpace(s.Text) != "" {
			return true
		}
	}
	return false
}

// RemoveMessage deletes the message identified by id, if present. Used to
// discard a stale in-flight streamed message (e.g. one whose provider call
// failed and is being retried from scratch) so its partial text doesn't
// linger and get concatenated with the retried attempt's output. Returns
// true if a message was removed.
func (h *ChatHistory) RemoveMessage(id string) bool {
	if id == "" {
		return false
	}
	h.mu.Lock()
	for i := range h.messages {
		if h.messages[i].ID == id {
			h.messages = append(h.messages[:i], h.messages[i+1:]...)
			if h.expandedGroups != nil {
				shifted := make(map[int]bool, len(h.expandedGroups))
				for idx, v := range h.expandedGroups {
					if idx < i {
						shifted[idx] = v
					} else if idx > i {
						shifted[idx-1] = v
					}
				}
				h.expandedGroups = shifted
			}
			if h.revealUntil > i {
				h.revealUntil--
			}
			h.dirty = true
			h.selActive = false
			h.selDragging = false
			h.mu.Unlock()
			h.invalidate()
			return true
		}
	}
	h.mu.Unlock()
	return false
}

// Clear empties the transcript.
func (h *ChatHistory) Clear() {
	h.mu.Lock()
	h.messages = nil
	h.emittedIDs = nil
	h.expandedGroups = nil
	h.copiedID = ""
	h.chipMenuID = ""
	h.offset = 0
	h.cachedAll = nil
	h.cachedMsgRanges = nil
	h.layoutLines = nil
	h.cachedTotal = 0
	h.startLine = 0
	h.dirty = true
	h.selActive = false
	h.selDragging = false
	h.revealUntil = -1
	h.mu.Unlock()
	h.invalidate()
}

// Messages returns a snapshot of the transcript.
func (h *ChatHistory) Messages() []ChatMessage {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]ChatMessage, len(h.messages))
	copy(out, h.messages)
	return out
}

// ScrollBy moves the viewport by n lines (positive = up, negative = down).
// Stops auto-following the tail when user scrolls up.
func (h *ChatHistory) ScrollBy(n int64) {
	h.mu.Lock()
	h.scrollByLocked(n)
	h.mu.Unlock()
	h.invalidate()
}

func (h *ChatHistory) scrollByLocked(n int64) {
	total := h.cachedTotal
	h.offset += n
	if h.offset <= 0 {
		h.offset = 0
		h.follow = true
	} else {
		h.follow = false
	}
	if h.maxRows > 0 && h.offset > total-h.maxRows {
		if total >= h.maxRows {
			h.offset = total - h.maxRows
		} else {
			h.offset = 0
			h.follow = true
		}
	}
}

// FollowTail resets the viewport to the bottom.
func (h *ChatHistory) FollowTail() {
	h.mu.Lock()
	h.offset = 0
	h.follow = true
	h.hasJump = false
	h.mu.Unlock()
	h.invalidate()
}

// Offset returns lines scrolled up from the tail (0 = following bottom).
func (h *ChatHistory) Offset() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.offset
}

// ViewportHeight returns the current MaxRows clamp.
func (h *ChatHistory) ViewportHeight() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.maxRows
}

// LineCount returns the virtual rendered line count (0 if never rendered).
func (h *ChatHistory) LineCount() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cachedTotal
}

// ScrollToOffset sets the viewport offset from the tail.
func (h *ChatHistory) ScrollToOffset(n int64) {
	h.mu.Lock()
	if n < 0 {
		n = 0
	}
	h.offset = n
	h.follow = n == 0
	h.hasJump = false
	h.mu.Unlock()
	h.invalidate()
}

// JumpToAbsoluteLine reveals an absolute layout line near the top of the viewport.
func (h *ChatHistory) JumpToAbsoluteLine(line int64) {
	h.mu.Lock()
	total := h.cachedTotal
	if total == 0 {
		h.pendingJump = line
		h.hasJump = true
		h.mu.Unlock()
		h.invalidate()
		return
	}
	h.applyJumpLocked(line, total)
	h.mu.Unlock()
	h.invalidate()
}

func (h *ChatHistory) applyJumpLocked(line, total int64) {
	if total <= 0 {
		h.pendingJump = line
		h.hasJump = true
		return
	}
	if line < 0 {
		line = 0
	}
	if line >= total {
		line = total - 1
	}
	end := line + h.maxRows
	if end > total {
		end = total
	}
	offset := total - end
	if offset < 0 {
		offset = 0
	}
	h.offset = offset
	h.follow = offset == 0
	h.hasJump = false
}

// RevealThroughMessage temporarily expands collapsed tool groups so a
// search hit inside a verbose-off transcript can be jumped to. Pass -1 to clear.
func (h *ChatHistory) RevealThroughMessage(msgIndex int) {
	h.mu.Lock()
	h.revealUntil = msgIndex
	h.dirty = true
	h.mu.Unlock()
	h.invalidate()
}

// SetSearchHighlight highlights case-insensitive occurrences of query in
// visible transcript lines. Pass "" to clear.
func (h *ChatHistory) SetSearchHighlight(query string) {
	h.mu.Lock()
	if h.searchQuery == query {
		h.mu.Unlock()
		return
	}
	h.searchQuery = query
	h.mu.Unlock()
	h.invalidate()
}

// JumpToMessageMatch reveals message msgIndex using the history's current
// rendered width (falling back to fallbackWidth only if never rendered) and
// jumps directly to the wrapped line inside that message containing query.
func (h *ChatHistory) JumpToMessageMatch(msgIndex int, query string, fallbackWidth int64) {
	h.mu.Lock()
	h.revealUntil = msgIndex
	contentW := h.cachedWidth
	if contentW <= 0 {
		if fallbackWidth <= 0 {
			fallbackWidth = 80
		}
		contentW = fallbackWidth - 2*h.hMargin
		if contentW < 1 {
			contentW = 1
		}
		h.cachedWidth = contentW
	}
	h.rebuildLayoutLocked(contentW)
	h.dirty = false
	lowerQ := strings.ToLower(strings.TrimSpace(query))
	target := int64(-1)
	for i, r := range h.cachedMsgRanges {
		if r.msgIndex != msgIndex || r.toolGroup {
			continue
		}
		target = int64(r.startLine)
		if lowerQ != "" && i < len(h.layoutLines) {
			for lineIdx, ln := range h.layoutLines[i] {
				if strings.Contains(strings.ToLower(core.StripAnsi(ln)), lowerQ) {
					target = int64(r.startLine + lineIdx)
					break
				}
			}
		}
		break
	}
	if target < 0 {
		for _, r := range h.cachedMsgRanges {
			if r.msgIndex == msgIndex {
				target = int64(r.startLine)
				break
			}
		}
	}
	if target >= 0 {
		h.applyJumpLocked(target, h.cachedTotal)
	}
	h.mu.Unlock()
	h.invalidate()
}

// MessageLineRange returns the cachedAll [start, end) range for message idx.
func (h *ChatHistory) MessageLineRange(msgIndex int) (start, end int, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.cachedMsgRanges {
		if r.msgIndex == msgIndex && !r.toolGroup {
			return r.startLine, r.endLine, true
		}
	}
	for _, r := range h.cachedMsgRanges {
		if r.msgIndex == msgIndex {
			return r.startLine, r.endLine, true
		}
	}
	return 0, 0, false
}

// Render draws the transcript, assembling only the visible window.
// 内容区宽度为 width-2*hMargin（左右各内缩 hMargin 列）；输出行左右补
// 空白到全宽，rail/浮层叠加在全宽坐标系上（贴窗口右缘）。
func (h *ChatHistory) Render(width int64) []string {
	if width < 1 {
		width = 1
	}
	h.mu.Lock()
	h.fullW = width
	contentW := width - 2*h.hMargin
	if contentW < 1 {
		contentW = 1
	}
	wasDirty := h.dirty
	if h.dirty || h.cachedWidth != contentW {
		if h.cachedWidth != contentW {
			h.clearLineCacheLocked()
		}
		h.rebuildLayoutLocked(contentW)
		h.cachedWidth = contentW
		h.dirty = false
		if wasDirty && h.follow {
			h.offset = 0
		}
	}
	total := h.cachedTotal
	if total > 0 && h.offset > 0 {
		if h.maxRows > 0 && total > h.maxRows && h.offset > total-h.maxRows {
			h.offset = total - h.maxRows
			if h.offset < 0 {
				h.offset = 0
			}
		} else if h.maxRows <= 0 || total <= h.maxRows {
			h.offset = 0
		}
	}
	if h.hasJump {
		h.applyJumpLocked(h.pendingJump, total)
	}
	maxRows := h.maxRows
	offset := h.offset
	follow := h.follow

	start, end := int64(0), total
	if maxRows > 0 && total > maxRows {
		end = total - offset
		if end > total {
			end = total
		}
		start = end - maxRows
		if start < 0 {
			start = 0
			end = maxRows
		}
	}
	visible := h.assembleViewportLocked(start, end)
	if h.searchQuery != "" {
		applySearchHighlightLines(visible, h.searchQuery)
	}
	if h.selActive && !h.isSelectionEmptyLocked() {
		h.applySelectionHighlightLocked(visible, contentW)
	}
	sticky := ""
	if !follow && offset > 0 {
		sticky = h.stickyUserPromptLocked(maxRows, offset)
	}
	h.mu.Unlock()

	if maxRows > 0 && total > maxRows && !follow && end < total {
		indicator := h.theme.DimStyle.Render(fmt.Sprintf("^ %d more lines — End to follow", total-end))
		if int64(len(visible)) >= maxRows && len(visible) > 0 {
			visible = visible[:len(visible)-1]
		}
		visible = append([]string{indicator}, visible...)
	}
	if sticky != "" && maxRows > 0 {
		if int64(len(visible)) >= maxRows && len(visible) > 0 {
			visible = visible[:len(visible)-1]
		}
		visible = append([]string{sticky}, visible...)
	}

	// Pad every line to full width so the TUI diff engine's \x1b[2K
	// never leaves a partial column that could bleed into the next line.
	// Also clamp over-wide lines (streaming cursor, wide CJK) so a wrap
	// cannot push the footer/status bar down. This runs on every path,
	// including short transcripts that previously skipped the clamp.
	out := fitHistoryLines(visible, contentW)
	if m := h.hMargin; m > 0 {
		pad := strings.Repeat(" ", int(m))
		for i := range out {
			out[i] = pad + out[i]
		}
	}
	for i := range out {
		out[i] = core.PadToWidth(out[i], width)
	}
	// rail 与浮层叠加在全宽坐标系上：tick 贴窗口右缘，不随内容边距内缩。
	// 叠加前把输出存为顶层图层的让位来源（rail.preLines）。
	h.mu.Lock()
	if h.rail.enabled {
		h.rail.preLines = append(h.rail.preLines[:0], out...)
		h.rail.preWidth = width
	}
	h.mu.Unlock()
	return h.applyRailOverlay(out, width)
}

func (h *ChatHistory) stickyUserPromptLocked(maxRows, offset int64) string {
	if len(h.cachedMsgRanges) == 0 || len(h.messages) == 0 || maxRows <= 0 {
		return ""
	}
	total := h.cachedTotal
	end := total - offset
	if end > total {
		end = total
	}
	start := end - maxRows
	if start < 0 {
		start = 0
	}
	best := -1
	for _, r := range h.cachedMsgRanges {
		if r.msgIndex < 0 || r.msgIndex >= len(h.messages) {
			continue
		}
		if h.messages[r.msgIndex].Role != RoleUser {
			continue
		}
		if int64(r.endLine) <= start {
			best = r.msgIndex
		}
	}
	if best < 0 {
		return ""
	}
	text := strings.ReplaceAll(h.messages[best].Text, "\n", " ")
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	prefix := h.theme.DimStyle.Render("↑ ")
	inner := core.TruncateToWidth(text, 80, "…")
	return prefix + h.theme.DimStyle.Render(inner)
}

const searchHighlightStyle = "\x1b[48;5;220;38;5;16m"

// applySearchHighlightLines highlights case-insensitive occurrences of query in
// already-rendered ANSI lines without altering their visible width.
func applySearchHighlightLines(lines []string, query string) {
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" {
		return
	}
	needleRunes := []rune(needle)
	nLen := len(needleRunes)
	for i, line := range lines {
		plain := core.StripAnsi(line)
		if !strings.Contains(strings.ToLower(plain), needle) {
			continue
		}
		plainRunes := []rune(plain)
		lowerRunes := []rune(strings.ToLower(plain))
		if len(plainRunes) != len(lowerRunes) {
			continue
		}
		var b strings.Builder
		pos := 0
		for pos < len(plainRunes) {
			if pos+nLen <= len(lowerRunes) && runesEqual(lowerRunes[pos:pos+nLen], needleRunes) {
				b.WriteString(searchHighlightStyle)
				b.WriteString(string(plainRunes[pos : pos+nLen]))
				b.WriteString("\x1b[0m")
				pos += nLen
				continue
			}
			b.WriteRune(plainRunes[pos])
			pos++
		}
		lines[i] = b.String()
	}
}

func runesEqual(a, b []rune) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func fitHistoryLines(lines []string, width int64) []string {
	if width < 1 {
		return lines
	}
	out := make([]string, len(lines))
	copy(out, lines)
	for i, ln := range out {
		vw := core.VisibleWidth(ln)
		if vw > width {
			out[i] = core.TruncateToWidth(ln, width, "")
		} else if vw < width {
			out[i] = core.PadToWidth(ln, width)
		}
	}
	return out
}

// appendStreamingCursor tacks a pending-stream cursor onto a rendered line
// without letting the result exceed `width`. A full-width line plus cursor
// would wrap on the terminal and scroll the footer/status chrome.
func appendStreamingCursor(line, cursor string, width int64) string {
	if width <= 0 {
		return line + cursor
	}
	cw := core.VisibleWidth(cursor)
	if cw <= 0 {
		return line
	}
	if core.VisibleWidth(line)+cw > width {
		remain := width - cw
		if remain < 0 {
			remain = 0
		}
		line = core.TruncateToWidth(line, remain, "")
	}
	return line + cursor
}

// Invalidate drops the render cache.
// toolArgPart renders the "(primary-argument)" suffix for a tool head,
// truncated to whatever fits the remaining line width. used is the visible
// width the head already occupies around the argument. In verbose mode the
// argument is shown un-truncated (WrapAnsi wraps it).
func (h *ChatHistory) toolArgPart(m ChatMessage, used, width int64, theme ChatHistoryTheme) string {
	if m.ArgPreview == "" {
		return ""
	}
	if h.toolsFullLocked() {
		return " " + theme.DimStyle.Render("("+m.ArgPreview+")")
	}
	avail := width - used - 3 // " (" prefix + ")" suffix
	if avail < 12 {
		return "" // too narrow to be readable — drop the argument
	}
	arg := core.TruncateToWidth(m.ArgPreview, avail-1, "…")
	return " " + theme.DimStyle.Render("("+arg+")")
}

// tryToggleToolDetailAtLineLocked expands/collapses the result body of the
// tool message under the clicked line, or toggles a tool-group header.
// Returns true when the click was consumed.
func (h *ChatHistory) tryToggleToolDetailAtLineLocked(absLine int64) bool {
	for _, r := range h.cachedMsgRanges {
		if absLine < int64(r.startLine) || absLine >= int64(r.endLine) {
			continue
		}
		if r.msgIndex < 0 || r.msgIndex >= len(h.messages) {
			return false
		}
		if r.toolGroup && r.groupHeader {
			cur, ok := h.expandedGroups[r.msgIndex]
			if !ok {
				cur = true
			}
			h.expandedGroups[r.msgIndex] = !cur
			return true
		}
		m := &h.messages[r.msgIndex]
		if m.Role != RoleTool {
			return false
		}
		// Host-application hook: a tool row click can carry a richer action
		// (e.g. open a sub-agent transcript view) than the default
		// detail-toggle. Returning true consumes the click.
		if h.toolLineClick != nil {
			if h.toolLineClick(m.Meta, m.ArgPreview, m.Text, m.Detail) {
				return true
			}
		}
		if strings.TrimSpace(m.Detail) == "" {
			return false
		}
		m.DetailVisible = !m.DetailVisible
		m.cachedLines = nil
		return true
	}
	return false
}

// ToolLineClickHandler receives the clicked tool row's tool name (Meta),
// distilled primary argument preview, status text, and detail body (full
// tool result; empty while the call is still running). Returning true
// consumes the click (suppressing the default expand/collapse toggle).
type ToolLineClickHandler func(meta, argPreview, statusText, detail string) bool

// SetToolLineClickHandler installs the host-application tool-row click hook.
// Pass nil to restore the default detail-toggle behavior for every row.
func (h *ChatHistory) SetToolLineClickHandler(fn ToolLineClickHandler) {
	h.mu.Lock()
	h.toolLineClick = fn
	h.mu.Unlock()
}

func (h *ChatHistory) Invalidate() {
	h.mu.Lock()
	h.dirty = true
	h.mu.Unlock()
	h.invalidate()
}

type chatAppendMsg struct {
	Message ChatMessage
}

func (chatAppendMsg) MsgMarker() {}

type chatUpdateMsg struct {
	ID string
	Fn func(m *ChatMessage)
}

func (chatUpdateMsg) MsgMarker() {}

type chatDeltaMsg struct {
	ID    string
	Delta string
}

func (chatDeltaMsg) MsgMarker() {}

type chatFinalizeMsg struct {
	ID string
}

func (chatFinalizeMsg) MsgMarker() {}

type chatClearMsg struct{}

func (chatClearMsg) MsgMarker() {}

type chatScrollMsg struct {
	Lines int64
}

func (chatScrollMsg) MsgMarker() {}

// Update implements Updatable. It processes Msg values from the TUI event
// loop, enabling message-driven mutation of the chat history.
func (h *ChatHistory) Update(msg core.Msg) core.Cmd {
	switch m := msg.(type) {
	case chatAppendMsg:
		h.Append(m.Message)
	case chatUpdateMsg:
		h.PatchMessage(m.ID, m.Fn)
	case chatDeltaMsg:
		h.AppendDelta(m.ID, m.Delta)
	case chatFinalizeMsg:
		h.Finalize(m.ID)
	case chatClearMsg:
		h.Clear()
	case chatScrollMsg:
		h.ScrollBy(m.Lines)
	case core.WindowSizeMsg:
		h.Invalidate()
	case core.MouseMsg:
		h.handleMouse(m)
	}
	return nil
}

func (h *ChatHistory) handleMouse(m core.MouseMsg) {
	h.mu.Lock()

	needInvalidate := false
	railJump := int64(-1)

	switch m.Action {
	case core.MouseWheelUp:
		h.lastWheelAt = time.Now()
		h.scrollByLocked(3)
		needInvalidate = true
	case core.MouseWheelDown:
		h.lastWheelAt = time.Now()
		h.scrollByLocked(-3)
		needInvalidate = true
	case core.MousePress:
		// Popup selection first: pressing inside the input-rail popup
		// starts a popup-local selection and must never start a history
		// selection or a rail jump.
		if h.railPopupPressLocked(m.Col, m.Row) {
			needInvalidate = true
			break
		}
		// Pressing outside the popup clears any popup selection.
		h.railClearPopupSelLocked()
		// Input rail first: a press in the right-edge gutter belongs to a
		// jump gesture and must never start a text selection.
		if h.railPressLocked(m.Col, m.Row) {
			needInvalidate = true
			break
		}
		// Clicking the "^ N more lines" scroll indicator jumps straight back to tail.
		if h.isScrollIndicatorRowLocked(m.Row) {
			h.offset = 0
			h.follow = true
			h.hasJump = false
			h.selActive = false
			h.selDragging = false
			h.dirty = true
			h.mu.Unlock()
			h.invalidate()
			return
		}
		// Left button press: check if clicking on thinking header to toggle collapse
		absLine := h.viewportRowToAbsoluteLocked(m.Row)
		if absLine < 0 {
			h.mu.Unlock()
			return
		}
		// If this press follows a wheel event within 400ms, it is part of a
		// scroll gesture (e.g. a trackpad two-finger slide that emits stray
		// press/release events). Suppress the whole gesture BEFORE any toggle
		// or selection so that scrolling never expands/collapses diffs or tool
		// groups and never starts an accidental selection.
		if time.Since(h.lastWheelAt) < 400*time.Millisecond {
			h.suppressGesture = true
			h.mu.Unlock()
			return
		}
		// Chip 复制菜单优先：点在菜单所在 chip 行按选项/收起处理；点在
		// 别处则先收起菜单，本次点击继续走正常路径（折叠、选区等）。
		if h.chipMenuID != "" {
			if h.tryCopyChipAtLineLocked(absLine, m.Col-h.hMargin) {
				h.dirty = true
				needInvalidate = true
				h.mu.Unlock()
				h.invalidate()
				return
			}
			h.closeChipMenuLocked()
			needInvalidate = true
		}
		// Click on a tool row: expand/collapse its stored result body;
		// click on a tool-group header: collapse/expand the whole group.
		// Consumed clicks do not start a text selection. Checked before the
		// thinking handler so tool rows are not shadowed by generic handlers.
		if h.tryToggleToolDetailAtLineLocked(absLine) {
			h.dirty = true
			needInvalidate = true
			h.mu.Unlock()
			h.invalidate()
			return
		}
		if h.tryToggleThinkingAtLineLocked(absLine) {
			h.dirty = true
			needInvalidate = true
			h.mu.Unlock()
			h.invalidate()
			return
		}
		// Click on a turn footer chip's copy button: copy that turn's user
		// input. Consumed clicks do not start a text selection.
		if h.tryCopyChipAtLineLocked(absLine, m.Col-h.hMargin) {
			h.dirty = true
			needInvalidate = true
			h.mu.Unlock()
			h.invalidate()
			return
		}
		// Start selection — convert viewport row to absolute line index
		mappedCol := h.mapMouseColToVisibleColLocked(absLine, m.Col-h.hMargin)
		h.selDragging = true
		h.selActive = true
		h.selStart = selectionPos{line: absLine, col: mappedCol}
		h.selEnd = selectionPos{line: absLine, col: mappedCol}
		// Don't trigger render yet — selection is empty and invisible until drag motion.
	case core.MouseMotion:
		// Rail hover takes priority — but never while a selection drag is
		// in flight: dragging across the gutter must keep extending the
		// selection instead of flipping the hover state.
		if !h.selDragging {
			handled, changed := h.railMotionLocked(m.Col, m.Row)
			if changed {
				h.dirty = true
				needInvalidate = true
			}
			if handled {
				break
			}
		}
		if h.suppressGesture {
			break
		}
		if h.selDragging {
			absLine := h.viewportRowToAbsoluteLocked(m.Row)
			if absLine >= 0 {
				mappedCol := h.mapMouseColToVisibleColLocked(absLine, m.Col-h.hMargin)
				h.selEnd = selectionPos{line: absLine, col: mappedCol}
				h.dirty = true // force re-render to update selection highlight
				needInvalidate = true
			}
		}
	case core.MouseRelease:
		if h.suppressGesture {
			h.suppressGesture = false
			break
		}
		// Popup selection drag release: finalize the popup-local selection.
		if h.railPopupReleaseLocked() {
			needInvalidate = true
			break
		}
		// Rail click-release: complete the jump gesture and consume the
		// event so it cannot finalize a phantom selection.
		if jump := h.railReleaseLocked(); jump >= 0 {
			railJump = jump
			needInvalidate = true
			break
		}
		if h.selDragging {
			h.selDragging = false
			// If selection is empty (no movement), clear it
			if h.isSelectionEmptyLocked() {
				h.selActive = false
			}
			h.dirty = true // force re-render for final selection state
			needInvalidate = true
		}
	}

	h.mu.Unlock()

	if railJump >= 0 {
		h.JumpToAbsoluteLine(railJump)
	}

	if needInvalidate {
		h.invalidate()
	}
}

// headerRowsLocked reports how many non-selectable chrome rows Render prepends
// above transcript content (0, 1, or 2: sticky prompt and/or scroll indicator),
// plus the viewport row index of the scroll indicator (-1 if absent).
func (h *ChatHistory) headerRowsLocked() (count int64, indicatorRow int64) {
	indicatorRow = -1
	total := h.cachedTotal
	if h.maxRows <= 0 || total <= h.maxRows || h.follow || h.offset <= 0 {
		return 0, -1
	}
	end := total - h.offset
	if end > total {
		end = total
	}
	hasIndicator := end < total
	hasSticky := h.stickyUserPromptLocked(h.maxRows, h.offset) != ""
	if hasSticky {
		count++
	}
	if hasIndicator {
		indicatorRow = count
		count++
	}
	return count, indicatorRow
}

func (h *ChatHistory) isScrollIndicatorRowLocked(viewportRow int64) bool {
	_, indicatorRow := h.headerRowsLocked()
	return indicatorRow >= 0 && viewportRow == indicatorRow
}

// viewportRowToAbsoluteLocked converts a viewport-relative row to an absolute
// line index in the virtual layout. Returns -1 if the row is out of range.
func (h *ChatHistory) viewportRowToAbsoluteLocked(viewportRow int64) int64 {
	total := h.cachedTotal
	if total == 0 || h.maxRows <= 0 || viewportRow < 0 {
		return -1
	}
	// Clamp offset if it's now past the valid range (content shrank).
	if total <= h.maxRows {
		h.offset = 0
	} else if h.offset > total-h.maxRows {
		h.offset = total - h.maxRows
	}
	end := total - h.offset
	start := end - h.maxRows
	if start < 0 {
		start = 0
	}
	headerCount, _ := h.headerRowsLocked()
	if headerCount > 0 {
		viewportRow -= headerCount
		if viewportRow < 0 {
			return -1 // click landed on sticky prompt or indicator chrome row
		}
	}
	absIdx := start + viewportRow
	if absIdx >= total {
		return -1
	}
	return absIdx
}

// mapMouseColToVisibleColLocked normalizes mouse columns into a stable
// visible-column coordinate for the target line. Continuation cells (the
// right half of a wide rune) are mapped back to the wide rune's start.
func (h *ChatHistory) mapMouseColToVisibleColLocked(absLine, mouseCol int64) int64 {
	line, ok := h.lineAtLocked(absLine)
	if !ok {
		if mouseCol < 0 {
			return 0
		}
		return mouseCol
	}
	row := core.ParseLine(line)
	lineWidth := row.VisibleWidth()
	if mouseCol < 0 {
		mouseCol = 0
	}
	if mouseCol > lineWidth {
		mouseCol = lineWidth
	}
	if row.IsRaw() || len(row.Cells) == 0 {
		return mouseCol
	}
	idx := int(mouseCol)
	if idx >= len(row.Cells) {
		idx = len(row.Cells) - 1
	}
	if idx >= 0 && row.Cells[idx].IsContinuation() {
		for idx > 0 && row.Cells[idx].IsContinuation() {
			idx--
		}
		return int64(idx)
	}
	return mouseCol
}

// tryToggleThinkingAtLineLocked checks if the clicked line is within a thinking
// segment and toggles its collapsed state. Returns true if toggled.
func (h *ChatHistory) expandToolGroup(msgRangeIdx int) {
	if h.expandedGroups == nil {
		h.expandedGroups = make(map[int]bool)
	}
	r := h.cachedMsgRanges[msgRangeIdx]
	if r.toolGroup {
		expanded, ok := h.expandedGroups[r.msgIndex]
		if !ok || expanded {
			// 默认展开或已展开 → 折叠
			h.expandedGroups[r.msgIndex] = false
		} else {
			// 已折叠 → 展开（删除 key 恢复默认展开）
			delete(h.expandedGroups, r.msgIndex)
		}
	}
	h.dirty = true
}

func (h *ChatHistory) tryToggleThinkingAtLineLocked(absLine int64) bool {
	// Find which message contains this line
	rangeIdx := -1
	for i, r := range h.cachedMsgRanges {
		if absLine >= int64(r.startLine) && absLine < int64(r.endLine) {
			rangeIdx = i
			break
		}
	}
	if rangeIdx < 0 || rangeIdx >= len(h.cachedMsgRanges) {
		return false
	}
	msgRange := &h.cachedMsgRanges[rangeIdx]

	// Click on expanded group header → collapse the group
	if msgRange.groupHeader {
		h.expandToolGroup(rangeIdx)
		h.dirty = true
		return true
	}
	// Click on collapsed group → expand the group
	if msgRange.toolGroup {
		h.expandToolGroup(rangeIdx)
		h.dirty = true
		return true
	}

	if msgRange.msgIndex < 0 || msgRange.msgIndex >= len(h.messages) {
		return false
	}
	msg := &h.messages[msgRange.msgIndex]
	if msg.Role == RoleTool {
		return false
	}
	if msg.Role == RoleAssistant && msg.Collapsed {
		msg.Collapsed = false
		msg.cachedLines = nil
		return true
	}
	if msg.Role == RoleAssistant && !msg.Collapsed && msg.Meta == "diff" {
		msg.Collapsed = true
		msg.cachedLines = nil
		return true
	}
	if msg.Role != RoleAssistant || len(msg.ThinkingSegments) == 0 {
		return false
	}

	// Calculate line offset within the message
	msgStart := msgRange.startLine
	lineOffset := absLine - int64(msgStart)

	// Track line positions to find which thinking segment contains this line
	currentLine := int64(0)
	for i := range msg.ThinkingSegments {
		seg := &msg.ThinkingSegments[i]
		if seg.Text == "" {
			continue
		}

		// Header line (e.g., "◐ thinking")
		if lineOffset == currentLine {
			seg.Collapsed = !seg.Collapsed
			msg.cachedLines = nil
			return true
		}
		currentLine++

		if !seg.Collapsed {
			// Content lines
			contentLines := int64(len(core.WrapAnsi(seg.Text, h.cachedWidth)))
			if lineOffset >= currentLine && lineOffset < currentLine+contentLines {
				seg.Collapsed = !seg.Collapsed
				msg.cachedLines = nil
				return true
			}
			currentLine += contentLines + 1 // +1 for separator
		} else {
			// Collapsed line (summary)
			if lineOffset == currentLine {
				seg.Collapsed = !seg.Collapsed
				msg.cachedLines = nil
				return true
			}
			currentLine++
		}
	}

	return false
}

func (h *ChatHistory) invalidate() {
	h.mu.Lock()
	cb := h.onInvalidate
	h.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (h *ChatHistory) messageAtViewportRow(row int64) *ChatMessage {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.messageAtViewportRowLocked(row)
}

func (h *ChatHistory) messageAtViewportRowLocked(row int64) *ChatMessage {
	total := h.cachedTotal
	if total == 0 || h.maxRows <= 0 || row < 0 {
		return nil
	}
	end := total - h.offset
	start := end - h.maxRows
	if start < 0 {
		start = 0
	}
	idx := start + row
	if idx >= total {
		return nil
	}
	for _, r := range h.cachedMsgRanges {
		if int64(r.startLine) <= idx && idx < int64(r.endLine) {
			if r.msgIndex < len(h.messages) {
				msg := h.messages[r.msgIndex]
				return &msg
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

func (h *ChatHistory) isSelectionEmptyLocked() bool {
	return h.selStart.line == h.selEnd.line && h.selStart.col == h.selEnd.col
}

// GetSelectedText returns the currently selected text, or empty string if no selection.
func (h *ChatHistory) GetSelectedText() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.getSelectedTextLocked()
}

// ClearSelection clears the current text selection.
func (h *ChatHistory) ClearSelection() {
	h.mu.Lock()
	h.selActive = false
	h.selDragging = false
	h.railClearPopupSelLocked()
	h.mu.Unlock()
	h.invalidate()
}

func (h *ChatHistory) getSelectedTextLocked() string {
	// Popup selection wins: when the user selects inside the input-rail
	// popup, copying extracts popup text, not the underlying history.
	if s := h.railPopupSelectedTextLocked(); s != "" {
		return s
	}
	if !h.selActive || h.isSelectionEmptyLocked() {
		return ""
	}

	total := h.cachedTotal
	if total == 0 {
		return ""
	}

	topLine := h.selStart.line
	botLine := h.selEnd.line
	topCol := h.selStart.col
	botCol := h.selEnd.col

	// Normalize so topLine <= botLine, and when equal topCol <= botCol
	if topLine > botLine || (topLine == botLine && topCol > botCol) {
		topLine, botLine = botLine, topLine
		topCol, botCol = botCol, topCol
	}

	if topLine < 0 || topLine >= total || botLine < 0 || botLine >= total {
		return ""
	}

	var result []string
	for i := topLine; i <= botLine && i < total; i++ {
		line, ok := h.lineAtLocked(i)
		if !ok {
			continue
		}
		var part string
		if i == topLine && i == botLine {
			part = core.SliceByColumn(line, topCol, botCol)
		} else if i == topLine {
			part = core.SliceByColumn(line, topCol, core.VisibleWidth(line))
		} else if i == botLine {
			part = core.SliceByColumn(line, 0, botCol)
		} else {
			part = line
		}
		result = append(result, core.StripAnsi(part))
	}

	return strings.Join(result, "\n")
}

func (h *ChatHistory) clearLineCacheLocked() {
	for i := range h.messages {
		h.messages[i].cachedLines = nil
		h.messages[i].mdCheckpoint = nil
	}
}

func (h *ChatHistory) messageLinesLocked(i int, width int64) []string {
	m := &h.messages[i]
	if m.cachedLines != nil {
		return m.cachedLines
	}
	lines := trimBlankEdges(h.renderMessage(m, h.theme, width))
	m.cachedLines = lines
	return lines
}

func (h *ChatHistory) appendSpanLocked(lines []string, r msgRange) {
	start := int(h.cachedTotal)
	r.startLine = start
	r.endLine = start + len(lines)
	h.cachedMsgRanges = append(h.cachedMsgRanges, r)
	h.layoutLines = append(h.layoutLines, lines)
	h.cachedTotal = int64(r.endLine)
}

func (h *ChatHistory) turnGapLocked(lastRole, role ChatRole, width int64) []string {
	if lastRole == 0 {
		return nil
	}
	// 分割线刻意低调：BorderMuted（各主题中最弱的边框色）+ SGR 2 faint
	// 由终端进一步压暗——任何主题（含自定义 JSON 主题）下都不抢眼。
	divider := h.theme.TurnDividerStyle
	if divider.IsZero() {
		divider = h.theme.DimStyle // 旧宿主手工构造 theme 的回退
	}
	if (lastRole == RoleUser && role == RoleAssistant) ||
		(lastRole == RoleAssistant && role == RoleUser) {
		sep := divider.Render(strings.Repeat("─", int(width)))
		return []string{"", sep, ""}
	}
	if lastRole == RoleTool || role == RoleTool {
		return nil
	}
	return []string{"", ""}
}

func (h *ChatHistory) rebuildLayoutLocked(width int64) {
	h.cachedMsgRanges = h.cachedMsgRanges[:0]
	h.layoutLines = h.layoutLines[:0]
	h.cachedTotal = 0
	h.startLine = 0
	h.cachedAll = nil

	if len(h.messages) == 0 {
		pal := h.theme.UserStyle
		welcome := pal.Render("▌ ") + h.theme.SystemStyle.Render("Ready — type a message")
		h.appendSpanLocked([]string{"", "", "", welcome, "", "", ""}, msgRange{msgIndex: -1})
		return
	}

	theme := h.theme
	var lastRole ChatRole
	for i := 0; i < len(h.messages); i++ {
		m := &h.messages[i]
		if h.scrollback && h.emittedIDs[m.ID] {
			continue
		}

		if m.Role == RoleTool || m.Role == RoleSystem {
			groupEnd := i
			for j := i + 1; j < len(h.messages); j++ {
				r := h.messages[j].Role
				if r == RoleTool || r == RoleSystem {
					groupEnd = j
				} else {
					break
				}
			}
			midTurn := groupEnd == len(h.messages)-1
			if midTurn {
				for j := i - 1; j >= 0; j-- {
					if h.messages[j].Role != RoleTool && h.messages[j].Role != RoleSystem {
						midTurn = h.messages[j].Pending
						break
					}
				}
			}
			revealed := h.revealUntil >= 0 && i <= h.revealUntil && groupEnd >= h.revealUntil
			hiddenOverride := h.toolsHiddenLocked() && !revealed
			if (groupEnd > i || hiddenOverride) && !midTurn {
				bar := theme.ToolBorder.Render("▌ ")
				toolCount, sysCount := 0, 0
				for j := i; j <= groupEnd; j++ {
					if h.messages[j].Role == RoleTool {
						toolCount++
					} else {
						sysCount++
					}
				}
				expanded, ok := h.expandedGroups[i]
				if !ok {
					expanded = true
				}
				if h.toolsFullLocked() {
					expanded = true
				}
				if hiddenOverride {
					expanded = false
				}
				if expanded {
					summary := fmt.Sprintf("[-] %d tools · %d msgs", toolCount, sysCount)
					if sysCount == 0 {
						summary = fmt.Sprintf("[-] %d tools", toolCount)
					}
					h.appendSpanLocked(
						[]string{core.PadToWidth(bar+theme.DimStyle.Render(summary), width)},
						msgRange{
							msgIndex: i, toolGroup: true, groupFrom: i, groupTo: groupEnd, groupHeader: true,
						},
					)
					for j := i; j <= groupEnd; j++ {
						h.appendSpanLocked(h.messageLinesLocked(j, width), msgRange{msgIndex: j})
					}
				} else {
					summary := fmt.Sprintf("[+] %d tools · %d msgs", toolCount, sysCount)
					if sysCount == 0 {
						summary = fmt.Sprintf("[+] %d tools", toolCount)
					}
					h.appendSpanLocked(
						[]string{bar + theme.DimStyle.Render(summary)},
						msgRange{
							msgIndex: i, toolGroup: true, groupFrom: i, groupTo: groupEnd,
						},
					)
				}
				i = groupEnd
				lastRole = RoleTool
				continue
			}
		}

		lines := h.messageLinesLocked(i, width)
		if len(lines) == 0 {
			continue
		}
		if gap := h.turnGapLocked(lastRole, m.Role, width); len(gap) > 0 {
			h.appendSpanLocked(gap, msgRange{msgIndex: -1})
		}
		h.appendSpanLocked(lines, msgRange{msgIndex: i})
		lastRole = m.Role
	}
}

func (h *ChatHistory) assembleViewportLocked(start, end int64) []string {
	if start < 0 {
		start = 0
	}
	if end > h.cachedTotal {
		end = h.cachedTotal
	}
	if end < start {
		end = start
	}
	h.startLine = start
	n := int(end - start)
	out := make([]string, 0, n)
	for i, r := range h.cachedMsgRanges {
		if int64(r.endLine) <= start {
			continue
		}
		if int64(r.startLine) >= end {
			break
		}
		lines := h.layoutLines[i]
		from := 0
		if int64(r.startLine) < start {
			from = int(start - int64(r.startLine))
		}
		to := len(lines)
		if int64(r.endLine) > end {
			to = int(end - int64(r.startLine))
		}
		if from < 0 {
			from = 0
		}
		if to > len(lines) {
			to = len(lines)
		}
		if from < to {
			out = append(out, lines[from:to]...)
		}
	}
	h.cachedAll = out
	return out
}

func (h *ChatHistory) lineAtLocked(absLine int64) (string, bool) {
	if absLine < 0 || absLine >= h.cachedTotal {
		return "", false
	}
	local := absLine - h.startLine
	if local >= 0 && local < int64(len(h.cachedAll)) {
		return h.cachedAll[local], true
	}
	for i, r := range h.cachedMsgRanges {
		if absLine >= int64(r.startLine) && absLine < int64(r.endLine) {
			idx := int(absLine - int64(r.startLine))
			if idx >= 0 && idx < len(h.layoutLines[i]) {
				return h.layoutLines[i][idx], true
			}
			return "", false
		}
	}
	return "", false
}

func (h *ChatHistory) applySelectionHighlightLocked(lines []string, width int64) {
	if len(lines) == 0 || h.maxRows <= 0 {
		return
	}

	viewStart := h.startLine
	viewEnd := viewStart + int64(len(lines))

	topLine := h.selStart.line
	botLine := h.selEnd.line
	topCol := h.selStart.col
	botCol := h.selEnd.col

	// Normalize so topLine <= botLine, and when equal topCol <= botCol
	if topLine > botLine || (topLine == botLine && topCol > botCol) {
		topLine, botLine = botLine, topLine
		topCol, botCol = botCol, topCol
	}

	// Clamp selection to the assembled viewport window.
	if botLine < viewStart || topLine >= viewEnd {
		return
	}
	if topLine < viewStart {
		topLine = viewStart
		topCol = 0
	}
	if botLine >= viewEnd {
		botLine = viewEnd - 1
		botCol = core.VisibleWidth(lines[botLine-viewStart])
	}

	selBg := h.theme.SelectedBg
	if selBg == "" {
		selBg = "\x1b[48;5;33m"
	}
	selStyle := core.ParseLine(selBg + " " + "\x1b[0m")
	if selStyle.IsRaw() || len(selStyle.Cells) == 0 {
		return
	}
	selectedStyle := selStyle.Cells[0].Style
	if selectedStyle.Bg.IsDefault() {
		return
	}

	for i := topLine; i <= botLine && i < viewEnd; i++ {
		local := i - viewStart
		if local < 0 || local >= int64(len(lines)) {
			continue
		}
		line := lines[local]
		row := core.ParseLine(line)
		if row.IsRaw() {
			continue
		}
		lineWidth := row.VisibleWidth()
		if lineWidth <= 0 {
			continue
		}

		fromCol := int64(0)
		toCol := lineWidth
		switch {
		case i == topLine && i == botLine:
			fromCol = topCol
			toCol = botCol
		case i == topLine:
			fromCol = topCol
		case i == botLine:
			toCol = botCol
		}

		if fromCol < 0 {
			fromCol = 0
		}
		if toCol < 0 {
			toCol = 0
		}
		if fromCol > lineWidth {
			fromCol = lineWidth
		}
		if toCol > lineWidth {
			toCol = lineWidth
		}
		if toCol < fromCol {
			toCol = fromCol
		}

		if fromCol != toCol {
			start := int(fromCol)
			endCol := int(toCol)
			if start < 0 {
				start = 0
			}
			if endCol > len(row.Cells) {
				endCol = len(row.Cells)
			}
			for c := start; c < endCol; c++ {
				row.Cells[c].Style = selectedStyle
			}
		}

		highlighted := core.SerializeRow(row)
		// Keep each highlighted row width-stable across drag updates.
		lines[local] = core.PadToWidth(core.TruncateToWidth(highlighted, lineWidth, ""), lineWidth)
	}
}

// trimBlankEdges removes leading and trailing blank (whitespace-only) lines
// from a rendered message block. Streamed assistant text often carries stray
// leading/trailing newlines which the markdown renderer turns into padded
// blank lines, inflating the vertical gap between turns. Internal blank lines
// (e.g. inside code blocks) are preserved.
func trimBlankEdges(lines []string) []string {
	start, end := 0, len(lines)
	for start < end && strings.TrimSpace(core.StripAnsi(lines[start])) == "" {
		start++
	}
	for end > start && strings.TrimSpace(core.StripAnsi(lines[end-1])) == "" {
		end--
	}
	return lines[start:end]
}

// turn footer chip 的复制按钮文案与几何：行结构为
// "  ▸ <chip>" + " │ " + <label>，命中测试与渲染共用这套常量。
// label 有三种形态：关闭态 "⎘ 复制"、菜单态 "⎘ Markdown │ ⎘ 解析后"、
// 复制反馈 "✓ 已复制"。图标用 U+2398（⎘）——单格宽、笔画细。
const (
	chipIcon        = "⎘ "
	chipCopyLabel   = chipIcon + "复制"
	chipCopiedLabel = "✓ 已复制"
	chipOptMD       = chipIcon + "Markdown" // 菜单选项：复制 markdown 源码
	chipOptPlain    = chipIcon + "解析后"      // 菜单选项：复制解析后的纯文本
	chipPrefixCols  = 4                     // "  ▸ "
	chipSepCols     = 3                     // " │ "
	chipCopiedFor   = 2 * time.Second
	chipMenuFor     = 10 * time.Second // 菜单无人理睬时的自动收起时长
)

// chipLine 渲染 turn footer chip 行：▸ <chip> │ <label>。label 随状态切换
// （复制按钮 / 格式菜单 / 已复制反馈）。调用方须持有 h.mu。
func (h *ChatHistory) chipLine(m *ChatMessage, chip string) string {
	base := h.theme.DimStyle.Render("  ▸ "+chip) + h.theme.DimStyle.Render(" │ ")
	if m.ID != "" && m.ID == h.copiedID && time.Since(h.copiedAt) < chipCopiedFor {
		return base + h.theme.SuccessStyle.Render(chipCopiedLabel)
	}
	if m.ID != "" && m.ID == h.chipMenuID && time.Since(h.chipMenuAt) < chipMenuFor {
		return base + h.theme.DimStyle.Render(chipOptMD) +
			h.theme.DimStyle.Render(" │ ") +
			h.theme.DimStyle.Render(chipOptPlain)
	}
	return base + h.theme.DimStyle.Render(chipCopyLabel)
}

// chipMenuOpen 报告该消息的格式选择菜单当前是否展开。调用方须持有 h.mu。
func (h *ChatHistory) chipMenuOpen(m *ChatMessage) bool {
	return m.ID != "" && m.ID == h.chipMenuID && time.Since(h.chipMenuAt) < chipMenuFor
}

// closeChipMenuLocked 收起格式选择菜单并让对应 chip 行重渲染。调用方须持有 h.mu。
func (h *ChatHistory) closeChipMenuLocked() {
	id := h.chipMenuID
	h.chipMenuID = ""
	if id == "" {
		return
	}
	for i := range h.messages {
		if h.messages[i].ID == id {
			h.messages[i].cachedLines = nil
			break
		}
	}
	h.dirty = true
}

// chipPlainCopyText 把 markdown 源码解析成纯文本（component.MarkdownPlain），
// 用于「解析后」复制——不带终端渲染的样式、边框与硬换行。
func (h *ChatHistory) chipPlainCopyText(src string) string {
	return component.MarkdownPlain(src)
}

// tryCopyChipAtLineLocked 处理 turn footer chip 上复制控件的点击。
// 关闭态：点击「⧉ 复制」展开格式选择菜单；菜单态：点击选项复制对应格式
// 的该 turn 助手输出（Markdown 源码 / 解析后纯文本）。命中时返回 true
// （事件被 consume）。col 是内容区行内可见列（已扣除边距）。调用方须持有 h.mu。
func (h *ChatHistory) tryCopyChipAtLineLocked(absLine, col int64) bool {
	for _, r := range h.cachedMsgRanges {
		if absLine < int64(r.startLine) || absLine >= int64(r.endLine) {
			continue
		}
		if r.toolGroup || r.msgIndex < 0 || r.msgIndex >= len(h.messages) {
			return false
		}
		m := &h.messages[r.msgIndex]
		chip := strings.TrimSpace(m.FooterChip)
		if m.Role != RoleAssistant || chip == "" || m.Pending {
			return false
		}
		// 按钮在 chip 行（该 span 的最后一行）上。
		if absLine != int64(r.endLine-1) {
			return false
		}
		// label 起始列 = "  ▸ " + chip + " │ "。
		labelStart := int64(chipPrefixCols + core.VisibleWidth(chip) + chipSepCols)
		if h.chipMenuOpen(m) {
			wMD := int64(core.VisibleWidth(chipOptMD))
			plainStart := labelStart + wMD + int64(chipSepCols)
			wPlain := int64(core.VisibleWidth(chipOptPlain))
			switch {
			case col >= labelStart && col < labelStart+wMD:
				h.closeChipMenuLocked()
				h.copyChipText(m, strings.TrimSpace(m.Text))
			case col >= plainStart && col < plainStart+wPlain:
				h.closeChipMenuLocked()
				h.copyChipText(m, h.chipPlainCopyText(m.Text))
			default:
				// 点在 chip 行其余位置：仅收起菜单。
				h.closeChipMenuLocked()
			}
			return true
		}
		if col < labelStart || col >= labelStart+int64(core.VisibleWidth(chipCopyLabel)) {
			return false
		}
		// 展开格式选择菜单（若别处有菜单开着，先收起）。
		if m.ID != "" {
			h.closeChipMenuLocked()
			h.chipMenuID = m.ID
			h.chipMenuAt = time.Now()
			m.cachedLines = nil // 让 chip 行按菜单态重渲染
			h.dirty = true
			id := m.ID
			time.AfterFunc(chipMenuFor+100*time.Millisecond, func() {
				h.mu.Lock()
				if h.chipMenuID == id {
					h.chipMenuID = ""
					for i := range h.messages {
						if h.messages[i].ID == id {
							h.messages[i].cachedLines = nil
							h.dirty = true
							break
						}
					}
				}
				h.mu.Unlock()
				h.invalidate()
			})
		}
		return true
	}
	return false
}

// copyChipText 复制文本（经 onCopy hook）并显示「已复制」反馈，2s 后恢复。
// 调用方须持有 h.mu。
func (h *ChatHistory) copyChipText(m *ChatMessage, text string) {
	if text == "" {
		return
	}
	if h.onCopy != nil {
		h.onCopy(text)
	}
	if m.ID == "" {
		return
	}
	h.copiedID = m.ID
	h.copiedAt = time.Now()
	m.cachedLines = nil // 让 chip 行按「已复制」态重渲染
	h.dirty = true
	// 反馈到期：清状态并让该消息的 chip 行重渲染（只 invalidate
	// 不够——Render 看到 !dirty 会直接复用布局缓存）。
	id := m.ID
	time.AfterFunc(chipCopiedFor+100*time.Millisecond, func() {
		h.mu.Lock()
		if h.copiedID == id {
			h.copiedID = ""
			for i := range h.messages {
				if h.messages[i].ID == id {
					h.messages[i].cachedLines = nil
					h.dirty = true
					break
				}
			}
		}
		h.mu.Unlock()
		h.invalidate()
	})
}

func (h *ChatHistory) renderMessage(m *ChatMessage, theme ChatHistoryTheme, width int64) []string {
	// Can't name the theme package here (shadowed by the param) — route
	// through a package-level helper for the palette generation counter.
	rev := h.themeRev + currentPaletteRevision()
	switch m.Role {
	case RoleUser:
		if m.Meta == "side" {
			bar := theme.DimStyle.Render("side ▌ ")
			barW := core.VisibleWidth("side ▌ ")
			innerW := width
			if width > 0 {
				innerW = width - barW
				if innerW < 1 {
					innerW = 1
				}
			}
			body := m.mdLines(m.Text, innerW, theme.MarkdownTheme, rev)
			if len(body) == 0 {
				return []string{core.PadToWidth(bar, width)}
			}
			out := make([]string, len(body))
			for i, ln := range body {
				out[i] = core.PadToWidth(bar+ln, width)
			}
			return out
		}
		bar := theme.UserStyle.Render("▌ ")
		barW := core.VisibleWidth("▌ ")
		innerW := width
		if width > 0 {
			innerW = width - barW
			if innerW < 1 {
				innerW = 1
			}
		}
		body := m.mdLines(m.Text, innerW, theme.MarkdownTheme, rev)
		if len(body) == 0 {
			return []string{core.PadToWidth(bar, width)}
		}
		out := make([]string, len(body))
		for i, ln := range body {
			out[i] = core.PadToWidth(bar+ln, width)
		}
		return out
	case RoleAssistant:
		if m.Meta == "side" {
			prefix := theme.DimStyle.Render("side ")
			var lines []string
			if m.Pending && strings.TrimSpace(m.Text) != "" {
				lines = core.WrapAnsi(prefix+theme.DimStyle.Render(m.Text), width)
			} else {
				body := m.mdLines(m.Text, width, theme.MarkdownTheme, rev)
				if len(body) == 0 {
					lines = []string{prefix}
				} else {
					lines = append([]string{prefix + body[0]}, body[1:]...)
				}
			}
			if chip := strings.TrimSpace(m.FooterChip); chip != "" && !m.Pending {
				lines = append(lines, h.chipLine(m, chip))
			}
			return lines
		}
		// Collapsed assistant messages (e.g. collapsed diffs)
		if m.Collapsed && m.Text != "" {
			// Show first line as summary + expand hint
			firstLine := m.Text
			if idx := strings.IndexByte(firstLine, '\n'); idx > 0 {
				firstLine = firstLine[:idx]
			}
			if runes := []rune(firstLine); len(runes) > 80 {
				firstLine = string(runes[:77]) + "..."
			}
			head := theme.ToolBorder.Render("▌") + " " + theme.DimStyle.Render(firstLine)
			lines := core.WrapAnsi(head, width)
			lines = append(lines, theme.DimStyle.Render("  ▸ expand"))
			return lines
		}

		var allLines []string

		// Render thinking segments first — delegated to the injected
		// ReasoningRenderer. The default implementation honours the
		// legacy Show/Mode policy; custom renderers can draw reasoning
		// anywhere (sidebar, overlay, etc.).
		if h.reasoningRenderer != nil {
			if rendered := h.reasoningRenderer.RenderThinking(*m, width); len(rendered) > 0 {
				allLines = append(allLines, rendered...)
			}
		}

		// Render text content
		if m.Text != "" {
			mdTheme := theme.MarkdownTheme
			if m.Pending {
				mdTheme.SkipIncomplete = true
			}
			lines := m.mdLines(m.Text, width, mdTheme, rev)
			if m.Pending {
				if len(lines) == 0 {
					lines = []string{theme.DimStyle.Render("…")}
				} else {
					lines[len(lines)-1] = appendStreamingCursor(lines[len(lines)-1], theme.UserStyle.Render("▊"), width)
				}
			}
			allLines = append(allLines, lines...)
		} else if len(m.ThinkingSegments) > 0 && m.Pending {
			// Only thinking, no text yet, show cursor
			if len(allLines) == 0 {
				allLines = []string{theme.DimStyle.Render("…")}
			} else {
				allLines[len(allLines)-1] = appendStreamingCursor(allLines[len(allLines)-1], theme.ThinkingStyle.Render("▊"), width)
			}
		}

		if len(allLines) == 0 && m.Pending {
			allLines = []string{theme.DimStyle.Render("…")}
		}
		if chip := strings.TrimSpace(m.FooterChip); chip != "" && !m.Pending {
			if len(allLines) > 0 {
				allLines = append(allLines, "")
			}
			allLines = append(allLines, h.chipLine(m, chip))
		}
		return allLines
	case RoleSystem:
		bar := theme.ToolBorder.Render("▌ ")
		return core.WrapAnsi(bar+theme.SystemStyle.Render(m.Text), width)
	case RoleTool:
		meta := ""
		if m.Duration > 0 {
			meta = " " + theme.DimStyle.Render(fmt.Sprintf("(%s)", m.Duration.Round(time.Millisecond)))
		}
		// Color the left bar based on tool status
		barColor := theme.ToolBorder
		if strings.Contains(m.Text, "done") || strings.Contains(m.Text, "✓") {
			barColor = theme.SuccessStyle
		} else if strings.Contains(m.Text, "failed") || strings.Contains(m.Text, "✗") {
			barColor = theme.ErrorStyle
		}
		bar := barColor.Render("▌")

		detailShown := m.DetailVisible || h.toolsFullLocked()
		argUsed := func() int64 {
			used := int64(1) + 1 + core.VisibleWidth(theme.ToolPrefix+m.Meta) + 1
			if detailShown {
				used += core.VisibleWidth(m.Text) + core.VisibleWidth(meta)
			} else {
				used += 5 /* "[+] " */ + 1 + core.VisibleWidth(core.TruncateToWidth(m.Text, h.limits.ToolStatusMaxWidth, "..."))
			}
			return used
		}
		argPart := h.toolArgPart(*m, argUsed(), width, theme)

		if m.Collapsed && !h.toolsFullLocked() && !m.DetailVisible {
			summary := core.TruncateToWidth(m.Text, h.limits.ToolStatusMaxWidth, "...")
			head := bar + " [+] " + theme.ToolStyle.Render(theme.ToolPrefix+m.Meta) + argPart + " " + theme.DimStyle.Render(summary)
			return core.WrapAnsi(head, width)
		}
		head := bar + " " + theme.ToolStyle.Render(theme.ToolPrefix+m.Meta) + argPart + " " + m.Text + meta
		lines := core.WrapAnsi(head, width)
		if detailShown && strings.TrimSpace(m.Detail) != "" {
			for _, dl := range strings.Split(strings.TrimRight(m.Detail, "\n"), "\n") {
				lines = append(lines, core.WrapAnsi(theme.DimStyle.Render("  "+dl), width)...)
			}
		}
		return lines
	case RoleError:
		bar := theme.ErrorStyle.Render("▌ ")
		if m.Meta == "side" {
			bar = theme.ErrorStyle.Render("side ▌ ")
		}
		return core.WrapAnsi(bar+theme.ErrorStyle.Render(m.Text), width)
	case RoleDivider:
		ch := theme.DividerChar
		if ch == "" {
			ch = "─"
		}
		// 与 turnGapLocked 的分割线同一观感：似有非有。
		// （该消息由 onTurnStart 在多 turn 续跑时插入，此前误用最亮的
		// DimStyle，是"分割线太显眼"的主要来源之一。）
		style := theme.TurnDividerStyle
		if style.IsZero() {
			style = theme.DimStyle // 旧宿主手工构造 theme 的回退
		}
		return []string{style.Render(strings.Repeat(ch, int(width)))}
	default:
		return core.WrapAnsi(m.Text, width)
	}
}
