# ACP Editor Sessions

The `acp` package implements a session-oriented JSON-RPC server over line-delimited
stdio. Use it to connect an editor/client to agent instances with explicit
session, working-directory, model, and mode boundaries.

## Host Interfaces

Implement `AgentFactory` to create an `AgentInstance` for a session and report
default models/modes. An instance exposes `Run`, `Core`, `Model`, and `Mode`.
Then compose the manager and server:

```go
manager := acp.NewSessionManager(acp.SessionManagerConfig{
    AgentFactory: factory,
    SessionStore: metadataStore,
    HomeDir: stateDirectory,
})
protocolServer := acp.NewServer(acp.ServerConfig{
    SessionManager: manager,
    AgentInfo: acp.AgentInfo{Name: "my-agent", Version: "1.0.0"},
})
if err := protocolServer.Run(ctx); err != nil {
    return err
}
```

`factory`, `metadataStore`, and `stateDirectory` are host-owned dependencies.
Default I/O is stdin/stdout. Never write debug text to protocol stdout: use
stderr or the configured logger. The server cleans up sessions when it exits.

## Optional Capabilities

| Interface | Application responsibility |
| --- | --- |
| `PermissionAware` | Consult the supplied permission requester before protected tools |
| `FileSystemAware` | Route file operations through the client's filesystem |
| `Rebuildable` | Rebuild actual runtime configuration when model/mode changes |
| `ContextPermissionAware` | Preserve request cancellation while waiting for permission |
| `SessionOptionsFactory` | Validate and apply ephemeral host MCP/vendor session options |
| `SessionRestoreFactory` | Restore actual conversation history, refusing missing/corrupt history |
| `RichPromptAgent` | Run an ordered `agentcore.Message` via `RunWithMessage(context.Context, agentcore.Message) (string, error)` |
| `PromptCapabilitiesFactory` | Explicitly declare supported prompt types using `SupportsPromptContent(string) bool` |
| `SessionLifecycleFactory` | Fork a supplied snapshot into a new owned instance; delete durable agent history |
| `SessionMetaDeleter` | Remove metadata with `DeleteSessionMeta(string) error` |
| `SessionSnapshotFactory` | Replace durable history with `SaveAgentSession(context.Context, string, agentcore.StateSnapshot) error` |
| `SessionListStore` | Return list/storage failures via `ListSessionsContext(context.Context, string) ([]SessionMeta, error)` |
| `AdditionalDirectoriesFactory` | Declare `SupportsAdditionalDirectories() bool` and enforce supplied directory grants |
| `ThinkingAgent` | Expose `Effort() string`, `AvailableEfforts() []string`, and `SetEffortContext(context.Context, string) error` |
| `Authenticator` | Complete an advertised authentication method or return an explicit error |

Editor-backed files can include unsaved buffers that do not exist on disk.
Route through `ACPFileSystem` where advertised rather than assuming direct disk
reads show the editor's current content.

Without `Rebuildable` or `ContextRebuildable`, changing model/mode is rejected
rather than updating metadata without changing the runtime. Without `PermissionAware`, merely
advertising a permission request mechanism does not enforce tool authorization.

## Persistence and Authentication

ACP session metadata and agent conversation state are different stores. Configure
both if restart recovery needs both. A default/no-op metadata store is not a
durable conversation history.
`session/list` prefers `SessionListStore` and returns storage/cancellation errors
without returning a partial list of active sessions. Legacy `SessionStore`
implementations still work, but their slice-only method cannot convey errors;
durable hosts should implement the error-capable interface.

`session/load` and `session/resume` never create replacement sessions on failure.
Stores should return `ErrSessionNotFound` (or `os.ErrNotExist`) only for missing
metadata, not damaged storage. A changed cwd is rejected rather than silently
changing metadata without rebuilding. Changed session options require a
`SessionRestoreFactory`: history is saved, a replacement is prepared with new
connections, and the old instance remains if preparation fails.
`SessionOptionsEqual` may normalize irrelevant/unknown client metadata.
Session options are passed as JSON containing `mcpServers`, `_meta`,
`additionalDirectories`, and an internal `effort` selector. MCP connections and
client metadata are never saved in `SessionMeta`; reconnect them on resume.
Nonsecret directory grants and effort are persisted as dedicated metadata fields.
Load/resume deliberately **replace** grants: omitted `additionalDirectories`
resets them, rather than inheriting persisted access. Saved effort is restored
independently. HTTP/SSE capabilities are
advertised only when the factory explicitly supports their transport.

`session/load` replays public user/assistant/tool history before replying;
`session/resume` does not replay. System messages and named internal DATA are
excluded; a host-assigned name does not hide a user message that retains its
original ACP prompt metadata. Empty stored prompt metadata falls back to typed
message blocks/content. `configOptions` and `session/set_config_option` provide standard
model/mode selectors in addition to legacy methods; `ThinkingAgent` adds the
standard `thought_level` category. Updates contain the complete option list;
switching models clears an effort no longer supported by the runtime.
Setup requires absolute, existing directories, with host permission enforcement.

Capabilities are opt-in: durable load/resume requires a real metadata store and
`SessionRestoreFactory`; fork/close require a real store and
`SessionLifecycleFactory`; delete additionally requires `SessionMetaDeleter`.
Fork deep-copies messages, metadata and interrupt state, carries model/mode/effort,
and uses only newly supplied grants/MCP connections. It never executes a model
or replays tools. The lifecycle factory signatures are:

```go
ForkAgentWithOptions(context.Context, string, string, string, string, json.RawMessage, agentcore.StateSnapshot) (AgentInstance, error)
DeleteAgentSession(context.Context, string) error
```

Close cancels and joins the prompt, saves history then metadata, and releases the
runtime only on success. Delete cancels and joins, deletes history, releases the
runtime, then deletes metadata. Failures are explicit; metadata deletion can be
retried if history is already gone. Missing close/delete is idempotent.

Close, changed-options reconnect, fork and cleanup use `SessionSnapshotFactory`
when implemented. This operation replaces a **full snapshot** atomically; it must
not append the snapshot to existing history. Hosts with append-oriented core
stores must supply it. Legacy embeddings fall back to `Agent.SaveState`.

Fork persistence failures include the newly allocated ID for reconciliation.
The SDK never deletes potentially committed fork history automatically after
an ambiguous persistence error.

Rich prompts retain ordered text, native base64 PNG/JPEG/GIF/WebP images, supplied
text/JSON/XML resources (including UTF-8 blobs), image resources, and resource
links for history/replay. `Agent.RunWithMessage` admits exactly one user message
through the ordinary run lifecycle, preserving blocks and metadata. Reference
URIs, including file image references, are **not read automatically**. Provider
normalization converts supplied text/resources and references to text, while
keeping images native. Audio, unsupported binary MIME types (including PDF), and
malformed blocks are rejected explicitly, never replaced by attachment placeholders.
Hosts declaring image/embedded-context support must implement `RichPromptAgent`.
Text audience annotations remain in the original ACP payload for replay.
User-only text is excluded from model conversion and compaction transcripts;
assistant-only text remains model context but is excluded from `UserInputText`
and lifecycle task identity. Shared/unannotated text remains normal input.
Annotations retained in older ACP metadata are reapplied during restoration.
Display-only prompts with no model-visible content are rejected before execution.

Core tool-result messages record `ToolOutcome` (`completed`, `failed` or
`cancelled`) with error detail. ACP replays failed/cancelled outcomes as `failed`,
including after snapshot/fork/restart. Invalid recorded outcomes fail load
explicitly. Legacy rows lacking an outcome retain their prior replay behavior;
the SDK does not guess status from tool output text.

Run errors produce JSON-RPC errors with observed usage in error data;
cancellation produces `stopReason: cancelled`, and output limits produce
`max_tokens`. Prompt usage follows ACP's draft end-turn shape and is cumulative
within that prompt, not lifetime totals.
`_meta.covo.usageByModel` optionally retains model attribution. Cache counters are
currently carried in extension metadata rather than root token fields.
When a positive context window is configured, `usage_update` reports `used` and
`size` after session setup/restore/fork, configuration changes and prompts
(including failure/cancellation). `used` estimates the current projected request
and selected tool schemas, not accumulated turn/lifetime tokens. Hosts can
implement `ContextUsageProvider` to reuse their own request preflight.
`_meta["io.covoyage/contextUsage"].estimated` marks the estimate; unknown windows
omit the notification, estimation failures are logged, and no cost is invented.
`ObservedUsageEvent` covers actual core provider invocations, including rejected
output and observed failed responses.

ACP text/thinking deltas are published live, before model completion; accepted
output is a deduplicated fallback for nonstreaming providers. Failed/rejected
attempts can therefore leave visible partial output, followed by an explicit
error or later retry output: standard ACP has no reset/retraction operation.
No private attempt-ID/reset extension is required or emitted. Tool frames and
single-use permission requests retain actual call IDs; an unoffered grant fails
closed. Server shutdown cancels and joins active prompts before session cleanup.

Public chunks carry stable `messageId`: a user prompt's blocks share one ID;
assistant text shares the persisted response ID, while separate reasoning blocks
have derived IDs. IDs survive restart/fork; legacy rows are assigned deterministic
IDs during restore/replay. Persistence hooks must preserve already assigned IDs.
Tool results use standard `content` arrays, including native images, alongside
`rawOutput`. Live completion comes from `ToolResultAcceptedEvent`, after output
processing/offload and state admission, so replay displays the same settled result.
Known file/shell tools and permission previews include absolute `locations`.
Presentation performs no file reads and grants no access; unknown/remote paths
are not invented as local locations. Tool results may carry presentation-only
`Message.ToolDiffs`, transported as standard `{type:"diff", path, oldText, newText}`
content after admission and persisted for identical replay. Creation uses null
`oldText`; deletion requires empty `newText`. `ToolDiffCarrier` transports raw JSON
snapshots independently of textual middleware; `ToolResultUnwrapper` preserves the
original result type. Native edit captures complete original/final text without
additional reads, preserving BOM and line endings; binary text is omitted with a
warning. Other mutators must supply their own confirmed snapshots. Diffs do not enter
model transforms/conversion or expand tool text/offload.

Optional `PlannedPermissionAware` carries standard proposed `diff` content in
`session/request_permission`. Hosts opt in after path/tool policy checks, binding
one invocation-local `DeferToolMutationApprovalForContext` requester. Mutators call
`ApproveToolMutation` after read-only planning and before any filesystem effects;
the requester must independently revalidate planned versions after approval.
Native edit reuses its exact original/final bytes for both preview and committed
output. Other mutators provide their own plans. `DecodeFileDiffs` validates the
shared raw JSON contract; malformed previews fail before asking. Legacy permission
interfaces keep their existing timing. Preview is transient, not persisted or
sent to the model, and grants no additional filesystem access.

`CommandAgent` optionally supplies an executable command catalog and dispatcher.
Setup, restore/resume, fork, and config updates refresh `available_commands_update`;
an empty catalog clears stale commands. Input hints use standard `input.hint`.
Only advertised slash names are dispatched; unknown names remain ordinary prompts.
Command selection uses `Message.UserInputText`, not assistant-only or display-only
text. Recognized commands reject attachments and extra assistant-only context,
do not echo/admit a normal task message, and retain prompt-slot cancellation.
The server drains command events before removing listeners and responding.

Compaction notifications require explicit non-null
`clientCapabilities.session.compaction: {}`. Negotiated `compaction_update` frames
carry stable `compactionId` and `in_progress` / `completed` / `failed` / `cancelled`
status; starts omit `summary`, terminals contain text blocks or `null`, and only
failure carries an error. Ordinary clients receive `session_info_update` with
optional neutral `io.covoyage/compaction` metadata instead.
Core manual/automatic compaction emits one terminal event for every started
operation, including prepared no-ops and preparation/storage errors. Separate
`CompactionFailedEvent` preserves `CompactionEndEvent`'s successful-only meaning.
Cancellation after durable commit still installs the snapshot and reports success.
Generated system summaries contain cloned `CompactionRecord` metadata before
persistence; load validates and replays the completed record with its original ID.
Internal typed summary messages/acknowledgements are not ordinary chat chunks.
Failures, cancellation and no-summary no-ops have no fabricated durable record.
There is no summary-streaming advertisement; detached transition preparation
does not participate in this compaction lifecycle.

`FormElicitationAware` accepts a connection-bound requester using a message and
raw JSON schema. The server supplies the active `sessionId` and executor-owned
`toolCallId`, never client-supplied identity metadata. Explicit non-null
`clientCapabilities.elicitation.form: {}` is required; an empty elicitation
object or URL-only support does not enable form requests.
`elicitation/create` always specifies `mode: "form"`. Flat primitive/enum schemas
and submitted answers are checked, including required fields, labeled choices,
string/number/array bounds and duplicate multi-selection. Unsupported constraints
are rejected, not silently ignored. Missing/null accepted content is equivalent
to an empty object; non-accept content is ignored.
Credential-like fields, choices and questions are conservatively rejected even
when forms are unavailable. Sensitive local forms are not automatically converted
to URL workflows.
Unsupported form capability returns an error with `ElicitationUnavailable()`,
so hosts can apply intentional non-sensitive defaults. Invalid answers, client
errors, disconnects and cancellation are ordinary errors, not successful answers.
The wait has no extra timer beyond its caller's prompt/tool context. Requests
are consumed once, isolated to the server connection and removed on cancellation.
Form input is not tool authorization or a fresh-human checkpoint.

`URLElicitationAware` receives connection-bound request, completion and abandonment
callbacks. The requester takes `(context, message, url)` and returns raw JSON with
`action` and, only on accept, an opaque `elicitationId` completion handle. Explicit
non-null `clientCapabilities.elicitation.url: {}` is required independently of
form support. The wire request includes `mode: "url"`, `url`, an automatically
allocated unique `elicitationId`, and the original session/tool scope; no form
schema is sent. Accepted content must be omitted/null, and non-accept content is
discarded. Consent never emits completion.

Only the trusted external flow owner may invoke completion after verifying that
the initiating and completing authenticated users match. It must provide a public
workflow URL containing no credentials, personal data or preauthenticated access.
The SDK rejects userinfo, fragments, common sensitive query fields, control
characters and non-HTTPS URLs except loopback development; these checks do not
replace the service's verification of opaque URLs or users. Clients must show the
full URL and obtain consent before opening it in a context inaccessible to models.
The SDK never opens/prefetches pages or accepts external credentials.
Completion emits only `elicitation/complete` with the original `elicitationId`,
on the original connection and session/agent ownership boundary. Abandonment
removes state without announcing completion. Cancellation, disconnect and
replacement invalidate old flows; accepted flows can complete after a normal
prompt ends. At most 64 outstanding flows are retained per connection.
No URLs, handles or out-of-band data are added to model/session history.

Terminal authentication is advertised only to clients with `auth.terminal`;
otherwise it is downgraded to an ordinary authentication method.
`AuthProvider` supplies authentication method information. It is not by itself a
successful authentication handler: unknown methods are rejected, and an
advertisement without an `Authenticator` cannot fabricate success. Unknown
notifications are ignored without a JSON-RPC response. It is not a network
gateway or sandbox. Protect process launch, working directories, client
capabilities, and tool execution in the host. Cancellation should propagate to
agent runs and cooperative tools.

See [ACP contracts](https://pkg.go.dev/github.com/covoyage/covonaut/acp) and the
[agent lifecycle](../guide/execution).