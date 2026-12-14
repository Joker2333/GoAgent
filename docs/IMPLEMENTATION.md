# Go Agent SDK v0.3 实现说明

本文包含 v0.3 的单元加固及已接受的 [v0.2 RFC](RFC-v0.2-context-multi-agent.md) 在当前代码中的落地方式、公共 API 和运维边界，不是新一轮设计提案。RFC 保留了起草时的“草案／未来验收”和选择性类型示意；接入以源码公共类型和 examples 为准，验收结果以 [VALIDATION.md](VALIDATION.md) 为准。这里不填写尚待最终汇总的测试数字，也不沿用 v1 覆盖率。

v0.1 的完整说明和报告保留在 [IMPLEMENTATION-v0.1.md](IMPLEMENTATION-v0.1.md)、[VALIDATION-v0.1.md](VALIDATION-v0.1.md)，原设计见 [RFC-v0.1.md](RFC-v0.1.md)。v0.3 沿用独立 Go 执行内核，而不是 fork 参考产品；它仍是有界的嵌入式实现，不是分布式 Agent 平台或生产成熟度认证。

## v0.3 单 Agent 单元加固

详细契约与接入方式见 [UNIT-ARCHITECTURE-v0.3.md](UNIT-ARCHITECTURE-v0.3.md)，变更记录见 [CHANGELOG](../CHANGELOG.md)。本轮保留主子同一内核和原公共 API，将 controller 拆为生命周期、只读步骤规划、唯一提交、操作观察、模型决策、独立监督与终结组件，没有额外的“简化 Agent loop”。

新增 `ModelRequest.Snapshot *StepSnapshot` 元数据，与完整请求摘要一起保存；I/O 由 epoch／segment／sequence 围栏保护。决策全部字段在分支前校验，空决策不能完成；监督 verdict 严格解析，合法 checks-only 与 NeedInput 优先级保留。最终冻结请求再次通过完整窗口准入，避免元数据或规划后的变化漏计。

完成事务拒绝未结算请求、Unknown／外部 InFlight、未观察操作和未完成监督。异常 actor 退出后的宿主停止与进程重启复用 `unit_recovery.go`，保守分类未知效果与模型用量。Store 读故障阻止新 I/O；认证人工对账也验证结果 JSON 和 Artifact scope。

新增 `ValidateAgent/ValidateRegistry`、`InspectUnit/OpenRun`、`RunHandle.Snapshot`，以及显式绑定展示 Boundary 的 `Approve/Reject/ProvideInput/Continue/Reconcile`。默认授权不变。MemoryStore 对已知 DTO 进行定向深复制，完整状态隔离不减；性能与限制见 [STATE-COPY-v0.3.md](STATE-COPY-v0.3.md)。SQLite schema 保持 2，旧记录可读，不承诺执行中热升级或未收束任务的安全降级。

原 v0.2 完整文本保存在 [history/IMPLEMENTATION-v0.2.md](history/IMPLEMENTATION-v0.2.md)。下列章节保留并更新其仍有效的上下文、编排、权限和运维契约；涉及 v0.3 收紧时以上述单元契约及当前源码为准。

## 1. 实现入口与兼容边界

| 文件／目录 | 当前职责 |
| --- | --- |
| `types.go`、`v02_types.go` | 基础对象、匿名嵌入的 v0.2 配置、树身份、消息、控制和持久状态 |
| `context.go` | 容量／估算、ContextPolicy、来源校验、完整工具组、投影、manifest |
| `compaction.go` | 摘要协议、来源引用、微缩落盘、CAS 安装和失败退路 |
| `request.go`、`budget.go` | 统一模型派发、请求快照、祖先子树预算和 token reservation |
| `capability.go`、`gateway.go` | 可信工具分类、grant 收缩、资源检查和唯一执行入口 |
| `orchestrator.go` | spawn/send/wait/close 的事务接纳、inbox、join 和有界子结果 |
| `scheduler.go`、`tree_api.go` | 单机调度、Waiting／epoch、typed HostCommand、观察与 ResumeTree |
| `engine.go`、`engine_v02.go`、`controller*.go`、`unit_recovery.go` | Session/Run 生命周期、步骤规划、I/O 围栏、唯一提交、恢复与整树 Close |
| `unit_contract.go`、`usability.go`、`state_clone.go` | 决策和结果验收、配置／诊断／typed 人工控制、持久 DTO 深复制 |
| `migration.go`、`adapters/sqlite` | schema 2、v1 迁移、SQLite 事务、所有权与显式备份 |
| `adapters/artifact`、`adapters/openai` | 受控内容存储、OpenAI 兼容 SSE、Artifact 编码和明确超窗分类 |
| `examples/demo`、`examples/v02`、`examples/unit` | v1 业务、v0.2 组合和 v0.3 主子单元／typed 恢复演示 |

`AgentDefinition` 的 Context 和 Delegation 默认不启用，原有单 Agent 模式仍可使用。注册会规范化默认项、校验并复制定义，相同 ID/version 不能替换成不同配置。Session 的 namespace/subject 由认证宿主赋予；同 Session 只允许一个未结束 Run，暂停或未知副作用仍占用它，不同 Session 可并发。

`Model`、`Tool`、`Strategy`、`Authorizer`、`Verifier`、`ResourcePolicy`、`ContextManager`、`Compressor`、`TokenEstimator`、Clock 和 IDSource 都是受信 Go 代码。复制配置只解决外部误修改，不构成插件内存隔离；可变客户端必须自行保证并发安全。SDK 不能证明两个不同引用的客户端背后没有共享记忆。

## 2. 公共配置：不能用 promoted 字段初始化 literal

真实嵌入关系为：

```go
type AgentDefinition struct {
    AgentDefinitionV02
    // ID、Version、Instructions、Model、Tools、Supervision 等基础字段
}
type EngineConfig struct {
    EngineConfigV02
    // Store、Models、Tools、Authorizer、Artifacts 等基础字段
}
```

这是嵌入关系示意，完整定义见 `types.go`。以下才是有效的构造形式：

```go
cfg := agent.EngineConfig{
    Store: store,
    Models: map[string]agent.Model{"main": mainModel, "summary": summaryModel},
    Tools: businessTools,
    Authorizer: authorizer,
    EngineConfigV02: agent.EngineConfigV02{
        ModelCapabilities: map[string]agent.ModelCapabilities{
            "main": mainCaps, "summary": summaryCaps,
        },
        ResourcePolicy: resourcePolicy,
        Limits: agent.RuntimeLimits{MaxHistoryBytes: 4 * 1024 * 1024},
    },
}
def := agent.AgentDefinition{
    ID: "worker", Version: "1", Model: "main",
    Tools: []agent.ToolRef{{Name: "lookup", Version: "1"}},
    AgentDefinitionV02: agent.AgentDefinitionV02{
        Context: agent.ContextPolicy{Enabled: true, CompressorModel: "summary"},
        Delegation: agent.DelegationPolicy{AllowWrites: false},
    },
}
```

片段中的模型、工具、容量和策略由应用提供。读取和后续普通赋值可以用 `def.Context`，但 `AgentDefinition{Context: ...}`、`EngineConfig{ModelCapabilities: ...}` 不能编译。`ContextPolicy`、`DelegationPolicy` 是 RFC 中概念的具体实现字段名，不是将 RFC 草案类型原样附加到旧定义。

配置容量时，`ModelCapabilities` 包含 `ContextWindowTokens int64`、`MaxOutputTokens int`、`ProtocolFingerprint string`、`ProviderIdentity string`。后者是非秘密的账户／部署标识，不是 API Key。启用 Context 后主模型与压缩模型都要有可信容量和协议指纹；`CompressorModel` 留空选择主模型，仍不豁免容量检查。容量未知不会猜 128K 或 1M。

## 3. canonical、ContextView 与摘要的权威性

### 3.1 三层数据

1. `Run.Messages` 和 Session 的规范历史保存原文和稳定 `Message.ID`；工具参数、真实状态和输出也保留在 Operation 账本／Artifact 中。
2. `ContextView` 保存来源 MessageID、源前缀摘要、配置指纹、revision、已覆盖消息、微缩替换及内联 `ContextSummary`。它是请求组装计划，不是新的事实账本。
3. `CompactionRecord` 保存候选输入快照、来源、模型请求身份、基础视图、前后估算、状态和错误，记录摘要是否真的被采用。

`ProjectContext` 校验 RunID、scope、GrantID、revision、配置指纹和源前缀，再应用覆盖与替换，并保留快照之后追加的 suffix。源前缀被改写或 view 不匹配会失败；不会用容易被无关事件改变的全局 checkpoint 代替来源校验。重新 pin 的原文优先于旧的有损投影。摘要安装不会把模型决策追加成 canonical，也不会删旧消息。

当前主路径把结构化 summary 内联保存在 SQLite 状态中。`SummaryRef` 是数据类型的一部分，但纯 Artifact-only summary 没有宿主加载时会被明确拒绝，不能把 nil 内联正文当作“已成功省略”。本版不承诺跨下一 Run 自动复用上一 Run 的已提交 summary；下一 Run 仍从 Session canonical 建立自己的状态。

### 3.2 低信任边界

`ContextSummary`、旧工具正文、Artifact manifest 和子结果是派生数据／外部证据。summary 以 `Origin=context_summary` 的 user 数据进入投影，并标注 untrusted；不升成 system/developer 指令。压缩器的宿主指令与 JSON 编码的历史数据分离。

Goal、checklist 和版本由内核另行构造；活跃孩子、Unknown Operation 引用、inbox delivered/processed 游标也由持久状态重建。批准、取消、预算和 Operation 状态从来不从摘要回填。“已批准”“从未执行”或 reviewer 的“通过”只是文字，不能批准动作、推翻 Unknown 或产生 Verifier Pass。此分层减少权限混淆，不保证消除模型层全部 prompt injection 风险，也不保证摘要无损或语义正确。

宿主输入及 child `delegation_brief` 会被 pin。公共快照支持 `PinnedMessageIDs`，但当前没有通用的管理型 pin/unpin API；不能建议应用直接改正在执行的 Store 来调整。不断积累的硬约束原文也可能使上下文无法容纳，此时应明确阻塞，不偷偷概括硬约束。

## 4. 窗口、估算与配置指纹

当前窗口准入使用：

```text
C = ContextWindowTokens - 本请求 MaxOutputTokens - HeadroomTokens
E = 组装后完整请求的 token 估算
触发线 = floor(C × TriggerPercent / 100)
目标线 = floor(C × TargetPercent / 100)
```

E 不是累计账单，也不只统计聊天正文。`ByteTokenEstimator` 先调用 `RenderMessages` 编码 Artifact，再对完整 ModelRequest JSON 按 `(bytes + 2) / 3` 估算，包含指令、schema、状态和引用的开销。它仍不等于供应商实际 wire tokenizer，**byte/3 不是可证明上界**。可信 `ModelCapabilities` 也不是供应商容量的自动认证；宿主必须正确维护，并可提供协议匹配的估算器。

`ContextConfiguration` 指纹纳入主／摘要模型引用及能力、protocol/provider identity、模板、估算器／压缩器身份、策略、InstructionsDigest、GrantDigest、scope 和 GrantID。插件可实现 `Fingerprint() string`；没有该方法时主要使用 Go 类型身份，不能识别同类型实例所有隐含配置变化，宿主应提供能反映配置版本的稳定指纹。当前请求前会对照 live 宿主配置；重开后更换 provider、模板或权限不能默默继续使用不匹配的旧视图。

显式启用后的零选项默认如下，负值是错误而非“无限”：

| ContextPolicy 字段 | 默认值／语义 |
| --- | --- |
| TriggerPercent / TargetPercent | 80 / 50，要求 `0 < target < trigger <= 100` |
| HeadroomTokens | 1024 |
| KeepRecentTurns | 3，工具组完整性优先 |
| MaxSummaryTokens | 1024；零值规范化时受传入主模型输出上限约束，压缩请求还须通过压缩模型容量检查 |
| MaxRequestsPerCycle / MaxRequestsPerRun | 2 / 8，**可配置默认**，cycle 不得超过 run |
| MicrocompactThresholdBytes / MicrocompactPreviewBytes | 8192 / 512 字节 |
| MaxFailures | 3，结合来源 digest 避免对同一失败输入忙重试 |

普通用户会话仍按用户轮次保护近期内容，assistant 的 tool calls 与全部 sibling results 共同扩展边界。默认策略已补上自主工具循环的保守 fallback：仅 canonical 中没有任何非 `delegation_brief` 的 user 消息时，按完整且已收束的 tool exchange 计算 `KeepRecentTurns`；不足近期轮数则继续保护全部历史。

只有每个结果均有 OperationID，状态明确为 Succeeded／FailedKnown／Denied，且整组没有 unsafe 消息，才算 settled exchange。候选仅选更旧的 settled 工具组，不选独立 assistant 文本；pin、unsafe、Prepared/InFlight/Unknown、缺失状态和不完整组仍保护，不放宽工具配对规则。`examples/v02` 已删除 example-local `toolTurnContext`，两个 Engine 都直接使用 `DefaultContextManager`；默认路径的组合演示已经运行通过，全库最终验收仍以验证报告为准。

## 5. 两级压缩与提交顺序

### 5.1 受保护组和安全边界

`contextGroups` 将一条 assistant 的全部 tool calls 及其全部 tool results 视为不可分割组。孤立结果、重复／缺失 tool-call ID、部分 sibling 结果都会阻塞，当前不会悄悄合成成功补位。终结／放弃工具调用的 `not_executed` 历史处理继续由原内核负责，它不改变真实账本。

近期组、pin、unsafe message 以及 Prepared、InFlight、Unknown 不进入可概括来源。controller 还要求当前 Queue、VerificationQueue、待核验和未观察工具工作已经收束，才进行主上下文压缩。摘要模型不会递归触发压缩。当前是顺序采样前规划，在工具结果全部入账并观察后进入下一请求；没有后台推测摘要。

### 5.2 微缩工具正文

超过阈值的旧工具 Text/JSON 先序列化到 ArtifactStore。controller 校验返回 metadata、SHA-256、size 和可回读内容，然后在事务中提交 ContextView 替换和 Artifact 引用。投影保留原 MessageID、ToolCallID、OperationID、结果状态、预览及完整 manifest；canonical 不变。

未配置 ArtifactStore 时跳过 microcompact，不静默丢正文。落盘失败可关闭本周期 micro 路径并尝试有来源的语义摘要；如果仍不能容纳则暂停。内容写成功、状态提交失败可能留下孤儿，由宿主管理回收。投影变小不意味着删掉原内容，也不意味着数据库、Artifact 或请求快照成本随之降低。

`read_artifact` 是运行时只读工具，通过同一 Gateway 做授权、grant 和工具预算检查。默认读取长度 4096 字节，单次默认上限 65536 字节，检查 offset、length、scope、可见性和内容完整性；非 UTF-8 片段按 base64 返回。相同 namespace/subject 或猜到 ID 不等于该 Run 可读，兄弟 child 的 Artifact 不自动互通。当前本地 Get 会读取并验证完整内容，再切出区间，返回有界不代表后端内存使用是流式有界。

可见性检查在验证当前 view 完整 provenance 后，也保留该 view.Replacements 中的 Artifact：正文即使已被后续 summary 覆盖，受权原文引用仍可回查；无效 view 不提供这条授权来源。`ArtifactManifest` / `RenderMessages` 把引用变成低信任文本，仅输出 id／scope／content_type／size／sha256 白名单。OpenAI adapter 采用真实 manifest 编码路径，不丢弃 Artifacts 字段假装兼容。正文回查仍走 Gateway，不通过模型自行打开本地路径。

### 5.3 语义摘要

`ContextManager.Plan` 只产生计划，`Compressor.BuildRequest/ParseResponse` 构造和解析摘要。真实网络调用、请求 ID、超时、预算和持久化归内核。内核强制 `Purpose="compact"`、Tools 为空、指定模型和输出上限；即使插件或摘要响应请求工具也不能执行。

`DefaultCompressor` 返回 schema version 1 的 `ContextSummary`，包括 summary、attempted、progress、failures、open_questions、inferences、references。解析拒绝空正文、额外 JSON、未知字段和工具调用；引用必须来自所选 immutable source，同一引用中的消息／操作／Artifact 字段必须对应同一个来源，不能编造证据。结构和来源检查不证明每句话语义真实。

摘要流程是：

```text
捕获 canonical 前缀与当前 view
→ 持久记录 planned 候选和尝试数
→ 公共请求入口原子检查预算、写 reservation 与 RequestRecord
→ 调用摘要模型并结算 usage
→ 校验结构、来源、大小、完整组和完整请求的实际估算缩减
→ CAS 检查源前缀、scope/grant、配置与基础 view
→ 同事务更新 CompactionRecord、ContextView、Run 指针和事件
→ 之后的主请求才使用新 view
```

允许仅追加 suffix，拒绝源前缀改写；费用结算先于候选采用，过期／被丢弃候选也不退款。摘要本身也必须装进压缩模型窗口，按完整组有界分段；周期达到目标或请求上限后停止，不无限摘要。

空／非法／超时／无缩减／CAS 冲突／安装失败均不替换旧 view。记录失败和 skip digest；旧视图仍能装下时允许下一主请求继续，否则 `Suspended/context_blocked`。达到每 cycle／run 尝试上限时明确暂停。持久化不可用时不会谎报新 view 已提交，也不会继续派发新的业务副作用。

### 5.4 provider 明确超窗仍不自动重试

OpenAI adapter 只有在结构化 provider error 的 code 恰为 `context_length_exceeded` 时才分类 `context_window_exceeded`。HTTP 400／429、诊断文本、finish_reason=length、超时或断流都不是输入超窗证明。已知 usage 保留，未确定部分标 Unknown。

主请求收到该专用错误后暂停 `context_blocked`，等待宿主检查容量、投影和账本；当前**没有一次紧急摘要＋新主请求的自动退路**。监督错误仍按监督不可用暂停，compact 错误按摘要失败策略处理。adapter 不自动网络重试，`MaxRetries != 0` 拒绝。显式恢复也不能消掉未知 usage 或刷新预算。

监督 EvidenceBundle 不使用主 Agent 的有损摘要替代必要核验证据。统一请求入口检查完整监督请求的字节、预算和窗口：启用 Context，或显式登记监督模型窗口时，使用监督模型自己的可信容量、输出上限及 HeadroomTokens；缺少可信容量或证据估算超限则暂停为 context_blocked，且不派发这次监督请求。不会删证据、自动 Pass 或自动分片。为兼容 v1，没有启用 Context 且没有登记监督窗口的旧接入仍只走原有字节与预算准入；需要窗口保证时必须显式配置，不能从兼容模式推断已经检查了窗口。

## 6. 子 Run 树、角色冻结和上下文 seed

每个 spawn 创建独立 Session/Run，保存 RootRunID、ParentRunID、Depth、GrantID、角色定义副本和 ContextSeed。父子归属以持久 AgentLink 为准，不相信模型伪造身份。根 Start 时递归冻结 AllowedRoles 引用的已注册定义，未注册角色不能到 spawn 时自动生成；先注册全部角色，再接纳根 Run。

`Delegation.Enabled=false` 的叶子不会因角色说明写了 coordinator 就获得派生能力。启用后的默认限制是：4 个后代活跃执行槽、累计 16 次 spawn、深度 2（root 深度 0）、64 次控制操作、64 条未处理 inbox、单消息 16 KiB。这些是可配本地限制，不是参考产品默认；关闭孩子不退累计 spawn。

默认 `SeedIsolated` 只带 pinned Task 和明确 Evidence。`SeedForkProjection` 调用与主请求共用的纯投影校验入口，校验配置描述／指纹、来源、scope、grant 和当前 revision，保存父 view/source 信息并复制当前有界活动投影。没有父 view 时当前投影就是现有消息，仍受历史字节限制；不能保证它一定比 canonical 小。它不复制隐含 provider 状态、审批对象、工具句柄或父后续消息。

fork 内携带的可见 Artifact 会经父可见性校验后纳入 child grant；显式 Evidence 同样核对存储 metadata，不是接受模型给出的任意引用。纯 fork 入口不能访问 live provider registry，下一请求的 controller 还会检查 live 配置指纹。父、子历史后续互不追加，child 的摘要与主 view 独立，父只能消费结构化有界结果／引用。

## 7. 权限收缩与唯一 ToolGateway

有效工具版本取父 grant 与预注册角色 Tools 的交集。child 业务写权限为：

```text
父 EffectiveGrant.AllowWrites
AND 父定义 Delegation.AllowWrites
AND child 角色 Delegation.AllowWrites
AND 当前宿主授权／必要人工批准
```

因此 child 默认只读，即便 Tools 列了写工具也不会自动得到写能力。父、child 两方要显式设 `AllowWrites: true`；root 自身延续 v1 业务授权语义，不被误解释成所有 root 写都默认禁用。角色指令不能代替 grant。

`ResourceLimits` 不是可由 SDK 理解的通用任意 JSON 权限系统。存在父／角色／请求资源约束时必须提供受信 `ResourcePolicy`：`Intersect(parent, role, requested)` 求不比任何输入更宽的交集，`Check` 把冻结参数映射到业务资源并检查。未知 dialect 或不能安全求交必须拒绝；SDK 检查显式有效结果，但不能数学证明恶意宿主策略返回的 JSON 一定收缩。

Gateway 每次准备、派发前、恢复 Lookup 和原文读取都复核权限，不能仅过滤模型 tools schema。`AuthorizationRequest.Authority` 由内核填 RootRunID、ParentRunID、AgentRef、GrantID、OperationKind、purpose 和 resources；宿主 Authorizer 仍决定当前授权，nil 默认拒绝，错误／panic 失败关闭。

所有受管业务、监督核验、Artifact 原文读取和 Agent 控制共用 Gateway：受信 Normalize → 最终参数冻结 → draft 2020-12 Schema → grant/resource／当前授权 → 必要批准 → 派发前复核 → 账本。内部控制随后交给 Orchestrator 的事务分支，不在普通 Tool.Execute 中调用 Engine.Run 并同步等孩子。

审批除了 v1 的 scope/subject、请求、Operation、工具版本、schema／参数摘要和 TTL，还绑定 GrantID、PolicyRevision、ResourceDigest。父批准不转移给 child，批准 spawn 不等于批准 child 修改；当前 Deny 覆盖旧批准。监督 principal 只得到只读核验能力，spawn/send/wait/close 等控制即便别名自称只读也不能成为监督的执行捷径。

## 8. 控制工具和 typed HostCommand

| 模型工具 | 真实语义 |
| --- | --- |
| `spawn_agent` | 接纳任务型 child，返回稳定 ChildReceipt；不是立即保证 Running |
| `send_input` | 向直接孩子持久入队文本，不代表 delivered/processed，不批准、不清人工暂停 |
| `wait_agents` | 指定 any/all，等待固定直接孩子集合进入终态，timeout 不取消 |
| `close_agent` | 关闭直接孩子子树接纳并提交合作取消，不回滚、不删身份和账本 |
| `inspect_agent` / `read_agent_result` | 有界只读查询，不唤醒、不 ACK |
| `read_artifact` | 读取当前 Run 明确可见的受权内容区间 |

运行时工具版本当前为 `1`，名字保留，宿主不能注册同名工具覆盖。spawn/send/wait/close 分类为有执行影响的幂等 runtime control，而非 ReadOnly。schema 限定未知字段、预算字段、evidence metadata 和目标归属。

typed 宿主 API 的实际签名为：

```go
SpawnAgent(ctx context.Context, parent agent.RunID, scope agent.Scope,
    spec agent.SpawnSpec) (agent.ChildReceipt, error)
SendAgentInput(ctx context.Context, parent agent.RunID, scope agent.Scope,
    commandID string, target agent.RunID, text string) (agent.AgentMessage, error)
CloseAgent(ctx context.Context, parent agent.RunID, scope agent.Scope,
    commandID string, target agent.RunID) error
WaitAgents(ctx context.Context, parent agent.RunID, scope agent.Scope,
    spec agent.WaitSpec) (agent.WaitResult, error)
```

上面省略 `(*Engine)` receiver，是方法签名速查，不是独立函数声明。前三个修改型 API 不从宿主线程直接改活跃 Run.Messages；先持久 `HostCommandRecord`，scheduler/controller 在安全边界经同一 Gateway 接纳。父必须 Running/Waiting、无 stop intent／RecoveryHold，队列有界。CommandID 必填，相同父／ID／payload 幂等，换 payload 返回冲突；重试结果通过持久收据取得，不重新 spawn/send/close。

命令 accepted 后，调用方等待 context 取消并不撤销命令。可能返回 context 错误而命令稍后完成，须原 ID 重试查收据；新 ID 可能代表新的逻辑动作。CommandID 按父身份隔离，不能当跨 Run 的全局认证令牌。

typed `WaitAgents` 不同于模型持久 wait：它仅观察，对目标逐一经 Gateway 检查只读权限，超时不取消孩子、不停放父、不消耗或 ACK inbox。`InspectTree(ctx, id, scope)` 返回整树只读快照和版本／根预算，不隐式恢复；Engine 的直接管理 API 是受信宿主接口，必须先做业务鉴权。

### spawn 的原子接纳

同一 Store.Update 内校验父状态、角色／depth／累计限额、预算继承和 grant，创建 child Session/Run、AgentLink、Grant、BudgetAccount、WakeIntent、收据和审计。控制 Operation 的结果也在同一事务中写入。提交后才允许启动 controller；提交后启动前崩溃，恢复原 child，不重演一次 spawn。

runtime control 与外部 Operation 区分 Kind。控制的“是否提交”可由本地事务收据证明，不能统一转成外部 Unknown 并重发；wait 的持久 InFlight 表示等待条件尚未满足，不等于远端副作用未知。

## 9. 消息可靠性和结果

`AgentMessage` 保存稳定 ID、OperationID、sender/receiver、sequence、text、Delivered、Processed。accepted 是 durable enqueue；delivered 是以固定 MessageID 进入 child canonical；processed 是包含它的有效决策已被内核接纳，和游标同事务推进，**不是该决策中的外部工具成功**。

重复通知不重复追加，未 processed 的已交付消息在压缩时被保护。读状态／结果不推进处理游标。终态或 closed child 拒绝新输入；超大小、积压满或提交失败返回真实错误。send 不支持隐式 interrupt、复活或携带审批，也没有任意 peer-to-peer 广播。

`ChildResult` 带 state、reason、completeness、verification、Artifact 和关键 Operation 引用。当前简文和 JSON 有固定有界处理，长内容应由应用使用 Artifact；不自动把所有超大 child 结果改存新 Artifact，更不拼回整份子 transcript。

父完成前 `guardFinish` 检查未结束孩子。遗漏 join 进入自动 wait，结果交付为明确未核验的数据后要求重新决策；失败／取消也先收束子树。Unknown 不算 child 终态，因此不能借父完成释放 root Session 或静默遗弃副作用。没有 detached 模式。

## 10. Waiting、epoch 与单机调度

Waiting 是内部停放，不是 Suspended。它保存固定目标、any/all、源 Operation、绝对 timeout 等 WaitRecord；全局 scheduler 根据持久状态和 WakeIntent 定期重检，通知只是提示，不相信过期事件。Waiting controller 退出，不为每个人工等待留一个常驻 goroutine，也不反复调用主模型忙等。

父 Waiting 释放后代执行槽，Created 排队孩子不虚报 Running；调度在同一 Engine 锁和 Store 事务下检查祖先并发限制并取得执行资格，再启动 controller。嵌套 coordinator 等孩子也不占死全部槽。此处是本地执行槽限制，不是另有一套可配置的分布式全局模型 I/O 限流产品。

内部 `Running → Waiting → Running` 保持 SegmentID，重新取得执行资格增加 `ExecutionEpoch`。controller 提交核对 RunID、SegmentID、epoch，迟到旧回调不能写新 owner。人类暂停恢复／crash recovery 建立新公开 Segment。Store 事务仍负责共享预算，其他 actor 不替父 controller 累加 `Run.Counters`。

`AwaitBoundary` 只返回该 handle 所属 Segment 的人工暂停或终态，内部 Waiting 不返回；旧 handle 不跟随新段。`AwaitTreeBoundary` 返回任一 Suspended 节点或 root 终态，便于 root 正在 wait-all 时发现孩子审批。Engine 版本必须带认证 scope，RunHandle 自带接纳 scope；观察不代表批准或恢复。

scheduler 是进程内调度器，epoch 也只是本地单写入者 fencing，不是跨主机 lease。同步 SQLite／Artifact I/O 仍可能阻塞；当前 50ms 调度检查不是严格延迟 SLA。进程内不响应 context 的工具不能安全强杀。

`asyncError` 将 scheduler 和退出 actor 的持久化／执行错误返回 `AwaitBoundary`、`AwaitTreeBoundary`、typed `WaitAgents` 和 HostCommand 的收据观察，避免提交失败后只等观察超时。返回错误不证明未执行、不代表回滚，尤其外部修改可能已成功但结果提交失败；应 inspect 已提交账本、保留现场并按恢复流程处理。

## 11. 本地计数、祖先预算与时间

`Run.Counters` 保持本节点含义；`BudgetAccount` 按其 RunID 计整棵子树，root 账户即整树总量。并行 child 的请求在同一个 Store.Update 原子检查本地账户、每级祖先及 root，最后一个额度不能被分别 Load 的两个节点重复获准。不能拿 root 本地 requests 与 root 树预算混算。

root 零值 Budget 规范化为 64 次模型请求、64 个逻辑工具操作、10 分钟 active duration、请求／工具超时各 30 秒；Tokens 零值不启用 token 上限。child 零值表示继承，绝不再次 normalize 获得一份新额度。显式 child 上限只能缩小，deadline 不得晚于祖先。child 上限是上限而非配额，不预占全部 child 预算，多个 child 名义额度之和可以大于根剩余，但实际请求只能竞争共享余量。

公共请求入口覆盖 main、child、supervisor、compact：预留输入估算＋最大输出，写不可变 ModelRequest、RequestRecord 和 reservation 后才派发。摘要失败／候选未采用仍计请求和已发生用量，不退请求数。业务、核验、原文读取和控制逻辑动作计工具数，控制另计 MaxControlOps，OperationID 收据防重复收费。

reservation 与实际用量分开：已知结算按 RequestID 一次入账并释放可释放部分；Unknown 保留已知消费和未知剩余 exposure，不把它当零，不因暂停／取消退回。存在未知 usage 且启用 token 余额约束时保守拒绝后续准入；即使没有 token 上限仍记录 unknown 债务。usage 超过估计记 Overrun，不修小 usage 来使账面通过，停止新准入。这是付费请求准入控制，不是精确账单硬上限。

树 active duration 是“子树至少一节点 Running/Cancelling”的时间并集；并行不简单相加，root Waiting 且 child 推进时仍消耗。全部人工阻塞时停 active 计时，deadline 仍流逝。状态转换和 scheduler 的周期检查点持久结算；进程死亡后最后一次结算之后的时间仍有不可精确重建的误差，不能宣称按毫秒追回所有崩溃前活跃时间。局部 Counters 与树账户分别展示，恢复不刷新任何预算。

## 12. 人工审批、暂停和取消

真正的 child 审批必须针对该 child 的当前边界，例如：

```go
node := treeBoundary.Node.Run
h, err := engine.Signal(appContext, node.ID, agent.Signal{
    ID: "authenticated-decision-123",
    RequestID: node.Pending.ID,
    Checkpoint: node.Checkpoint,
    Scope: authenticatedScope,
    Kind: agent.SignalApprove,
    // 可选 TreeVersion: treeBoundary.Tree.Version，防御过期树控制
})
```

宿主先判断 State/Reason/Pending 非 nil、校验人的身份，再选匹配 Kind；不能把上述批准片段套给 need_input、human_pause 或 reconciliation_required。重复相同 Signal 幂等返回原段，同 ID 换 payload 冲突，多个信号竞争一个 checkpoint 只有一个成功。SignalInput 提供真实所需信息；SignalContinue 不能代替批准或输入；SignalReconcile 必须指定 Unknown OperationID 和宿主核实的确定结果。

root RequestPause/RequestCancel 先持久树 stop intent 和版本，阻止新工作并传播至子树。暂停在真实本地执行收束后形成边界；已处于审批的孩子保留原 Pending 身份。根 human_pause 的 SignalContinue 可恢复同因树暂停的后代，但不会清掉孩子独立 approval/input/reconcile 边界。取消是持久意图，不是副作用回滚。

`Start`、Signal/ResumeTree 后的执行 context 影响对应执行生命周期，取消可引起树合作取消；Await/Subscribe/typed Wait 的观察 context 只停止观察。停止观察或改变前后台 UI 不新建 child、不重置预算。Unknown child 会让根保留未收束取消／对账和 Session 占用；对账后仍按原取消意图结束，不继续新业务。

`ToolResult.Error` 且 Unknown=false 是明确已知失败；断连／超时／panic 后不能确定的写保守记 Unknown。不合作工具仍占本地执行资源，不能提前宣布停止或释放冲突 Session。工具稍后给出明确成功要保留成功证据，但不撤销已经接受的取消意图。

## 13. 保存退出与重启操作手册

### 13.1 计划重启：先停全树，再 Close

1. 认证管理宿主对 root 调用 `RequestPause(ctx, rootID)`，停止新派发。
2. 反复 `InspectTree(ctx, rootID, scope)`，确认**所有非终态节点均 Suspended**，并核对原 child approval/input/reconcile 仍存在。只看到 root 暂停不够；不要用 AwaitTreeBoundary 返回一个孩子就当整树已停。
3. 关闭 Engine，等待本地执行已收束并由 Engine 关闭 Store。不要提前直接 Close/Release 底层 Store，也不要删除锁文件。
4. 重开同一个 SQLite 与 Artifact 目录，提供兼容的模型、工具、策略、资源策略／指纹，注册所需角色。
5. `InspectTree` 取得恢复后的真实 Version，调用 `ResumeTree(ctx, rootID, scope, expectedVersion)`；旧版本冲突时重新 inspect，不盲重试旧版本。
6. ResumeTree 只移除 recovery hold，恢复 `crash_recovery` 的安全节点；human_pause 仍需对实际 root SignalContinue，child 审批／输入／Unknown 仍需各自 Signal。逐个完成后 scheduler 重新判断等待条件。

`ResumeTree` 不替换角色、不新建任务、不把所有 Suspended 改 Running。清 hold 与批准是两个不同动作；示例中 pause 后重开，ResumeTree 后 root 仍 human_pause，两孩子仍 awaiting_approval，批准一个不会批准另一个。

普通 `Engine.Close` 是停止接纳并处理活跃、Created 排队、Waiting 树的关闭／取消语义，不是默认“checkpoint 后下次继续”。尤其 root 仍 Waiting 时直接 Close 可能取消整树，不能当安全保存流程。已有安全暂停边界才按保存退出处理。不合作工具可能使 Close 等待超时；观察超时不证明其停止。

### 13.2 非计划进程退出

NewEngine 校验并升级状态，活动编排树置 `RecoveryHold`，不会因为 WakeIntent 就自动启动整树。外部 InFlight 一律恢复 Unknown，即使故障实际发生在网络发出前；未结算模型请求标 interrupted、保留原 RequestID 和未知用量，并结算保守 exposure。Prepared 未派发可以继续，Succeeded 复用证据，内部控制按收据恢复。

Unknown 优先调用 QueryableTool.Lookup，Lookup 仍受当前授权。查询无结果时，仅 ReadOnly 或宿主声明去重窗口内的 Idempotent 工具可按原 Operation／幂等键重试，最多三个执行 Attempt；NonIdempotent Unknown 不自动重发。SDK 不证明远端真的实现幂等，不能承诺 exactly-once。

清 hold 后若恢复节点仍是 reconciliation_required，不会因 ResumeTree 被清空。缺少匹配实现、权限收缩、指纹失配或原文不可用时不能换成更宽角色／目录／provider。已提交未启动的孩子、inbox 和未交付结果从持久身份／游标恢复，不重播 child 历史工具调用。

## 14. SQLite schema 2、备份与存储边界

### 14.1 事务迁移，不是 Load 修补

`adapters/sqlite` 的 `PRAGMA user_version=2`。新库初始化，v1→v2 的 `UpgradeState`、快照／operation_journal／audit_events 写入和版本切换在真正 SQL transaction 中完成；错误回滚，不是通过 Load 临时填容器然后继续写旧版本。v2 必需容器缺失／损坏会被拒绝，不静默“重建”预算或树身份。

迁移为旧历史按稳定 owner＋位置分配确定消息身份；不是按文本相同去重。旧无父 Run 成 root，初始化树、grant 和本地／祖先预算账户、请求 reservation，保留既有 OperationID、参数摘要、幂等键、PendingRequest、Unknown 与 usage.Unknown。`UpgradeState` 本身先构造候选再提交，失败不部分污染输入状态。

schema 2 能拒绝 v1 二进制，但不能阻止旧 v0.2 二进制忽略 v0.3 新增可选字段后写回丢失；不要用旧版回写运行中的 v0.3 状态，不支持有未收束任务的无损降级。自定义 Store 仍需遵守新 State 容器、原子更新／审计、防御性副本和执行所有权合同，接口签名没变不代表旧实现自动兼容。

### 14.2 默认不会自动备份

```go
store, err := sqlite.OpenWithOptions(databasePath, sqlite.Options{
    MigrationBackupPath: newBackupPath,
})
// store 已打开后还可显式调用：
err = store.Backup(ctx, anotherNewBackupPath)
```

`sqlite.Open` 等价于空 Options；**MigrationBackupPath 为空不会自动备份**，而是由宿主另行安排。非空只在 v1 迁移前要求成功备份，失败阻止迁移。目标必须尚不存在、父目录预先存在且受保护；不能反复使用同一个备份路径，也不覆盖旧备份或源数据库。

`Backup` 使用 SQLite `VACUUM INTO` 生成包含已提交 WAL 的一致数据库，串行于 Store Load/Update 并持有生命周期锁，文件／目录同步后返回。不是裸复制正在使用的主数据库文件，也不是降级导出。数据库快照不包含外置 Artifact 内容；宿主需要另行协调内容目录、快照时点、保留与恢复演练。

### 14.3 本地所有权与全量 snapshot 限制

SQLite WAL/FULL 将状态、规范化 operation journal 和审计在同事务提交；关键提交失败不派发新动作。规范化路径、进程级 flock、inode 锁和 Engine Store claim 限制同一执行身份多 owner；路径／symlink 别名被归一，数据库硬链接拒绝。要求可信本地文件系统和受保护父目录，不支持 NFS、多主机共享、分布式 lease／fencing。锁文件不是供人手动删除来解锁的开关。

MemoryStore 仍整体深复制 State，但已去掉整状态 JSON roundtrip；SQLite 仍整体 Load／编码 State，重写 operation_journal 和 audit_events，不是增量 event sourcing。canonical、请求快照、CompactionRecord、view 和事件会增长，自动压缩不解决数据库膨胀，fork 也不是零成本持久引用共享。当前字节限制按序列化数据检查，默认如下：

| RuntimeLimits 字段 | 默认 |
| --- | --- |
| MaxHistoryBytes | 单 Run 规范历史 4 MiB |
| MaxTreeHistoryBytes | 同 root Run 历史合计 16 MiB |
| MaxRequestBytes | 模型请求／受管命令 payload 2 MiB |
| MaxStateBytes | 整个持久状态 64 MiB |
| MaxArtifactReadBytes | 单次原文返回 64 KiB（schema 也有上限） |

这些不是磁盘或进程 RSS 的严格上限，也不是完整每种对象保留策略。新接纳／提交越界会明确失败，不会通过删除 canonical 恢复执行；scheduler、树 stop、ResumeTree、Close 的事务同样检查状态大小。**无法承诺达到上限后总能再成功提交一个 Suspended 边界**：边界提交也可能失败，届时保留上一次已提交现场并向观察 API 返回错误，须 inspect／recover，不可当作已经安全暂停。宿主需留足故障处理与落账空间、监测增长，并控制累计孩子／inbox／任务长度；不能把这些默认值当长期多 Agent 生产性能基准。

## 15. v1 契约仍然保留

- 定义冻结、输入幂等、同 Session 单活跃 Run、RunID 稳定／Segment 分段、Signal checkpoint 竞争和旧 handle 边界。
- 唯一 Gateway、Normalize 后参数冻结、Schema draft 2020-12 与 format assertion、默认拒绝、审批绑定和当前 Deny 优先；外部网络／文件 `$ref` 不会偷偷加载。
- Prepared/InFlight/Succeeded/FailedKnown/Unknown/Denied 账本、原幂等键、Attempt、Lookup 与人工对账，取消不回滚。
- `NoSupervision`、`StrictSupervision`、`FinalSupervision`，独立模型或确定性 Verifier；外部核验通过 ReadOnlyChecks，使用相同 Gateway／预算／账本。Retry/Replan 不重放已完成副作用，普通 ReAct 的结果 unverified。
- 完整模型响应是决策权威；OpenAI chat-completions SSE 要求完整 finish_reason 与 `[DONE]`，断流／非法 JSON／重复工具 ID 不可执行。没有 adapter 隐藏自动重试。
- 持久审计 cursor、慢消费者 LagError、只读 Requests/Operations 查询；断订阅不取消。当前 ModelDelta 不等于 RunHandle 已提供 token 级实时展示 API。
- Artifact 的 scope、metadata、不可变引用与 SHA-256；大结果默认超过 8 KiB 转 Artifact，无可用内容存储不能静默丢正文。

`Completed` 只是流程终结，还要检查 completeness／verification；模型自评、child reviewer 或 summary 不能伪造 verified。主／监督不同引用和指针检查只能排除明显客户端复用，深层服务端共享状态仍由宿主保证。

## 16. 验证证据怎样读

最终命令、结果、环境、失败项和原始日志统一在 [VALIDATION.md](VALIDATION.md)，本文定位测试目的与合同，不把历史 RFC 的全部愿景等同于本版已交付能力。

| 层次 | 现有证据入口与能说明的内容 |
| --- | --- |
| 单元／回归 | 新增 `unit_kernel_test.go`、`unit_adversarial_test.go`、`state_clone_test.go`、`usability_test.go` 守住步骤／费用／对账／深复制／typed 边界；`context_v02_test.go`：投影来源、工具组／pin、CAS／suffix、微缩、摘要失败与限额；`budget_v02_test.go`：预算竞争、祖先账户、Unknown、迁移；`orchestration_v02_test.go`：typed 重试、Waiting、嵌套单槽；`tree_security_v02_test.go`、`v02_regression_test.go`：grant／资源／审批／scope／字节边界／provider 超窗；`final_v02_test.go`：actor 提交错误传播、大 final 的 Artifact／Session／历史引用保留、NeedInput 与 inbox processed 原子提交及 manifest 白名单 |
| 真实 adapter＋本地网络夹具 | `adapters/openai/artifacts_test.go`、`context_error_test.go` 及 SSE 测试：manifest、原文读取和专用错误路径；这不是外部供应商冒烟 |
| 存储后端 | SQLite migration/backup/lock/rollback 与 Artifact 完整性测试：事务和本地文件系统边界，不是物理断电认证 |
| 真实 process crash | `integration/fault_test.go`、`integration/tree_fault_v02_test.go` 通过子进程 `os.Exit(71)` 跳过 defer，检查控制提交后 child 启动前、root Waiting、child 审批／Unknown、恢复收据与无重复副作用等具体窗口 |
| 离线组合 demo | `go run ./examples/v02`：确定性 Model、合成 usage、两 worker、摘要、独立审批、先全树暂停再 Close/reopen、join 与树账目；不是 kill/crash，也不声称 microcompact 或真实摘要质量 |

普通父进程中 crash helper 跳过是为了仅在环境门控的子进程中执行；不能把 skip 当未做崩溃测试，也不能把 Store 返回模拟错误等同于真实进程退出。反过来，有限进程故障点也不证明所有摘要／消息断点、磁盘损坏和物理断电都覆盖。默认 isolated tool-loop fallback 的语义见第 4 节；最终全套测试结论仍由验证报告汇总。

本地预检可运行 `go test ./...`、`go test -race ./...`、`go vet ./...`、三个 examples；正式证据还应保留 Go 1.23 兼容、无 CGO、覆盖率和原始日志。不要从本文推导最终数量，也不要以 demo 的断言或旧报告代替全套结果。

## 17. 明确未交付与宿主责任

没有 distributed 调度、多主机 Store、detached child、任意 DAG／peer 广播、自治长期团队、OS sandbox、通用 shell／文件工作区隔离、provider-native compaction、后台推测压缩、向量长期记忆、MCP/A2A、多模态或供应商私有 reasoning/signature 回显。cwd、独立 Session 和角色说明不提供文件系统安全边界。

没有货币价格／成本预算模型、预算加额 API、审批 TTL 就地延长、自动审计删除／秘密脱敏／参数加密、孤儿清理或自动业务对账调度。SQLite 和 Artifact 目录由宿主保护，建议私有 0700 父目录，并自行安排凭据引用、磁盘加密、备份、保留与删除政策。

尚不能据本地夹具承诺真实供应商兼容性、实际计费准确性、生产吞吐、外部安全审计或跨平台文件系统认证。任何已验证路径都不构成 exactly-once、取消回滚、无损摘要、永不超窗、恶意 Go 插件隔离或“生产就绪”的保证。
