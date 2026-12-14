# Go Agent SDK RFC v0.2：自动上下文压缩与子代理编排

状态：已接受的 v0.2 原始设计，基线为 SDK v0.1.0。下文保留设计时态，不作为实际完成情况或测试结果的证明。落地说明见 [IMPLEMENTATION.md](IMPLEMENTATION.md)，实际验证与剩余限制见 [VALIDATION.md](VALIDATION.md)。

日期：2026-12-06。作者：Manus AI。

## 1. 采用的方案

为 SDK 增加两个内核能力：**ContextManager 管理每次请求的上下文投影，Orchestrator 管理同一 Engine 中的子 Run 树。** 两者共享请求账本、工具网关、预算和持久化，不另造一套可以绕过授权的 Agent 循环。

上下文压缩采用“先缩短旧工具输出，再对旧对话生成摘要，保留近期完整交互和确定性运行状态”的方式。压缩只改变送给模型的视图，不覆盖规范历史，不改写 Operation 的真实状态。

子代理采用 coordinator–worker 树。每个子代理有独立 Session、Run、消息历史和上下文视图；主代理通过有明确语义的 spawn、send、wait、close 控制它们。默认只传任务简报和选定证据，不继承完整父对话；有需要时显式分支当前上下文投影。

v0.2 支持并行分工、嵌套派生、有界消息、汇总结果和重启后的受控恢复。不同时引入任意 DAG、自治长期团队、分布式调度或操作系统沙箱。它是可嵌入业务应用的运行时，不是复制 Codex CLI。

![v0.2 架构：上下文投影与子 Run 编排](./v0.2-architecture.png)

图中 RequestDispatcher 是从现有 controller 请求逻辑抽出的内部组件，不是新的模型执行策略；ToolGateway 仍是唯一受管工具入口。

## 2. 参考实现中真正值得吸收的机制

### 2.1 Codex：参考分层和生命周期，不照搬所有版本

已阅读官方 `openai/codex`，固定提交为 `4a7cc49a2350e06aed1fcda8125a043bc18ed36b`，提交时间为 2026-12-06T05:46:28Z。仓库采用 Apache-2.0，另有 NOTICE；本方案只借鉴机制，后续代码独立编写。如以后复制具体实现，需要另行履行适用的许可证和归属要求。[1] [2]

Codex 将模型窗口容量、自动压缩阈值、服务端 token usage 和新追加内容的估算分开处理。自动压缩可以发生在采样前、需要继续执行的轮中，以及可选的轮后。源码中的默认自动阈值上界与模型窗口的 90% 有关，但不能把这个值套到所有分支；本文采用的阈值是本 SDK 的建议配置，不是声称与 Codex 默认相同。[3] [4]

压缩实现区分完整 rollout 与模型活动视图。工具调用和结果有正规化及成对裁剪规则；恢复使用有效 checkpoint 和其后的增量。后台前缀压缩安装时验证 generation、原前缀和身份，保留快照之后的新内容。我们吸收“原始事实与模型视图分离”“源快照验证”“checkpoint 后重放增量”这三个设计。[5] [6] [7]

当前提交按 provider capability 选择远程 V2 或普通模型摘要路径。远程 V2 可在 Responses 请求中使用 compaction trigger，并不是所有版本都调用同一个独立 compact endpoint；也不存在可概括为“任意远程压缩失败后自动改成本地摘要”的统一退路。我们当前只有 Chat Completions 适配器，所以首版实现普通模型摘要，不伪装成已经支持 Codex 的远程协议。“本地摘要”仍可能调用远端模型，不意味着数据不出网。[8] [9]

Codex 的多 Agent 必须区分 v1、v2 和 v3：v1 的目标等待主要是任一目标进入终态；v2 的同名等待可以是当前线程的 mailbox/input 活动；v3 的 stop 也不等同于 v1 的 close。版本还受配置、模型元数据和工具可见性影响。SDK 因此明确提供 wait-any / wait-all，不用同名 API 隐藏不同含义。[10] [11] [12]

Codex 也有共享 rollout budget，但相关实现不能直接当成我们所需的持久原子预算预留；部分执行准入是 advisory，原生 mailbox 和预算包含内存状态，一些投递与持久写入是 best effort。这些是合同差异，不是本次静态阅读证明了其产品整体不可靠。我们的设计选择在 SQLite 事务内完成硬准入和收据提交。[13] [14] [15]

官方文档特别提醒：子代理继承父 sandbox 和权限模式，角色指令本身不构造独立只读沙箱。我们进一步将能力交集放入执行内核，而不是相信角色描述里写了“只读”。[16]

### 2.2 上传的 Claude Code 代码包：吸收分层压缩和独立 worker

上传包的 README 自述为反编译／逆向还原项目，不能认证为 Anthropic 官方开源版本。未找到明确授权复制再分发主体代码的标准许可证。本文仅静态分析，不运行、不安装依赖，也不直接搬运实现或大段提示词。样本标识见文末源码索引。

普通自动压缩有真实调用链：`src/query.ts:365–543` 先处理工具输出投影，再进入 microcompact 和 autoCompact；`src/services/compact/autoCompact.ts:28–90,241–351` 根据有效窗口判断并执行摘要，有失败跟踪；`compact.ts:301–339,600–626` 组装压缩边界、摘要和恢复附件。这支持我们采用分层策略，但不证明所有压缩分支都完整。

必须排除占位能力：`cachedMicrocompact.ts:22–37` 的关键函数为空或固定值；`reactiveCompact.ts:7–22` 是占位实现。完整摘要路径也不等于总会自动保留最近若干轮原文。我们的近期窗口、失败退路和恢复合同需要自己明确实现，不能依赖 README 的完成标记。

普通 AgentTool 有任务简报启动、独立子上下文、同步／异步消费、进展和 sidechain 恢复的实逻辑，主要在 `src/tools/AgentTool/AgentTool.tsx:513–540,603–858` 与 `runAgent.ts:368–378,648–859`。消息可以在安全边界进入 worker，适合借鉴；但 async 仍然可以只是本进程里的任务，transcript 恢复不等于持久工作流恢复。

不采用其中三类模式：用原始 prompt 重启任务来“转后台”；把发送消息或派生执行概括为只读；把历史存在当成恢复许可。这些会与当前 SDK 的副作用账本、最小权限和 Unknown 处理冲突。相关静态路径是 `AgentTool.tsx:883–940`、`AgentTool.tsx:1264–1296`、`SendMessageTool.ts:800–872` 和 `resumeAgent.ts:80–112`。这是对上传样本的设计风险分析，不是对官方 Claude Code 的动态漏洞认定。

### 2.3 两份参考的综合取舍

吸收 Codex 的窗口／日志分离、分支上下文和树生命周期；吸收上传包的轻量投影、压缩边界、任务简报和边界消息注入。权限、预算、事务和恢复则继续以我们已有的可信内核为准。既不把“参考产品有这个接口”当作实现证明，也不为追求界面相似而降低账本要求。

## 3. 不允许被新能力破坏的规则

规范历史、审批、取消意图、Operation 状态与预算是权威状态；摘要和子结果只能是派生数据。摘要中出现“已批准”“操作未执行”之类文字，不会产生批准，也不能推翻 Unknown。

所有业务工具、核验工具、Artifact 原文读取和 Agent 控制工具都经过 ToolGateway。压缩模型零工具；监督器只保留明确允许的只读核验能力，不能 spawn、send、close 或审批。

子代理不能获得父代理没有的能力，不能继承父动作的审批票据，不能通过换角色或重启刷新预算。全树模型请求，包括摘要和监督，都走同一计量入口。取消是请求，不是回滚；本版不承诺外部 exactly-once。

Go 的模型、工具和策略扩展仍是受信宿主代码。逻辑上下文隔离不防恶意 Go 插件访问进程内存，也不是容器或文件系统沙箱。

## 4. 自动上下文压缩

### 4.1 三层数据，不把 Messages 原地换成摘要

保留现有规范消息历史作为事实来源，为消息增加稳定 MessageID；历史的追加、终态配对修复仍由内核负责。压缩不删改原始消息、工具参数和输出。

新增 ContextView，记录当前采用的摘要、仍保留的原文范围、投影版本和来源摘要。它是模型输入的组装计划，不是另一个权威对话。每个 Run 独立持有视图；同一 Session 的下一 Run 只有在前缀来源与配置指纹匹配时，才可复用上一份已提交摘要。

新增 CompactionRecord，记录输入范围、源摘要、基础视图版本、模型／模板指纹、关联 RequestID、输入输出估算和结果状态。摘要保存在受控存储中，旧视图保持可查询，便于定位信息损失。

首版可以保留 `Run.Messages` / `SessionRecord.Messages` 的当前存储方式，避免一次性改写所有历史接口。但这只改善模型请求大小，不会自动降低现有 SQLite 全量快照的磁盘和内存成本。存储优化另见第 10 节。

### 4.2 触发策略：容量、成本和余量是三个概念

为每个模型注册可信能力参数。设窗口为 W，本次最大输出为 O，协议及估算安全余量为 H，则可用输入容量为：

```text
C = W - O - H
E = 组装后全部输入的 token 估算
触发条件：E >= floor(C × TriggerPercent / 100)
期望目标：E <= floor(C × TargetPercent / 100)
```

E 必须包含系统指令、工具 schema、运行状态、摘要、消息和 provider 包装开销。不能只统计聊天正文，也不能拿累计账单 token 代替当前窗口大小。

建议初值是触发 80%、压缩后目标 50%，保留最近 3 个完整用户轮次。80% 和 50% 形成间隔，避免每次新增一点文本就再压缩。这些是待实测调优的 SDK 初值，不是性能保证，也不是 Codex 或 Claude Code 的默认值。

W 必须来自宿主明确配置或经过验证的模型元数据；缺少 W 时不猜 128K 或 1M。TokenEstimator 优先使用匹配协议的 tokenizer；字节启发式必须标明估算方法和误差性质。当前 byte/3 估算不是可证明的上界，不能据此宣称绝不超窗。最近 provider usage 只有在覆盖范围和计算口径匹配时才能用于校准，不能直接套用累计 usage。

检查发生在新模型请求组装前、工具结果全部落账并进入观察之后，以及新 Run 接纳后首次请求前。首版不开后台推测摘要，先保证顺序实现正确。

### 4.3 第一级：旧工具输出的确定性缩减

先处理占空间最大的旧工具正文。近期受保护交互不动；更旧的长结果在投影中替换成有界摘要、内容类型、大小、SHA-256 和受权原文引用。工具 call ID、结果状态和 OperationID 保留，不能只删除输出壳。

原始结果仍在操作账本或 ArtifactStore。需要新建 Artifact 时，先写内容，再事务提交引用；失败留下的孤儿按宿主清理策略处理，不能提交不存在的引用。未配置可用原文存储时不静默丢正文，可以跳过这一级，改走有来源的语义摘要；两者都不能满足容量就暂停。

这里有一个必须补的现有接入缺口：`adapters/openai/openai.go:234–237` 当前会拒绝带 Artifacts 的 Message，而 `controller.consume()` 会将工具 Artifact 放入消息。v0.2 必须增加请求视图编码，把引用完整渲染为文本 manifest，并提供经过 Gateway 的 `read_artifact`，不能只清空 Artifacts 字段假装兼容。OpenAI SSE 端到端测试必须覆盖这一条真实编码路径。

`read_artifact` 限制可见 Artifact、读取区间和每次返回大小，也受只读授权和工具预算约束。同一 namespace/subject 下的其他子代理文件，不因 ID 可猜到就自动可读。

### 4.4 第二级：旧交互的语义摘要

轻量缩减仍不足时，按完整交互组选择旧前缀，为当前视图生成结构化摘要。摘要模型的 Request.Purpose 为 `compact`，Tools 强制为空；模型返回工具调用直接判为协议错误，不交给业务策略。Compressor 不能持有工具执行器，也不能递归触发自动压缩。

建议摘要包含：已尝试的方案、已知进展、失败与原因、重要文件或数据引用、尚待解决的问题，以及原始证据引用。模型可以报告推断，但必须与已确认事实区分。Operation 状态、审批和预算不从这份摘要回填。

每个候选输入只有一个不可变 SnapshotRef，包含 MessageID 范围及摘要，所有摘要路径共用它，避免“外层传旧历史，缓存分支实际收到空历史”的问题。摘要输入本身必须满足压缩模型窗口；可以分完整组处理，但每个周期最多 2 个摘要请求，整个 Run 建议最多 8 个。达到上限就暂停，而不是靠删除最旧内容无限重试。

保留近期完整交互比只保存摘要更有利于接续，但摘要本身有损，不能保证任意旧细节都不遗失。业务关键原文应由宿主 pin，或提供可回查引用。

### 4.5 受保护内容与协议组

受保护状态由内核直接重新生成：当前不可变 Goal、验收清单及版本、取消意图、未收束副作用、当前能力上限，以及待处理子任务／消息游标。关键人类补充要求可以 pin 原文；只有宿主可改变 pin，模型不能自行取消。

这些状态不要求把无限长账本全文塞回 prompt。内核提供有界状态摘要和精确引用；如果连必要 pin 都装不下，返回明确的上下文阻塞，不能悄悄概括用户的硬约束。

压缩按“assistant 的整组 tool calls + 对应全部 tool results”选择。边界不能切开组，不能只保留某个 sibling 结果。待审批、派发中、Unknown、未观察结果和未完成队列附近的交互不进入可概括前缀。首版只在这些工作收束后进行主上下文压缩。

如因旧格式恢复必须生成协议补位，只能标明 `synthetic_projection`，并真实区分 `not_executed` 与 `unknown`。补位是模型输入修复，不改变账本，不产生工具重试。Codex 和上传包的 tool-pair 修复说明了这个需求，但不能把其中的 aborted/error 文案当执行证明。[5] [17]

摘要以有来源标记的低信任数据进入消息，不把模型摘要或 worker 原文升级到 system/developer 权限。真正的高优先级指令始终由宿主和内核独立生成；这一点也不能消除模型层全部 prompt injection 风险。

### 4.6 提交与失败处理

一次压缩按以下顺序完成：

```text
捕获源消息范围和 ContextView revision
→ 生成候选计划并持久记录
→ 为 compact 请求原子预留预算、写 RequestRecord
→ 调用模型并结算 usage
→ 校验结构、引用、完整工具组及实际容量
→ CAS 检查源前缀、配置指纹和视图 revision
→ 同事务写 CompactionCommitted、切换 ContextView、写审计事件
→ 后续请求才能使用新视图
```

CAS 不使用容易随无关事件变化的全局 checkpoint 代替来源检查。若只追加了 suffix，可在验证原前缀未变后保留并重组 suffix；否则候选作废。即使候选未采用，已经发生的模型费用仍需计入。

空摘要、非法 JSON、错误引用、工具调用、超时、持久化失败或没有实质缩减，都不替换旧视图。仍在硬容量内时可以按明确策略继续一次主请求；已超容量就 Suspended / `context_blocked`，等待宿主处理，不默默裁掉旧历史。成功率不佳时有持久失败计数和冷却，禁止反复摘要耗尽预算。

服务商报上下文超限时，首版至多做一次有记录的紧急压缩并发起新的主请求，而且必须有适配器可验证的专用错误分类、可用预算和明确的 usage 状态。不能把任意 HTTP 400、429、断流或超时都当超窗并自动重试。当前 OpenAI adapter 尚无完整专用超窗分类；实现之前默认暂停。重试是新的付费请求，不是隐藏在 adapter 内的网络重试。

监督 EvidenceBundle 也要检查其模型窗口，但不能为了塞进窗口而删掉本轮必要核验证据或自动判 Pass。首版对过大的监督证据暂停；后续可增加有范围的只读取证，而不是复用主 Agent 的摘要替代证据。

## 5. 子代理与多 Agent 编排

### 5.1 子代理是持久 Run，不是递归函数

每次派生创建独立子 Session 和 Run，保存 RootRunID、ParentRunID、Depth、冻结角色版本、GrantID、输入和 ContextSeed。父子关系以持久 AgentLink 为准；这些身份不来自模型可修改的参数。

角色使用预注册 AgentDefinition，例如 explorer、analyst、reviewer、worker。主代理只能选择允许列表中的角色与版本，不能提交任意模型地址或扩大工具集合。根 Run 接纳时冻结可用角色清单及摘要，子派生时校验；恢复时缺少匹配实现就暂停，不自动降级成更宽的 general-purpose。

默认采用 isolated：只传任务、输出要求和明确选择的证据。显式 `fork_projection` 则捕获父代理当前已提交视图的不可变快照，记录来源和摘要；不复制全部规范历史，不自动接收以后到达的父消息，不继承审批票据、活工具句柄或 provider 私有状态。

子代理与父代理的历史不相互追加。子结果以结构化结果或引用交给父代理消费；主上下文压缩也不能回收仍被子 seed 引用的内容。

### 5.2 明确固定控制语义

`spawn_agent` 创建一个任务型子 Run，返回稳定 ChildRunID、角色、状态和输入收据。重试同一个已接受 Operation，只返回原收据，不新建孩子。

`send_input` 向自己的直接子 Run 的持久 inbox 追加文本或受权证据，默认在下一安全决策边界注入。入队成功只代表 accepted，不代表已读、已处理或业务成功。它不能给子工具审批，也不能清掉子 Run 的人工暂停。首版不隐式复活已 Completed / Failed / Cancelled 的子任务；新工作需要明确派生新 Run。

`wait_agents` 必须明确 `any` 或 `all`，目标只能是自己的合法直接子节点，等待条件是终态，不是 idle，也不是 mailbox 活动。timeout 只结束这次等待，不取消孩子。等待结果标明各节点的 state、reason、completeness 和 verification；Unknown 不伪装成成功。需要树级结果时由各 coordinator 逐层 join，避免任意跨树依赖形成环。

`close_agent` 对目标子树提交关闭／取消意图，禁止新工作和新后代，保留结果与审计。它不是擦除身份、释放已消耗预算或撤销外部修改。清理未完成时不能报告全部已停止。

另提供受权 `inspect_agent` / `read_agent_result` 只读查询，不隐式 ACK、消费消息或启动工作。首版不提供同名但不同含义的 activity-wait，也不把长期 teammate 偷塞进普通 worker 生命周期。

### 5.3 控制工具仍然走唯一 Gateway

Agent 控制工具使用固定版本 schema，拒绝未知字段，并检查目标归属、可用角色、能力上限和配额。它们不是简单标成 ReadOnly：发送消息可能推动执行，spawn 会创建执行主体和消耗预算。

ToolGateway 校验后将控制意图交给受信 Orchestrator，由 controller／scheduler 在事务边界完成；不能在普通 `Tool.Execute()` 中调用 `Engine.Run()` 再同步等子任务。后者容易绕过预算、阻塞父 actor，并让内部事务和外部 Unknown 混在一起。

Operation 新增 Kind，区分 external 与 runtime_control。所有控制都有独立授权；spawn、send、close 的重复接纳按稳定 OperationID 去重。内部控制能在同一个 Store 中证明是否提交，因此恢复走收据查账，不将其一概转成外部副作用 Unknown。

监督 principal 即使能看子结果，也不能通过这些控制工具启动、唤醒或关闭子代理。给监督器注册一个“只读 spawn”别名同样不允许。

### 5.4 spawn 的原子接纳

一次成功 spawn 的事务必须同时完成：验证父 Run 仍允许执行；验证角色、depth、total-spawn 和能力；登记控制 Operation；创建子 Session/Run、AgentLink 和 Grant；保存输入收据；增加累计派生计数；写入调度意图和审计事件。

事务后才能启动子 controller。崩溃发生在提交前则没有接纳；发生在提交后、启动前则调度意图可恢复；发生在子已启动、父结果交付前则查询原收据，不重复派生。

执行并发 permit 可在调度时原子获取，不要求所有已接纳孩子立即占住槽位。排队孩子处于 Created，仍计入累计派生数和持久字节上限。不得先执行，事后才补 AgentLink 或预算记录。

### 5.5 原子资源限制与调度

分别限制累计派生数、树深度、活跃执行槽、消息积压和模型 I/O 并发。建议初值：每个根最多 4 个活跃子执行槽，累计最多 16 次派生，深度上限 2，根深度为 0。关闭任务不返还累计派生次数；普通叶角色默认不能再派生，只有显式 coordinator 角色具备该能力。

这些是本 SDK 初值，不是 Codex 默认。注册身份数、排队数和正在执行数分开统计。许可检查与占用在同一事务或同一原子调度临界区完成，不能使用先 check 再异步递增的 advisory 合同。

父 Run 等孩子时释放执行槽，否则容易出现“所有父节点占满槽，孩子永远不能启动”的死锁。槽位按稳定 permit ID 记录，清理和恢复幂等；工具不合作时不得提前释放其尚占用的本地执行资源。

### 5.6 Waiting 与现有 RunHandle 的兼容

新增内部 Waiting 状态，用于等待子结果、调度许可或可恢复定时条件。Waiting 不等于人工 Suspended，不产生人类审批，不需要常驻 goroutine。

停放前保存 WaitRecord，包含固定目标集合、any/all、绝对超时、源控制 Operation 和结果游标。通知与超时写持久 WakeIntent，通知丢失时仍可从记录重建条件；收到通知后必须重新读状态，不能相信过期事件。

内部 Waiting 保持原 SegmentID；唤醒使用内部 ExecutionEpoch CAS 重新取得写入资格。旧回调不能落进新 epoch，且同一时刻只有一个 controller 写这个 Run。只有显式暂停后的恢复或崩溃恢复创建新公开 SegmentID。

因此原 `AwaitBoundary` 仍等待该 segment 的外部暂停或终态，关闭观察不取消任务。新增 `AwaitTreeBoundary` 用于让宿主看到子节点的审批、输入和对账边界；否则根代理 wait-all 时，宿主可能不知道某个孩子已经停在人类审批处。该观察 API 不代替子节点的批准，也不偷偷恢复人工暂停。

### 5.7 消息可靠性

消息 envelope 保存稳定 MessageID、sender/receiver RunID、父树身份、序号、关联 Operation 和 payload 引用。入队、交付和处理是三个不同记录：

```text
accepted：消息已持久入队，重复相同命令返回原收据
 delivered：消息已以固定 MessageID 进入接收方规范历史／请求快照
 processed：包含该消息的有效决策已被内核接受
```

processed 也不代表该决策中的外部工具已经成功。业务完成以 Operation 和 Run 结果为准。消息不能承载批准或其他需要认证的控制信号。

接收方有界处理 inbox，消息先保存再推进游标；决策接纳与 processed 游标原子提交。重复唤醒不能重复追加消息。UI 的“已读”与处理 ACK 分开，读取结果不改变通知状态。

消息积压过多、payload 过大或存储失败必须返回真实失败，不吞错后报 success。对终态或已关闭目标明确拒绝。首版不开放任意 peer-to-peer 广播，避免同时扩大权限图和依赖图。

## 6. 权限、预算与副作用的树级合同

### 6.1 能力只能收缩

有效能力为父 EffectiveGrant、预注册角色上限与显式派生限制的交集，且每次动作还受宿主当前授权约束。Grant 不等于一次性永久 Allow；当前 Deny 仍优先。

Grant 至少包含允许的 ToolRef 版本、可见证据／Artifact、允许派生的角色，以及具名资源限制。工具名子集不足以约束资源：查询同一 API 也可能访问不同账户。资源交集和参数到资源的映射由宿主注册的可信策略实现；无法理解或不能安全求交的约束，拒绝派生，不把任意 JSON 当作已经求交。

AuthorizationRequest 增加 RootRunID、ParentRunID、AgentRef、GrantID、OperationKind 和 purpose。Gateway 在准备、派发前和恢复查询时检查能力；只有过滤模型 tools schema 不算鉴权。QueryableTool.Lookup 和原文读取也受同样的能力限制。

新的 Approval 还绑定 GrantID、资源／执行环境引用及可用的策略修订标识。父工具批准不转移给 child；批准 spawn 也不批准 child 的每个业务修改。参数、工具版本或有效权限条件变化必须重新检查，不能让旧批准覆盖新政策。

当前 SDK 没有通用文件／Shell 工具和 sandbox。本设计不把 cwd、独立 Session 或 worktree 当安全隔离。以后加并行写文件时，应由执行设施提供独立工作区和明确合并，或用资源锁排除冲突；v0.2 不额外实现这套设施。

### 6.2 根预算与本地预算同时生效

保留 Run.Counters 的本地含义，新增 RootBudgetAccount / TreeCounters。启用编排后，根 Input.Budget 表示整棵任务树上限；每个子 Run 可以有更小的子树限制，不能增加根额度。单 Agent 模式行为不变。

派生请求的预算零值表示继承有效上限，而不是调用现有 normalizeBudget 重新获得一份 64 次请求或 10 分钟额度。子预算只是上限，不是保底配额；创建孩子不预占其全部额度，各请求再向共享账户申请，因此多个孩子的名义上限之和可以大于根余量，但实际准入不能超出根上限。

主模型、子模型、监督和摘要都通过同一个 RequestDispatcher。每次准入原子检查本地／祖先子树与根账户，再写 RequestRecord 和 reservation。请求次数在接纳派发时消耗，不因压缩失败或候选作废返还；工具次数包含业务、核验和控制逻辑动作，并另设控制操作上限防止忙等。

Token 的在途预留与实际 usage 分开：

```text
准入：已结算消费 + 所有在途预留 + 本次预留 <= 各层有效 token 上限
结算：按 RequestID 一次记入已知 usage，释放已知可释放的预留
未知：保留已知消费，记录 unknown exposure，不将未结算部分记成 0
```

预留使用输入估算和最大输出；服务商实际计量可能超过估计，因此这是受控准入而不是账单绝不超额的保证。发生超额要记录 overrun 并停止新准入，不修小 usage 来使账面通过。存在未知 usage 时，依赖精确余额的后续准入按保守策略暂停；不能自动释放额度后继续花费。

父子并行竞争最后一份预算时，由同一 Store 事务决定谁获准；不能分别 Load 后都认为有余额。取消也不能把仍在途或费用未知的预留直接退回。

### 6.3 时间预算不能因父等待而失效

绝对 deadline 不因暂停、恢复或派生重置，孩子 deadline 不能晚于祖先。根的 active duration 按整棵树是否在自主推进计算，不把并行 worker 时间简单相加，也不能因父节点 Waiting 就停止计时；至少一个孩子仍运行时，根时间继续消耗。

整树明确人工暂停或全部阻塞于人类输入时，可以停止 active 计时，但绝对 deadline 仍继续。每个子 Run 自身仍有请求／工具超时和局部活跃限制。

崩溃前最后一次时间结算之后的时长无法凭空精确恢复。应增加周期性持久时间检查点并披露误差，不能借树调度承诺精确追溯崩溃前所有活跃时间。

### 6.4 取消、暂停与最终结果

根取消先持久记录整树取消意图和调度版本，阻止新派生与新派发，再向子节点传播合作取消。父 context 结束是否取消整树保持当前 Start 的执行语义；Await / Subscribe 的观察 context 结束仍只影响观察。

根暂停默认传播到子树，在安全边界收束并保留待处理消息和等待记录；继续时不清掉已累积预算，也不把需要批准的孩子变成已批准。

已派发的非幂等动作结果不明时，子 Operation 维持 Unknown，根保持未收束的取消／对账状态，不释放根 Session。子节点 UI 显示 killed、输出已读或模型说“没有执行”，都不能绕过此规则。

根收到最终回答时必须检查未收束孩子。模型遗漏 join，内核不能直接 Completed；应停放等待，并将必要的子结果交付后要求重新决策。该自动等待也有预算／截止时间和无进展限制。结果失败可以被父代理解释为部分完成，但未知副作用不能被静默遗弃。

前台转后台只改变观察方式，不重建执行任务。同一 ChildRunID、OperationID、上下文和预算继续存在。v0.2 默认不允许 detached child 在根终结后继续运行。

## 7. 两项能力的组合行为

主代理先收到用户目标，派生两个 isolated worker，各自执行并在必要时独立压缩。两个孩子的摘要请求都扣根预算；主代理等待时不反复调用模型，也不占住孩子所需的执行槽。

孩子结束后，向主代理交付有界 ChildResult：任务身份、完成程度、验证状态、简明结论、产物引用和关键 Operation 引用。大正文只给引用，不把全部子 transcript 拼回主 prompt。结论仍是子代理数据，不是通过监督的证明。

主代理若发现上下文接近阈值，可以概括已经消费的子结果，但仍保留未消费结果的游标、活跃孩子、未解决 Unknown 和当前目标等运行状态。原始子结果可回查，压缩不等于删除任务。

独立监督器收到的是目标及显式证据。它可以通过只读 Gateway 获取批准范围内的新证据；不能仅因 reviewer 子代理说“通过”就自动 Pass，也不能借监督角色发消息唤醒写工具。

## 8. Go 接口与对象草案

以下是用于确定边界的选择性接口，尚未加入代码，也不是完整可编译文件。最终实现应沿用现有包的命名与错误风格，不为配置添加没有执行保证的空接口。

```go
// 模型容量与协议信息由宿主注册，不信任模型自报。
type ModelCapabilities struct {
    ContextWindowTokens int64
    MaxOutputTokens     int
    ProtocolFingerprint string
}

type ContextPolicy struct {
    Enabled             bool
    CompressorModel     string
    TriggerPercent      int // 建议 80
    TargetPercent       int // 建议 50，必须低于 TriggerPercent
    HeadroomTokens      int64
    KeepRecentTurns     int // 建议 3，按完整工具组扩展
    MaxSummaryTokens    int
    MaxRequestsPerCycle int // 建议 2
    MaxRequestsPerRun   int // 建议 8
}

type MessageID string

type ContextView struct {
    ID                 string
    RunID              RunID
    Revision           uint64
    SourceDigest       string
    ConfigFingerprint  string
    CoveredMessageIDs  []MessageID
    SummaryRef         *Artifact
    RawSuffixStart     MessageID
}

// Plan 只形成计划，不做网络请求、不执行工具。
// ContextSnapshot / ContextPlan 承载源范围、投影及有界摘要任务。
type ContextManager interface {
    Plan(ContextSnapshot, ContextPolicy) (ContextPlan, error)
}

// 实际 Generate、RequestID、预算、超时和持久化归内核。
// 插件不能改变 purpose 或添加 tools。
type Compressor interface {
    BuildRequest(CompactionInput) (ModelRequest, error)
    ParseResponse(ModelResponse) (ContextSummary, error)
}
```

ContextView 的范围按稳定消息身份校验，不仅保存数组下标。没有摘要或采用 SQLite 内联摘要时，使用另一种明确的 SummaryStorage 记录，不能让 nil 引用代表“正文已丢弃”。ConfigFingerprint 包括 provider／模型协议、非秘密的账户身份标识、摘要模板／结构版本、估算器和关键策略；另校验 scope 与 Grant 来源，不保存凭据明文。

```go
type ContextSeedMode string
const (
    SeedIsolated       ContextSeedMode = "isolated"
    SeedForkProjection ContextSeedMode = "fork_projection"
)

type AgentRef struct {
    ID      string
    Version string
}

type DelegationPolicy struct {
    Enabled           bool
    AllowedRoles      []AgentRef
    MaxConcurrent     int
    MaxTotalSpawns    int
    MaxDepth          int
    MaxControlOps     int
    MaxInboxMessages  int
    MaxMessageBytes   int
}

type SpawnSpec struct {
    CommandID string // 宿主 API 的幂等接纳 ID
    Role      AgentRef
    Task      string
    SeedMode  ContextSeedMode
    Evidence  []Artifact
    Budget    Budget // 只能收缩；不能替换根账户
}

type ChildReceipt struct {
    ParentRunID RunID
    ChildRunID  RunID
    OperationID OperationID
    State       RunState
}

type WaitMode string
const (
    WaitAny WaitMode = "any"
    WaitAll WaitMode = "all"
)

type ChildResult struct {
    RunID       RunID
    State       RunState
    Reason      StopReason
    Result      Result
    Artifacts   []Artifact
    Operations  []OperationID
}
```

现有 AgentDefinition 增加 ContextPolicy 和 DelegationPolicy。Run 增加根／父身份、Depth、GrantID、ContextViewID、ExecutionEpoch 和 inbox 游标。AuthorizationRequest 和 Operation 增加前述可信身份字段；这些字段由内核补齐，不接受模型伪造。

宿主需要 `SpawnAgent`、`SendAgentInput`、`WaitAgents`、`CloseAgent` 和 `InspectTree` 的类型化 API，均传入认证 scope，并经过同一 Gateway／controller 接纳。模型工具只是这些能力的受限 schema 表达，不是另一条执行路径。首版 send 不提供隐式 interrupt；有中断需求先使用明确控制 API。

WaitAgents 的观察等待 context 不取消目标任务；模型内的 wait 则对应持久 WaitRecord。`AwaitTreeBoundary` 返回涉及节点的只读边界视图，包括孩子真实 PendingRequest，宿主对该孩子调用已有 Signal；根在依赖条件满足后由 scheduler 重新判断，而不是代理代替人类签批准。

## 9. 状态、单写入者和恢复

### 9.1 运行状态的增量

保留原有 Created、Running、Suspended、Cancelling、Completed、Failed、Cancelled。增加 Waiting，允许 `Running → Waiting → Running`；Waiting 也可因暂停进入 Suspended，因取消进入 Cancelling。创建后排队的孩子保留 Created，不虚报正在执行。

Waiting 不产生旧 handle 的外部 Boundary。内部唤醒保持 SegmentID，通过 ExecutionEpoch 区分 controller 所有权；人工暂停与崩溃恢复仍按原合同生成稳定边界与新 segment。

活动 controller 仍是 Run 的单写入者。scheduler 只可在无活动 controller、已持有正确 epoch 时接管；发给活动节点的消息先写 inbox／intent，不直接从外部修改其 Messages。共享根预算是独立账户，由事务更新，不通过别的 actor 改父 Run.Counters，避免破坏单写入者规则。

### 9.2 持久记录

State 增加 ContextViews、Compactions、AgentLinks、Grants、Waits、Inboxes、WakeIntents、BudgetAccounts 和 Reservations。可以用组合结构减少 map 数量，但各类状态的身份和事务边界不可混淆。

关键原子边界包括：摘要请求准入与 reservation；摘要提交与视图切换；spawn 收据与孩子／关系创建；消息入队与接纳收据；消息处理游标与决策接纳；终态与结果交付意图；整树停止意图与禁止新准入。通知发布发生在持久提交之后。

WakeIntent 是持久的“需要重新检查”记录，允许至少一次投递。通过目标 epoch、条件版本和消费游标保证重复唤醒无害，不把这称为所有外部动作 exactly-once。为 waiting timeout 保留绝对时间；重启后从存储重建定时检查。

### 9.3 重启时重建状态，不重演历史命令

启动先验证树属于正确 scope、父子关系无环、深度及版本一致，再恢复外部 Operation：InFlight 仍转 Unknown，未结算请求仍保留未知 usage。内部控制 Operation 按事务收据恢复，不能套用外部 Unknown 重放路径。

保留 v0.1 的显式恢复原则：NewEngine 不因为看到 WakeIntent 就自动启动整树。根进入 recovery hold；宿主重新注册兼容角色、模型、工具后，通过显式 ResumeTree 意图恢复安全节点。ResumeTree 需要根和树版本检查，并为被恢复的执行段生成新 SegmentID。

待审批、待输入和 Unknown 节点不因 ResumeTree 被批准或清空；仍需各自真实请求和认证 Signal。缺工具版本、权限收缩、摘要指纹不匹配或原文不可用时暂停，不能自动换更宽角色／目录／provider。

已提交但尚未启动的孩子从持久接纳记录继续调度，不重复 spawn；已入队消息按游标交付；已完成但未通知的结果按收据再次可见。重建任务树不等于重放 child 历史中的每个 tool call。

### 9.4 Engine.Close 需要一起修改

Close 先关闭新接纳，再处理全部非终态节点，包括排队和 Waiting 的节点，不能只拍一份当前 controllers map。传播取消后等待真实本地执行收束；不合作工具仍不能被安全强杀。

需要保存后退出时，宿主应先暂停整树并等待可持久边界，再关闭 Engine。不能把普通 Close 的取消语义暗中改成“所有任务自动下次继续”。

## 10. 存储迁移与性能边界

SQLite 升到 schema version 2，即使首版主要新增 JSON 状态也应升版本，避免旧二进制读入后写回而丢掉新字段。提供备份后事务迁移：初始化新容器，为旧历史补稳定消息身份和来源映射，将无父节点的旧 Run 视为根，初始化本地与根预算账户，再校验并提交版本。已有 Unknown、PendingRequest 和 usage 未知标记原样保留。

迁移不使用文本相同就合并消息的启发式。恢复已有 Run 不重新生成其 OperationID、幂等键或审批参数摘要。旧二进制拒绝 v2 数据库；有未收束任务时不支持无损降级。自定义 Store 必须支持新原子状态合同，不能仅因接口签名没变就视作兼容。

首版允许继续使用整体状态快照，但必须配置规范历史总字节、请求快照大小、inbox 积压和累计孩子上限，并记录实际基线。fork 只分支有界当前视图或引用，不成倍复制完整父历史。达到存储上限时明确暂停，不以删除事实恢复执行。

随后独立演进为增量历史／请求表、增量账本和内容寻址的大正文存储。自动压缩不等于数据库压缩；在没有测量前，不声称新版本适合大规模多代理长期运行。

## 11. 必须通过的验收

以下是未来实现的放行条件，不是本轮已经执行的测试。现有测试数量与覆盖率不能当作新能力的验证结果。

### 11.1 压缩与模型编码

验证完整消息、工具 schema 和系统指令都计入阈值；阈值前后及小窗口模型不会错误派发；缺少容量配置时不猜默认窗口。验证先 micro 后 summary，压缩后实际组装仍在边界内，没有缩减则有界失败。

覆盖多 tool call、部分 sibling result、待审批、Unknown 和旧格式补位；任意投影都不能改变真实 Operation 状态。对摘要中的伪批准、伪 system 指令和工具调用验证零执行。

覆盖摘要空响应、非法 JSON、超时、usage 未知、写内容成功但提交失败、提交后进程退出，以及源快照之后收到新消息。旧视图可用，suffix 不丢失，费用不漏记。

必须使用真实 `adapters/openai` 对接 httptest SSE，跑通 Artifact manifest 和受权原文读取，不能仅以假 Model 证明 provider 路径可用。真实供应商冒烟测试与夹具测试分开报告。

### 11.2 派生、消息和等待

并发派生抢最后一个 total／执行 permit，不能超额；深度、角色和闭环伪造被拒绝。Created 排队和 Waiting 父节点不会占死孩子槽位。

在 spawn 提交前、提交后启动前、孩子启动后父收据交付前分别退出进程，恢复只出现一个 ChildRunID。切换观察方式不会重启已经执行一半的子任务。

持久入队、交付入历史和决策处理三个断点分别恢复。重复命令不重复消息，消息丢失或存储损坏不能伪报成功；UI 读取不消费 ACK。wait-any 与 wait-all、空／非法目标、目标已终态、超时和通知竞态各有独立用例。

### 11.3 权限、监督与树预算

子角色更宽、fork 含父批准、伪 sender、跨树消息、越域 Artifact、恢复时撤销权限都必须失败关闭。没有 Authorizer 仍默认拒绝。资源限制不能只靠工具名过滤。

监督器尝试 spawn/send/close 或写工具时，即便名称或 hook 自称只读也被拒绝。子 reviewer 的通过结果不能替代独立核验。

多个孩子和父模型竞争最后一份请求、工具或 token 额度，最多只有允许的请求获准；摘要、监督、失败请求和未采用候选均入账。未知 usage 不归零，取消不返还未知在途额度，恢复不重置根预算。

### 11.4 取消与兼容性

根在孩子等待模型、工具、审批及排队时取消／暂停；禁止新后代，传播取消且记录结果。孩子有已成功副作用或 Unknown 时不能由根提前 Completed / Cancelled 并释放 Session。

验证旧 RunHandle 固定旧段、观察取消不影响执行、等待内部唤醒不改 SegmentID；旧 epoch 的迟到结果不能写入新 owner。Close 包括 parked 和 queued 节点。

回归现有审批信号竞争、终态 tool pairing、五个真实进程退出点、Store 失败禁止派发、race、vet 和 Go 1.23 兼容性。新增测试必须有独立的失败数、覆盖率和环境说明，不沿用 v0.1 的统计。

## 12. 实现拆分与放行顺序

**第一步：公共基础。** 新增稳定消息身份、OperationKind、根身份和 Grant；抽出 RequestDispatcher 与可事务化 BudgetAccount；定义 v2 存储迁移。此时不开子代理功能，先证明单 Agent 行为保持兼容。

**第二步：自动上下文压缩。** 完成 ContextView、摘要记录、token 能力、工具组切分、Artifact 编码和只读原文读取；先顺序 micro + summary，完成源校验、错误暂停和请求计量。独立 demo 使用小窗口强制触发多次压缩，验证目标和副作用事实没有被摘要改写。

**第三步：结构化子任务。** 完成经 Gateway 的 spawn/send/wait/close、Created 排队、Waiting 停放、原子 permit、inbox 和结果交付。先打通宿主类型化调用，再向获准 Agent 暴露相同能力的工具 schema，避免两条路径各自实现。

**第四步：组合恢复与验收。** 完成 ResumeTree、整树暂停／取消、终态 guard 和真实进程退出测试。demo 同时展示两个独立孩子、各自压缩、根预算竞争、一个孩子等待审批、重启后恢复和无重复业务修改。

两项能力的 P0 放行都依赖根预算、权限和恢复验证，不能先宣布“已支持多 Agent”再补这些合同。P1 才增加后台推测压缩、provider 原生 compact、跨角色更复杂协作、长期团队和增量存储优化；它们不阻塞当前最小可用闭环，也不混入本次已完成范围。

现有 AgentDefinition 的两个能力默认关闭以保持兼容；新增定义显式开启。开启压缩需有效模型容量配置，开启派生需角色清单和宿主授权。用户使用时可直接获得默认 isolated 的任务分工与自动摘要，不需要自己实现循环，但仍要提供业务工具、权限和实际模型客户端。

## 附录 A：上传样本的证据位置

上传文件为 `claude-code-main.zip`，SHA-256：

```text
93d6994c926cf3dca6d6db74cb157c12ba182ebcdd4ec550b63bc6cc260b0f71
```

源码行号相对本次上传快照，不代表官方版本。来源／许可见 `README.md:3–9,405–407`、`RECORD.md:3–13,66–88` 和 `package.json`。样本没有可认证的官方提交身份，不把其可任意设置的版本字符串当版本依据。

自动压缩主链见 `src/query.ts:365–543`、`src/services/compact/autoCompact.ts:28–90,241–351`、`compact.ts:301–339,413–626,1157–1249`。压缩恢复链见 `src/utils/sessionStorage.ts:1840–1902`；配对修复见 `src/utils/messages.ts:5173–5441`。占位模块见 `src/services/compact/cachedMicrocompact.ts:22–37`、`reactiveCompact.ts:7–22`。

子代理主链见 `src/tools/AgentTool/AgentTool.tsx:513–858`、`src/tools/AgentTool/runAgent.ts:368–378,648–859`；fork 工厂见 `src/utils/forkedAgent.ts:345–461`；消息与恢复见 `src/tools/SendMessageTool/SendMessageTool.ts:800–872`、`src/tools/AgentTool/resumeAgent.ts:42–265`。这些是可追踪函数体，不是已通过动态测试的保证。

本文不复制该包主体代码，不将其文件纳入 SDK 发布包。后续实现应独立编写，并以本 RFC 的合同及故障测试验证。

## 附录 B：现有 SDK 的落点

`types.go` 承载新增配置与状态；`engine.go` 负责角色冻结、宿主接纳 API、树恢复和 Close；`controller.go` 在 main 请求前调用 ContextManager，处理 Waiting、内核控制完成和终态 guard。`gateway.go` 处理控制工具 schema、Grant 和当前授权；`history.go` 保持规范历史与合成配对结果的真实含义。

建议新增 `context.go`、`compaction.go`、`orchestrator.go`、`scheduler.go`、`budget.go`，但不暴露第二个工具 Execute 入口。`store.go` 初始化新容器；`adapters/sqlite` 增加版本迁移；`adapters/openai` 增加投影编码与明确错误分类。`integration` 增加组合流程和退出点，`examples` 展示无需真实凭据的确定性演示。

这些是实施落点，不表示文件已经创建或代码已经改动。

## References

[1]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/LICENSE "Codex Apache-2.0 license"
[2]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/NOTICE "Codex third-party notices"
[3]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/session/context_window.rs#L56-L132 "Codex context window accounting and thresholds"
[4]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/protocol/src/openai_models.rs#L574-L592 "Codex model auto compact token limit"
[5]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/context_manager/history.rs#L781-L807 "Codex live context truncation and rollout payload separation"
[6]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/session/compaction_replacement.rs#L35-L98 "Codex prefix compaction installation validation"
[7]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/session/rollout_reconstruction.rs#L563-L685 "Codex compaction checkpoint and suffix reconstruction"
[8]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/session/turn.rs#L1774-L2020 "Codex automatic compaction routing"
[9]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/compact_remote_v2_attempt.rs#L174-L305 "Codex remote V2 compaction request and response"
[10]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/tools/handlers/multi_agents/wait.rs#L63-L245 "Codex v1 target agent waiting"
[11]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/tools/handlers/multi_agents_v2/wait.rs#L37-L169 "Codex v2 mailbox and input waiting"
[12]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/config/mod.rs#L1865-L1917 "Codex multi-agent version resolution"
[13]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/rollout_budget.rs#L25-L235 "Codex shared rollout budget state and charging"
[14]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/agent/control/execution.rs#L17-L88 "Codex execution admission and limiter"
[15]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/agent/control/mailbox.rs#L15-L125 "Codex local agent mailbox state"
[16]: https://developers.openai.com/codex/subagents "Official Codex subagent workflow and permission documentation"
[17]: https://github.com/openai/codex/blob/4a7cc49a2350e06aed1fcda8125a043bc18ed36b/codex-rs/core/src/context_manager/normalize.rs#L21-L333 "Codex tool call and output normalization"
