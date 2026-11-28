package acp

import (
	"encoding/json"
	"fmt"
)

const ProtocolVersion = 1

type JSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type JSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}

type JSONRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *JSONRPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("acp error %d: %s", e.Code, e.Message)
}

type JSONRPCNotification struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type Implementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type ClientCapabilities struct {
	FS          *FileSystemCapability      `json:"fs,omitempty"`
	Terminal    bool                       `json:"terminal,omitempty"`
	Auth        *AuthCapabilities          `json:"auth,omitempty"`
	Session     *ClientSessionCapabilities `json:"session,omitempty"`
	Elicitation *ElicitationCapabilities   `json:"elicitation,omitempty"`
}

type ElicitationCapabilities struct {
	Form *struct{} `json:"form,omitempty"`
	URL  *struct{} `json:"url,omitempty"`
}

type CreateElicitationParams struct {
	SessionID       string          `json:"sessionId"`
	ToolCallID      string          `json:"toolCallId,omitempty"`
	Mode            string          `json:"mode"`
	Message         string          `json:"message"`
	RequestedSchema json.RawMessage `json:"requestedSchema,omitempty"`
	ElicitationID   string          `json:"elicitationId,omitempty"`
	URL             string          `json:"url,omitempty"`
}

type ElicitationCompleteParams struct {
	ElicitationID string `json:"elicitationId"`
}

type CreateElicitationResult struct {
	Action  string          `json:"action"`
	Content json.RawMessage `json:"content,omitempty"`
}

type ClientSessionCapabilities struct {
	Compaction *struct{} `json:"compaction,omitempty"`
}

type AuthCapabilities struct {
	Terminal bool `json:"terminal,omitempty"`
}

type FileSystemCapability struct {
	ReadTextFile  bool `json:"readTextFile,omitempty"`
	WriteTextFile bool `json:"writeTextFile,omitempty"`
}

type AgentCapabilities struct {
	LoadSession         bool                 `json:"loadSession,omitempty"`
	PromptCapabilities  *PromptCapabilities  `json:"promptCapabilities,omitempty"`
	SessionCapabilities *SessionCapabilities `json:"sessionCapabilities,omitempty"`
	MCPCapabilities     *MCPCapabilities     `json:"mcpCapabilities,omitempty"`
}

type MCPCapabilities struct {
	HTTP bool `json:"http,omitempty"`
	SSE  bool `json:"sse,omitempty"`
}

type PromptCapabilities struct {
	Image           bool `json:"image,omitempty"`
	Audio           bool `json:"audio,omitempty"`
	EmbeddedContext bool `json:"embeddedContext,omitempty"`
}

type SessionCapabilities struct {
	Fork                  *SessionForkCapabilities                  `json:"fork,omitempty"`
	List                  *SessionListCapabilities                  `json:"list,omitempty"`
	Resume                *SessionResumeCapabilities                `json:"resume,omitempty"`
	Close                 *SessionCloseCapabilities                 `json:"close,omitempty"`
	Delete                *SessionDeleteCapabilities                `json:"delete,omitempty"`
	AdditionalDirectories *SessionAdditionalDirectoriesCapabilities `json:"additionalDirectories,omitempty"`
}

type SessionForkCapabilities struct{}
type SessionListCapabilities struct{}
type SessionResumeCapabilities struct{}
type SessionCloseCapabilities struct{}
type SessionDeleteCapabilities struct{}
type SessionAdditionalDirectoriesCapabilities struct{}

type AuthMethodAgent struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type TerminalAuthMethod struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Type        string   `json:"type"`
	Args        []string `json:"args,omitempty"`
}

type InitializeParams struct {
	ProtocolVersion    int                 `json:"protocolVersion,omitempty"`
	ClientCapabilities *ClientCapabilities `json:"clientCapabilities,omitempty"`
	ClientInfo         *Implementation     `json:"clientInfo,omitempty"`
}

type InitializeResult struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities"`
	AuthMethods       []any             `json:"authMethods,omitempty"`
	AgentInfo         *Implementation   `json:"agentInfo,omitempty"`
	Meta              map[string]any    `json:"_meta,omitempty"`
}

type AuthenticateParams struct {
	MethodID string `json:"methodId"`
}

type AuthenticateResult struct{}

type ModelInfo struct {
	ModelID     string `json:"modelId"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type SessionMode struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type SessionModeState struct {
	CurrentModeID  string        `json:"currentModeId"`
	AvailableModes []SessionMode `json:"availableModes"`
}

type SessionModelState struct {
	AvailableModels []ModelInfo `json:"availableModels"`
	CurrentModelID  string      `json:"currentModelId"`
}

type NewSessionParams struct {
	CWD                   string                     `json:"cwd"`
	AdditionalDirectories []string                   `json:"additionalDirectories,omitempty"`
	MCPServers            []any                      `json:"mcpServers,omitempty"`
	Meta                  map[string]json.RawMessage `json:"_meta,omitempty"`
}

type NewSessionResult struct {
	SessionID     string                `json:"sessionId"`
	Models        *SessionModelState    `json:"models,omitempty"`
	Modes         *SessionModeState     `json:"modes,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

type LoadSessionParams struct {
	CWD                   string                     `json:"cwd"`
	AdditionalDirectories []string                   `json:"additionalDirectories,omitempty"`
	SessionID             string                     `json:"sessionId"`
	MCPServers            []any                      `json:"mcpServers,omitempty"`
	Meta                  map[string]json.RawMessage `json:"_meta,omitempty"`
}

type LoadSessionResult struct {
	Models        *SessionModelState    `json:"models,omitempty"`
	Modes         *SessionModeState     `json:"modes,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

type ResumeSessionParams struct {
	CWD                   string                     `json:"cwd"`
	AdditionalDirectories []string                   `json:"additionalDirectories,omitempty"`
	SessionID             string                     `json:"sessionId"`
	MCPServers            []any                      `json:"mcpServers,omitempty"`
	Meta                  map[string]json.RawMessage `json:"_meta,omitempty"`
}

type ResumeSessionResult struct {
	SessionID     string                `json:"sessionId"`
	Models        *SessionModelState    `json:"models,omitempty"`
	Modes         *SessionModeState     `json:"modes,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

type ForkSessionParams struct {
	CWD                   string                     `json:"cwd"`
	SessionID             string                     `json:"sessionId"`
	AdditionalDirectories []string                   `json:"additionalDirectories,omitempty"`
	MCPServers            []any                      `json:"mcpServers,omitempty"`
	Meta                  map[string]json.RawMessage `json:"_meta,omitempty"`
}

type ForkSessionResult struct {
	SessionID     string                `json:"sessionId"`
	Models        *SessionModelState    `json:"models,omitempty"`
	Modes         *SessionModeState     `json:"modes,omitempty"`
	ConfigOptions []SessionConfigOption `json:"configOptions,omitempty"`
}

type CloseSessionParams struct {
	SessionID string `json:"sessionId"`
}
type DeleteSessionParams = CloseSessionParams
type CloseSessionResult struct{}
type DeleteSessionResult struct{}

type ListSessionsParams struct {
	Cursor string `json:"cursor,omitempty"`
	CWD    string `json:"cwd,omitempty"`
}

type SessionInfo struct {
	SessionID             string   `json:"sessionId"`
	CWD                   string   `json:"cwd"`
	Title                 string   `json:"title,omitempty"`
	UpdatedAt             string   `json:"updatedAt,omitempty"`
	AdditionalDirectories []string `json:"additionalDirectories,omitempty"`
}

type ListSessionsResult struct {
	Sessions   []SessionInfo `json:"sessions"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

type TextContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type ImageContentBlock struct {
	Type     string `json:"type"`
	Data     string `json:"data,omitempty"`
	URI      string `json:"uri,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

type PromptResponse struct {
	StopReason string         `json:"stopReason"`
	Usage      *Usage         `json:"usage,omitempty"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type Usage struct {
	InputTokens   int            `json:"inputTokens"`
	OutputTokens  int            `json:"outputTokens"`
	TotalTokens   int            `json:"totalTokens"`
	ThoughtTokens int            `json:"thoughtTokens,omitempty"`
	Meta          map[string]any `json:"_meta,omitempty"`
}

type SessionConfigValue struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type SessionConfigOption struct {
	ID           string               `json:"id"`
	Name         string               `json:"name"`
	Category     string               `json:"category"`
	Type         string               `json:"type"`
	CurrentValue string               `json:"currentValue"`
	Options      []SessionConfigValue `json:"options"`
}

type SetSessionConfigParams struct {
	SessionID string          `json:"sessionId"`
	ConfigID  string          `json:"configId"`
	Value     json.RawMessage `json:"value"`
}

type CancelParams struct {
	SessionID string `json:"sessionId"`
}

type SetSessionModeParams struct {
	SessionID string `json:"sessionId"`
	ModeID    string `json:"modeId"`
}

type SetSessionModelParams struct {
	SessionID string `json:"sessionId"`
	ModelID   string `json:"modelId"`
}

// SessionNotification is the params object for a "session/update" notification.
type SessionNotification struct {
	SessionID string        `json:"sessionId"`
	Update    SessionUpdate `json:"update"`
}

// SessionUpdate is the discriminated update payload, keyed by "sessionUpdate".
// Variants: user_message_chunk, agent_message_chunk, agent_thought_chunk,
// tool_call, tool_call_update, plan, available_commands_update,
// current_mode_update, usage_update.
type SessionUpdate struct {
	SessionUpdate string         `json:"sessionUpdate"`
	Meta          map[string]any `json:"_meta,omitempty"`

	// *_message_chunk / agent_thought_chunk
	MessageID string `json:"messageId,omitempty"`
	Content   any    `json:"content,omitempty"`

	// tool_call / tool_call_update
	ToolCallID string             `json:"toolCallId,omitempty"`
	Locations  []ToolCallLocation `json:"locations,omitempty"`
	Title      string             `json:"title,omitempty"`
	Kind       string             `json:"kind,omitempty"`
	Status     string             `json:"status,omitempty"`
	RawInput   any                `json:"rawInput,omitempty"`
	RawOutput  any                `json:"rawOutput,omitempty"`

	// plan
	Entries []PlanEntry `json:"entries,omitempty"`

	// available_commands_update
	AvailableCommands []AvailableCommand `json:"availableCommands,omitempty"`

	// current_mode_update
	CurrentModeID string `json:"currentModeId,omitempty"`

	// usage_update
	Used         *int64              `json:"used,omitempty"`
	Size         *int64              `json:"size,omitempty"`
	CompactionID string              `json:"compactionId,omitempty"`
	Summary      *[]TextContentBlock `json:"summary,omitempty"`
	Error        string              `json:"error,omitempty"`
}

type PlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority"`
	Status   string `json:"status"`
}

type ToolCallLocation struct {
	Path string `json:"path"`
	Line *int   `json:"line,omitempty"`
}

type ToolCallContent struct {
	Type    string  `json:"type"`
	Content any     `json:"content,omitempty"`
	Path    string  `json:"path,omitempty"`
	OldText *string `json:"-"`
	NewText *string `json:"-"`
}

func (content ToolCallContent) MarshalJSON() ([]byte, error) {
	if content.Type == "diff" {
		return json.Marshal(struct {
			Type    string  `json:"type"`
			Path    string  `json:"path"`
			OldText *string `json:"oldText"`
			NewText *string `json:"newText"`
		}{Type: content.Type, Path: content.Path, OldText: content.OldText, NewText: content.NewText})
	}
	type plain ToolCallContent
	return json.Marshal(plain(content))
}

func (content *ToolCallContent) UnmarshalJSON(raw []byte) error {
	var value struct {
		Type    string  `json:"type"`
		Content any     `json:"content"`
		Path    string  `json:"path"`
		OldText *string `json:"oldText"`
		NewText *string `json:"newText"`
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	*content = ToolCallContent{Type: value.Type, Content: value.Content, Path: value.Path, OldText: value.OldText, NewText: value.NewText}
	return nil
}

type AvailableCommand struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Input       *AvailableCommandInput `json:"input,omitempty"`
	// Deprecated: use Input.
	InputHint string `json:"-"`
}

type AvailableCommandInput struct {
	Hint string `json:"hint"`
}

func (command AvailableCommand) MarshalJSON() ([]byte, error) {
	type plain AvailableCommand
	if command.Input == nil && command.InputHint != "" {
		command.Input = &AvailableCommandInput{Hint: command.InputHint}
	}
	return json.Marshal(plain(command))
}

// --- Permission (agent -> client request: "session/request_permission") ---

type RequestPermissionParams struct {
	SessionID string             `json:"sessionId"`
	ToolCall  PermissionToolCall `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}

type PermissionToolCall struct {
	ToolCallID string             `json:"toolCallId"`
	Title      string             `json:"title"`
	Kind       string             `json:"kind,omitempty"`
	Status     string             `json:"status,omitempty"`
	RawInput   any                `json:"rawInput,omitempty"`
	Locations  []ToolCallLocation `json:"locations,omitempty"`
	Content    []ToolCallContent  `json:"content,omitempty"`
}

// PermissionOption.Kind is one of: allow_once, allow_always, reject_once,
// reject_always.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type RequestPermissionResult struct {
	Outcome PermissionOutcome `json:"outcome"`
}

// PermissionOutcome.Outcome is "selected" or "cancelled".
type PermissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}
