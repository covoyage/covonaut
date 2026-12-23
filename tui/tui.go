package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	core "github.com/covoyage/covonaut/tui/core"
	terminal "github.com/covoyage/covonaut/tui/terminal"
)

// errTUIAlreadyStopped is returned by Start when called on a TUI that has
// already been Stop'd. A TUI is one-shot; construct a new one to restart.
var errTUIAlreadyStopped = errors.New("tui: Start called on a stopped TUI; construct a new TUI to restart")

// ---------------------------------------------------------------------------
// TUI — differential-rendering container.
//
// A TUI instance owns:
//   - A Terminal (real or virtual) for raw I/O.
//   - A set of child Components rendered top-to-bottom.
//   - A focus stack routing Update(Msg) to the focused component.
//   - An overlay stack for floating panels.
//   - A message channel for the Elm-Architecture-style event loop.
//
// All user interaction (keys, mouse, paste, resize) is delivered as Msg
// values through the Updatable interface. Components that implement
// Updatable receive messages and return optional Cmd values for
// asynchronous side effects.
// ---------------------------------------------------------------------------

// TUIOptions configures a TUI instance.
type TUIOptions struct {
	// TickInterval is the minimum time between frames when many renders are
	// requested in a burst. Defaults to 16ms (~60 fps).
	TickInterval time.Duration

	// DisableBracketedPaste suppresses paste mode at start. Default is to enable.
	DisableBracketedPaste bool

	// DisableSynchronizedOutput suppresses CSI 2026 wrapping (useful when the
	// terminal doesn't support it — most modern terminals do, and ignoring
	// terminals ignore the sequence harmlessly).
	DisableSynchronizedOutput bool

	// AltScreen switches to the alternate screen buffer on Start and restores
	// the main screen on Stop. This prevents the TUI from polluting the
	// terminal scrollback and gives a clean "app" feel.
	AltScreen bool

	// Scrollback renders the live frame into a bottom-pinned scroll region of
	// the main screen, so content written via WriteScrollback scrolls up into
	// the terminal's native scrollback instead of being overwritten. Mutually
	// exclusive with AltScreen (Scrollback wins if both are set).
	Scrollback bool

	// MouseMode enables mouse event reporting. Supported values:
	//   "" or "off" — no mouse events (default).
	//   "x11"       — X11-style mouse tracking (basic click/wheel).
	//   "sgr"       — SGR-style mouse tracking (extended, preferred).
	//   "on" / "auto" — auto-detect best available (SGR if supported).
	//
	// When enabled, alternate scroll mode (DEC 1007) is disabled so that
	// the terminal sends real mouse wheel events instead of arrow-key
	// sequences.
	MouseMode string

	// Keybindings overrides the keybinding manager for this TUI (nil = global).
	Keybindings *terminal.KeybindingsManager

	// Filter is invoked before the TUI processes a Msg. The filter can
	// return any Msg which will then be handled instead of the original
	// event. If the filter returns nil, the event will be ignored entirely.
	// This is useful for intercepting quit events, implementing confirm
	// dialogs, or globally transforming messages.
	Filter func(c core.Component, msg core.Msg) core.Msg
}

// TUIOption is a functional option for configuring a TUI.
type TUIOption func(*TUIOptions)

// WithFilter supplies an event filter that will be invoked before the TUI
// processes a Msg. The filter can return any Msg which will then be handled
// instead of the original event. If the filter returns nil, the event will
// be ignored and the TUI will not process it.
func WithFilter(filter func(core.Component, core.Msg) core.Msg) TUIOption {
	return func(o *TUIOptions) {
		o.Filter = filter
	}
}

// WithTickInterval sets the minimum time between frames.
func WithTickInterval(d time.Duration) TUIOption {
	return func(o *TUIOptions) {
		o.TickInterval = d
	}
}

// WithoutBracketedPaste disables bracketed paste mode.
func WithoutBracketedPaste() TUIOption {
	return func(o *TUIOptions) {
		o.DisableBracketedPaste = true
	}
}

// WithoutSynchronizedOutput disables CSI 2026 synchronized output.
func WithoutSynchronizedOutput() TUIOption {
	return func(o *TUIOptions) {
		o.DisableSynchronizedOutput = true
	}
}

// WithKeybindings overrides the keybinding manager.
func WithKeybindings(km *terminal.KeybindingsManager) TUIOption {
	return func(o *TUIOptions) {
		o.Keybindings = km
	}
}

// WithAltScreen enables the alternate screen buffer.
func WithAltScreen() TUIOption {
	return func(o *TUIOptions) {
		o.AltScreen = true
	}
}

// WithMouse enables mouse event reporting. mode is one of "off", "x11",
// "sgr", "on", "auto" (empty = "off").
func WithMouse(mode string) TUIOption {
	return func(o *TUIOptions) {
		o.MouseMode = mode
	}
}

// TUI is the top-level differential renderer.
// fullRepaintInterval bounds how long a differential-render desync can
// survive before the next frame forces a full repaint.
const fullRepaintInterval = 30 * time.Second

type TUI struct {
	term    terminal.Terminal
	stdin   *terminal.StdinBuffer
	options TUIOptions
	km      *terminal.KeybindingsManager

	mu       sync.Mutex
	children []core.Component
	overlays []*Overlay
	focus    []core.Component // focus stack; top is the active target

	renderRequested int64
	prevFrame       []core.Row
	prevWidth       int64
	firstFrame      bool
	firstFrameGen   uint64
	lastFullPaint   time.Time
	started         bool

	// outMu guards terminal-output state (altScreenOn, mouseMode) that can be
	// mutated from public EnableMouse/DisableMouse calls concurrently with
	// Start/Stop.
	outMu       sync.Mutex
	altScreenOn bool
	mouseMode   string

	// suspendMu serializes RunSuspended calls; suspended suppresses frame
	// writes while an external full-screen program owns the terminal.
	suspendMu sync.Mutex
	suspended atomic.Bool

	// liveRows is the height of the bottom-pinned scroll region in
	// scrollback mode. Content written via WriteNativeScrollback scrolls up
	// into the terminal's native scrollback above this region.
	liveRows int64

	doneCh chan struct{}
	tickCh chan struct{}
	msgCh  chan core.Msg

	// inputCh carries input-priority messages (key presses, pastes, mouse).
	// They are routed by type in sendMsgSafe and drained by the event loop
	// BEFORE msgCh, so fast typing is never queued behind a long burst of
	// async agent updates (which would otherwise make the UI lag the
	// keystrokes).
	inputCh chan core.Msg

	// stopped is set atomically BEFORE close(doneCh) in Stop. sendMsgSafe
	// checks it to decide whether to enqueue, which closes the TOCTOU window
	// that a pure channel-based check leaves: doneCh-closed and msgCh-writable
	// can both be ready in a select, letting Go pseudorandomly pick the send
	// even after Stop. The atomic flag is observed before the select, so a
	// send is impossible once stopped=true is published.
	stopped atomic.Bool

	// ctx is cancelled when the TUI stops. It is the cancellation root for
	// Tick/Every/WithContext Cmds issued via the TUI's helper methods, so
	// background timers and long-running Cmds terminate promptly on Stop.
	ctx    context.Context
	cancel context.CancelFunc

	// OnDebug is invoked for ctrl+shift+d (if the terminal sends that chord).
	OnDebug func()
}

// NewTUI constructs a TUI bound to term.
// Accepts either the legacy TUIOptions struct or the new functional options.
func NewTUI(term terminal.Terminal, opts ...TUIOptions) *TUI {
	var o TUIOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.TickInterval <= 0 {
		o.TickInterval = 16 * time.Millisecond
	}
	km := o.Keybindings
	if km == nil {
		km = terminal.GetGlobalKeybindings()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &TUI{
		term:       term,
		stdin:      terminal.NewStdinBuffer(),
		options:    o,
		km:         km,
		firstFrame: true,
		doneCh:     make(chan struct{}),
		tickCh:     make(chan struct{}, 1),
		msgCh:      make(chan core.Msg, 64),
		inputCh:    make(chan core.Msg, 128),
		ctx:        ctx,
		cancel:     cancel,
	}
}

// NewTUIWithOptions constructs a TUI using functional options.
func NewTUIWithOptions(term terminal.Terminal, opts ...TUIOption) *TUI {
	var o TUIOptions
	for _, opt := range opts {
		opt(&o)
	}
	return NewTUI(term, o)
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

// Start begins input and render loops. Non-blocking.
//
// A TUI is one-shot: after Stop, calling Start again returns an error
// rather than silently failing. This avoids the subtle bug where a second
// Start appears to succeed but the event loop exits immediately because
// doneCh is already closed. Callers that need a fresh TUI should construct
// a new one.
func (t *TUI) Start() error {
	teeInit()
	t.mu.Lock()
	if t.started {
		t.mu.Unlock()
		return nil
	}
	// Detect a stopped TUI (doneCh already closed) and refuse to restart.
	select {
	case <-t.doneCh:
		t.mu.Unlock()
		return errTUIAlreadyStopped
	default:
	}
	t.started = true
	t.mu.Unlock()

	t.stdin.OnKey(func(data string) { t.onKey(data) })
	t.stdin.OnPaste(func(text string) { t.onPaste(text) })
	t.stdin.OnMouse(func(msg core.MouseMsg) { t.onMouse(msg) })

	if err := t.term.Start(t.onTerminalInput, t.onTerminalResize); err != nil {
		// Roll back started and fully tear down lifecycle signals (doneCh,
		// ctx, stdin) so the object is in a clean terminal state regardless
		// of whether the caller remembers to defer Stop(). Stop is
		// idempotent, so a later defer Stop() from the caller is a no-op.
		// We swallow Stop's error here because the term.Start failure is the
		// primary error the caller needs to see.
		t.mu.Lock()
		t.started = false
		t.mu.Unlock()
		_ = t.Stop()
		return err
	}

	if t.options.AltScreen {
		_, _ = t.term.Write([]byte("\x1b[?1049h"))
		t.outMu.Lock()
		t.altScreenOn = true
		t.outMu.Unlock()
		// Re-push Kitty keyboard after entering the alt screen. The alt
		// screen switch resets the Kitty protocol state negotiated in
		// terminal.Start; without this re-push, modifier-rich keys (e.g.
		// Cmd+C on macOS) fall back to legacy encoding and their modifiers
		// are lost — breaking shortcuts like copy. The Kitty spec
		// recommends emitting CSI >1u "when entering alternate screen
		// mode". See https://sw.kovidgoyal.net/kitty/keyboard-protocol/
		t.term.PushKittyKeyboard()
	}

	t.enableMouse(t.options.MouseMode)

	go t.eventLoop()

	cols, rows := t.term.Size()
	t.SendMsg(core.WindowSizeMsg{Width: cols, Height: rows})

	t.RequestRender()
	return nil
}

// Stop ends input/render loops and restores the terminal.
//
// Stop is safe to call even if Start was never called or failed:
//   - The stdin buffer's flushLoop goroutine is always cleaned up (it starts
//     at NewStdinBuffer time, so a never-started TUI would otherwise leak it).
//   - Done() is always closed so callers waiting on it don't block forever.
//   - The lifecycle context is always cancelled so Tick/Every/WithContext
//     goroutines terminate.
//
// Stop is idempotent — subsequent calls are no-ops that return nil.
//
// The error (if any) comes from the underlying terminal's Stop; it is no
// longer swallowed so callers can surface terminal-restoration failures.
func (t *TUI) Stop() error {
	defer teeClose()
	// Coordinate with RunSuspended so an in-flight resume cannot restart the
	// terminal after Stop completes.
	t.suspendMu.Lock()
	defer t.suspendMu.Unlock()

	// Always close the stdin buffer, even if Start was never called or
	// failed. The buffer starts its flushLoop in its constructor, so it
	// must be explicitly closed regardless of TUI started state.
	t.stdin.Close()

	// Idempotency gate: if doneCh is already closed, we've fully stopped.
	// This must come before the !started check — a TUI where Start failed
	// has started=false but doneCh still open, and we still need to close
	// doneCh + cancel ctx below.
	t.mu.Lock()
	select {
	case <-t.doneCh:
		t.mu.Unlock()
		return nil
	default:
	}
	wasStarted := t.started
	t.started = false
	// Publish stopped BEFORE close(doneCh). sendMsgSafe observes this flag
	// before its select, so once we set it no new message can enter msgCh —
	// closing the TOCTOU window where doneCh closes mid-check and a select
	// still picks the send branch.
	t.stopped.Store(true)
	t.mu.Unlock()

	// Tear down the lifecycle context unconditionally. This covers all
	// paths: never-started, Start-failed, and normal running. ctx/cancel
	// are created in NewTUI, so cancel is never nil here.
	if t.cancel != nil {
		t.cancel()
	}

	var stopErr error
	if wasStarted {
		t.disableMouse()

		t.outMu.Lock()
		altScreenOn := t.altScreenOn
		t.altScreenOn = false
		t.outMu.Unlock()
		if altScreenOn {
			// Pop the alt-screen Kitty push before leaving the alt screen
			// so the pop targets the correct screen context. terminal.Stop
			// will issue the final pop for the main-screen push.
			t.term.PopKittyKeyboard()
			_, _ = t.term.Write([]byte("\x1b[?1049l"))
		} else if t.options.Scrollback {
			// Restore the full-screen scroll region before exiting so the
			// caller's shell isn't left with a leftover DECSTBM.
			_, _ = t.term.Write([]byte("\x1b[r"))
		}

		// Restore terminal state BEFORE signaling done, so callers waiting on
		// Done() don't exit the process before termios is restored. Capture
		// the error rather than swallowing it — callers may need to surface
		// terminal-restoration failures.
		stopErr = t.term.Stop()
	}

	// Signal completion last. Callers blocked on Done() see a fully torn-down
	// TUI (terminal restored, context cancelled, stdin closed).
	close(t.doneCh)
	return stopErr
}

// RunSuspended temporarily restores the terminal to cooked mode, stops the
// TUI's stdin reader and mouse/alt-screen modes, executes fn (for example an
// external $EDITOR process), and then resumes the TUI with a full repaint.
func (t *TUI) RunSuspended(fn func() error) error {
	if fn == nil {
		return nil
	}
	t.suspendMu.Lock()
	defer t.suspendMu.Unlock()

	t.mu.Lock()
	running := t.started && !t.stopped.Load()
	t.mu.Unlock()
	if !running {
		return fn()
	}

	t.suspended.Store(true)
	defer t.suspended.Store(false)
	t.outMu.Lock()
	prevMouse := t.mouseMode
	prevAlt := t.altScreenOn
	t.outMu.Unlock()

	t.disableMouse()
	if prevAlt {
		t.term.PopKittyKeyboard()
		_, _ = t.term.Write([]byte("\x1b[?1049l"))
		t.outMu.Lock()
		t.altScreenOn = false
		t.outMu.Unlock()
	} else if t.options.Scrollback {
		_, _ = t.term.Write([]byte("\x1b[r"))
	}
	_ = t.term.Stop()
	t.stdin.Reset()

	runErr := fn()

	if t.stopped.Load() {
		return runErr
	}
	if startErr := t.term.Start(t.onTerminalInput, t.onTerminalResize); startErr != nil {
		if runErr != nil {
			return runErr
		}
		return startErr
	}
	if prevAlt {
		_, _ = t.term.Write([]byte("\x1b[?1049h"))
		t.outMu.Lock()
		t.altScreenOn = true
		t.outMu.Unlock()
		t.term.PushKittyKeyboard()
	}
	if prevMouse != "" && prevMouse != "off" {
		t.enableMouse(prevMouse)
	}
	t.mu.Lock()
	t.firstFrame = true
	t.firstFrameGen++
	t.prevFrame = nil
	t.mu.Unlock()
	t.suspended.Store(false)

	cols, rows := t.term.Size()
	t.SendMsg(core.WindowSizeMsg{Width: cols, Height: rows})
	t.RequestRender()
	return runErr
}

// Quit is an alias for Stop that returns no error. Useful for Ctrl+C handlers.
func (t *TUI) Quit() { _ = t.Stop() }

// Done returns a channel closed when the TUI has exited.
func (t *TUI) Done() <-chan struct{} { return t.doneCh }

// Context returns a context cancelled when the TUI stops. Use it to derive
// cancellation contexts for long-running operations triggered from Cmds.
// The context is created at NewTUI time (not Start), so Tick/Every/WithContext
// are always bound to the TUI's lifecycle — even if called before Start or if
// Start fails. Stop cancels it unconditionally.
func (t *TUI) Context() context.Context {
	return t.ctx
}

// Tick schedules fn to fire once after d, delivering its Msg to the event
// loop. The timer runs on the TUI's lifecycle context, so it is cancelled
// when the TUI stops (no goroutine leak). Unlike core.Tick (which is a Cmd
// constructor), this method starts the timer immediately and is the
// preferred way to schedule one-shot delays from application code.
func (t *TUI) Tick(d time.Duration, fn func(time.Time) core.Msg) {
	ctx := t.Context()
	go func() {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case ts := <-timer.C:
			t.SendMsg(fn(ts))
		}
	}()
}

// Every schedules fn to fire repeatedly every d, delivering each Msg to the
// event loop. The ticker runs on the TUI's lifecycle context and stops when
// the TUI stops. This is the correct way to implement periodic updates
// (spinners, clock displays, polling); core.Every was removed because the
// Cmd signature (func() Msg) cannot express repeated emission.
func (t *TUI) Every(d time.Duration, fn func(time.Time) core.Msg) {
	if d <= 0 || fn == nil {
		return
	}
	ctx := t.Context()
	go func() {
		ticker := time.NewTicker(d)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case ts := <-ticker.C:
				t.SendMsg(fn(ts))
			}
		}
	}()
}

// ---------------------------------------------------------------------------
// Children
// ---------------------------------------------------------------------------

// AddChild appends a root-level component.
func (t *TUI) AddChild(c core.Component) {
	if c == nil {
		return
	}
	t.mu.Lock()
	t.children = append(t.children, c)
	t.mu.Unlock()
	t.RequestRender()
}

// RemoveChild removes the first occurrence of c.
func (t *TUI) RemoveChild(c core.Component) bool {
	t.mu.Lock()
	for i, ch := range t.children {
		if ch == c {
			t.children = append(t.children[:i], t.children[i+1:]...)
			t.mu.Unlock()
			t.RequestRender()
			return true
		}
	}
	t.mu.Unlock()
	return false
}

// Children returns a snapshot of root-level children.
func (t *TUI) Children() []core.Component {
	t.mu.Lock()
	defer t.mu.Unlock()
	cp := make([]core.Component, len(t.children))
	copy(cp, t.children)
	return cp
}

// ---------------------------------------------------------------------------
// Focus
// ---------------------------------------------------------------------------

// Focus pushes c onto the focus stack and makes it the active input target.
func (t *TUI) Focus(c core.Component) {
	if c == nil {
		return
	}
	t.mu.Lock()
	for i, f := range t.focus {
		if f == c {
			t.focus = append(t.focus[:i], t.focus[i+1:]...)
			break
		}
	}
	t.focus = append(t.focus, c)
	if fc, ok := c.(core.Focusable); ok {
		fc.SetFocused(true)
	}
	for i := 0; i < len(t.focus)-1; i++ {
		if fc, ok := t.focus[i].(core.Focusable); ok {
			fc.SetFocused(false)
		}
	}
	t.mu.Unlock()
	t.RequestRender()
}

// Unfocus pops c from the focus stack (if present) and returns focus to the
// previous target.
func (t *TUI) Unfocus(c core.Component) {
	t.mu.Lock()
	for i, f := range t.focus {
		if f == c {
			t.focus = append(t.focus[:i], t.focus[i+1:]...)
			if fc, ok := c.(core.Focusable); ok {
				fc.SetFocused(false)
			}
			break
		}
	}
	if len(t.focus) > 0 {
		if fc, ok := t.focus[len(t.focus)-1].(core.Focusable); ok {
			fc.SetFocused(true)
		}
	}
	t.mu.Unlock()
	t.RequestRender()
}

// Focused returns the current top of the focus stack (may be nil).
func (t *TUI) Focused() core.Component {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.focus) == 0 {
		return nil
	}
	return t.focus[len(t.focus)-1]
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

// RequestRender coalesces repeated calls into a single frame.
func (t *TUI) RequestRender() {
	atomic.StoreInt64(&t.renderRequested, 1)
	select {
	case t.tickCh <- struct{}{}:
	default:
	}
}

// Keybindings returns the manager used by this TUI.
func (t *TUI) Keybindings() *terminal.KeybindingsManager { return t.km }

// Terminal returns the underlying Terminal.
func (t *TUI) Terminal() terminal.Terminal { return t.term }

func (t *TUI) eventLoop() {
	defer func() {
		if r := recover(); r != nil {
			// Ensure terminal is restored before the process exits
			t.Stop()
			panic(r) // re-panic after cleanup so the stack trace still shows
		}
	}()

	// On-demand coalescing timer: armed only when a render is deferred to
	// respect TickInterval, so an idle TUI performs zero background wakeups.
	var frameTimer *time.Timer
	var frameCh <-chan time.Time
	var lastRender time.Time
	stopFrameTimer := func() {
		if frameTimer != nil {
			if !frameTimer.Stop() {
				select {
				case <-frameTimer.C:
				default:
				}
			}
			frameCh = nil
		}
	}
	defer stopFrameTimer()

	for {
		// Phase 1 — input priority. Drain every buffered input event first.
		// While input keeps arriving the loop stays here, so keystrokes /
		// pastes / mouse never queue behind a burst of async agent msgs.
		// The batch cap guarantees the loop can't be monopolised forever.
		t.drainInputBatch(inputDrainBatchMax)

		// Phase 2 — block until work arrives (or coalesced frame timer fires).
		inputArrived := false
		select {
		case <-t.doneCh:
			return
		case msg := <-t.inputCh:
			t.processMsg(msg)
			inputArrived = true
		case msg := <-t.msgCh:
			t.processMsg(msg)
		case <-t.tickCh:
		case <-frameCh:
			frameCh = nil
		}

		// Phase 3 — coalescing. When the last select did not deliver input,
		// absorb a small batch of buffered background msgs so bursts (e.g. a
		// stream of tool updates) render as one frame instead of one per
		// msg. Input events are never part of this batch: they stay ahead of
		// msgCh, drained first next iteration.
		if !inputArrived {
			t.drainMsgBatch(msgDrainBatchMax)
		}

		// Promote a pending lone ESC byte into an actual key event so
		// ESC-only presses reach the application (not just CSI sequences).
		if t.stdin != nil {
			t.stdin.FlushEsc()
		}
		if atomic.LoadInt64(&t.renderRequested) == 0 {
			t.maybeProbeCursor()
			continue
		}
		if !lastRender.IsZero() && t.options.TickInterval > 0 {
			if remaining := t.options.TickInterval - time.Since(lastRender); remaining > 0 {
				if frameCh == nil {
					if frameTimer == nil {
						frameTimer = time.NewTimer(remaining)
					} else {
						frameTimer.Reset(remaining)
					}
					frameCh = frameTimer.C
				}
				continue
			}
		}
		atomic.StoreInt64(&t.renderRequested, 0)
		stopFrameTimer()
		t.renderFrame()
		lastRender = time.Now()
		t.maybeProbeCursor()
	}
}

// inputDrainBatchMax caps how many input events the loop processes in a row
// before checking for stop/done and other lanes. Pastes arrive as a single
// PasteMsg, so typing bursts rarely exceed this.
const inputDrainBatchMax = 32

// msgDrainBatchMax caps the coalescing batch drained when idle.
const msgDrainBatchMax = 16

// drainInputBatch processes up to max queued input events.
func (t *TUI) drainInputBatch(max int) bool {
	drained := false
	for i := 0; i < max; i++ {
		select {
		case msg := <-t.inputCh:
			t.processMsg(msg)
			drained = true
		default:
			return drained
		}
	}
	return drained
}

// drainMsgBatch processes up to max queued input-or-background msgs when the
// loop is otherwise idle.
func (t *TUI) drainMsgBatch(max int) {
	for i := 0; i < max; i++ {
		select {
		case msg := <-t.inputCh:
			t.processMsg(msg)
		case msg := <-t.msgCh:
			t.processMsg(msg)
		default:
			return
		}
	}
}

func (t *TUI) processMsg(msg core.Msg) {
	if msg == nil {
		return
	}

	switch m := msg.(type) {
	case core.BatchMsg:
		// Run every Cmd concurrently — each result Msg flows back into the
		// event loop asynchronously. This never blocks the loop, even if a
		// Cmd performs slow IO. Order of completion is unspecified by design
		// (use Sequence when order matters).
		for i, cmd := range m {
			if cmd != nil {
				go t.execCmdIndexed(cmd, i)
			}
		}
		return
	case core.SequenceMessage:
		// Asynchronous ordered execution: run the first Cmd, and when it
		// completes, re-enqueue the remaining Cmds as a new SequenceMessage
		// so the event loop runs the next one. This preserves order without
		// blocking the loop.
		//
		// Skip leading nil Cmds defensively (core.Sequence filters them at
		// construction, but an externally-built SequenceMessage might not).
		// This mirrors BatchMsg's nil guard and avoids a panic → PanicMsg
		// round-trip for what is really a no-op.
		for len(m) > 0 && m[0] == nil {
			m = m[1:]
		}
		if len(m) == 0 {
			return
		}
		first := m[0]
		rest := m[1:]
		go func() {
			defer func() {
				if r := recover(); r != nil {
					t.SendMsg(core.PanicMsg{Err: r, Stack: captureStack(), CmdIndex: 0})
				}
			}()
			result := first()
			if result != nil {
				t.SendMsg(result)
			}
			if len(rest) > 0 {
				t.SendMsg(core.SequenceMessage(rest))
			}
		}()
		return
	case core.CtxMessage:
		if m.Inner() != nil {
			t.processMsg(m.Inner())
		}
		return
	case core.QuitMsg:
		t.Stop()
		return
	}

	focused := t.Focused()

	if t.options.Filter != nil {
		filtered := t.options.Filter(focused, msg)
		if filtered == nil {
			return
		}
		msg = filtered
	}

	if focused != nil {
		if u, ok := focused.(core.Updatable); ok {
			if cmd := u.Update(msg); cmd != nil {
				go t.execCmd(cmd)
			}
		}
	}

	t.mu.Lock()
	focusedIsOverlay := false
	for _, ov := range t.overlays {
		if ov != nil && ov.Content == focused {
			focusedIsOverlay = true
			break
		}
	}
	children := make([]core.Component, len(t.children))
	copy(children, t.children)
	t.mu.Unlock()

	if !focusedIsOverlay {
		for _, child := range children {
			if child == focused {
				continue
			}
			if u, ok := child.(core.Updatable); ok {
				// Non-focused children also get to run Cmds. This matches
				// the focused-component path and avoids the footgun where a
				// background component's Cmd is silently dropped.
				if cmd := u.Update(msg); cmd != nil {
					go t.execCmd(cmd)
				}
			}
		}
	}

	// Overlays are modal layers: once any overlay exists, only the focused
	// component receives input. The focused component (overlay content or
	// otherwise) was already updated above, so no further dispatch to
	// non-focused overlays is needed here.

	t.RequestRender()
}

func (t *TUI) execCmd(cmd core.Cmd) {
	t.execCmdIndexed(cmd, 0)
}

// execCmdIndexed runs a Cmd and forwards its result Msg to the event loop.
// If the Cmd panics, a PanicMsg is emitted instead of silently dropping the
// result. The index is preserved in PanicMsg for Batch diagnostics.
func (t *TUI) execCmdIndexed(cmd core.Cmd, idx int) {
	if cmd == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			t.sendMsgSafe(core.PanicMsg{Err: r, Stack: captureStack(), CmdIndex: idx})
		}
	}()
	msg := cmd()
	if msg == nil {
		return
	}
	t.sendMsgSafe(msg)
}

// sendMsgSafe enqueues a Msg, aborting silently if the TUI is already stopped.
//
// The stopped atomic flag is observed first. Stop sets it BEFORE closing
// doneCh, so once stopped=true is published no message can enter msgCh.
// This closes the TOCTOU window a pure channel-based check leaves: doneCh
// being closed and msgCh being writable can both be ready in a select, and
// Go's pseudorandom select could pick the send — accumulating zombie
// messages the (exited) event loop never drains.
//
// We still fall back to the doneCh select for the actual blocking send:
// once stopped is true we've already returned, so the select only runs in
// the not-stopped path, where doneCh-closed is the normal "TUI stopped
// while we were trying to send" race that the select handles correctly.
func (t *TUI) sendMsgSafe(msg core.Msg) {
	if t.stopped.Load() {
		return // already stopped — drop silently
	}
	if isInputMsg(msg) {
		select {
		case t.inputCh <- msg:
		case <-t.doneCh:
		}
		return
	}
	select {
	case t.msgCh <- msg:
	case <-t.doneCh:
	}
}

// isInputMsg reports whether msg belongs to the input-priority lane. Key,
// paste and mouse events are all user-initiated; routing them by type (rather
// than by caller) means every path that delivers them — stdin handlers,
// SendMsg, execCmd results — goes through the prioritized lane.
func isInputMsg(msg core.Msg) bool {
	switch msg.(type) {
	case core.KeyMsg, core.PasteMsg, core.MouseMsg:
		return true
	default:
		return false
	}
}

// captureStack returns a truncated stack trace for panic diagnostics.
func captureStack() string {
	buf := make([]byte, 4096)
	n := runtime.Stack(buf, false)
	return string(buf[:n])
}

// SendMsg enqueues a message for processing by the event loop.
// This is the primary way to deliver custom messages to Updatable
// components from outside the event loop (e.g. from agent callbacks).
func (t *TUI) SendMsg(msg core.Msg) {
	if msg == nil {
		return
	}
	t.sendMsgSafe(msg)
}

func (t *TUI) renderFrame() {
	if t.suspended.Load() || t.stopped.Load() {
		return
	}
	cols, _ := t.term.Size()
	if cols <= 0 {
		cols = 80
	}

	t.mu.Lock()
	children := make([]core.Component, len(t.children))
	copy(children, t.children)
	prev := t.prevFrame
	prevW := t.prevWidth
	first := t.firstFrame
	frameGen := t.firstFrameGen
	t.mu.Unlock()

	// Bounded staleness: no matter how careful the differential path is,
	// out-of-band writes or terminal quirks can desync the screen from the
	// model. Force a full repaint periodically so such artifacts self-heal
	// within this interval instead of persisting for the whole session.
	if !first && time.Since(t.lastFullPaint) > fullRepaintInterval {
		first = true
	}

	// Render children to strings, then parse each line into a cell Row.
	// Parsing happens here (not in components) so component authors keep the
	// simple []string API and the engine owns the cell model.
	// childStarts 记录每个 child 在帧内的起始行号，供 TopLayer 合并时对齐。
	var rows []core.Row
	childStarts := make([]int64, len(children))
	for i, c := range children {
		childStarts[i] = int64(len(rows))
		for _, ln := range c.Render(cols) {
			ln = normalizeLine(ln, cols)
			rows = append(rows, core.ParseLine(ln))
		}
	}

	t.mu.Lock()
	overlays := make([]*Overlay, len(t.overlays))
	copy(overlays, t.overlays)
	t.mu.Unlock()
	_, termRows := t.term.Size()
	if termRows <= 0 {
		termRows = int64(len(rows))
	}
	rows = composeOverlays(rows, overlays, cols, termRows)
	if len(overlays) > 0 {
		// TopLayer：overlay 之上的最高层。overlay 会盖住 children 的普通
		// 输出（并可能压暗），实现 TopLayer 的组件在此重绘需要保持可见
		// 的部分（如输入记录横条）。
		for i, c := range children {
			if tl, ok := c.(TopLayer); ok {
				if lines := tl.RenderTopLayer(cols); len(lines) > 0 {
					mergeTopLayer(rows, childStarts[i], lines)
				}
			}
		}
	}
	if termRows > 0 && int64(len(rows)) > termRows {
		// Never emit a frame taller than the terminal: the surplus rows
		// would scroll the screen and permanently desync the differential
		// renderer from the real terminal state (ghost rows, mid-line
		// splices in the footer). Clip the tail; the layout is expected to
		// shrink components to fit, this is the last line of defense.
		rows = rows[:termRows]
	}
	preventLastRowWrap(rows, cols, termRows)

	// Locate the IME cursor marker across all rows. ParseLine already strips
	// CURSOR_MARKER and records its column on the Row; here we just find the
	// first row that carries one.
	cursorRow := int64(-1)
	cursorCol := int64(-1)
	for i, r := range rows {
		if r.CursorCol >= 0 {
			cursorRow = int64(i)
			cursorCol = int64(r.CursorCol)
			break
		}
	}

	// Scrollback mode: pin the live frame to a scroll region at the bottom of
	// the terminal. Content emitted above the region via WriteNativeScrollback
	// then scrolls up into the native scrollback buffer instead of being
	// overwritten by the next repaint.
	scrollback := t.options.Scrollback && termRows > 0
	liveRows := int64(len(rows))
	regionTop := int64(1) // 1-based terminal row
	if scrollback {
		if liveRows > termRows {
			liveRows = termRows
		}
		if liveRows < termRows {
			regionTop = termRows - liveRows + 1
		}
		t.outMu.Lock()
		t.liveRows = liveRows
		t.outMu.Unlock()
	}

	var buf bytes.Buffer
	if !t.options.DisableSynchronizedOutput {
		buf.WriteString("\x1b[?2026h")
	}

	// Disable auto-wrap (DECAWM) for the duration of the frame render.
	// VisibleWidth (which drives truncation/padding) treats East-Asian
	// Ambiguous chars (—, →, ★, …) as width 1, but CJK-capable terminals
	// on macOS often render them as width 2. When a history line contains
	// such a character, the terminal sees the line as wider than cols and
	// wraps the last column to the next row. If that next row (e.g. the
	// editor top border) is unchanged, the diff engine skips it, and the
	// wrapped character overwrites its first cell — visible as a "gap" at
	// the left edge of the border. With DECAWM off, excess characters are
	// silently dropped at the right margin instead of wrapping.
	buf.WriteString("\x1b[?7l")

	// Row-count changes (loader appearing/disappearing, panels opening)
	// shift every subsequent row; repaint those frames fully so the
	// terminal state can never drift from the model across transitions.
	frameMode, frameDiffs, frameMaxDiffRow := "full", 0, int64(0)
	if scrollback {
		// Bottom-pinned scroll region. The frame occupies rows
		// [regionTop, termRows]; DECSTBM confines scrolling to this region
		// so scrollback writes or cursor motion can't repaint history.
		buf.WriteString(fmt.Sprintf("\x1b[%d;%dr", regionTop, termRows))
		buf.WriteString("\x1b[?25l")
		if first || prevW != cols || len(rows) != len(prev) {
			t.lastFullPaint = time.Now()
			buf.WriteString(fmt.Sprintf("\x1b[%d;1H", regionTop))
			buf.WriteString("\x1b[0J")
			for i, r := range rows {
				buf.WriteString(core.SerializeRow(r))
				buf.WriteString("\x1b[0m")
				if i < len(rows)-1 {
					buf.WriteString("\r\n")
				}
			}
		} else {
			diff := core.DiffRows(prev, rows)
			frameMode = "diff"
			frameDiffs = len(diff)
			for _, d := range diff {
				if d.Row+1 > frameMaxDiffRow {
					frameMaxDiffRow = d.Row + 1
				}
				fmt.Fprintf(&buf, "\x1b[%d;1H", d.Row+1+regionTop-1)
				buf.WriteString("\x1b[2K")
				buf.WriteString(core.SerializeRow(d.Content))
				buf.WriteString("\x1b[0m")
			}
			if len(rows) < len(prev) {
				fmt.Fprintf(&buf, "\x1b[%d;1H", termRows+1)
				buf.WriteString("\x1b[0J")
			}
		}
		// Restore the full-screen scroll region for scrollback writes.
		// DECSTBM home the cursor, so the IME position is applied after.
		buf.WriteString("\x1b[r\x1b[?7h")
		if cursorRow >= 0 {
			fmt.Fprintf(&buf, "\x1b[%d;%dH", cursorRow+1+regionTop-1, cursorCol+1)
			buf.WriteString("\x1b[?25h")
		} else {
			fmt.Fprintf(&buf, "\x1b[%d;1H", termRows)
			buf.WriteString("\x1b[?25l")
		}
		if !t.options.DisableSynchronizedOutput {
			buf.WriteString("\x1b[?2026l")
		}
		if t.stopped.Load() || t.suspended.Load() {
			return
		}
		t.teeFrame(frameMode, len(rows), termRows, frameDiffs, frameMaxDiffRow, buf.Bytes())
		_, _ = t.term.Write(buf.Bytes())
		t.mu.Lock()
		t.prevFrame = rows
		t.prevWidth = cols
		if t.firstFrameGen == frameGen {
			t.firstFrame = false
		}
		t.mu.Unlock()
		return
	}
	if first || prevW != cols || len(rows) != len(prev) {
		t.lastFullPaint = time.Now()
		// Full repaint: write every row from top to bottom.
		buf.WriteString("\x1b[?25l")
		buf.WriteString("\x1b[H")
		buf.WriteString("\x1b[0J")
		for i, r := range rows {
			buf.WriteString(core.SerializeRow(r))
			// SerializeRow emits its own reset when needed, but a trailing
			// reset guarantees no style leaks across lines.
			buf.WriteString("\x1b[0m")
			if i < len(rows)-1 {
				buf.WriteString("\r\n")
			}
		}
	} else {
		// Differential repaint: emit only rows that changed at the cell level.
		buf.WriteString("\x1b[?25l")
		diff := core.DiffRows(prev, rows)
		frameMode = "diff"
		frameDiffs = len(diff)
		for _, d := range diff {
			if d.Row+1 > frameMaxDiffRow {
				frameMaxDiffRow = d.Row + 1
			}
			fmt.Fprintf(&buf, "\x1b[%d;1H", d.Row+1)
			buf.WriteString("\x1b[2K")
			buf.WriteString(core.SerializeRow(d.Content))
			buf.WriteString("\x1b[0m")
		}
		if len(rows) < len(prev) {
			fmt.Fprintf(&buf, "\x1b[%d;1H", len(rows)+1)
			buf.WriteString("\x1b[0J")
		}
	}

	if cursorRow >= 0 {
		fmt.Fprintf(&buf, "\x1b[%d;%dH", cursorRow+1, cursorCol+1)
		buf.WriteString("\x1b[?25h")
	} else if termRows > 0 {
		// Park on the last row, column 1 before wrap is re-enabled so a
		// pending DEC xenl from the last cell cannot scroll the screen.
		fmt.Fprintf(&buf, "\x1b[%d;1H", termRows)
		buf.WriteString("\x1b[?25l")
	} else {
		buf.WriteString("\x1b[?25l")
	}

	// Re-enable auto-wrap after the frame render.
	buf.WriteString("\x1b[?7h")

	if !t.options.DisableSynchronizedOutput {
		buf.WriteString("\x1b[?2026l")
	}

	if t.stopped.Load() || t.suspended.Load() {
		return
	}
	t.teeFrame(frameMode, len(rows), termRows, frameDiffs, frameMaxDiffRow, buf.Bytes())
	_, _ = t.term.Write(buf.Bytes())

	t.mu.Lock()
	t.prevFrame = rows
	t.prevWidth = cols
	if t.firstFrameGen == frameGen {
		t.firstFrame = false
	}
	t.mu.Unlock()
}

// Write forwards raw bytes through the underlying terminal's synchronized writer.
func (t *TUI) Write(p []byte) (int, error) {
	if t.stopped.Load() {
		return 0, io.ErrClosedPipe
	}
	return t.term.Write(p)
}

// EnableMouse enables SGR mouse reporting. Safe to call multiple times.
func (t *TUI) EnableMouse(mode string) { t.enableMouse(mode) }

// WriteNativeScrollback appends rendered lines to the terminal's native
// scrollback buffer, above the bottom-pinned live region used in scrollback
// mode. Each frame re-renders only its own region, so content written here
// persists in the terminal's history for the user to scroll up through.
//
// The implementation mirrors the inline live-region model: move to the top
// of the live region, clear from there down, print the new content, then
// re-create the live region's blank space at the bottom. Old content above
// is pushed into native scrollback by the terminal.
func (t *TUI) WriteNativeScrollback(lines []string) {
	if !t.options.Scrollback || len(lines) == 0 {
		return
	}
	cols, termRows := t.term.Size()
	if cols <= 0 || termRows <= 0 {
		return
	}
	t.outMu.Lock()
	liveRows := t.liveRows
	t.outMu.Unlock()
	if liveRows < 1 {
		liveRows = termRows
	}
	if liveRows > termRows {
		liveRows = termRows
	}
	regionTop := termRows - liveRows + 1

	var buf bytes.Buffer
	buf.WriteString("\x1b[0m")
	buf.WriteString(fmt.Sprintf("\x1b[%d;1H", regionTop))
	buf.WriteString("\x1b[0J")
	buf.WriteString("\x1b[0m")
	for i, ln := range lines {
		if i > 0 {
			buf.WriteString("\r\n")
		}
		buf.WriteString(ln)
	}
	buf.WriteString("\x1b[0m")
	// Re-create the live region as blank rows at the bottom so the next
	// frame render has stable space and the terminal scrolls the printed
	// content up into history.
	for i := int64(0); i < liveRows; i++ {
		buf.WriteString("\r\n\x1b[0m")
	}
	buf.WriteString("\x1b[0m")
	_, _ = t.term.Write(buf.Bytes())
	t.RequestRender()
}

// DisableMouse disables SGR mouse reporting.
func (t *TUI) DisableMouse() { t.disableMouse() }

// ---------------------------------------------------------------------------
// Input
// ---------------------------------------------------------------------------

func (t *TUI) onTerminalInput(data []byte) {
	if rest, handled := interceptDSRReply(data); handled {
		data = rest
		if len(data) == 0 {
			return
		}
	}
	t.stdin.Feed(data)
}

func (t *TUI) onTerminalResize() {
	t.mu.Lock()
	t.firstFrame = true
	t.firstFrameGen++
	t.mu.Unlock()

	cols, rows := t.term.Size()
	t.SendMsg(core.WindowSizeMsg{Width: cols, Height: rows})
	t.RequestRender()
}

func (t *TUI) onKey(data string) {
	if t.OnDebug != nil && terminal.MatchesKey(data, "ctrl+shift+d") {
		t.OnDebug()
		return
	}
	t.SendMsg(core.KeyMsg{Data: data})
}

func (t *TUI) onPaste(text string) {
	t.SendMsg(core.PasteMsg{Text: text})
}

func (t *TUI) onMouse(msg core.MouseMsg) {
	t.SendMsg(msg)
}

func (t *TUI) enableMouse(mode string) {
	mode = strings.ToLower(mode)
	if mode == "" || mode == "off" {
		t.outMu.Lock()
		t.mouseMode = ""
		t.outMu.Unlock()
		return
	}
	if mode == "auto" || mode == "on" {
		mode = "sgr"
	}
	t.outMu.Lock()
	t.mouseMode = mode
	t.outMu.Unlock()
	switch mode {
	case "sgr":
		// Enable SGR positioning (?1006h) + button-event tracking (?1002h)
		// + any-motion tracking (?1003h). Any-motion is a superset of
		// button-motion and is required for hover interactions (e.g. the
		// input rail) — without it terminals only report motion while a
		// button is held. No ?1007l — we let the terminal convert
		// wheel-to-arrow itself; some terminals show rendering artifacts
		// when toggling ?1007.
		_, _ = t.term.Write([]byte("\x1b[?1002h\x1b[?1003h\x1b[?1006h"))
	case "x11":
		_, _ = t.term.Write([]byte("\x1b[?1000h"))
	}
}

func (t *TUI) disableMouse() {
	t.outMu.Lock()
	mode := t.mouseMode
	t.mouseMode = ""
	t.outMu.Unlock()
	if mode == "" {
		return
	}
	switch mode {
	case "sgr":
		_, _ = t.term.Write([]byte("\x1b[?1006l\x1b[?1003l\x1b[?1002l"))
	case "x11":
		_, _ = t.term.Write([]byte("\x1b[?1000l"))
	}
}

// ---------------------------------------------------------------------------
// Overlay helpers (public API — the Overlay type itself lives in overlay.go).
// ---------------------------------------------------------------------------

// PushOverlay mounts an overlay on top of the root view.
func (t *TUI) PushOverlay(o *Overlay) {
	if o == nil {
		return
	}
	t.mu.Lock()
	t.overlays = append(t.overlays, o)
	t.mu.Unlock()
	if o.Focus {
		t.Focus(o.Content)
	}
	t.RequestRender()
}

// PopOverlay removes the top overlay; returns it or nil if the stack is empty.
func (t *TUI) PopOverlay() *Overlay {
	t.mu.Lock()
	if len(t.overlays) == 0 {
		t.mu.Unlock()
		return nil
	}
	top := t.overlays[len(t.overlays)-1]
	t.overlays = t.overlays[:len(t.overlays)-1]
	t.mu.Unlock()
	if top.Focus {
		t.Unfocus(top.Content)
	}
	t.RequestRender()
	return top
}

// RemoveOverlay pops the given overlay (no-op if not on the stack).
func (t *TUI) RemoveOverlay(o *Overlay) bool {
	if o == nil {
		return false
	}
	t.mu.Lock()
	for i, cur := range t.overlays {
		if cur == o {
			t.overlays = append(t.overlays[:i], t.overlays[i+1:]...)
			t.mu.Unlock()
			if o.Focus {
				t.Unfocus(o.Content)
			}
			t.RequestRender()
			return true
		}
	}
	t.mu.Unlock()
	return false
}

// Overlays returns a snapshot of the current overlay stack.
func (t *TUI) Overlays() []*Overlay {
	t.mu.Lock()
	defer t.mu.Unlock()
	cp := make([]*Overlay, len(t.overlays))
	copy(cp, t.overlays)
	return cp
}

// ---------------------------------------------------------------------------
// Internals
// ---------------------------------------------------------------------------

// normalizeLine ensures a single component-rendered line fits within `cols`.
// It truncates with ellipsis and preserves ANSI styles across the cut.
func normalizeLine(line string, cols int64) string {
	if cols < 1 {
		cols = 80
	}
	if core.VisibleWidth(line) <= cols {
		return line
	}
	return core.TruncateToWidth(line, cols, "…")
}

// preventLastRowWrap leaves the last cell of the last terminal row empty.
//
// Writing into that cell advances the cursor onto a phantom next line
// (DEC xenl / wrap-pending). The next printable character then scrolls
// the whole screen, leaving a duplicate footer and leftover chat text
// glued to the old status line.
func preventLastRowWrap(rows []core.Row, cols, termRows int64) {
	if termRows <= 0 || int64(len(rows)) < termRows || cols <= 1 {
		return
	}
	last := &rows[len(rows)-1]
	limit := cols - 1
	if last.VisibleWidth() <= limit {
		return
	}
	if last.IsRaw() {
		last.Raw = core.TruncateToWidth(last.Raw, limit, "")
		return
	}
	*last = core.TruncateRow(*last, limit)
}
