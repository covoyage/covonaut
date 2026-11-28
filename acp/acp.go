package acp

import (
	"context"
	"encoding/json"

	"github.com/covoyage/covonaut/agentcore"
)

type AgentInfo struct {
	Name    string
	Version string
}

type AuthProvider interface {
	AuthMethods() []any
}

type Authenticator interface {
	Authenticate(context.Context, string) error
}

type AgentFactory interface {
	CreateAgent(ctx context.Context, sessionID, cwd, model, mode string) (AgentInstance, error)
	DefaultModel() string
	DefaultMode() string
	AvailableModes() []SessionMode
}

// SessionOptionsFactory receives ephemeral, host-owned session configuration.
// Raw options are never written to SessionStore (they may contain credentials).
// Only nonsecret directory grants and the effort selector are retained as metadata.
type SessionOptionsFactory interface {
	CreateAgentWithOptions(ctx context.Context, sessionID, cwd, model, mode string, options json.RawMessage) (AgentInstance, error)
}

type SessionRestoreFactory interface {
	RestoreAgentWithOptions(ctx context.Context, sessionID, cwd, model, mode string, options json.RawMessage) (AgentInstance, error)
}

type RichPromptAgent interface {
	RunWithMessage(context.Context, agentcore.Message) (string, error)
}

type CommandAgent interface {
	AvailableCommands() []AvailableCommand
	RunCommand(context.Context, string, string) error
}

// FormElicitationAware accepts a connection-bound requester. Raw schemas keep
// host adapters independent of protocol type versions.
type FormElicitationAware interface {
	SetFormElicitationRequester(func(context.Context, string, json.RawMessage) (json.RawMessage, error))
}

// URLElicitationAware receives an opaque completion handle with the action.
// The trusted external service must verify the initiating/completing user;
// consent alone is never evidence of completion. Neither callback carries secrets.
type URLElicitationAware interface {
	SetURLElicitationRequester(
		request func(context.Context, string, string) (json.RawMessage, error),
		complete func(context.Context, string) error,
		abandon func(string),
	)
}

type PromptCapabilitiesFactory interface {
	SupportsPromptContent(string) bool
}

type AdditionalDirectoriesFactory interface {
	SupportsAdditionalDirectories() bool
}

type SessionLifecycleFactory interface {
	ForkAgentWithOptions(ctx context.Context, newSessionID, cwd, model, mode string, options json.RawMessage, snapshot agentcore.StateSnapshot) (AgentInstance, error)
	DeleteAgentSession(ctx context.Context, sessionID string) error
}

// SessionSnapshotFactory persists a complete snapshot by replacement, not append.
// Hosts with append-oriented core stores must implement this lifecycle boundary.
type SessionSnapshotFactory interface {
	SaveAgentSession(context.Context, string, agentcore.StateSnapshot) error
}

type ThinkingAgent interface {
	Effort() string
	AvailableEfforts() []string
	SetEffortContext(context.Context, string) error
}

type SessionMetaDeleter interface {
	DeleteSessionMeta(string) error
}

type ContextPermissionAware interface {
	SetPermissionRequesterContext(fn func(context.Context, string, string, any) bool)
}

// PlannedPermissionAware adds mutation-owned previews without filesystem reads.
type PlannedPermissionAware interface {
	SetPlannedPermissionRequesterContext(fn func(context.Context, string, string, any, json.RawMessage) bool)
}

type AgentInstance interface {
	Run(ctx context.Context, input string) (string, error)
	Core() *agentcore.Agent
	Model() string
	Mode() string
}

// PermissionAware is an optional interface an AgentInstance can implement to
// route tool-call authorization to the ACP client (editor). When set, the
// instance consults fn before executing a tool that requires permission; fn
// returns true to allow, false to deny.
type PermissionAware interface {
	SetPermissionRequester(fn func(toolCallID, name string, rawInput any) bool)
}

// ACPFileSystem is the editor-backed filesystem exposed to an agent instance so
// its read/write tools can see unsaved buffers via the ACP client.
type ACPFileSystem interface {
	ReadTextFile(path string) ([]byte, error)
	WriteTextFile(path string, content []byte) error
}

// Rebuildable is an optional interface an AgentInstance can implement to
// support runtime mode/model changes. Without Rebuildable or ContextRebuildable,
// mode/model changes are rejected rather than only updating metadata.
type Rebuildable interface {
	Rebuild(mode, model string) error
}

// ContextRebuildable allows model/mode preparation to stop when the server
// request context is cancelled. Legacy Rebuildable remains supported.
type ContextRebuildable interface {
	RebuildContext(ctx context.Context, mode, model string) error
}

// FileSystemAware is an optional interface an AgentInstance can implement to
// route file reads/writes through the ACP client (editor). Set only when the
// client advertised filesystem capability.
type FileSystemAware interface {
	SetFileSystem(fs ACPFileSystem)
}

type SessionStore interface {
	LoadSessionMeta(sessionID string) (SessionMeta, error)
	SaveSessionMeta(meta SessionMeta) error
	ListSessions(cwd string) []SessionMeta
}

// SessionListStore preserves storage errors at the JSON-RPC list boundary.
type SessionListStore interface {
	ListSessionsContext(context.Context, string) ([]SessionMeta, error)
}

type SessionMeta struct {
	SessionID             string   `json:"session_id"`
	CWD                   string   `json:"cwd"`
	Model                 string   `json:"model"`
	Mode                  string   `json:"mode"`
	Effort                string   `json:"effort,omitempty"`
	AdditionalDirectories []string `json:"additional_directories,omitempty"`
	Title                 string   `json:"title,omitempty"`
	UpdatedAt             string   `json:"updated_at"`
}
