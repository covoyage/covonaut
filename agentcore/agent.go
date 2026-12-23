package agentcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const defaultMaxTurns = 20

// ToolCallOverride controls how a loop-level BeforeToolCall can block or replace
// the execution of a tool call.
type ToolCallOverride struct {
	Block   bool   // if true, skip execution
	Result  string // result to use when blocked (empty = default error message)
	IsError bool   // whether the override result should be treated as an error
}

// Config defines the parameters for constructing an Agent.
//
// Config is composed of embedded sub-configs that group related fields:
//   - ModelConfig:      LLM model selection and generation parameters
//   - SkillConfig:      skill loading, selection, and API control
//   - ExecutionConfig:  execution mode, concurrency, middleware, and hooks
//   - CompactionConfig: context window management and compaction behavior
//
// Because sub-configs are embedded, fields are promoted to the top level:
// you can access c.Model or c.ModelConfig.Model interchangeably.
// Both struct literal construction and functional options (NewConfig) are supported.
type Config struct {
	ModelConfig
	SkillConfig
	ExecutionConfig
	CompactionConfig

	// Top-level agent configuration not belonging to a specific sub-config.
	Tools        []*Tool
	SystemPrompt string

	Store Store // optional: enables SaveState / LoadState
	// StateMigrators upgrades versioned snapshots loaded from Store or checkpoints.
	StateMigrators map[int]StateSnapshotMigrator
	// Checkpoint optional durable snapshots per thread (see CheckpointSettings).
	Checkpoint *CheckpointSettings

	Handoffs []HandoffConfig // optional: sub-agents reachable via handoff
	Tracer   Tracer          // optional: distributed tracing
	Metrics  Metrics         // optional: runtime metrics (token usage, errors)

	// LLM-level retry with exponential backoff.
	// Context overflow errors trigger compaction instead of retry.
	RetryConfig *RetryConfig

	// TransformContext is called before ConvertToLLM to filter/modify/inject messages.
	TransformContext func(ctx context.Context, msgs []Message) []Message

	// ConvertToLLM converts internal message types to standard LLM messages.
	// If nil, DefaultConvertToLLM is used which strips custom types.
	ConvertToLLM ConvertToLLMFunc

	// BeforeToolCall is invoked before each tool at the agent loop level.
	// Return non-nil ToolCallOverride with Block=true to skip the tool.
	BeforeToolCall func(ctx context.Context, tc ToolCall) *ToolCallOverride

	// AfterToolCall is invoked after each tool at the agent loop level.
	// It can modify the ToolResult before it's added to conversation messages.
	AfterToolCall func(ctx context.Context, tc ToolCall, result *ToolResult) *ToolResult

	// PostProcessResults is invoked after all tools in a turn have executed,
	// before results are persisted to conversation messages. It receives the
	// full batch of calls and results and can modify results in-place.
	// Use this for turn-level processing (e.g., output budget enforcement).
	PostProcessResults func(ctx context.Context, calls []ToolCall, results []ToolResult) []ToolResult

	// Extensions are registered during New() and contribute tools, hooks, etc.
	Extensions []Extension

	// Lifecycle hooks intercept every stage of agent execution.
	// Multiple hooks are composed via LifecycleChain.
	Lifecycle LifecycleHook

	// ArtifactOffload stores large tool results outside model history.
	ArtifactOffload *ArtifactOffloadConfig
}

// Agent is the core runtime that orchestrates LLM calls and tool execution.
type Agent struct {
	config                 Config
	configMu               sync.RWMutex
	initErr                error
	state                  *AgentState
	registry               *Registry
	executor               *Executor
	eventBus               *EventBus
	ownsEventBus           bool
	steering               *messageQueue
	followUp               *messageQueue
	extensions             *ExtensionRegistry
	contextEngine          ContextEngine
	engineReg              *EngineRegistry
	failoverMu             sync.Mutex
	lastTarget             *ModelTarget
	compactionMu           sync.Mutex
	compactionCommitter    func(context.Context) (func(context.Context, StateSnapshot) error, error)
	outputRecoveryEnabled  bool
	outputRecoveryRetries  int
	lastToolBatchSucceeded bool
}

func New(cfg Config) *Agent {
	cfg = ApplyModelProfile(cfg)
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = defaultMaxTurns
	}

	reg := NewRegistry()
	reg.Register(cfg.Tools...)
	if cfg.ArtifactOffload != nil && cfg.ArtifactOffload.Store != nil {
		if _, exists := reg.Get("artifact_read"); !exists {
			reg.Register(NewArtifactReadTool(cfg.ArtifactOffload.Store))
		}
	}

	unknownHandler := cfg.UnknownToolHandler
	if unknownHandler == nil {
		unknownHandler = DynamicUnknownToolHandler(reg)
	}

	execCfg := ExecutorConfig{
		Mode:               cfg.ExecutionMode,
		Concurrency:        cfg.Concurrency,
		Middleware:         cfg.Middleware,
		Before:             cfg.GlobalBefore,
		After:              cfg.GlobalAfter,
		ValidateArguments:  cfg.ValidateArguments,
		UnknownToolHandler: unknownHandler,
		ArgumentRepairFunc: cfg.ArgumentRepairFunc,
	}
	execCfg.Middleware = append([]Middleware{TracingMiddleware(cfg.Tracer)}, execCfg.Middleware...)
	execCfg.Middleware = append(execCfg.Middleware, MetricsMiddleware(cfg.Metrics))

	engineReg := NewEngineRegistry()

	var ctxEngine ContextEngine
	var engineInitErr error
	if cfg.CustomEngine != nil {
		ctxEngine = cfg.CustomEngine
	} else if cfg.ContextWindow > 0 {
		engineName := cfg.Engine
		if engineName == "" {
			engineName = engineReg.Default()
		}
		engineCfg := ContextEngineConfig{
			Model:                cfg.Model,
			BaseURL:              "",
			APIKey:               "",
			Provider:             cfg.Provider,
			ContextWindow:        cfg.ContextWindow,
			ReserveTokens:        cfg.ReserveTokens,
			KeepRecentTokens:     cfg.KeepRecentTokens,
			ProtectFirstN:        cfg.ProtectFirstN,
			CompressionThreshold: cfg.CompressionThreshold,
			AutoCompactLimit:     cfg.AutoCompactTokenLimit,
			StructuredCompaction: cfg.StructuredCompaction,
			CompressionModel:     cfg.CompressionModel,
			CompressionProvider:  cfg.CompressionProvider,
			CompressionBaseURL:   cfg.CompressionBaseURL,
			CompressionAPIKey:    cfg.CompressionAPIKey,
			antiThrashDisabled:   cfg.antiThrashSet && !cfg.AntiThrashEnabled,
		}
		var err error
		ctxEngine, err = engineReg.Create(engineName, engineCfg)
		if err != nil {
			engineInitErr = fmt.Errorf("initialize context engine: %w", err)
		}
	}

	a := &Agent{
		config:        cfg,
		initErr:       engineInitErr,
		state:         NewState(),
		registry:      reg,
		executor:      NewExecutor(reg, execCfg),
		eventBus:      NewEventBus(),
		ownsEventBus:  true,
		steering:      newMessageQueue(cfg.SteeringMode),
		followUp:      newMessageQueue(cfg.FollowUpMode),
		extensions:    NewExtensionRegistry(),
		contextEngine: ctxEngine,
		engineReg:     engineReg,
	}

	a.registerHandoffs()

	if len(cfg.AvailableSkills) > 0 {
		cfg.Extensions = append(cfg.Extensions, NewSkillExtension(cfg.AvailableSkills, cfg.SelectedSkills))
		a.config = cfg
	}

	if len(cfg.Extensions) > 0 {
		if err := a.extensions.Register(context.Background(), a, cfg.Extensions...); err != nil {
			if a.initErr == nil {
				a.initErr = fmt.Errorf("initialize extensions: %w", err)
			}
		}
	}

	return a
}

// NewWithError constructs an Agent and reports extension initialization errors.
// New remains available for compatibility; agents returned by New surface the
// same error from Run, Continue, Resume, and InvokeTool.
func NewWithError(cfg Config) (*Agent, error) {
	a := New(cfg)
	if a.initErr != nil {
		err := a.initErr
		a.Close()
		return nil, err
	}
	return a, nil
}

func (a *Agent) rebuildExecutor() {
	cfg := a.Config()
	unknownHandler := cfg.UnknownToolHandler
	if unknownHandler == nil {
		unknownHandler = DynamicUnknownToolHandler(a.registry)
	}
	middleware := append([]Middleware{TracingMiddleware(cfg.Tracer)}, cfg.Middleware...)
	middleware = append(middleware, MetricsMiddleware(cfg.Metrics))
	a.executor = NewExecutor(a.registry, ExecutorConfig{
		Mode:               cfg.ExecutionMode,
		Concurrency:        cfg.Concurrency,
		Middleware:         middleware,
		Before:             cfg.GlobalBefore,
		After:              cfg.GlobalAfter,
		ValidateArguments:  cfg.ValidateArguments,
		UnknownToolHandler: unknownHandler,
		ArgumentRepairFunc: cfg.ArgumentRepairFunc,
	})
}

// --- event subscriptions ---

func (a *Agent) On(t EventType, h EventHandler) func() { return a.eventBus.On(t, h) }
func (a *Agent) OnAll(h EventHandler) func()           { return a.eventBus.OnAll(h) }
func (a *Agent) EmitEvent(e Event)                     { a.eventBus.Emit(e) }
func (a *Agent) EmitExtensionSnapshots() {
	for _, e := range a.extensions.SnapshotEvents() {
		a.eventBus.Emit(e)
	}
}

// SetEventBus replaces the agent's event bus (used by sub-agents to forward
// events to a parent's bus). Any previously owned bus is closed first. The
// agent will not close a bus it did not create.
func (a *Agent) SetEventBus(bus *EventBus) {
	if a.ownsEventBus && a.eventBus != nil && a.eventBus != bus {
		a.eventBus.Close()
	}
	a.eventBus = bus
	a.ownsEventBus = false
}

// --- state access ---

func (a *Agent) Config() Config {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	return a.config
}

// SetFastMode enables or disables priority/low-latency API processing.
func (a *Agent) SetFastMode(enabled bool) {
	a.configMu.Lock()
	defer a.configMu.Unlock()
	a.config.FastMode = enabled
}

// ApplyCallConfig updates the agent's Model, Thinking, ResponseFormat, and
// SelectedSkills from the given CallConfig. This is used by the server pool
// to apply thread-level or request-level overrides before reusing a cached agent.
func (a *Agent) ApplyCallConfig(cc *CallConfig) {
	if cc == nil {
		return
	}
	a.configMu.Lock()
	defer a.configMu.Unlock()
	if cc.Model != "" {
		if cc.Model != a.config.Model {
			a.failoverMu.Lock()
			a.lastTarget = nil
			a.failoverMu.Unlock()
		}
		a.config.Model = cc.Model
	}
	if cc.ResponseFormat != nil {
		a.config.ResponseFormat = CloneResponseFormat(cc.ResponseFormat)
	}
	if cc.Thinking != nil {
		a.config.Thinking = CloneThinkingConfig(cc.Thinking)
	}
	if len(cc.Skills) > 0 {
		a.config.SelectedSkills = CloneStringSlice(cc.Skills)
		a.extensions.Visit("skills", func(ext Extension) {
			if s, ok := ext.(interface{ SetSelected([]string) }); ok {
				s.SetSelected(CloneStringSlice(cc.Skills))
			}
		})
	}
}

// SetThinkingConfig updates thinking/reasoning configuration at runtime.
func (a *Agent) SetThinkingConfig(tc *ThinkingConfig) {
	a.configMu.Lock()
	defer a.configMu.Unlock()
	a.config.Thinking = tc
}

func (a *Agent) State() *AgentState { return a.state }

func (a *Agent) lifecycle() LifecycleHook {
	a.configMu.RLock()
	lc := a.config.Lifecycle
	a.configMu.RUnlock()
	return lc
}

func (a *Agent) transformContext() func(ctx context.Context, msgs []Message) []Message {
	a.configMu.RLock()
	fn := a.config.TransformContext
	a.configMu.RUnlock()
	return fn
}

func (a *Agent) systemPrompt() string {
	a.configMu.RLock()
	s := a.config.SystemPrompt
	a.configMu.RUnlock()
	return s
}

// --- tool hot-reload ---

func (a *Agent) RegisterTools(tools ...*Tool)      { a.registry.Register(tools...) }
func (a *Agent) UnregisterTools(names ...string)   { a.registry.Unregister(names...) }
func (a *Agent) ToolNames() []string               { return a.registry.Names() }
func (a *Agent) GetTool(name string) (*Tool, bool) { return a.registry.Get(name) }

// InvokeTool runs a single named tool through the exact same hook pipeline
// as a normal model-issued tool call (tool-before -> global-before ->
// middleware chain -> global-after -> tool-after), rather than calling its
// Func directly. Use this instead of GetTool+Func when a caller needs to
// invoke a tool programmatically -- e.g. from a sandboxed script via
// Programmatic Tool Calling -- while still getting audit logging,
// guardrails, and any other configured hooks applied exactly as they would
// be for the model's own tool calls.
func (a *Agent) InvokeTool(ctx context.Context, name string, args json.RawMessage) (string, error) {
	if a.initErr != nil {
		return "", a.initErr
	}
	tc := ToolCall{ID: newRunID(), Name: name, Arguments: string(args)}
	result := a.executor.Execute(ctx, tc, a.state)
	if result.Err != nil {
		var failure FailureResultCarrier
		if errors.As(result.Err, &failure) {
			return result.EffectiveResult(), result.Err
		}
		return "", result.Err
	}
	return result.EffectiveResult(), nil
}

// --- steering & follow-up ---

// Steer injects a message that will be picked up before the next LLM call.
// Use this to redirect or interrupt the agent mid-conversation.
func (a *Agent) Steer(msg Message) { a.steering.Push(msg) }

// ClearSteering drops pending steering messages that have not yet been
// injected into the transcript. Call this when the current run is cancelled
// so a leftover steer cannot leak into the next Run.
func (a *Agent) ClearSteering() { a.steering.Clear() }

// SteeringPending reports how many steering messages are waiting.
func (a *Agent) SteeringPending() int64 { return a.steering.Len() }

// FollowUp queues a message that will be processed after the current
// conversation finishes (no more tool calls). The agent loop restarts
// with the follow-up as new input.
func (a *Agent) FollowUp(msg Message) { a.followUp.Push(msg) }

// --- extensions ---

func (a *Agent) ExtensionNames() []string { return a.extensions.Names() }

// --- context engine ---

// ContextEngine returns the active context engine (nil if compaction is disabled).
func (a *Agent) ContextEngine() ContextEngine {
	a.configMu.RLock()
	defer a.configMu.RUnlock()
	return a.contextEngine
}

// RegisterContextEngine registers a custom context engine factory.
func (a *Agent) RegisterContextEngine(name string, factory ContextEngineFactory) {
	a.engineReg.Register(name, factory)
}

// SetContextEngine replaces the active context engine at runtime.
func (a *Agent) SetContextEngine(engine ContextEngine) {
	a.configMu.Lock()
	defer a.configMu.Unlock()
	a.contextEngine = engine
}

// ResetContextEngine clears per-session state for the active engine.
func (a *Agent) ResetContextEngine() {
	if engine := a.ContextEngine(); engine != nil {
		engine.OnSessionReset()
	}
}

// ContextEngineStats returns diagnostics from the active engine.
func (a *Agent) ContextEngineStats() map[string]any {
	engine := a.ContextEngine()
	if engine == nil {
		return nil
	}
	stats := map[string]any{
		"name":              engine.Name(),
		"context_length":    engine.ContextLength(),
		"threshold_tokens":  engine.ThresholdTokens(),
		"compression_count": engine.CompressionCount(),
		"last_savings_pct":  engine.LastSavingsPct(),
	}
	if ce, ok := engine.(*CompressorEngine); ok {
		stats["details"] = ce.SummaryStats()
	}
	return stats
}

// Close releases all resources held by the agent, including extensions and the
// event bus. Call this when the agent is no longer needed. It is safe to call
// multiple times. After Close, the agent should not be used for further Run
// calls — create a new Agent instead.
func (a *Agent) Close() {
	if engine := a.ContextEngine(); engine != nil {
		engine.OnSessionEnd()
	}
	_ = a.extensions.Dispose()
	if a.ownsEventBus {
		a.eventBus.Close()
	}
}

// --- persistence ---

func (a *Agent) SaveState(ctx context.Context, key string) error {
	store := a.Config().Store
	if store == nil {
		return fmt.Errorf("no store configured")
	}
	return store.Save(ctx, key, a.state.Snapshot())
}

func (a *Agent) LoadState(ctx context.Context, key string) error {
	store := a.Config().Store
	if store == nil {
		return fmt.Errorf("no store configured")
	}
	snap, err := store.Load(ctx, key)
	if err != nil {
		return err
	}
	snap, err = MigrateStateSnapshot(ctx, snap, a.stateMigrators())
	if err != nil {
		return err
	}
	a.state.Restore(snap)
	return nil
}

func (a *Agent) stateMigrators() map[int]StateSnapshotMigrator {
	cfg := a.Config()
	if cfg.StateMigrators != nil {
		return cfg.StateMigrators
	}
	if cfg.Checkpoint != nil {
		return cfg.Checkpoint.Migrators
	}
	return nil
}

func (a *Agent) checkpointThreadID() string {
	cfg := a.Config()
	if cfg.Checkpoint == nil || cfg.Checkpoint.ThreadID == "" {
		return "default"
	}
	return cfg.Checkpoint.ThreadID
}

// SaveCheckpoint persists the current StateSnapshot to the configured CheckpointSaver.
func (a *Agent) SaveCheckpoint(ctx context.Context) (int64, error) {
	cfg := a.Config()
	if cfg.Checkpoint == nil || cfg.Checkpoint.Saver == nil {
		return 0, fmt.Errorf("checkpoint: no saver configured")
	}
	return cfg.Checkpoint.Saver.Append(ctx, a.checkpointThreadID(), a.state.Snapshot())
}

// RestoreLatestCheckpoint loads the latest snapshot for threadID into this agent.
// If threadID is empty, Config.Checkpoint.ThreadID (or "default") is used.
// The restored Status is whatever was saved (e.g. StatusFinished after a completed
// reply, StatusInterrupted after an interrupt); call Resume() to continue from
// an interrupt, or SetStatus(StatusRunning) before Continue for a normal follow-up.
func (a *Agent) RestoreLatestCheckpoint(ctx context.Context, threadID string) error {
	cfg := a.Config()
	if cfg.Checkpoint == nil || cfg.Checkpoint.Saver == nil {
		return fmt.Errorf("checkpoint: no saver configured")
	}
	tid := threadID
	if tid == "" {
		tid = a.checkpointThreadID()
	}
	snap, _, err := cfg.Checkpoint.Saver.Latest(ctx, tid)
	if err != nil {
		return err
	}
	snap, err = MigrateStateSnapshot(ctx, snap, a.stateMigrators())
	if err != nil {
		return err
	}
	a.state.Restore(snap)
	return nil
}

func (a *Agent) appendCheckpoint(ctx context.Context) error {
	cfg := a.Config()
	if cfg.Checkpoint == nil || cfg.Checkpoint.Saver == nil {
		return nil
	}
	_, err := cfg.Checkpoint.Saver.Append(ctx, a.checkpointThreadID(), a.state.Snapshot())
	return err
}

// --- run ---

// Run starts the agent loop with a new user input.
// The Agent can be reused across multiple Run calls — conversation state is
// preserved between calls and system prompt is only persisted once.
func (a *Agent) Run(ctx context.Context, input string) (string, error) {
	return a.RunWithMessage(ctx, Message{Role: RoleUser, Content: input})
}

// RunWithMessage admits one user message through the same lifecycle as Run.
func (a *Agent) RunWithMessage(ctx context.Context, message Message) (string, error) {
	if message.Role != RoleUser {
		return "", fmt.Errorf("RunWithMessage requires a user message")
	}
	message = message.Clone()
	projected := forModelAudience(message)
	if len(message.Blocks) != len(projected.Blocks) && projected.Content == "" && len(projected.Blocks) == 0 {
		return "", fmt.Errorf("rich prompt contains no model-visible content")
	}
	input := message.UserInputText()
	if a.initErr != nil {
		return "", a.initErr
	}
	ctx, span, _ := StartComponentRun(ctx, a.tracer(), "agent", a.config.Name,
		Attr("agent.name", a.config.Name),
		Attr("agent.model", a.config.Model),
	)
	defer span.End()
	defer a.eventBus.Drain()

	a.state.SetStatus(StatusRunning)
	a.emit(ctx, &AgentStartEvent{
		baseEvent: newBase(EventAgentStart),
		AgentName: a.config.Name,
		Input:     input,
	})

	// Only persist system prompt if not already present in conversation history.
	if sp := a.systemPrompt(); sp != "" && !a.state.HasSystemPrompt() {
		if err := a.persistMessage(ctx, Message{Role: RoleSystem, Content: sp}); err != nil {
			a.state.SetStatus(StatusError)
			a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: err})
			span.RecordError(err)
			return "", WrapNodeError(err, "lifecycle:persist_system")
		}
	}
	if err := a.persistMessage(ctx, message); err != nil {
		a.state.SetStatus(StatusError)
		a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: err})
		span.RecordError(err)
		return "", WrapNodeError(err, "lifecycle:persist_user")
	}

	// Lifecycle: BeforeAgentRun
	if lc := a.lifecycle(); lc != nil {
		arc := &AgentRunContext{Agent: a, Input: input, Messages: a.state.Messages()}
		if err := lc.BeforeAgentRun(ctx, arc); err != nil {
			wrapped := WrapNodeError(err, "lifecycle:before_agent_run")
			a.state.SetStatus(StatusError)
			lc.AfterAgentRun(ctx, arc, "", wrapped)
			a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: wrapped})
			span.RecordError(err)
			return "", wrapped
		}
	}

	if engine := a.ContextEngine(); engine != nil {
		cfg := a.Config()
		engine.OnSessionStart(ctx, cfg.Model, cfg.ContextWindow)
	}

	output, err := a.runLoop(ctx)
	if ctx.Err() != nil {
		a.ClearSteering()
	}

	// Lifecycle: AfterAgentRun
	if lc := a.lifecycle(); lc != nil {
		arc := &AgentRunContext{Agent: a, Input: input, Messages: a.state.Messages()}
		lc.AfterAgentRun(ctx, arc, output, err)
	}

	if err != nil {
		span.RecordError(err)
	}
	a.recordAgentError(ctx, err)
	return output, err
}

// Continue resumes the agent loop from the current state without adding new input.
func (a *Agent) Continue(ctx context.Context) (string, error) {
	if a.initErr != nil {
		return "", a.initErr
	}
	ctx, span, _ := StartComponentRun(ctx, a.tracer(), "agent", a.config.Name,
		Attr("agent.name", a.config.Name),
	)
	defer span.End()
	defer a.eventBus.Drain()

	a.state.SetStatus(StatusRunning)
	a.emit(ctx, &AgentStartEvent{
		baseEvent: newBase(EventAgentStart),
		AgentName: a.config.Name,
	})

	output, err := a.runLoop(ctx)
	if ctx.Err() != nil {
		a.ClearSteering()
	}
	if err != nil {
		span.RecordError(err)
	}
	a.recordAgentError(ctx, err)
	return output, err
}

// Interrupted returns the interrupt reason if the agent was interrupted,
// or nil if it completed normally or hasn't run yet.
func (a *Agent) Interrupted() *InterruptReason {
	return a.state.GetInterruptReason()
}

// Resume continues execution after an interrupt. The agent must have
// StatusInterrupted (check Interrupted() != nil). It replays the
// conversation from the tool result that triggered the interrupt,
// allowing the LLM to continue naturally.
func (a *Agent) Resume(ctx context.Context) (string, error) {
	if a.initErr != nil {
		return "", a.initErr
	}
	ir := a.Interrupted()
	if ir == nil {
		return "", fmt.Errorf("agent is not interrupted (status: %s)", a.state.Status())
	}
	cfg := a.Config()
	ctx, span, _ := StartComponentRun(ctx, a.tracer(), "agent", cfg.Name,
		Attr("agent.name", cfg.Name),
		Attr("agent.resume", true),
	)
	defer span.End()
	a.state.ClearInterruptReason()
	a.state.SetStatus(StatusRunning)
	a.emit(ctx, &AgentStartEvent{
		baseEvent: newBase(EventAgentStart),
		AgentName: cfg.Name,
	})

	defer a.eventBus.Drain()
	output, err := a.runLoop(ctx)
	if ctx.Err() != nil {
		a.ClearSteering()
	}
	if err != nil {
		span.RecordError(err)
		a.recordAgentError(ctx, err)
		return "", WrapNodeError(err, "resume")
	}
	return output, nil
}

// runLoop is the core turn loop shared by Run, Continue, and Resume.
// Outer loop handles follow-up messages; inner loop handles tool call turns.
// MaxTurns is enforced per runLoop invocation (not cumulative across the session).
func (a *Agent) runLoop(ctx context.Context) (string, error) {
	var finalOutput string
	loopStartTurn := a.state.Turn()

	var lastContent string
	var repeatCount int
	var lastToolSignature string
	var toolRepeatCount int

	// Recovery-attempt counters for the repetition-recovery ladder — one per
	// detector, scoped to this runLoop invocation (reset on every new
	// user message / Run call, not cumulative across the whole session).
	// Separate from repeatCount/toolRepeatCount above, which count
	// consecutive *detections* (the fire threshold); these count how many
	// corrective nudges have actually been sent before giving up.
	var streamRepeatAttempts int64
	var textRecoveryAttempts int64
	var toolRecoveryAttempts int64
	var stalledEmptyRetries int
	runCtx := ctx
	var toolStep *toolRegistrationStep
	defer func() {
		if toolStep != nil {
			toolStep.close()
		}
	}()

	for {
		// Inner loop: process turns until the model stops calling tools
		for a.state.Status() == StatusRunning {
			ctx := runCtx
			if toolStep != nil {
				toolStep.close()
				toolStep = nil
			}
			turn := a.state.NextTurn()

			if turn-loopStartTurn > a.config.MaxTurns {
				err := NewNodeError("exceeded max turns", ErrExceedMaxSteps, a.config.Name, fmt.Sprintf("turn:%d", turn))
				a.state.SetStatus(StatusError)
				a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: err})
				return "", err
			}

			// Grace call: on the final allowed turn, inject a transient wrap-up
			// instruction so the model can produce a summary without persisting
			// it into conversation state or letting SteeringOneAtATime starve it.
			var finalTurnMsg *Message
			if a.config.MaxTurns > 0 && a.config.MaxTurns < 1<<30 && turn-loopStartTurn == a.config.MaxTurns {
				finalTurnMsg = &Message{
					Role:    RoleSystem,
					Content: "[FINAL TURN] You have reached the maximum number of tool-calling turns. You MUST produce your final response now without making any more tool calls.",
				}
			}

			// Context compaction
			if err := a.maybeCompact(ctx); err != nil {
				ne := NewNodeError("compaction failed", err, a.config.Name, fmt.Sprintf("turn:%d", turn), "compaction")
				a.state.SetStatus(StatusError)
				a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
				return "", ne
			}

			// Inject steering messages before LLM call
			if steered := a.steering.Drain(); len(steered) > 0 {
				for _, msg := range steered {
					if err := a.persistMessage(ctx, msg); err != nil {
						ne := NewNodeError("lifecycle persist steering failed", err, a.config.Name, fmt.Sprintf("turn:%d", turn))
						a.state.SetStatus(StatusError)
						a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
						return "", ne
					}
				}
			}

			if lc := a.lifecycle(); lc != nil {
				arc := &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: turn}
				if err := lc.BeforeTurn(ctx, arc); err != nil {
					var stopHook interface{ HookStopReason() string }
					if errors.As(err, &stopHook) {
						reason := stopHook.HookStopReason()
						a.state.SetStatus(StatusFinished)
						a.emit(ctx, &AgentEndEvent{baseEvent: newBase(EventAgentEnd), AgentName: a.config.Name})
						return reason, nil
					}
					ne := NewNodeError("lifecycle before_turn failed", err, a.config.Name, fmt.Sprintf("turn:%d", turn))
					a.state.SetStatus(StatusError)
					a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
					return "", ne
				}
			}

			if err := a.checkpointTurnStart(ctx, turn); err != nil {
				a.state.SetStatus(StatusError)
				a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: err})
				return "", err
			}

			a.emit(ctx, &TurnStartEvent{baseEvent: newBase(EventTurnStart), Turn: turn})

			toolStep = a.registry.captureStep()
			ctx = withToolStep(ctx, toolStep)
			ctx = a.withProviderRetryBudget(ctx)
			reqMsgs := a.state.Messages()
			if finalTurnMsg != nil {
				reqMsgs = append(reqMsgs, *finalTurnMsg)
			}
			req, selectErr := a.PreviewModelRequest(ctx, reqMsgs)
			if selectErr != nil {
				if errors.Is(selectErr, context.Canceled) && ctx.Err() != nil {
					a.state.SetStatus(StatusFinished)
					a.emit(ctx, &TurnEndEvent{baseEvent: newBase(EventTurnEnd), Turn: turn})
					if lc := a.lifecycle(); lc != nil {
						lc.AfterTurn(ctx, &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: turn}, TurnInfo{HadToolCalls: false})
					}
					checkpointCtx, cancelCheckpoint := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					checkpointErr := a.checkpointTurnEnd(checkpointCtx, turn)
					cancelCheckpoint()
					if checkpointErr != nil {
						a.state.SetStatus(StatusError)
						a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: checkpointErr})
						return "", checkpointErr
					}
					a.emit(ctx, &AgentEndEvent{baseEvent: newBase(EventAgentEnd), AgentName: a.Config().Name})
					return "", nil
				}
				ne := NewNodeError("tool selection failed", selectErr, a.Config().Name, fmt.Sprintf("turn:%d", turn))
				a.state.SetStatus(StatusError)
				a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
				return "", ne
			}

			// Lifecycle: BeforeModelCall
			if lc := a.lifecycle(); lc != nil {
				arc := &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: turn}
				mcc := &ModelCallContext{Request: req}
				if lcErr := lc.BeforeModelCall(ctx, arc, mcc); lcErr != nil {
					ne := NewNodeError("lifecycle before_model_call failed", lcErr, a.Config().Name, fmt.Sprintf("turn:%d", turn))
					a.state.SetStatus(StatusError)
					a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
					return "", ne
				}
			}

			resp, err := a.callProviderWithOutputRecoveryBudget(ctx, req, &stalledEmptyRetries)
			if err != nil {
				// Context overflow: attempt compaction then retry once
				if IsContextOverflowError(err) && a.Config().ContextWindow > 0 {
					if compErr := a.ForceCompact(ctx); compErr == nil {
						refreshedMsgs := a.state.Messages()
						if finalTurnMsg != nil {
							refreshedMsgs = append(refreshedMsgs, *finalTurnMsg)
						}
						refreshed, previewErr := a.PreviewModelRequest(ctx, refreshedMsgs)
						if previewErr != nil {
							if errors.Is(previewErr, context.Canceled) && ctx.Err() != nil {
								a.state.SetStatus(StatusFinished)
								a.emit(ctx, &TurnEndEvent{baseEvent: newBase(EventTurnEnd), Turn: turn})
								if lc := a.lifecycle(); lc != nil {
									lc.AfterTurn(ctx, &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: turn}, TurnInfo{HadToolCalls: false})
								}
								checkpointCtx, cancelCheckpoint := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
								checkpointErr := a.checkpointTurnEnd(checkpointCtx, turn)
								cancelCheckpoint()
								if checkpointErr != nil {
									a.state.SetStatus(StatusError)
									a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: checkpointErr})
									return "", checkpointErr
								}
								a.emit(ctx, &AgentEndEvent{baseEvent: newBase(EventAgentEnd), AgentName: a.Config().Name})
								return "", nil
							}
							return "", previewErr
						}
						req.Messages = refreshed.Messages
						resp, err = a.callProviderWithOutputRecoveryBudget(ctx, req, &stalledEmptyRetries)
					} else {
						err = errors.Join(err, fmt.Errorf("context compaction failed: %w", compErr))
					}
				}

				// Repetition loop detected mid-stream (e.g. by covo-agent's
				// stream_health n-gram/periodicity middleware). Rather than
				// failing the turn outright, inject an escalating corrective
				// steering message and give the model another chance — up to
				// MaxAttempts — before giving up. Mirrors the
				// compaction-then-retry pattern above, but for degeneration
				// rather than context overflow.
				if err != nil && IsRepetitionLoopError(err) {
					if streamRepeatAttempts < a.repetitionMaxAttempts() {
						a.steering.Push(Message{
							Role:    RoleSystem,
							Content: a.repetitionPrompt(RepetitionKindStream, streamRepeatAttempts),
						})
						a.emit(ctx, &RepetitionRecoveryEvent{
							baseEvent:   newBase(EventRepetitionRecovery),
							Kind:        RepetitionKindStream,
							Attempt:     streamRepeatAttempts,
							MaxAttempts: a.repetitionMaxAttempts(),
						})

						streamRepeatAttempts++
						continue
					}
					ne := NewNodeError("repetition loop", ErrRepetitionLoop, a.config.Name, fmt.Sprintf("turn:%d", turn))
					a.state.SetStatus(StatusError)
					a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
					return "", ne
				}

				if err != nil {
					if errors.Is(err, context.Canceled) {
						// User interrupted — emit clean end event instead of cryptic error
						a.state.SetStatus(StatusFinished)
						a.emit(ctx, &AgentEndEvent{
							baseEvent: newBase(EventAgentEnd),
							AgentName: a.config.Name,
						})

						return "", nil
					}
					ne := NewNodeError("provider call failed", err, a.config.Name, fmt.Sprintf("turn:%d", turn), "provider")
					a.state.SetStatus(StatusError)
					a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
					return "", ne
				}
			}

			// Lifecycle: AfterModelCall
			if lc := a.lifecycle(); lc != nil {
				arc := &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: turn}
				mcc := &ModelCallContext{Request: req, Response: resp, Err: err}
				lc.AfterModelCall(ctx, arc, mcc)
				if mcc.Err != nil && err == nil {
					if !resp.SuppressPersist {
						if pErr := a.persistMessage(ctx, Message{
							ID:        resp.messageID,
							Role:      RoleAssistant,
							Content:   resp.Content,
							Blocks:    resp.Blocks,
							ToolCalls: resp.ToolCalls,
						}); pErr != nil {
							ne := NewNodeError("lifecycle persist assistant failed", pErr, a.config.Name, fmt.Sprintf("turn:%d", turn))
							a.state.SetStatus(StatusError)
							a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
							return "", ne
						}
					}
					if err := a.persistMessage(ctx, Message{
						Role:    RoleSystem,
						Content: fmt.Sprintf("Error: %s", mcc.Err.Error()),
					}); err != nil {
						ne := NewNodeError("lifecycle persist guardrail error failed", err, a.config.Name, fmt.Sprintf("turn:%d", turn))
						a.state.SetStatus(StatusError)
						a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
						return "", ne
					}
					continue
				}
			}

			if !resp.SuppressPersist {
				persisted, err := a.persistMessageValue(ctx, Message{
					ID:           resp.messageID,
					Role:         RoleAssistant,
					Content:      resp.Content,
					Blocks:       resp.Blocks,
					ToolCalls:    resp.ToolCalls,
					InvocationID: resp.streamAttemptID,
				})
				if err != nil {
					ne := NewNodeError("lifecycle persist assistant failed", err, a.config.Name, fmt.Sprintf("turn:%d", turn))
					a.state.SetStatus(StatusError)
					a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
					return "", ne
				}
				a.emit(ctx, &ModelOutputAcceptedEvent{
					baseEvent:    newBase(EventModelOutputAccepted),
					Message:      persisted,
					FinishReason: resp.FinishReason,
				})
			}

			if len(resp.ToolCalls) == 0 {
				if strings.TrimSpace(resp.Content) != "" || json.Valid(resp.Structured) {
					stalledEmptyRetries = 0
				}
				finalOutput = resp.Content
				a.state.SetStatus(StatusFinished)
				a.emit(ctx, &TurnEndEvent{
					baseEvent: newBase(EventTurnEnd),
					Turn:      turn,
					Usage:     resp.Usage,
				})

				if lc := a.lifecycle(); lc != nil {
					arc := &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: turn}
					lc.AfterTurn(ctx, arc, TurnInfo{HadToolCalls: false})
				}
				if err := a.checkpointTurnEnd(ctx, turn); err != nil {
					a.state.SetStatus(StatusError)
					a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: err})
					return "", err
				}
				toolStep.close()
				break
			}

			// Truncation guard: when the provider reports finish_reason="length" the
			// model hit max_tokens and any tool-call arguments may be cut mid-JSON.
			// The executor validates JSON per-call, but a partial batch (some calls
			// valid, some not) leaves the conversation in an inconsistent state.
			// Refuse the entire batch up front and persist error results so the
			// model regenerates with complete output.
			if resp.FinishReason == "length" && hasInvalidToolCallArgs(resp.ToolCalls) {
				for _, tc := range resp.ToolCalls {
					if perr := a.persistMessage(ctx, Message{
						Role:        RoleTool,
						Content:     "Error: this tool call was not executed because the model output was truncated by max_tokens, producing invalid JSON arguments. Regenerate the tool call with complete arguments; if the call is large, split it or reduce output length.",
						ToolCallID:  tc.ID,
						Name:        tc.Name,
						ToolOutcome: &ToolOutcome{Status: ToolOutcomeFailed},
					}); perr != nil {
						ne := NewNodeError("truncation guard persist failed", perr, a.config.Name, fmt.Sprintf("turn:%d", turn))
						a.state.SetStatus(StatusError)
						a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
						return "", ne
					}
				}
				a.emit(ctx, &TurnEndEvent{
					baseEvent: newBase(EventTurnEnd),
					Turn:      turn,
					Usage:     resp.Usage,
				})

				if lc := a.lifecycle(); lc != nil {
					arc := &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: turn}
					lc.AfterTurn(ctx, arc, TurnInfo{HadToolCalls: true})
				}
				if err := a.checkpointTurnEnd(ctx, turn); err != nil {
					a.state.SetStatus(StatusError)
					a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: err})
					return "", err
				}
				continue
			}

			if err := a.executeToolCalls(ctx, resp.ToolCalls); err != nil {
				if IsInterrupt(err) {
					reason := a.state.GetInterruptReason()
					a.state.SetStatus(StatusInterrupted)
					a.emit(ctx, &TurnEndEvent{
						baseEvent: newBase(EventTurnEnd),
						Turn:      turn,
						Usage:     resp.Usage,
					})
					if lc := a.lifecycle(); lc != nil {
						arc := &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: turn}
						lc.AfterTurn(ctx, arc, TurnInfo{HadToolCalls: true})
					}
					a.emit(ctx, &AgentInterruptEvent{
						baseEvent: newBase(EventAgentInterrupt),
						AgentName: a.Config().Name,
						Reason:    reason,
					})

					return "", nil
				}
				ne := NewNodeError("tool execution persist failed", err, a.config.Name, fmt.Sprintf("turn:%d", turn))
				a.state.SetStatus(StatusError)
				a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
				return "", ne
			}
			if a.lastToolBatchSucceeded {
				stalledEmptyRetries = 0
			}

			// Context cancellation during tool execution — exit cleanly.
			if errors.Is(ctx.Err(), context.Canceled) {
				a.state.SetStatus(StatusFinished)
				checkpointCtx, cancelCheckpoint := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				checkpointErr := a.checkpointTurnEnd(checkpointCtx, turn)
				cancelCheckpoint()
				if checkpointErr != nil {
					a.state.SetStatus(StatusError)
					a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: checkpointErr})
					return "", checkpointErr
				}
				a.emit(ctx, &AgentEndEvent{
					baseEvent: newBase(EventAgentEnd),
					AgentName: a.config.Name,
				})

				return "", nil
			}
			a.emit(ctx, &TurnEndEvent{
				baseEvent: newBase(EventTurnEnd),
				Turn:      turn,
				Usage:     resp.Usage,
			})

			if lc := a.lifecycle(); lc != nil {
				arc := &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: turn}
				lc.AfterTurn(ctx, arc, TurnInfo{HadToolCalls: true})
			}
			if err := a.checkpointTurnEnd(ctx, turn); err != nil {
				a.state.SetStatus(StatusError)
				a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: err})
				return "", err
			}

			// Transfer handoff
			if handoff := a.state.PendingHandoff(); handoff != nil {
				a.state.ClearPendingHandoff()
				return a.handleTransfer(ctx, handoff)
			}

			// Repetition detection: if the model emits (near-)identical text
			// 3+ turns in a row it is stuck in a loop. Normalize before
			// comparing so minor wording variations ("Let me check X" vs
			// "I'll check X") on an otherwise-identical repeated action still
			// count as the same loop. Injects an escalating corrective
			// steering message (mild, then strong) and gives up with a
			// terminal error once MaxAttempts nudges fail to break it.
			normalizedContent := normalizeForLoopDetection(resp.Content)
			if turn-loopStartTurn >= 2 && normalizedContent != "" && normalizedContent == lastContent {
				repeatCount++
				if repeatCount >= 2 {
					if textRecoveryAttempts < a.repetitionMaxAttempts() {
						a.steering.Push(Message{
							Role:    RoleSystem,
							Content: a.repetitionPrompt(RepetitionKindText, textRecoveryAttempts),
						})
						a.emit(ctx, &RepetitionRecoveryEvent{
							baseEvent:   newBase(EventRepetitionRecovery),
							Kind:        RepetitionKindText,
							Attempt:     textRecoveryAttempts,
							MaxAttempts: a.repetitionMaxAttempts(),
						})

						textRecoveryAttempts++
						lastContent = ""
						repeatCount = 0
					} else {
						ne := NewNodeError("repetition loop", ErrRepetitionLoop, a.config.Name, fmt.Sprintf("turn:%d", turn))
						a.state.SetStatus(StatusError)
						a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
						return "", ne
					}
				}
			} else if normalizedContent != "" {
				lastContent = normalizedContent
				repeatCount = 0
			}

			// Tool-call repetition detection: if the model makes the same
			// tool call (name AND arguments) 3+ turns in a row, it is stuck
			// in a retry loop even though the text content differs each
			// turn. Arguments are part of the signature so legitimate
			// repeated-tool-different-arguments sequences (e.g. reading
			// three different files in a row) are never mistaken for a
			// stuck loop.
			if len(resp.ToolCalls) > 0 {
				sig := toolCallSignature(resp.ToolCalls)
				if sig == lastToolSignature {
					toolRepeatCount++
					if toolRepeatCount >= 2 {
						if toolRecoveryAttempts < a.repetitionMaxAttempts() {
							a.steering.Push(Message{
								Role:    RoleSystem,
								Content: a.repetitionPrompt(RepetitionKindTool, toolRecoveryAttempts),
							})
							a.emit(ctx, &RepetitionRecoveryEvent{
								baseEvent:   newBase(EventRepetitionRecovery),
								Kind:        RepetitionKindTool,
								Attempt:     toolRecoveryAttempts,
								MaxAttempts: a.repetitionMaxAttempts(),
							})

							toolRecoveryAttempts++
							lastToolSignature = ""
							toolRepeatCount = 0
						} else {
							ne := NewNodeError("repetition loop", ErrRepetitionLoop, a.config.Name, fmt.Sprintf("turn:%d", turn))
							a.state.SetStatus(StatusError)
							a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
							return "", ne
						}
					}
				} else {
					lastToolSignature = sig
					toolRepeatCount = 0
				}
			}
		}

		// Outer loop: check for follow-up messages
		followUps := a.followUp.Drain()
		if len(followUps) == 0 {
			break
		}

		// Restart the loop with follow-up messages
		a.state.SetStatus(StatusRunning)
		for _, msg := range followUps {
			if err := a.persistMessage(ctx, msg); err != nil {
				ne := NewNodeError("lifecycle persist follow-up failed", err, a.config.Name, "follow_up")
				a.state.SetStatus(StatusError)
				a.emit(ctx, &AgentErrorEvent{baseEvent: newBase(EventAgentError), Err: ne})
				return "", ne
			}
		}
	}

	a.emit(ctx, &AgentEndEvent{
		baseEvent: newBase(EventAgentEnd),
		AgentName: a.config.Name,
		Output:    finalOutput,
	})

	return finalOutput, nil
}

// toolCallSignature returns a stable string key for a set of tool calls,
// used by the repetition detector to catch retry loops where the model
// calls the same tools with the same arguments each turn. Arguments are
// included (not just names) so legitimate repeated-tool-different-arguments
// sequences (e.g. reading three different files in a row) are never
// mistaken for a stuck loop.
func toolCallSignature(calls []ToolCall) string {
	sigs := make([]string, len(calls))
	for i, c := range calls {
		sigs[i] = c.Name + ":" + c.Arguments
	}
	sort.Strings(sigs)
	return strings.Join(sigs, "|")
}

// repetitionMaxAttempts returns how many corrective steering nudges the
// repetition-recovery ladder should try (per detector) before giving up.
func (a *Agent) repetitionMaxAttempts() int64 {
	if a.config.RepetitionRecovery != nil && a.config.RepetitionRecovery.MaxAttempts > 0 {
		return a.config.RepetitionRecovery.MaxAttempts
	}
	return 2
}

// repetitionPrompt returns the corrective steering message for the given
// detector and 0-based attempt number, using Config.RepetitionRecovery.Prompt
// if supplied (e.g. so covo-agent can localize the text) or the built-in
// English default ladder otherwise.
func (a *Agent) repetitionPrompt(kind RepetitionKind, attempt int64) string {
	if a.config.RepetitionRecovery != nil && a.config.RepetitionRecovery.Prompt != nil {
		return a.config.RepetitionRecovery.Prompt(kind, attempt)
	}
	return defaultRepetitionPrompt(kind, attempt)
}

// persistMessage appends a message after lifecycle BeforeMessagePersist /
// AfterMessagePersist hooks. ReplaceMessages (compaction) bypasses this.
func (a *Agent) persistMessage(ctx context.Context, m Message) error {
	_, err := a.persistMessageValue(ctx, m)
	return err
}

func (a *Agent) persistMessageValue(ctx context.Context, m Message) (Message, error) {
	if lc := a.lifecycle(); lc != nil {
		arc := &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: a.state.Turn()}
		cp := m
		if err := lc.BeforeMessagePersist(ctx, arc, &cp); err != nil {
			return Message{}, err
		}
		if m.ID != "" && cp.ID != m.ID {
			return Message{}, fmt.Errorf("message identity %q changed during persistence", m.ID)
		}
		m = cp
	}
	if err := ValidateToolDiffs(m); err != nil {
		return Message{}, err
	}
	m = m.Clone()
	a.state.AddMessage(m)
	if lc := a.lifecycle(); lc != nil {
		arc := &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: a.state.Turn()}
		lc.AfterMessagePersist(ctx, arc, m.Clone())
	}
	if m.Role == RoleTool {
		a.emit(ctx, &ToolResultAcceptedEvent{baseEvent: newBase(EventToolResultAccepted), Message: m.Clone()})
	}
	return m.Clone(), nil
}

func (a *Agent) checkpointTurnStart(ctx context.Context, turn int64) error {
	c := a.config.Checkpoint
	if c == nil || c.Saver == nil || !c.SaveOnTurnStart {
		return nil
	}
	if err := a.appendCheckpoint(ctx); err != nil {
		return NewNodeError("checkpoint failed", err, a.config.Name, fmt.Sprintf("turn:%d", turn), "checkpoint_turn_start")
	}
	return nil
}

func (a *Agent) checkpointTurnEnd(ctx context.Context, turn int64) error {
	c := a.config.Checkpoint
	if c == nil || c.Saver == nil || c.SkipSaveOnTurnEnd {
		return nil
	}
	if err := a.appendCheckpoint(ctx); err != nil {
		return NewNodeError("checkpoint failed", err, a.config.Name, fmt.Sprintf("turn:%d", turn), "checkpoint_turn_end")
	}
	return nil
}

// --- context compaction ---

func (a *Agent) maybeCompact(ctx context.Context) error {
	engine := a.ContextEngine()
	if engine == nil {
		return nil
	}
	msgs := a.state.Messages()
	toolDefs := a.registry.Definitions()
	if !engine.ShouldCompact(msgs, toolDefs, a.Config().ContextWindow) {
		return nil
	}
	return a.forceCompact(ctx, "", "auto")
}

func (a *Agent) ForceCompact(ctx context.Context) error {
	return a.ForceCompactWithTopic(ctx, "")
}

func (a *Agent) ForceCompactWithTopic(ctx context.Context, focusTopic string) error {
	return a.forceCompact(ctx, focusTopic, "manual")
}

func (a *Agent) forceCompact(ctx context.Context, focusTopic, reason string) (err error) {
	a.compactionMu.Lock()
	defer a.compactionMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	engine := a.ContextEngine()
	if engine == nil {
		return nil
	}
	cfg := a.Config()
	run := compactionRun{
		record: CompactionRecord{ID: newRunID(), Reason: reason},
		before: EstimateMessagesTokens(a.state.Messages()) + EstimateToolDefinitionsTokens(a.registry.Definitions()),
		start:  time.Now(),
	}
	ctx = context.WithValue(ctx, compactionRunKey{}, run)
	a.emit(ctx, &CompactionStartEvent{
		baseEvent: newBase(EventCompactionStart), CompactionID: run.record.ID, Reason: reason,
		TokensBefore: run.before, ContextWindow: cfg.ContextWindow,
	})
	defer func() {
		if err != nil {
			a.emit(ctx, &CompactionFailedEvent{
				baseEvent: newBase(EventCompactionFailed), CompactionID: run.record.ID, Reason: reason,
				Error: err.Error(), Cancelled: errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded),
				Duration: time.Since(run.start),
			})
		}
	}()
	a.configMu.RLock()
	committer := a.compactionCommitter
	a.configMu.RUnlock()
	if committer != nil {
		return a.compactPrepared(ctx, focusTopic, committer)
	}
	msgs := a.state.Messages()
	newMsgs, messagesCut, err := engine.Compress(ctx, msgs, focusTopic)
	if err != nil {
		return err
	}
	if messagesCut > 0 {
		a.state.ReplaceMessages(newMsgs)
	}

	a.finishCompaction(ctx, messagesCut)

	return nil
}

// --- provider call with retry ---

func (a *Agent) callProviderWithRetry(ctx context.Context, req *ProviderRequest) (*ProviderResponse, error) {
	ctx = a.withProviderRetryBudget(ctx)
	agentCfg := a.Config()
	primary := ModelTarget{Name: "primary", Model: req.Model, Provider: agentCfg.Provider}
	cfg := agentCfg.Failover
	if cfg != nil {
		a.failoverMu.Lock()
		if a.lastTarget != nil {
			primary = *a.lastTarget
		}
		a.failoverMu.Unlock()
	}

	resp, err := a.callTargetWithRetry(ctx, req, primary)
	if err == nil {
		return resp, nil
	}

	maxAttempts := 0
	if cfg != nil {
		maxAttempts = cfg.MaxAttempts
		if maxAttempts <= 0 {
			maxAttempts = len(cfg.Targets)
		}
	}
	lastTarget := primary
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		failure := ModelFailoverContext{
			Attempt:      attempt,
			LastTarget:   lastTarget,
			LastResponse: resp,
			LastErr:      err,
		}
		if !cfg.shouldFailover(ctx, failure) {
			break
		}
		target, selectErr := cfg.target(ctx, failure)
		if selectErr != nil {
			return nil, selectErr
		}
		if target.Provider == nil {
			break
		}
		if target.Model == "" {
			target.Model = req.Model
		}
		budget := ctx.Value(providerRetryBudgetKey{}).(*providerRetryBudget)
		if err := budget.admit(0, err); err != nil {
			return resp, err
		}
		a.emit(ctx, &ModelFailoverEvent{
			baseEvent: newBase(EventModelFailover),
			Attempt:   attempt,
			From:      lastTarget.Name,
			To:        target.Name,
			FromModel: lastTarget.Model,
			ToModel:   target.Model,
			Err:       err,
		})
		resp, err = a.callTargetWithRetry(ctx, req, target)
		if err == nil {
			a.rememberSuccessfulTarget(target)
			return resp, nil
		}
		lastTarget = target
	}
	return resp, err
}

func (a *Agent) rememberSuccessfulTarget(target ModelTarget) {
	a.failoverMu.Lock()
	defer a.failoverMu.Unlock()
	a.lastTarget = &target
}

func (a *Agent) callTargetWithRetry(ctx context.Context, req *ProviderRequest, target ModelTarget) (*ProviderResponse, error) {
	resp, err := a.callProvider(ctx, req, target)
	if err == nil {
		return resp, nil
	}

	cfg := a.Config().RetryConfig
	if cfg == nil || !IsRetryableError(err) {
		return resp, err
	}

	maxRetries := cfg.MaxRetries
	if maxRetries <= 0 {
		maxRetries = 3
	}
	effectiveMaxRetries := maxRetries
	applyRetryCap := func(e error) {
		var retryCap interface{ MaxProviderRetries() int64 }
		if errors.As(e, &retryCap) {
			if capVal := retryCap.MaxProviderRetries(); capVal >= 0 && capVal < effectiveMaxRetries {
				effectiveMaxRetries = capVal
			}
		}
	}
	applyRetryCap(err)
	if effectiveMaxRetries <= 0 {
		return resp, err
	}
	budget, _ := ctx.Value(providerRetryBudgetKey{}).(*providerRetryBudget)
	if budget == nil {
		ctx = a.withProviderRetryBudget(ctx)
		budget = ctx.Value(providerRetryBudgetKey{}).(*providerRetryBudget)
	}

	for attempt := int64(1); attempt <= effectiveMaxRetries; attempt++ {
		delay := applyFullJitter(retryDelay(attempt, cfg))
		var failure *ProviderFailure
		if errors.As(NormalizeProviderFailure(err, 0), &failure) && failure.retryAfter > delay {
			delay = failure.retryAfter
		}
		if budgetErr := budget.admit(delay, err); budgetErr != nil {
			return resp, budgetErr
		}
		a.emit(ctx, &AutoRetryEvent{
			baseEvent:  newBase(EventAutoRetry),
			Attempt:    attempt,
			MaxRetries: effectiveMaxRetries,
			Delay:      delay,
			Err:        err,
		})

		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}

		resp, err = a.callProvider(ctx, req, target)
		if err == nil {
			return resp, nil
		}
		if !IsRetryableError(err) {
			return resp, err
		}
		applyRetryCap(err)
	}

	return resp, fmt.Errorf("after %d retries: %w", effectiveMaxRetries, err)
}

// --- internal helpers ---

func (a *Agent) callProvider(ctx context.Context, req *ProviderRequest, target ModelTarget) (*ProviderResponse, error) {
	if target.Provider == nil {
		return nil, errors.New("agent: provider is nil")
	}
	targetReq := *req
	if target.Model != "" {
		targetReq.Model = target.Model
	}
	if step := toolStepFromContext(ctx, a.registry); step != nil {
		step.setModelDefinitions(targetReq.Tools)
	}
	streaming := a.Config().Streaming
	startAttrs := []SpanAttribute{
		Attr("model", targetReq.Model),
		Attr("target", target.Name),
		Attr("streaming", streaming),
		Attr("tool_count", len(targetReq.Tools)),
	}
	// OpenTelemetry GenAI semantic convention attributes (request side).
	startAttrs = append(startAttrs, modelRequestAttrs(&targetReq)...)
	ctx, span, _ := StartComponentRun(ctx, a.tracer(), "model", targetReq.Model, startAttrs...)
	defer span.End()

	var resp *ProviderResponse
	var err error
	if streaming {
		resp, err = a.runStreamingWithProvider(ctx, target.Provider, &targetReq)
	} else {
		resp, err = target.Provider.Complete(ctx, &targetReq)
		if resp != nil {
			copy := *resp
			resp = &copy
			resp.messageID = newRunID()
		}
	}
	if err != nil {
		span.RecordError(err)
		if resp != nil && resp.RetryUnsafe {
			err = &ProviderFailure{cause: fmt.Errorf("provider response may contain effects and was not replayed: %w", err), reason: "retry_unsafe"}
		}
	}
	a.recordObservedResponseUsage(ctx, targetReq.Model, resp)
	if resp != nil {
		attrs := modelResponseAttrs(&targetReq, &resp.Usage, resp.FinishReason, resp.Content, genAIPromptFromMessages(targetReq.Messages))
		span.SetAttributes(attrs...)
	}
	return resp, err
}

func (a *Agent) runStreaming(ctx context.Context, req *ProviderRequest) (*ProviderResponse, error) {
	return a.runStreamingWithProvider(ctx, a.config.Provider, req)
}

func (a *Agent) runStreamingWithProvider(ctx context.Context, provider Provider, req *ProviderRequest) (*ProviderResponse, error) {
	ch, err := provider.Stream(ctx, req)
	if err != nil {
		return nil, err
	}

	var content strings.Builder
	var blocks []ContentBlock
	toolCallMap := make(map[int64]*ToolCall)
	var usage TokenUsage
	var finishReason string
	var retryUnsafe bool
	attemptID := newRunID()
	messageID := newRunID()
	reasoningIndex := -1
	emitted := false
	reset := func(reason string) {
		if !emitted {
			return
		}
		a.emit(ctx, &MessageResetEvent{
			baseEvent: newBase(EventMessageReset),
			AttemptID: attemptID,
			Reason:    reason,
		})
		emitted = false
	}

	for {
		select {
		case <-ctx.Done():
			reset(ctx.Err().Error())
			return nil, ctx.Err()
		case delta, ok := <-ch:
			if !ok {
				if ctx.Err() != nil {
					reset(ctx.Err().Error())
					return nil, ctx.Err()
				}
				goto buildResponse
			}
			if delta.Err != nil {
				if delta.Usage != nil {
					usage.Merge(*delta.Usage)
				}
				reset(delta.Err.Error())
				return &ProviderResponse{Content: content.String(), Blocks: blocks, Usage: usage, RetryUnsafe: retryUnsafe || delta.RetryUnsafe}, delta.Err
			}
			if delta.Content != "" {
				content.WriteString(delta.Content)
				emitted = true
				a.emit(ctx, &MessageDeltaEvent{
					baseEvent: newBase(EventMessageDelta),
					Delta:     delta.Content,
					Kind:      BlockKindText,
					AttemptID: attemptID,
					MessageID: messageID,
				})
			}
			for _, bl := range delta.Blocks {
				before := len(blocks)
				blocks = MergeContentBlocks(blocks, bl)
				if len(blocks) > before && bl.Kind == BlockKindThinking {
					reasoningIndex++
				}
				if bl.Kind == BlockKindThinking && bl.Text != "" && bl.Text != delta.Content {
					emitted = true
					a.emit(ctx, &MessageDeltaEvent{
						baseEvent:  newBase(EventMessageDelta),
						Delta:      bl.Text,
						Kind:       BlockKindThinking,
						AttemptID:  attemptID,
						MessageID:  messageID,
						BlockIndex: reasoningIndex,
					})
				}
			}
			if len(delta.Blocks) == 0 && delta.Content != "" {
				blocks = MergeContentBlocks(blocks, ContentBlock{
					Kind: BlockKindText,
					Text: delta.Content,
				})
			}

			for _, tcd := range delta.ToolCalls {
				tc, ok := toolCallMap[tcd.Index]
				if !ok {
					tc = &ToolCall{}
					toolCallMap[tcd.Index] = tc
				}
				if tcd.ID != "" {
					tc.ID = tcd.ID
				}
				if tcd.Name != "" {
					tc.Name = tcd.Name
				}
				tc.Arguments += tcd.Arguments
			}

			if delta.Usage != nil {
				usage.Merge(*delta.Usage)
			}
			if delta.FinishReason != "" {
				finishReason = delta.FinishReason
			}
			retryUnsafe = retryUnsafe || delta.RetryUnsafe
		}
	}

buildResponse:
	var indices []int64
	for idx := range toolCallMap {
		indices = append(indices, idx)
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })

	toolCalls := make([]ToolCall, 0, len(indices))
	for _, idx := range indices {
		toolCalls = append(toolCalls, *toolCallMap[idx])
	}

	return &ProviderResponse{
		Content:         content.String(),
		Blocks:          blocks,
		ToolCalls:       toolCalls,
		Usage:           usage,
		FinishReason:    finishReason,
		RetryUnsafe:     retryUnsafe,
		streamAttemptID: attemptID,
		messageID:       messageID,
	}, nil
}

// hasInvalidToolCallArgs checks if any tool call in the batch has arguments
// that are not valid JSON. Empty arguments are considered valid (some tools
// take no arguments).
func hasInvalidToolCallArgs(calls []ToolCall) bool {
	for _, tc := range calls {
		if tc.Arguments != "" && !json.Valid([]byte(tc.Arguments)) {
			return true
		}
	}
	return false
}

func (a *Agent) executeToolCalls(ctx context.Context, calls []ToolCall) error {
	if toolStepFromContext(ctx, a.registry) == nil {
		step := a.registry.captureStep()
		ctx = withToolStep(ctx, step)
		defer step.close()
	}
	// Lifecycle: BeforeToolExecution
	if lc := a.lifecycle(); lc != nil {
		arc := &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: a.state.Turn()}
		tec := &ToolExecutionContext{ToolCalls: calls}
		if err := lc.BeforeToolExecution(ctx, arc, tec); err != nil {
			for _, tc := range calls {
				if perr := a.persistMessage(ctx, Message{
					Role:        RoleTool,
					Content:     fmt.Sprintf("Error: tool execution blocked by lifecycle hook: %v", err),
					ToolCallID:  tc.ID,
					Name:        tc.Name,
					ToolOutcome: ToolOutcomeForError(err),
				}); perr != nil {
					return perr
				}
			}
			return nil
		}
	}

	cb := &ExecuteCallbacks{
		OnStart: func(tc ToolCall) {
			a.emit(ctx, &ToolCallStartEvent{
				baseEvent: newBase(EventToolCallStart),
				ToolCall:  tc,
			})

		},
		OnEnd: func(r ToolResult) {
			a.emit(ctx, &ToolCallEndEvent{
				baseEvent:  newBase(EventToolCallEnd),
				ToolCallID: r.ToolCallID,
				ToolName:   r.ToolName,
				Result:     r.Result,
				Blocks:     Message{Blocks: r.Blocks}.Clone().Blocks,
				Err:        r.Err,
				Duration:   r.Duration,
			})

		},
	}

	var results []ToolResult
	if a.config.BeforeToolCall != nil || a.config.AfterToolCall != nil {
		results = a.executeWithLoopHooks(ctx, calls, cb)
	} else {
		results = a.executor.ExecuteAll(ctx, calls, a.state, cb)
	}

	// Lifecycle: AfterToolExecution
	if lc := a.lifecycle(); lc != nil {
		arc := &AgentRunContext{Agent: a, Messages: a.state.Messages(), Turn: a.state.Turn()}
		tec := &ToolExecutionContext{ToolCalls: calls, Results: results}
		lc.AfterToolExecution(ctx, arc, tec)
	}

	// Turn-level result post-processing (e.g. output budget enforcement)
	if a.config.PostProcessResults != nil {
		results = a.config.PostProcessResults(ctx, calls, results)
	}
	results = offloadToolResults(ctx, a.config.ArtifactOffload, results)

	var interruptReason *InterruptReason
	a.lastToolBatchSucceeded = false
	for i, tc := range calls {
		r := results[i]

		// Skip unexecuted tools (serial mode stopped early after interrupt).
		if r.ToolCallID == "" && r.ToolName == "" && r.Result == "" && r.Err == nil {
			continue
		}
		if r.Err == nil {
			a.lastToolBatchSucceeded = true
		}

		content := r.Result
		if r.Err != nil {
			var failure FailureResultCarrier
			if content != "" && errors.As(r.Err, &failure) {
				// Explicit structured failures retain completed/unknown effects,
				// including when cancellation stopped a multi-operation batch.
			} else if errors.Is(r.Err, context.Canceled) {
				content = "Tool execution was interrupted"
			} else if IsInterrupt(r.Err) {
				content = r.Result
				if content == "" {
					content = r.Err.Error()
				}
			} else {
				content = fmt.Sprintf("Error: %s", r.Err.Error())
			}
		}
		if err := a.persistMessage(ctx, Message{
			Role:        RoleTool,
			Content:     content,
			Blocks:      r.Blocks,
			ToolDiffs:   r.ToolDiffs,
			ToolCallID:  tc.ID,
			Name:        tc.Name,
			ToolOutcome: ToolOutcomeForError(r.Err),
		}); err != nil {
			return err
		}

		if IsInterrupt(r.Err) && interruptReason == nil {
			interruptReason = &InterruptReason{
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				Reason:     InterruptMessage(r.Err),
				Data:       InterruptData(r.Err),
			}
		}
	}
	if interruptReason != nil {
		a.state.SetInterruptReason(interruptReason)
		if err := a.appendCheckpoint(ctx); err != nil {
			return err
		}
		return ErrInterrupt
	}
	return nil
}

func (a *Agent) executeWithLoopHooks(ctx context.Context, calls []ToolCall, cb *ExecuteCallbacks) []ToolResult {
	results := make([]ToolResult, len(calls))
	cfg := a.Config()

	for i, tc := range calls {
		if cfg.BeforeToolCall != nil {
			if override := cfg.BeforeToolCall(ctx, tc); override != nil && override.Block {
				result := override.Result
				if result == "" {
					result = fmt.Sprintf("tool call blocked: %s", tc.Name)
				}
				var toolErr error
				if override.IsError {
					toolErr = fmt.Errorf("%s", result)
				}
				results[i] = ToolResult{
					ToolCallID: tc.ID,
					ToolName:   tc.Name,
					Result:     result,
					Err:        toolErr,
				}
				if cb != nil && cb.OnStart != nil {
					cb.OnStart(tc)
				}
				if cb != nil && cb.OnEnd != nil {
					cb.OnEnd(results[i])
				}
				continue
			}
		}

		if cb != nil && cb.OnStart != nil {
			cb.OnStart(tc)
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					results[i] = ToolResult{
						ToolCallID: tc.ID,
						ToolName:   tc.Name,
						Result:     fmt.Sprintf("panic: %v", r),
						Err:        fmt.Errorf("tool panic: %v", r),
					}
				}
			}()
			results[i] = a.executor.Execute(ctx, tc, a.state)
		}()
		if cb != nil && cb.OnEnd != nil {
			cb.OnEnd(results[i])
		}

		if cfg.AfterToolCall != nil {
			if modified := cfg.AfterToolCall(ctx, tc, &results[i]); modified != nil {
				results[i] = *modified
			}
		}

		// Stop executing subsequent tools on interrupt so unexecuted
		// results are skipped by executeToolCalls.
		if IsInterrupt(results[i].Err) {
			break
		}
	}

	return results
}

func (a *Agent) emit(ctx context.Context, event Event) {
	if info, ok := RunInfoFromContext(ctx); ok {
		copy := info
		copy.Path = append([]string(nil), info.Path...)
		if carrier, ok := event.(interface{ setEventRunInfo(*RunInfo) }); ok {
			carrier.setEventRunInfo(&copy)
		}
	}
	a.eventBus.Emit(event)
}

func (a *Agent) tracer() Tracer {
	if t := a.Config().Tracer; t != nil {
		return t
	}
	return noopTracer{}
}

func (a *Agent) metrics() Metrics {
	if m := a.Config().Metrics; m != nil {
		return m
	}
	return noopMetrics{}
}

func (a *Agent) recordAgentError(ctx context.Context, err error) {
	if err != nil {
		a.metrics().RecordError(ctx, "agent", err)
	}
}
