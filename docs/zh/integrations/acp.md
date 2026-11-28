# ACP 编辑器会话 {#acp-editor-sessions}

ACP 通过标准输入输出传递逐行 JSON-RPC 消息，将编辑器与 Agent 连接起来，并管理会话、工作目录、模型和运行模式。

## 应用需要实现的接口 {#host-interfaces}

应用通过 `AgentFactory` 创建实例，并提供默认模型和模式。实例需要实现 `AgentInstance` 的 `Run`、`Core`、`Model` 和 `Mode` 方法，再将工厂接入会话管理器和服务：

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

示例中的依赖由应用提供和管理。协议默认使用 stdin 和 stdout，调试信息必须写入 stderr 或日志系统，不能混入 stdout。服务退出时会清理会话。

## 可选能力 {#optional-capabilities}

| 接口 | 应用职责 |
| --- | --- |
| `PermissionAware` | 受保护操作前请求权限 |
| `FileSystemAware` | 通过客户端文件系统操作 |
| `Rebuildable` | 模型／模式改变时重建实际运行配置 |
| `ContextPermissionAware` | 等待审批时保留请求取消 |
| `SessionOptionsFactory` | 校验并应用临时宿主 MCP／厂商会话选项 |
| `SessionRestoreFactory` | 恢复真实历史，不把缺失或损坏历史当作新会话 |
| `RichPromptAgent` | 通过 `RunWithMessage(context.Context, agentcore.Message) (string, error)` 处理有序富消息 |
| `PromptCapabilitiesFactory` | 通过 `SupportsPromptContent(string) bool` 明确声明内容类型 |
| `SessionLifecycleFactory` | 根据独立快照创建 fork，删除持久历史 |
| `SessionMetaDeleter` | 通过 `DeleteSessionMeta(string) error` 删除元数据 |
| `SessionSnapshotFactory` | 通过 `SaveAgentSession(context.Context, string, agentcore.StateSnapshot) error` 替换完整历史 |
| `SessionListStore` | 通过 `ListSessionsContext(context.Context, string) ([]SessionMeta, error)` 返回列表/存储错误 |
| `AdditionalDirectoriesFactory` | 通过 `SupportsAdditionalDirectories() bool` 声明并落实额外目录权限 |
| `ThinkingAgent` | 提供 `Effort() string`、`AvailableEfforts() []string` 和 `SetEffortContext(context.Context, string) error` |
| `Authenticator` | 实际处理已声明认证方式，失败明确报错 |

编辑器中可能有尚未保存的内容，因此应根据客户端能力使用 `ACPFileSystem`，不能假设磁盘文件始终是最新版本。未实现 `Rebuildable` / `ContextRebuildable` 时，模型或模式变更明确拒绝，不仅修改元数据。未实现 `PermissionAware` 时，仅声明支持权限机制也不会自动完成授权检查。

## 持久化与认证 {#persistence-and-authentication}

会话元数据与 Agent 历史分别存储。如果重启后需要恢复两者，就需要分别配置持久化。默认的空元数据存储不会保存持久会话。
`session/list` 优先使用 `SessionListStore`，存储错误或取消明确返回，
不以仅活动会话的部分列表掩盖故障。旧 `SessionStore` 仍可使用，但仅返回切片的
方法不能表达错误，持久宿主应实现带错误的接口。

`session/load` / `session/resume` 失败不再静默新建会话；缺失元数据与损坏存储必须
区分。已加载会话的 cwd 变更会明确拒绝；宿主选项改变需要 `SessionRestoreFactory`，
先保存历史，再准备带新连接的替代实例，准备失败保留旧实例。
可通过 `SessionOptionsEqual` 归一化不影响会话的未知客户端元数据。
`SessionOptionsFactory` 收到包含 `mcpServers`、`_meta`、`additionalDirectories`
以及内部 `effort` 选择器的 JSON。MCP 与客户端元数据不持久化，避免保存凭证；
非敏感目录授权与思考强度独立存入 `SessionMeta`。
load/resume **替换**授权，省略额外目录会清空授权，不静默继承；保存的思考强度仍恢复。
HTTP/SSE 能力只在工厂明确支持对应传输时声明。

`session/load` 在回复前回放公开用户/Assistant/工具历史，`session/resume` 不回放；
系统消息与具名内部 DATA 不对外回放；保留原始 ACP Prompt 元数据的用户消息
不会因宿主添加发送者名称而隐藏。空 Prompt 元数据回退至消息的类型化块/文本。
支持标准 `configOptions` /
`session/set_config_option` 与完整配置更新，同时保留旧模型/模式方法。
`ThinkingAgent` 增加标准 `thought_level` 选项，模型切换清除不再支持的值。
会话设置要求存在的绝对目录，实际权限由宿主落实。

持久 load/resume 仅在真实元数据存储与 `SessionRestoreFactory` 齐备时声明；
fork/close 还需 `SessionLifecycleFactory`，delete 还需 `SessionMetaDeleter`。
fork 深拷贝消息、元数据和中断信息，保留模型/模式/强度，仅采用新请求的目录与 MCP。
不会执行模型或重放工具。工厂签名：

```go
ForkAgentWithOptions(context.Context, string, string, string, string, json.RawMessage, agentcore.StateSnapshot) (AgentInstance, error)
DeleteAgentSession(context.Context, string) error
```

close 先取消并等待 Prompt，再保存历史、元数据，成功后释放实例。
delete 先取消并等待，删除历史、释放实例，再删除元数据；
错误明确返回，历史已删除但元数据删除失败可重试。缺失 close/delete 幂等。
fork 持久化错误包含新分配的会话 ID，供宿主核对；提交结果不明确时，
SDK 不自动删除可能已经提交的 fork 历史。
close、选项变化后的重连、fork 与清理优先使用 `SessionSnapshotFactory`，
必须原子替换**完整快照**，不能向已有历史追加整个快照。
核心存储采用追加语义的宿主必须实现此接口；旧嵌入默认回退至 `Agent.SaveState`。

富输入保留有序文本、PNG/JPEG/GIF/WebP 原生 base64 图像、提供的文本/JSON/XML
资源（含 UTF-8 blob）、图像资源和资源链接。`Agent.RunWithMessage` 通过普通
生命周期仅接纳一条用户消息，保留块与元数据。URI 引用（含文件图像引用）
**不自动读取**；Provider 归一化将文本资源和引用转为文本，图像保持原生。
音频、不支持的二进制 MIME（包括 PDF）及格式错误明确拒绝，不生成附件占位文本。
声明图像/嵌入上下文能力的宿主必须实现 `RichPromptAgent`。
文本 audience 注解保留于原始 ACP 载荷，回放不丢失。
仅给用户的文本不进入模型转换及压缩转录；仅给 Assistant 的文本仍作为模型上下文，
但不进入 `UserInputText` 或生命周期任务身份；共享/未注解文本保持正常输入。
恢复时会重新落实旧 ACP 元数据中保留的注解。
只有展示文本、没有模型可见内容的 Prompt 在执行前明确拒绝。

核心工具结果消息记录 `ToolOutcome`（`completed`、`failed`、`cancelled`）
及错误详情。ACP 将失败/取消结果回放为 `failed`，快照/fork/重启均保留；
记录了非法终态时 load 明确失败。没有终态的旧记录保留原有回放行为，
不从工具输出文本猜测状态。

执行失败返回含已观察用量的 JSON-RPC 错误，取消返回 `stopReason: cancelled`，
输出上限返回 `max_tokens`。Prompt 用量遵循 ACP 的回合结束用量草案，是本次累计值，
`_meta.covo.usageByModel` 可选保留模型归属；cache 明细目前放在扩展元数据而非根字段。
配置了正数上下文窗口时，在会话创建/恢复/fork、配置切换与 Prompt 结束
（含失败/取消）后发送标准 `usage_update` 的 `used` / `size`。
`used` 估算当前请求投影及已选择工具 Schema，不混用回合/生命周期累计消耗；
宿主可实现 `ContextUsageProvider` 复用自身请求预检。
`_meta["io.covoyage/contextUsage"].estimated` 明确标记估算；窗口未知时不发送，
估算失败记录日志，不虚构成本。`ObservedUsageEvent` 仍记录每次实际调用及失败响应的已观察用量。

ACP 文本/思考 delta 在模型结束前实时发布，非流式已接纳输出作为去重后的后备。
失败或被拒绝的尝试可能留下部分可见文字，随后明确报错或输出重试结果；
标准 ACP 没有 reset/撤回操作，不发送私有尝试 ID 或撤回扩展。
工具帧和单次审批保留调用 ID，未提供的授权选项拒绝。
服务退出先取消并等待活动 Prompt，再清理会话。

公开消息块携带稳定 `messageId`：同一用户 Prompt 共用 ID，助手文本沿用落盘响应 ID，
不同思考段使用派生 ID。重启/fork 保留 ID；旧记录在恢复/回放时生成确定性 ID。
持久化 Hook 不得修改已经分配的 ID。
工具结果在 `rawOutput` 外提供标准 `content` 数组，含原生图片；
实时终态来自输出处理/offload 并写入会话状态后的 `ToolResultAcceptedEvent`，
与回放展示一致。已知文件/命令工具及审批预览携带绝对路径 `locations`。
展示不读取文件、不授予权限，不把未知工具或远程 URI 臆造为本地路径。
工具结果可携带仅展示的 `Message.ToolDiffs`，接纳后转换为标准
`{type:"diff", path, oldText, newText}` 内容，持久化后原样回放。
创建的 `oldText` 为 null，删除的 `newText` 必须为空字符串。
`ToolDiffCarrier` 以原始 JSON 独立于文本中间件传递快照，
`ToolResultUnwrapper` 保留原结果类型。原生 edit 复用修改时的完整原文/结果，
不额外读取文件，保留 BOM 和换行；二进制内容省略并记录警告。
其他修改工具需自行提供已确认快照。diff 不进入模型转换/变换，不扩充工具文本/offload。

可选 `PlannedPermissionAware` 在 `session/request_permission` 中携带标准拟议 `diff`。
宿主先检查路径/工具策略，再通过 `DeferToolMutationApprovalForContext` 为本次工具调用
绑定单次请求。修改工具在只读规划之后、任何文件系统副作用之前调用
`ApproveToolMutation`，请求器必须在获准后独立复验规划时的版本。
原生 edit 将精确前后字节同时用于预览和已完成输出，其他修改工具提供自身规划。
`DecodeFileDiffs` 校验共用 JSON 契约，非法预览在请求前失败。
旧权限接口保持原有审批时机。预览只暂存于本次调用，不落盘、不进入模型，也不授予额外文件权限。

可选 `CommandAgent` 提供可执行命令列表和分发器。创建、恢复/resume、fork 及配置更新
刷新 `available_commands_update`；空列表清除旧命令，输入提示使用标准 `input.hint`。
仅分发已声明的斜杠命令，未知名称仍为普通 Prompt。识别使用 `Message.UserInputText`，
不把 assistant-only 或仅展示文本当成命令。已识别命令拒绝附件及额外的 assistant-only
上下文，不回显/写入普通任务消息，保留 Prompt 槽的取消机制。
服务端在移除监听器和响应前排空命令事件。

压缩通知要求客户端明确声明非 null 的 `clientCapabilities.session.compaction: {}`。
协商后的 `compaction_update` 携带稳定 `compactionId` 及 `in_progress` / `completed` /
`failed` / `cancelled` 状态；开始时省略 `summary`，终态为文本块或 `null`，
仅失败携带错误。普通客户端收到标准 `session_info_update`，附可选、
平台无关的 `io.covoyage/compaction` 元数据。
核心手动/自动压缩对每次已开始的操作发送唯一终态，包含准备阶段的无操作及准备/存储错误。
独立 `CompactionFailedEvent` 保持 `CompactionEndEvent` 仅代表成功的既有语义。
持久提交后的取消仍安装快照并报告成功。生成的 system 摘要在持久化前携带独立克隆的
`CompactionRecord`；load 校验并回放原 ID 的完成记录。
内部类型化摘要/确认消息不作为普通聊天块展示；失败、取消和未生成摘要的无操作
不伪造持久记录。暂不声明摘要流式输出，模型切换的独立候选压缩不参与这组生命周期。

`FormElicitationAware` 接收当前连接绑定的询问回调，参数为问题及原始 JSON Schema。
服务端绑定活动 `sessionId` 和执行器提供的 `toolCallId`，不信任客户端身份元数据。
仅明确声明非 null 的 `clientCapabilities.elicitation.form: {}` 才启用；
空 elicitation 对象或仅 URL 能力不代表支持表单。
`elicitation/create` 必须包含 `mode: "form"`。扁平基本类型/枚举 Schema 和回答均校验，
涵盖必填字段、具名选项、字符串/数字/数组边界及重复多选；不支持的约束明确拒绝，
不静默忽略。接受时缺失/null 的 content 等价于空对象，非接受状态的 content 忽略。
疑似凭据的字段、选项及问题保守拒绝，即使没有表单能力也不降级；
不会自动将本地敏感表单转换为 URL 流程。没有表单能力时返回带 `ElicitationUnavailable()`
的错误，宿主可据此使用有意声明的非敏感默认值。非法回答、客户端错误、断开连接和取消
均返回错误，不冒充有效答案。等待不添加超出调用方 Prompt/工具上下文的额外计时器；
请求仅消费一次，隔离于当前连接，取消后移除。表单输入不代表工具授权或真人检查点。

`URLElicitationAware` 接收当前连接绑定的请求、完成和放弃回调。
请求参数为 `(context, message, url)`，返回原始 JSON：`action`，以及仅接受时提供的
不透明 `elicitationId` 完成句柄。必须单独协商非 null 的
`clientCapabilities.elicitation.url: {}`。线上请求包含 `mode: "url"`、`url`、
自动生成的唯一 `elicitationId` 和原会话/工具作用域，不发送表单 Schema。
接受的 content 只能缺失/null，非接受的 content 丢弃；同意导航不产生完成通知。

仅可信外部流程所有者在验证发起与完成交互的认证用户一致后，才可调用完成回调。
必须提供不含凭据、个人数据或预授权访问的公开流程 URL。SDK 拒绝 userinfo、fragment、
常见敏感查询字段、控制字符及非 HTTPS URL（回环开发地址除外）；这些检查不能替代
服务端验证不透明 URL 和用户身份。客户端须展示完整 URL，征得同意后在模型无法访问
的安全上下文打开。SDK 不打开/预取网页，也不接收外部凭据。
完成仅向原连接发送带原 `elicitationId` 的 `elicitation/complete`，保持原会话/Agent
所有权边界。放弃仅清理状态、不宣布完成。取消、断开连接和运行时替换使旧流程失效；
正常 Prompt 结束后仍可收到真正完成。每个连接最多保留 64 个未完成交互。
URL、句柄和带外交互数据不加入模型/会话历史。

终端认证仅对声明 `auth.terminal` 的客户端提供，否则降级为普通认证方式。
`AuthProvider` 仅提供认证方式信息；未提供实际 `Authenticator` 或未知认证方式不会伪造成功。未知通知忽略，不生成 JSON-RPC 响应。这些接口不能代替网络访问控制或沙箱。应用需要保护进程启动、工作目录、客户端能力和工具执行。取消请求应传递给正在运行的 Agent，工具也需要响应取消。

见 [ACP API](https://pkg.go.dev/github.com/covoyage/covonaut/acp) 与[生命周期](../guide/execution)。