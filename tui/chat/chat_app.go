package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/covoyage/covonaut/tui/component"
	"github.com/covoyage/covonaut/tui/core"
	"github.com/covoyage/covonaut/tui/terminal"
	"github.com/covoyage/covonaut/tui/theme"
)

type AppHost interface {
	Start() error
	Stop() error
	Done() <-chan struct{}

	AddChild(c core.Component)
	Focus(c core.Component)
	RequestRender()

	PushOverlay(ov OverlayRef)
	RemoveOverlay(ov OverlayRef) bool

	TerminalSize() (cols, rows int64)

	// EnableMouse / DisableMouse toggle SGR mouse reporting at runtime.
	// Used to disable mouse when the editor is focused so the terminal's
	// native right-click menu can appear.
	EnableMouse(mode string)
	DisableMouse()

	// WriteScrollback writes rendered lines directly to the terminal's
	// native scrollback buffer (main screen). Used by ChatHistory in
	// scrollback mode to finalize completed messages without keeping
	// them in the live viewport.
	WriteScrollback(lines []string)
}

type OverlayRef interface {
	OverlayContent() core.Component
	SetOverlayFocus(bool)
	SetOverlayDimBackground(bool)
	OverlayWantsFocus() bool
	OverlayDimBackground() bool
	OverlayAnchor() int
	OverlayPercentX() int
	OverlayPercentY() int
	OverlayWidthPct() int
	OverlayHeightPct() int
}

type ChatAppConfig struct {
	Title string

	KittyKeyboardMode     string
	KittyKeyboardFlags    int64
	DisableBracketedPaste bool
	AltScreen             bool
	MouseMode             string

	// ProbeTerminal runs a bounded DA1/DA2/XTVERSION capability probe at
	// startup so the engine can detect terminals that don't advertise
	// support via env vars (e.g. foot, remote hosts under tmux passthrough).
	// Terminals already detected via env skip the probe.
	ProbeTerminal bool

	// Scrollback enables native scrollback mode: completed assistant
	// messages are written directly to terminal scrollback (via
	// AppHost.WriteScrollback) and excluded from the live viewport.
	// The live area shows only pending content pinned at the bottom.
	// Default is false: ChatHistory virtualizes the in-app viewport
	// (per-message line cache, assemble only the visible window) and
	// keeps the full transcript in the component tree.
	Scrollback bool

	// InputRail enables the right-edge input rail (chat_rail.go): one tick
	// per user prompt, hover shows a preview popup, click jumps to the
	// prompt. Requires a mouse mode that reports motion events (SGR +
	// any-motion, ?1003h).
	InputRail bool

	// HorizontalMargin insets the content area (history text, editor,
	// status bar, footer) from the window's left/right edges by this many
	// columns on each side. The input rail keeps hugging the true window
	// right edge regardless of this margin. Default 0 (edge-to-edge).
	HorizontalMargin int64

	EditorMinRows int64
	EditorMaxRows int64
	EditorPrompt  string

	// EditorPlaceholder is shown when the composer is empty and idle.
	EditorPlaceholder string
	// EditorStartingPlaceholder is shown while HoldSubmit is active.
	EditorStartingPlaceholder string
	// EditorBusyPlaceholder is shown while the agent is running.
	EditorBusyPlaceholder string

	ShowTimings bool
	ShowTurns   bool

	// ReasoningRenderer controls how thinking segments are displayed in the
	// chat history. Pass nil (default) to hide reasoning; pass a
	// *DefaultReasoningRenderer to restore the legacy Show/Mode policy; pass
	// a custom implementation for full control (sidebar, overlay, etc.).
	ReasoningRenderer ReasoningRenderer

	Theme *ChatHistoryTheme

	Providers []core.AutocompleteProvider

	// Context is the cancellation root passed to OnSubmit. When nil,
	// context.Background() is used. Callers should wire the TUI's lifecycle
	// context here so in-flight submissions are cancelled on Stop.
	Context context.Context

	OnSubmit    func(ctx context.Context, input string)
	OnQuit      func()
	OnInterrupt func()
	// CanInterrupt reports extra interrupt targets beyond the main agent
	// turn (e.g. a side question). When true, Esc/Ctrl+C still fire
	// OnInterrupt even if the main agent is idle.
	CanInterrupt func() bool
	OnImagePaste func()                                  // called when an image paste is detected (clipboard image, empty text)
	OnQueue      func(ctx context.Context, input string) // Tab while the agent is running

	// ExpandSubmit rewrites the composer value before it is shown in history
	// and passed to OnSubmit. Used to expand paste chips into the original text.
	ExpandSubmit func(input string) string

	// OnTextPaste is called for non-empty bracketed pastes before the editor
	// inserts the text. replacement is inserted when consume is true; an empty
	// replacement drops the paste. When consume is false the original text is
	// inserted unchanged.
	OnTextPaste func(text string) (replacement string, consume bool)

	// Filter is invoked by the host TUI before a message is dispatched.
	// Returning nil drops the event. Nil means no extra filtering.
	Filter func(c core.Component, msg core.Msg) core.Msg

	// OnHistoryJump is called when the user presses ESC twice quickly on an
	// empty, idle editor (no agent turn running). Callers typically open a
	// history / rewind navigation dialog. Nil disables the gesture.
	OnHistoryJump func()

	// OnGhostRequest is called when the editor content changes and an inline
	// completion should be fetched. The callback receives the full editor
	// content and must call cb(completionText) asynchronously (or with "" to
	// clear). The editor shows the completion as dimmed ghost text after the
	// cursor; Tab accepts it.
	OnGhostRequest func(prompt string, cb func(string))

	// Limits caps transcript rendering/storage sizes. Zero values fall back
	// to defaults; embedders (covo-agent) use it to tune the transcript for
	// their own UX without touching library internals.
	Limits DisplayLimits

	Host AppHost
}

// DisplayLimits caps transcript rendering and storage sizes.
type DisplayLimits struct {
	// ToolArgMaxRunes caps the primary tool argument stored for inline
	// display (default 2000 runes).
	ToolArgMaxRunes int
	// ToolResultMaxLines caps the full tool result body stored for
	// click/verbose expansion (default 400 lines).
	ToolResultMaxLines int
	// ToolResultMaxBytes caps the stored result body before lines (default
	// 32 KiB).
	ToolResultMaxBytes int
	// ToolStatusMaxWidth caps the collapsed tool status head width in cells
	// (default 120).
	ToolStatusMaxWidth int64
}

// withDefaults fills zero fields with the library defaults.
func (l DisplayLimits) withDefaults() DisplayLimits {
	if l.ToolArgMaxRunes <= 0 {
		l.ToolArgMaxRunes = 2000
	}
	if l.ToolResultMaxLines <= 0 {
		l.ToolResultMaxLines = 400
	}
	if l.ToolResultMaxBytes <= 0 {
		l.ToolResultMaxBytes = 32 << 10
	}
	if l.ToolStatusMaxWidth <= 0 {
		l.ToolStatusMaxWidth = 120
	}
	return l
}

// ghostGeneration guards against stale ghost completions: every editor
// change (including the submit-time clear) bumps it, and a completion whose
// generation no longer matches is discarded instead of displayed.
var ghostGeneration atomic.Int64

type chatModel struct {
	Interrupted    bool
	StreamID       string
	AttemptID      string
	ActiveTools    map[string]time.Time
	ActiveToolArgs map[string]string
	Running        bool
}

type ChatApp struct {
	activityMu sync.Mutex
	cfg        ChatAppConfig

	host      AppHost
	history   *ChatHistory
	editor    *component.Editor
	loader    *component.Loader
	layout    *chatLayout
	statusBar *component.StatusBar
	ac        *component.Autocomplete
	km        *terminal.KeybindingsManager

	limits DisplayLimits

	// lastEscIdle records the previous ESC press on an empty, idle editor so
	// a second press within the window triggers OnHistoryJump.
	lastEscIdle time.Time

	mu    sync.Mutex
	model chatModel

	submitHeld    bool
	pendingCommit bool

	helpOverlay OverlayRef

	// SuppressAutoRetry suppresses auto-retry messages from being printed to
	// the chat history. When true, retry events are silently dropped instead of
	// showing "⚠ retry N/M in D". Used by covo-agent to buffer retry messages
	// and only flush them on final failure.
	SuppressAutoRetry bool

	skipRefresh bool // suppress autocomplete re-activation after applying a suggestion
}

func NewChatApp(cfg ChatAppConfig) *ChatApp {
	return newChatApp(cfg)
}

func NewChatAppWithHost(cfg ChatAppConfig, host AppHost) *ChatApp {
	cfg.Host = host
	return newChatApp(cfg)
}

func newChatApp(cfg ChatAppConfig) *ChatApp {
	if cfg.EditorMinRows <= 0 {
		cfg.EditorMinRows = 1
	}
	if cfg.EditorMaxRows <= 0 {
		cfg.EditorMaxRows = 8
	}
	if cfg.EditorPrompt == "" {
		cfg.EditorPrompt = "> "
	}

	km := terminal.NewKeybindingsManager(terminal.DefaultKeybindings())

	history := NewChatHistory()
	history.SetDisplayLimits(cfg.Limits)
	if cfg.InputRail {
		history.SetRailEnabled(true)
	}
	if cfg.Theme != nil {
		history.SetTheme(*cfg.Theme)
	}
	if cfg.ReasoningRenderer != nil {
		history.SetReasoningRenderer(cfg.ReasoningRenderer)
	}

	editor := component.NewEditor(km)
	editor.SetMinRows(cfg.EditorMinRows)
	editor.SetMaxRows(cfg.EditorMaxRows)
	editor.SetPrompt(cfg.EditorPrompt, strings.Repeat(" ", int(core.VisibleWidth(cfg.EditorPrompt))))
	editor.SetFocusIndicator("")
	idlePlaceholder := cfg.EditorPlaceholder
	if idlePlaceholder == "" {
		idlePlaceholder = "Type a message..."
	}
	editor.SetPlaceholder(idlePlaceholder)
	editor.SetPlaceholderFn(func(s string) string { return theme.CurrentPalette().Dim.Render(s) })
	if cfg.OnTextPaste != nil {
		editor.OnTextPaste(cfg.OnTextPaste)
	}

	loader := component.NewLoader(func() {}, theme.CurrentPalette().Dim.Render("thinking..."))

	statusBar := component.NewStatusBar()
	if cfg.Title != "" {
		statusBar.SetMode(cfg.Title)
	}

	chatApp := &ChatApp{
		cfg:       cfg,
		host:      cfg.Host,
		history:   history,
		editor:    editor,
		loader:    loader,
		statusBar: statusBar,
		km:        km,
		limits:    cfg.Limits.withDefaults(),
		model: chatModel{
			ActiveTools:    make(map[string]time.Time),
			ActiveToolArgs: make(map[string]string),
		},
	}

	if len(cfg.Providers) > 0 {
		chatApp.ac = component.NewAutocomplete(cfg.Providers...)
		chatApp.ac.OnApply(func(newValue string, _ int64, _ core.Suggestion) {
			chatApp.skipRefresh = true
			chatApp.editor.SetValue(newValue)
			// Force a refresh only when switching to a file/folder browser so
			// that cascading providers activate immediately.
			if strings.HasPrefix(newValue, "@file:") || strings.HasPrefix(newValue, "@folder:") {
				chatApp.ac.Refresh(newValue, chatApp.editor.CursorRuneOffset())
			}
			chatApp.host.Focus(chatApp.editor)
			chatApp.host.RequestRender()
		})
		chatApp.ac.OnDismiss(func() {
			// File browser: ESC navigates up one directory level instead of
			// dismissing outright. At the root, dismiss normally.
			value := chatApp.editor.GetValue()
			if (strings.HasPrefix(value, "@file:") || strings.HasPrefix(value, "@folder:")) &&
				len(value) > len("@file:") {
				// Remove the last path segment (file or directory).
				newValue := popLastPathSegment(value)
				chatApp.editor.SetValue(newValue)
				chatApp.ac.Refresh(newValue, chatApp.editor.CursorRuneOffset())
			}
			chatApp.host.RequestRender()
		})
	}

	layout := &chatLayout{
		host:      chatApp,
		app:       chatApp,
		history:   history,
		editor:    editor,
		loader:    loader,
		statusBar: statusBar,
		ac:        chatApp.ac,
		hMargin:   cfg.HorizontalMargin,
	}
	// history 的边距在组件内部生效（内容缩进、rail 仍贴窗口右缘）。
	history.SetHorizontalMargin(cfg.HorizontalMargin)
	chatApp.layout = layout

	// Ghost generation guard: every editor change — including the clear on
	// submit — invalidates in-flight ghost completions, so a suggestion
	// fetched for a submitted draft can never land on the emptied box.
	editor.OnChange(func(value string) {
		if chatApp.ac != nil {
			if chatApp.skipRefresh {
				chatApp.skipRefresh = false
			} else {
				chatApp.ac.Refresh(value, chatApp.editor.CursorRuneOffset())
			}
			chatApp.host.RequestRender()
		}
		// Trigger ghost text request
		gen := ghostGeneration.Add(1)
		if chatApp.cfg.OnGhostRequest != nil && value != "" {
			chatApp.cfg.OnGhostRequest(value, func(completion string) {
				if gen != ghostGeneration.Load() {
					return // superseded by newer input or a submit
				}
				chatApp.editor.SetGhost(completion)
				chatApp.host.RequestRender()
			})
		} else {
			chatApp.editor.ClearGhost()
		}
	})
	editor.OnSubmit(func(value string) {
		chatApp.onEditorSubmit(value)
	})
	editor.OnCancel(func() {
		if cfg.OnQuit != nil {
			cfg.OnQuit()
		}
		chatApp.Stop()
	})

	history.SetOnCopy(func(text string) {
		go func() {
			if err := CopyToClipboard(text); err != nil {
				chatApp.PrintError(fmt.Errorf("clipboard: %w", err))
			}
		}()
	})

	return chatApp
}

func (a *ChatApp) SetHost(host AppHost) {
	a.host = host
	a.loader = component.NewLoader(host.RequestRender, theme.CurrentPalette().Dim.Render("thinking..."))
	a.layout.loader = a.loader
	a.history.SetOnInvalidate(host.RequestRender)
	// Native scrollback mode: completed assistant messages are emitted to
	// terminal scrollback and left out of the live viewport.
	if a.cfg.Scrollback {
		a.history.SetScrollback(true, func(lines []string) {
			host.WriteScrollback(lines)
		})
	}
}

func (a *ChatApp) Host() AppHost { return a.host }

func (a *ChatApp) History() *ChatHistory { return a.history }

func (a *ChatApp) Editor() *component.Editor { return a.editor }

func (a *ChatApp) Loader() *component.Loader { return a.loader }

func (a *ChatApp) Keybindings() *terminal.KeybindingsManager { return a.km }

func (a *ChatApp) StatusBar() *component.StatusBar { return a.statusBar }

// UpdateStatusBar updates the status bar title after provider/model/mode switches.
func (a *ChatApp) UpdateStatusBar(provider, model, mode string) {
	if a.statusBar == nil {
		return
	}
	a.statusBar.SetMode(fmt.Sprintf("covo-agent · provider=%s model=%s mode=%s", provider, model, mode))
}

func (a *ChatApp) SetFooter(f core.Component) {
	a.layout.footer = f
	if a.host != nil {
		a.host.RequestRender()
	}
}

func (a *ChatApp) Footer() core.Component {
	return a.layout.footer
}

func (a *ChatApp) Start() error {
	a.host.AddChild(a.layout)
	a.host.Focus(a.editor)
	if err := a.host.Start(); err != nil {
		return err
	}
	a.host.Focus(a.editor)
	return nil
}

// HoldSubmit keeps the composer editable but defers Enter/Tab until SetReady.
func (a *ChatApp) HoldSubmit() {
	a.mu.Lock()
	a.submitHeld = true
	a.mu.Unlock()
	if a.editor != nil {
		a.editor.SetPlaceholder(a.startingPlaceholder())
	}
	if a.host != nil {
		a.host.RequestRender()
	}
}

// SetReady allows submit/queue and flushes Enter pressed during HoldSubmit.
func (a *ChatApp) SetReady() {
	a.mu.Lock()
	a.submitHeld = false
	pending := a.pendingCommit
	a.pendingCommit = false
	running := a.model.Running
	a.mu.Unlock()
	if a.editor != nil && !running {
		a.editor.SetPlaceholder(a.idlePlaceholder())
	}
	if a.host != nil {
		a.host.RequestRender()
	}
	if pending && a.editor != nil {
		if v := a.editor.GetValue(); v != "" {
			a.commitComposer(v, false)
		}
	}
}

func (a *ChatApp) Stop() error { return a.host.Stop() }

func (a *ChatApp) Done() <-chan struct{} { return a.host.Done() }

func (a *ChatApp) snapshot() chatModel {
	a.mu.Lock()
	defer a.mu.Unlock()
	tools := make(map[string]time.Time, len(a.model.ActiveTools))
	for k, v := range a.model.ActiveTools {
		tools[k] = v
	}
	return chatModel{
		StreamID:    a.model.StreamID,
		AttemptID:   a.model.AttemptID,
		ActiveTools: tools,
		Running:     a.model.Running,
	}
}

func (a *ChatApp) isRunning() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.model.Running
}

func (a *ChatApp) shouldInterrupt() bool {
	if a.cfg.OnInterrupt == nil {
		return false
	}
	if a.isRunning() {
		return true
	}
	return a.cfg.CanInterrupt != nil && a.cfg.CanInterrupt()
}

func (a *ChatApp) Subscribe(sub EventSubscriber) {
	sub.On(ChatEventAgentStart, a.onAgentStart)
	sub.On(ChatEventMessageDelta, a.onMessageDelta)
	sub.On(ChatEventMessageReset, a.onMessageReset)
	sub.On(ChatEventToolCallStart, a.onToolStart)
	sub.On(ChatEventToolCallEnd, a.onToolEnd)
	sub.On(ChatEventHandoffStart, a.onHandoffStart)
	sub.On(ChatEventHandoffEnd, a.onHandoffEnd)
	sub.On(ChatEventTurnStart, a.onTurnStart)
	sub.On(ChatEventTurnEnd, a.onTurnEnd)
	sub.On(ChatEventCompactionStart, a.onCompactionStart)
	sub.On(ChatEventCompactionEnd, a.onCompactionEnd)
	sub.On(ChatEventAutoRetry, a.onAutoRetry)
	sub.On(ChatEventRepetitionRecovery, a.onRepetitionRecovery)
	sub.On(ChatEventAgentError, a.onAgentError)
	sub.On(ChatEventAgentEnd, a.onAgentEnd)
}

func (a *ChatApp) PrintSystem(msg string) {
	a.history.Append(ChatMessage{Role: RoleSystem, Text: msg})
}

func (a *ChatApp) PrintError(err error) {
	if err == nil {
		return
	}
	a.history.Append(ChatMessage{Role: RoleError, Text: err.Error()})
}

func (a *ChatApp) PrintUser(input string) {
	a.history.Append(ChatMessage{Role: RoleUser, Text: input})
}

func (a *ChatApp) Busy(message string) {
	a.activityMu.Lock()
	defer a.activityMu.Unlock()
	a.mu.Lock()
	interrupted := a.model.Interrupted
	a.mu.Unlock()
	if interrupted {
		return
	}
	if message != "" {
		a.loader.SetMessage(theme.CurrentPalette().Dim.Render(message))
	}
	a.loader.Start()
	a.mu.Lock()
	a.model.Running = true
	a.mu.Unlock()
	a.history.SetTurnRunning(true)
	if a.statusBar != nil {
		a.statusBar.Busy()
	}
	a.editor.SetPlaceholder(a.busyPlaceholder())
	a.host.RequestRender()
}

func (a *ChatApp) Idle() {
	a.activityMu.Lock()
	defer a.activityMu.Unlock()
	a.idle()
}

func (a *ChatApp) idle() {
	a.loader.Stop()
	a.mu.Lock()
	a.model.Running = false
	a.mu.Unlock()
	a.history.SetTurnRunning(false)
	if a.statusBar != nil {
		a.statusBar.Idle()
	}
	a.editor.SetPlaceholder(a.idlePlaceholder())
	a.host.RequestRender()
}

func (a *ChatApp) Interrupt() {
	a.activityMu.Lock()
	defer a.activityMu.Unlock()
	a.mu.Lock()
	a.model.Interrupted = true
	a.finalizeStreamLocked()
	for id := range a.model.ActiveTools {
		a.history.PatchMessage("tool-"+id, func(message *ChatMessage) {
			message.Text = theme.CurrentPalette().Dim.Render("cancelled")
			message.Pending = false
		})
	}
	clear(a.model.ActiveTools)
	clear(a.model.ActiveToolArgs)
	a.mu.Unlock()
	a.loader.SetMessage("")
	a.loader.SetTicker("")
	a.idle()
}

func (a *ChatApp) idlePlaceholder() string {
	if a.cfg.EditorPlaceholder != "" {
		return a.cfg.EditorPlaceholder
	}
	return "Type a message..."
}

func (a *ChatApp) startingPlaceholder() string {
	if a.cfg.EditorStartingPlaceholder != "" {
		return a.cfg.EditorStartingPlaceholder
	}
	return "Starting..."
}

func (a *ChatApp) busyPlaceholder() string {
	if a.cfg.EditorBusyPlaceholder != "" {
		return a.cfg.EditorBusyPlaceholder
	}
	return "Ctrl+C interrupt · Tab queue"
}

func (a *ChatApp) PrintStatus(message string) {
	a.activityMu.Lock()
	defer a.activityMu.Unlock()
	a.mu.Lock()
	interrupted := a.model.Interrupted
	a.mu.Unlock()
	if interrupted && message != "" {
		return
	}
	a.loader.SetMessage(theme.CurrentPalette().Dim.Render(message))
	a.host.RequestRender()
}

// SetThinkingTail 更新 loader 行的思考尾部滚动预览（空串清除）。
// 数据来自 thinking delta 流：Loader 只存最新文本并贴尾截取，滚动感
// 由内容增长自然产生，动画帧负责刷新节拍。
func (a *ChatApp) SetThinkingTail(text string) {
	a.activityMu.Lock()
	defer a.activityMu.Unlock()
	a.mu.Lock()
	interrupted := a.model.Interrupted
	a.mu.Unlock()
	if interrupted && text != "" {
		return
	}
	a.loader.SetTicker(text)
}

func (a *ChatApp) ToggleKeyHelp() OverlayRef {
	a.mu.Lock()
	if a.helpOverlay != nil {
		// Close path: capture the overlay under the lock, then call host
		// methods outside the lock. Calling host.RemoveOverlay/PushOverlay
		// under a.mu would acquire host.mu / TUI.mu; if any other path took
		// those locks first and then ChatApp.mu, we'd deadlock.
		ov := a.helpOverlay
		a.helpOverlay = nil
		editor := a.editor
		a.mu.Unlock()
		a.host.RemoveOverlay(ov)
		a.host.Focus(editor)
		return nil
	}
	help := component.NewKeyHelp(a.km)
	help.SetTitle("Keybindings — Esc to close")
	ov := &overlayHandle{
		content:       help,
		focus:         true,
		dimBackground: true,
		widthPct:      70,
		heightPct:     70,
	}
	a.helpOverlay = ov
	a.mu.Unlock()
	a.host.PushOverlay(ov)
	return ov
}

func (a *ChatApp) CloseKeyHelp() {
	a.mu.Lock()
	ov := a.helpOverlay
	a.helpOverlay = nil
	a.mu.Unlock()
	if ov != nil {
		a.host.RemoveOverlay(ov)
		a.host.Focus(a.editor)
	}
}

type overlayHandle struct {
	content       core.Component
	focus         bool
	dimBackground bool
	anchor        int
	percentX      int
	percentY      int
	widthPct      int
	heightPct     int
}

func (o *overlayHandle) OverlayContent() core.Component { return o.content }
func (o *overlayHandle) SetOverlayFocus(v bool)         { o.focus = v }
func (o *overlayHandle) SetOverlayDimBackground(v bool) { o.dimBackground = v }
func (o *overlayHandle) OverlayWantsFocus() bool        { return o.focus }
func (o *overlayHandle) OverlayDimBackground() bool     { return o.dimBackground }
func (o *overlayHandle) OverlayAnchor() int             { return o.anchor }
func (o *overlayHandle) OverlayPercentX() int           { return o.percentX }
func (o *overlayHandle) OverlayPercentY() int           { return o.percentY }
func (o *overlayHandle) OverlayWidthPct() int           { return o.widthPct }
func (o *overlayHandle) OverlayHeightPct() int          { return o.heightPct }

func (a *ChatApp) prepareComposerValue(value string) string {
	trimmed := strings.TrimSpace(value)
	if a.cfg.ExpandSubmit != nil {
		trimmed = strings.TrimSpace(a.cfg.ExpandSubmit(trimmed))
	}
	return trimmed
}

func (a *ChatApp) onEditorSubmit(value string) {
	a.commitComposer(a.liveComposerValue(value), false)
}

func (a *ChatApp) onEditorQueue(value string) {
	a.commitComposer(a.liveComposerValue(value), true)
}

func (a *ChatApp) liveComposerValue(fallback string) string {
	if a.editor == nil {
		return fallback
	}
	return a.editor.GetValue()
}

func (a *ChatApp) commitComposer(value string, queue bool) {
	a.mu.Lock()
	if a.submitHeld {
		a.pendingCommit = true
		a.mu.Unlock()
		return
	}
	if a.ac != nil && a.ac.Active() {
		if strings.HasPrefix(strings.TrimSpace(value), "/") {
			if next, ok := a.ac.ApplyCurrent(); ok {
				value = next
			}
		} else {
			a.mu.Unlock()
			return
		}
	}
	if a.ac != nil {
		a.ac.Hide()
	}
	onSubmit := a.cfg.OnSubmit
	onQueue := a.cfg.OnQueue
	ctx := a.cfg.Context
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Unlock()

	trimmed := a.prepareComposerValue(value)
	if trimmed == "" {
		return
	}
	a.PrintUser(trimmed)
	a.editor.PushInputHistory(trimmed)
	a.editor.SetValue("")
	if queue && onQueue != nil {
		onQueue(ctx, trimmed)
		return
	}
	if onSubmit != nil {
		onSubmit(ctx, trimmed)
	}
}

func (a *ChatApp) onAgentStart(e ChatEvent) {
	if _, ok := e.(AgentStartChatEvent); !ok {
		return
	}
	a.mu.Lock()
	a.model.Interrupted = false
	a.model.StreamID = ""
	a.model.AttemptID = ""
	a.mu.Unlock()
	a.Busy("thinking...")
}

func (a *ChatApp) onMessageDelta(e ChatEvent) {
	d, ok := e.(MessageDeltaChatEvent)
	if !ok {
		return
	}
	// Read-modify-write StreamID under a single critical section. The
	// previous code released the lock between reading StreamID and writing
	// the new one, so two concurrent deltas could both read the same old id
	// and both append to the same baseline — corrupting the stream.
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.model.Interrupted {
		return
	}
	if a.model.AttemptID != "" && d.AttemptID != "" && a.model.AttemptID != d.AttemptID {
		a.finalizeStreamLocked()
	}
	a.model.AttemptID = d.AttemptID
	id := a.model.StreamID
	newID := a.history.AppendDeltaWithKind(id, d.Delta, d.Kind)
	if newID != id {
		a.model.StreamID = newID
	}
}

func (a *ChatApp) onMessageReset(e ChatEvent) {
	reset, ok := e.(MessageResetChatEvent)
	if !ok {
		return
	}
	a.mu.Lock()
	if reset.AttemptID != "" && a.model.AttemptID != "" && reset.AttemptID != a.model.AttemptID {
		a.mu.Unlock()
		return
	}
	staleID := a.model.StreamID
	a.model.StreamID = ""
	a.model.AttemptID = ""
	a.mu.Unlock()
	if staleID != "" {
		a.history.RemoveMessage(staleID)
	}
}

func (a *ChatApp) onToolStart(e ChatEvent) {
	tc, ok := e.(ToolCallStartChatEvent)
	if !ok {
		return
	}
	a.activityMu.Lock()
	defer a.activityMu.Unlock()
	a.mu.Lock()
	if a.model.Interrupted {
		a.mu.Unlock()
		return
	}
	a.model.ActiveTools[tc.ToolCall.ID] = time.Now()
	a.model.ActiveToolArgs[tc.ToolCall.ID] = tc.ToolCall.Arguments
	a.finalizeStreamLocked()
	a.mu.Unlock()
	a.history.Append(ChatMessage{
		ID:         "tool-" + tc.ToolCall.ID,
		Role:       RoleTool,
		Meta:       tc.ToolCall.Name,
		ArgPreview: ToolArgPreview(tc.ToolCall.Arguments, a.limits.ToolArgMaxRunes),
		Text:       theme.CurrentPalette().Dim.Render("..."),
	})
}

func (a *ChatApp) onToolEnd(e ChatEvent) {
	tc, ok := e.(ToolCallEndChatEvent)
	if !ok {
		return
	}
	a.activityMu.Lock()
	defer a.activityMu.Unlock()
	a.mu.Lock()
	if a.model.Interrupted {
		a.mu.Unlock()
		return
	}
	delete(a.model.ActiveTools, tc.ToolCallID)
	args := a.model.ActiveToolArgs[tc.ToolCallID]
	delete(a.model.ActiveToolArgs, tc.ToolCallID)
	a.mu.Unlock()

	status := theme.CurrentPalette().Success.Render(theme.SymbolCheck + " done")
	dur := time.Duration(0)
	if a.cfg.ShowTimings {
		dur = tc.Duration
	}
	if tc.Err != nil {
		errMsg := tc.Err.Error()
		if core.VisibleWidth(errMsg) > 180 {
			errMsg = core.TruncateToWidth(errMsg, 177, "...")
		}
		status = theme.CurrentPalette().Error.Render(theme.SymbolCross + " failed: " + errMsg)
	}
	toolID := "tool-" + tc.ToolCallID
	collapsed := core.VisibleWidth(status) > a.limits.ToolStatusMaxWidth
	detail := a.toolResultDetail(tc.Result)
	if !a.history.PatchMessage(toolID, func(m *ChatMessage) {
		m.Text = status
		m.Duration = dur
		m.Detail = detail
		m.Collapsed = collapsed
	}) {
		a.history.Append(ChatMessage{
			Role:       RoleTool,
			Meta:       tc.ToolName,
			ArgPreview: ToolArgPreview(args, a.limits.ToolArgMaxRunes),
			Text:       status,
			Duration:   dur,
			Detail:     detail,
			Collapsed:  collapsed,
		})
	}

	// Automatically show diff blocks for edit/file-writing tools (inline, collapsed).
	if tc.Err == nil && tc.Result != "" && isEditorTool(tc.ToolName) {
		filePath, diffText, added, removed, fileContent := extractToolDiff(tc.ToolName, tc.Result)
		if diffText != "" || filePath != "" {
			var parts []string
			if filePath != "" {
				switch {
				case (tc.ToolName == "write_file" || tc.ToolName == "write") && fileContent != "":
					// Write tool: show content preview, fenced with the
					// file's language when known so it gets highlighted.
					parts = append(parts, fmt.Sprintf("⌨  Wrote %d lines to %s", added, filePath))
					parts = append(parts, fencedContentPreview(filePath, fileContent))
				default:
					summary := fmt.Sprintf("✏️ %s", filePath)
					if added > 0 || removed > 0 {
						if added > 0 {
							summary += " " + theme.CurrentPalette().Success.Render(fmt.Sprintf("+%d", added))
						}
						if removed > 0 {
							summary += " " + theme.CurrentPalette().Error.Render(fmt.Sprintf("-%d", removed))
						}
					}
					parts = append(parts, summary)
				}
			}
			if diffText != "" {
				fence := markdownFenceFor(diffText)
				parts = append(parts, fence+"diff")
				parts = append(parts, diffText)
				parts = append(parts, fence)
			}
			if len(parts) > 0 {
				a.history.Append(ChatMessage{
					Role:      RoleAssistant,
					Meta:      "diff",
					Text:      strings.Join(parts, "\n"),
					Collapsed: false,
				})
			}
		}
	}
}

var editorTools = map[string]bool{
	"edit_block":  true,
	"edit":        true,
	"write_file":  true,
	"write":       true,
	"apply_patch": true,
}

func isEditorTool(name string) bool {
	return editorTools[name]
}

func extractToolDiff(toolName, resultJSON string) (path, diff string, added, removed int64, content string) {
	var raw struct {
		Path     string `json:"path"`
		Diff     string `json:"diff"`
		Patch    string `json:"patch"`
		OldLines int64  `json:"old_lines"`
		NewLines int64  `json:"new_lines"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal([]byte(resultJSON), &raw); err != nil {
		return "", "", 0, 0, ""
	}

	path = raw.Path
	added = raw.NewLines
	removed = raw.OldLines
	content = raw.Content

	switch toolName {
	case "edit_block", "edit":
		// Prefer unified patch, fall back to full diff.
		diff = raw.Patch
		if diff == "" {
			diff = raw.Diff
		}
	case "apply_patch":
		diff = raw.Patch
		if diff == "" {
			diff = raw.Diff
		}
		if diff != "" {
			if added == 0 && removed == 0 {
				for _, line := range strings.Split(diff, "\n") {
					if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
						added++
					} else if strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---") {
						removed++
					}
				}
			}
		}
	case "write_file", "write":
		if content != "" {
			added = int64(strings.Count(content, "\n")) + 1
		}
		return path, "", added, removed, content
	}
	return path, diff, added, removed, content
}

// markdownFenceFor returns a backtick fence longer than any backtick run in
// body so untrusted content cannot close the code block early.
func markdownFenceFor(body string) string {
	maxRun := 0
	cur := 0
	for _, r := range body {
		if r == '`' {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	n := maxRun + 1
	if n < 3 {
		n = 3
	}
	return strings.Repeat("`", n)
}

// fencedContentPreview renders the first lines of written content. When the
// file's language is known it emits a language-fenced block so the markdown
// renderer highlights it; otherwise it falls back to the plain preview.
func fencedContentPreview(filePath, content string) string {
	const previewLines = 6
	lines := strings.Split(content, "\n")
	body := lines
	trailer := ""
	if int64(len(lines)) > previewLines {
		body = lines[:previewLines]
		trailer = fmt.Sprintf("... +%d lines", int64(len(lines))-previewLines)
	}
	lang := component.LanguageForFilename(filePath)
	if lang == "" {
		// Plain preview with the legacy two-space indent.
		var b strings.Builder
		for i, line := range body {
			b.WriteString("  ")
			b.WriteString(line)
			if i < len(body)-1 || trailer != "" {
				b.WriteString("\n")
			}
		}
		if trailer != "" {
			b.WriteString("  " + trailer)
		}
		return b.String()
	}
	previewContent := strings.Join(body, "\n")
	fence := markdownFenceFor(previewContent)
	var out strings.Builder
	out.WriteString(fence + lang + "\n")
	out.WriteString(previewContent)
	out.WriteString("\n" + fence)
	if trailer != "" {
		out.WriteString("\n  " + trailer)
	}
	return out.String()
}

func (a *ChatApp) onHandoffStart(e ChatEvent) {
	h, ok := e.(HandoffStartChatEvent)
	if !ok {
		return
	}
	a.mu.Lock()
	a.finalizeStreamLocked()
	a.mu.Unlock()
	a.history.Append(ChatMessage{
		Role: RoleSystem,
		Text: fmt.Sprintf("%s handoff %s %s %s (%s)",
			theme.SymbolArrow, h.SourceAgent, theme.SymbolArrow, h.TargetAgent, h.Mode),
	})
}

func (a *ChatApp) onHandoffEnd(e ChatEvent) {
	h, ok := e.(HandoffEndChatEvent)
	if !ok {
		return
	}
	if h.Err != nil {
		a.history.Append(ChatMessage{
			Role: RoleError,
			Text: fmt.Sprintf("%s handoff failed: %s", h.TargetAgent, h.Err.Error()),
		})
		return
	}
	meta := h.TargetAgent + " done"
	if a.cfg.ShowTimings {
		meta += fmt.Sprintf(" (%s)", h.Duration.Round(time.Millisecond))
	}
	a.history.Append(ChatMessage{Role: RoleSystem, Text: theme.SymbolCheck + " " + meta})
}

func (a *ChatApp) onTurnStart(e ChatEvent) {
	t, ok := e.(TurnStartChatEvent)
	if !ok {
		return
	}
	if a.cfg.ShowTurns && t.Turn > 1 {
		a.history.Append(ChatMessage{
			Role: RoleDivider,
			Text: fmt.Sprintf("turn %d", t.Turn),
		})
	}
}

func (a *ChatApp) onTurnEnd(e ChatEvent) {
	// (Token-usage display, if enabled, is owned by the StatusBar via its
	// own event subscription; this hook no longer forwards raw numbers to
	// a config callback. Consumers needing the numbers should subscribe to
	// ChatEventTurnEnd directly.)
}

func (a *ChatApp) onCompactionStart(e ChatEvent) {
	ev, ok := e.(CompactionStartChatEvent)
	if !ok {
		return
	}
	a.Busy(fmt.Sprintf("compacting context (%d tokens)...", ev.TokensBefore))
}

func (a *ChatApp) onCompactionEnd(e ChatEvent) {
	ev, ok := e.(CompactionEndChatEvent)
	if !ok {
		return
	}
	a.history.Append(ChatMessage{
		Role: RoleSystem,
		Text: fmt.Sprintf("%s compacted %d %s %d tokens (-%d msgs, %s)",
			theme.SymbolCheck, ev.TokensBefore, theme.SymbolArrow, ev.TokensAfter,
			ev.MessagesCut, ev.Duration.Round(time.Millisecond)),
	})
}

func (a *ChatApp) onAutoRetry(e ChatEvent) {
	r, ok := e.(AutoRetryChatEvent)
	if !ok {
		return
	}
	// The in-flight streamed message (if any) belongs to the failed attempt.
	// The retried provider call re-streams the assistant reply from scratch,
	// so without discarding this stale partial text, the retry's deltas get
	// appended after it (same StreamID), producing a visibly duplicated
	// message (partial text + full text concatenated in one bubble).
	a.mu.Lock()
	staleID := a.model.StreamID
	a.model.StreamID = ""
	a.mu.Unlock()
	if staleID != "" {
		a.history.RemoveMessage(staleID)
	}
	if a.SuppressAutoRetry {
		return
	}
	a.history.Append(ChatMessage{
		Role: RoleSystem,
		Text: fmt.Sprintf("%s retry %d/%d in %s",
			theme.SymbolWarning, r.Attempt, r.MaxRetries, r.Delay.Round(time.Millisecond)),
	})
}

// onRepetitionRecovery handles a corrective steering nudge injected by
// runLoop's repetition-recovery ladder (see agentcore.RepetitionRecoveryEvent).
// Like onAutoRetry, this discards any in-flight streamed message first: for
// the "stream" kind in particular, the partial/degenerate text belongs to an
// attempt that is being abandoned (the model will re-generate from scratch
// on the next attempt), so leaving it wired to the live StreamID would let
// the next attempt's deltas append after it in the same bubble.
func (a *ChatApp) onRepetitionRecovery(e ChatEvent) {
	r, ok := e.(RepetitionRecoveryChatEvent)
	if !ok {
		return
	}
	a.mu.Lock()
	staleID := a.model.StreamID
	a.model.StreamID = ""
	a.mu.Unlock()
	if staleID != "" {
		a.history.RemoveMessage(staleID)
	}
	a.history.Append(ChatMessage{
		Role: RoleSystem,
		Text: fmt.Sprintf("%s repetition detected (%s), nudging model to recover (%d/%d)",
			theme.SymbolWarning, r.Kind, r.Attempt+1, r.MaxAttempts),
	})
}

func (a *ChatApp) onAgentError(e ChatEvent) {
	ev, ok := e.(AgentErrorChatEvent)
	if !ok {
		return
	}
	a.mu.Lock()
	a.finalizeStreamLocked()
	a.mu.Unlock()
	a.Idle()
	a.PrintError(ev.Err)
}

func (a *ChatApp) onAgentEnd(e ChatEvent) {
	if _, ok := e.(AgentEndChatEvent); !ok {
		return
	}
	a.mu.Lock()
	a.finalizeStreamLocked()
	a.mu.Unlock()
	a.Idle()
}

func (a *ChatApp) finalizeStreamLocked() {
	id := a.model.StreamID
	a.model.StreamID = ""
	if id != "" {
		a.history.Finalize(id)
	}
	// Always try to emit any remaining un-emitted user prompts, covering
	// the case where the agent produced only tool calls with no text.
	a.history.emitPendingTurn()
}

func (a *ChatApp) TerminalSize() (cols, rows int64) {
	if a.host != nil {
		return a.host.TerminalSize()
	}
	return 80, 24
}

type layoutHost interface {
	TerminalSize() (cols, rows int64)
}

type chatLayout struct {
	host      layoutHost
	app       *ChatApp
	history   *ChatHistory
	loader    *component.Loader
	editor    core.Component
	statusBar *component.StatusBar
	footer    core.Component
	ac        *component.Autocomplete
	lastRows  int64
	// editorTop is the absolute screen row of the editor's top border, as
	// computed by the most recent Render call. Used to translate MouseMsg
	// screen coordinates into the editor's own row space (see Update).
	editorTop int64
	// hMargin insets all content from the window's left/right edges
	// (ChatAppConfig.HorizontalMargin). The history applies the same inset
	// internally (see ChatHistory.SetHorizontalMargin) while its rail keeps
	// hugging the true window right edge.
	hMargin int64

	// 顶层图层（TopLayer）几何快照：最近一次 Render 的输出总行数与其中
	// history 区块的行数（含补白）。RenderTopLayer 用它们把 rail 图层对齐
	// 到本帧。帧末尾发生裁剪（out 超过终端行数、从顶部丢行）时置 0 跳过
	// ——裁剪后 rail 的视口行坐标整体位移，再叠加会错位。
	lastFrameLen int64
	historyRows  int64
}

type textSelectionComponent interface {
	GetSelectedText() string
	ClearSelection()
}

func (l *chatLayout) Render(width int64) []string {
	var rows int64
	if l.host != nil {
		_, rows = l.host.TerminalSize()
	}
	if rows <= 0 {
		rows = l.lastRows
	}
	if rows <= 0 {
		rows = 24
	}

	var out []string
	var loaderLines, editorLines, statusLines, footerLines, acLines []string

	// 内容区宽度：左右各内缩 hMargin 列。rail 由 history 内部按全宽贴
	// 窗口右缘，不受此影响。
	contentW := width - 2*l.hMargin
	if contentW < 1 {
		contentW = 1
	}
	// padLines 给组件输出补上左右边距空白（右侧补齐到全宽）。
	padLines := func(ls []string) []string {
		if l.hMargin <= 0 || len(ls) == 0 {
			return ls
		}
		pad := strings.Repeat(" ", int(l.hMargin))
		for i := range ls {
			ls[i] = core.PadToWidth(pad+ls[i], width)
		}
		return ls
	}

	editorLines = l.editor.Render(contentW)
	editorBorder := theme.CurrentPalette().Border.Render(strings.Repeat("─", int(contentW)))
	editorLines = append(append([]string{editorBorder}, editorLines...), editorBorder)
	editorLines = padLines(editorLines)
	if l.loader != nil && l.loader.IsRunning() {
		loaderLines = padLines(l.loader.Render(contentW))
	}
	if l.footer != nil {
		footerLines = padLines(l.footer.Render(contentW))
	}
	if l.statusBar != nil {
		statusLines = padLines(l.statusBar.Render(contentW))
	}
	if l.ac != nil && l.ac.Active() {
		acLines = padLines(l.ac.Render(contentW))
	}

	reserved := int64(len(editorLines) + len(loaderLines) + len(footerLines) + len(statusLines) + len(acLines))
	remaining := rows - reserved
	if remaining < 1 {
		// Before clamping the history viewport, reclaim rows from the
		// editor content: a frame taller than the terminal would scroll the
		// screen and permanently desync the differential renderer. Both
		// editor borders are kept; content rows are dropped from the middle.
		overflow := 1 - remaining
		shrinkable := int64(len(editorLines)) - 3 // top border + 1 content row + bottom border
		if shrinkable > 0 {
			if overflow > shrinkable {
				overflow = shrinkable
			}
			end := len(editorLines) - 1
			editorLines = append(editorLines[:end-int(overflow)], editorLines[end:]...)
			reserved = int64(len(editorLines) + len(loaderLines) + len(footerLines) + len(statusLines) + len(acLines))
			remaining = rows - reserved
		}
		if remaining < 1 {
			// Prefer keeping the footer/status chrome over forcing a
			// history row that would make the frame taller than the
			// terminal (that extra line scrolls the screen and leaves a
			// duplicate status line with leftover chat text glued to it).
			remaining = 0
		}
	}

	// Row order below is: history(remaining), ac, loader, editor(with
	// top/bottom border), footer, statusBar. editorTop marks where the
	// editor's top border row lands; the editor's own content starts one row
	// after that.
	l.editorTop = remaining + int64(len(acLines)) + int64(len(loaderLines))

	var historyLines []string
	if remaining > 0 && l.history != nil {
		l.history.SetMaxRowsDirect(remaining)
		historyLines = l.history.Render(width)
	}

	out = append(out, historyLines...)
	for int64(len(historyLines)) < remaining {
		out = append(out, strings.Repeat(" ", int(width)))
		historyLines = append(historyLines, " ")
	}
	out = append(out, acLines...)
	out = append(out, loaderLines...)
	out = append(out, editorLines...)
	out = append(out, footerLines...)
	out = append(out, statusLines...)
	if int64(len(out)) > rows {
		// Last-resort: drop history from the top so the footer/status bar
		// stay on screen. The engine also clips, but it clips the tail.
		out = out[int64(len(out))-rows:]
		// 裁剪后 rail 的视口行坐标整体位移，顶层图层无法对齐，本帧跳过。
		l.lastFrameLen = 0
		l.historyRows = 0
	} else {
		l.lastFrameLen = int64(len(out))
		l.historyRows = int64(len(historyLines))
	}
	return out
}

// RenderTopLayer 实现 TUI 的 TopLayer 接口：在所有 overlay 合成之后重绘
// rail，使其 z 序高于键位帮助等任何浮层。返回行与最近一次 Render 输出按
// 行对齐：前 historyRows 行是 rail 图层（空白画布上只画 tick/浮层），
// 其余保持空白透出下层。
func (l *chatLayout) RenderTopLayer(width int64) []string {
	if l.historyRows <= 0 || l.lastFrameLen <= 0 {
		return nil
	}
	rail := l.history.RenderRailLayer(int(l.historyRows), width)
	if rail == nil {
		return nil
	}
	out := make([]string, l.lastFrameLen)
	copy(out, rail)
	return out
}

func (l *chatLayout) Invalidate() {}

func doCopy(l *chatLayout) {
	// Copy editor selection first. The selection is intentionally left
	// intact after copying — matching standard clipboard UX (browsers, VS
	// Code, Terminal.app all keep the selection visible after Cmd+C) — so
	// the user can see what was copied, copy it again, or extend the
	// selection afterward. It's cleared by the usual triggers instead:
	// typing, clicking elsewhere, starting a new drag, etc.
	if sel, ok := l.editor.(textSelectionComponent); ok {
		if text := sel.GetSelectedText(); text != "" {
			go func() {
				if err := CopyToClipboard(text); err != nil {
					l.app.PrintError(fmt.Errorf("clipboard: %w", err))
				}
			}()
			return
		}
	}
	// Copy history selection
	text := l.history.GetSelectedText()
	if text != "" {
		go func() {
			if err := CopyToClipboard(text); err != nil {
				l.app.PrintError(fmt.Errorf("clipboard: %w", err))
			}
		}()
		return
	}
	// No selection — do nothing. Cmd/Ctrl+C only copies explicitly selected
	// content; falling back to the last assistant message would overwrite the
	// clipboard with content the user never asked to copy.
}

// hasSelection reports whether the editor or chat history currently has a
// non-empty text selection, without clearing it. Used to decide whether
// Ctrl/Cmd+C should copy instead of interrupting the running agent.
func hasSelection(l *chatLayout) bool {
	if sel, ok := l.editor.(textSelectionComponent); ok && sel.GetSelectedText() != "" {
		return true
	}
	return l.history.GetSelectedText() != ""
}

func isPrimaryShortcutMod(mods terminal.Modifier) bool {
	return mods&terminal.ModCtrl != 0 || mods&terminal.ModSuper != 0 || mods&terminal.ModMeta != 0
}

func isCopyShortcut(k terminal.Key) bool {
	name := strings.ToLower(k.Name)
	if name == "c" {
		return isPrimaryShortcutMod(k.Mods)
	}
	if name == "insert" {
		return k.Mods&terminal.ModCtrl != 0 || k.Mods&terminal.ModShift != 0
	}
	return false
}

func (l *chatLayout) Update(msg core.Msg) core.Cmd {
	switch m := msg.(type) {
	case core.WindowSizeMsg:
		l.lastRows = m.Height
		l.recalcMaxRows(m.Width, m.Height)
	case core.PasteMsg:
		if m.Text == "" || (len(m.Text) < 4 && m.Text == "\r") {
			if l.app.cfg.OnImagePaste != nil {
				l.app.cfg.OnImagePaste()
				return nil
			}
		}
	}
	if l.history != nil {
		switch m := msg.(type) {
		case core.MouseMsg:
			adjusted := m
			if adjusted.Row >= 0 {
				l.history.Update(adjusted)
			}
			// Also forward to the editor (row-adjusted for its own screen
			// position, skipping its top border row) so click-drag text
			// selection works inside the input box. Mouse mode itself stays
			// globally enabled — the editor bounds-checks and ignores events
			// outside its own rendered rows.
			//
			// Forwarded unconditionally (not gated on the adjusted row being
			// in range): once a drag starts, the mouse can easily drift onto
			// the editor's border row or outside it entirely before the
			// button is released. If MouseRelease were dropped here because
			// the row briefly fell out of range, the editor would be stuck
			// with selDragging=true forever, and every later mouse move
			// (terminals report motion regardless of button state) would
			// keep extending a phantom selection. The editor's own
			// hitTestLocked/selDragging checks already validate press/motion
			// positions, so forwarding everything is safe.
			if upd, ok := l.editor.(core.Updatable); ok {
				editorAdjusted := m
				editorAdjusted.Row -= l.editorTop + 1
				editorAdjusted.Col -= l.hMargin
				upd.Update(editorAdjusted)
			}
		case core.KeyMsg:
			for _, k := range terminal.ParseKeys(m.Data) {
				name := strings.ToLower(k.Name)
				switch name {
				case "v":
					if isPrimaryShortcutMod(k.Mods) &&
						k.Mods&terminal.ModAlt != 0 {
						// Ctrl+Alt+V / Cmd+Alt+V → image paste
						if l.app.cfg.OnImagePaste != nil {
							l.app.cfg.OnImagePaste()
						}
						return nil
					}
				case "escape":
					if l.ac != nil && l.ac.Active() {
						l.ac.Hide()
						// File browser: ESC navigates up one level.
						value := l.app.editor.GetValue()
						if (strings.HasPrefix(value, "@file:") || strings.HasPrefix(value, "@folder:")) &&
							len(value) > len("@file:") {
							newValue := popLastPathSegment(value)
							l.app.editor.SetValue(newValue)
							l.app.skipRefresh = false
							l.ac.Refresh(newValue, l.app.editor.CursorRuneOffset())
						}
						return nil
					}
					// ESC while the agent (or a side question) is running
					// interrupts the current turn and drops any stale ghost.
					if l.app.shouldInterrupt() {
						if l.app.editor.GhostText() != "" {
							l.app.editor.ClearGhost()
						}
						l.app.cfg.OnInterrupt()
						return nil
					}
					// ESC also clears ghost text
					if l.app.editor.GhostText() != "" {
						l.app.editor.ClearGhost()
						l.app.host.RequestRender()
						return nil
					}
					// ESC with editor content clears the input line.
					if l.app.editor.GetValue() != "" {
						l.app.editor.SetValue("")
						l.app.host.RequestRender()
						return nil
					}
					// ESC on an empty, idle editor: a second press within the
					// window opens the history jump dialog.
					if l.app.cfg.OnHistoryJump != nil {
						now := time.Now()
						if now.Sub(l.app.lastEscIdle) < 500*time.Millisecond {
							l.app.lastEscIdle = time.Time{}
							l.app.cfg.OnHistoryJump()
							return nil
						}
						l.app.lastEscIdle = now
					}
					return nil
				case "tab":
					if l.app.editor.GhostText() != "" {
						l.app.editor.AcceptGhost()
						l.app.host.RequestRender()
						return nil
					}
					if l.app.isRunning() && l.app.cfg.OnQueue != nil && l.app.editor.GetValue() != "" {
						l.app.onEditorQueue(l.app.editor.GetValue())
						return nil
					}
				case "pageup":
					step := l.history.ViewportHeight() / 2
					if step < 5 {
						step = 5
					}
					l.history.ScrollBy(step)
					return nil
				case "pagedown":
					step := l.history.ViewportHeight() / 2
					if step < 5 {
						step = 5
					}
					l.history.ScrollBy(-step)
					return nil
				case "end":
					if l.history.Offset() > 0 && l.app.editor.GetValue() == "" {
						l.history.FollowTail()
						return nil
					}
				case "c", "insert":
					if isCopyShortcut(k) {
						if hasSelection(l) {
							doCopy(l)
							return nil
						}
						// Ctrl+C while agent or side question is running: interrupt
						if k.Mods&terminal.ModCtrl != 0 && l.app.shouldInterrupt() {
							l.app.cfg.OnInterrupt()
							return nil
						}
						doCopy(l)
						return nil
					}
				}
			}
		}
	}
	if l.statusBar != nil {
		l.statusBar.Update(msg)
	}
	if l.ac != nil && l.ac.Active() {
		switch msg.(type) {
		case core.KeyMsg:
			// Tab while autocomplete is active: if there's ghost text, accept
			// it instead of applying the autocomplete suggestion.
			for _, k := range terminal.ParseKeys(msg.(core.KeyMsg).Data) {
				name := strings.ToLower(k.Name)
				if name == "tab" && l.app.editor.GhostText() != "" {
					l.app.editor.AcceptGhost()
					l.app.host.RequestRender()
					return nil
				}
			}
			l.ac.Update(msg)
		}
	}
	return nil
}

func (l *chatLayout) recalcMaxRows(width, height int64) {
	var loaderH, editorH, footerH, statusH, acH int64
	// 高度估算用内容宽（与 Render 一致），避免 margin 导致的换行差。
	contentW := width - 2*l.hMargin
	if contentW < 1 {
		contentW = 1
	}
	if l.editor != nil {
		editorH = int64(len(l.editor.Render(contentW))) + 2
	}
	if l.loader != nil && l.loader.IsRunning() {
		loaderH = int64(len(l.loader.Render(contentW)))
	}
	if l.footer != nil {
		footerH = int64(len(l.footer.Render(contentW)))
	}
	if l.statusBar != nil {
		statusH = int64(len(l.statusBar.Render(contentW)))
	}
	if l.ac != nil && l.ac.Active() {
		acH = int64(len(l.ac.Render(contentW)))
	}
	reserved := editorH + loaderH + footerH + statusH + acH
	remaining := height - reserved
	if remaining < 1 {
		remaining = 1
	}
	if l.history != nil {
		l.history.SetMaxRows(remaining)
	}
}

// popLastPathSegment removes the trailing directory or file name from a value
// like "@file:cmd/covo-agent/" → "@file:cmd/" or "@file:main.go" → "@file:".
func popLastPathSegment(value string) string {
	// Strip trailing slash if present, then remove the last segment.
	trimmed := strings.TrimSuffix(value, "/")
	idx := strings.LastIndexAny(trimmed, "/:")
	if idx < 0 {
		return value
	}
	return trimmed[:idx+1]
}

// toolResultDetail caps a full tool result for verbose display: at most
// Limits.ToolResultMaxLines lines and ToolResultMaxBytes bytes, with a
// truncation marker.
func (a *ChatApp) toolResultDetail(result string) string {
	if result == "" {
		return ""
	}
	if len(result) > a.limits.ToolResultMaxBytes {
		cut := a.limits.ToolResultMaxBytes
		for cut > 0 && (result[cut]&0xc0) == 0x80 {
			cut--
		}
		result = result[:cut] + "\n… (truncated)"
	}
	lines := strings.Split(result, "\n")
	if len(lines) > a.limits.ToolResultMaxLines {
		lines = append(lines[:a.limits.ToolResultMaxLines], fmt.Sprintf("… (+%d more lines)", len(lines)-a.limits.ToolResultMaxLines))
	}
	return strings.Join(lines, "\n")
}
