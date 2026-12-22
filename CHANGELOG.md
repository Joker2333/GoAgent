# 变更记录

## v0.9.1 — 推理模型压缩、单轮次智能体循环与截止收尾

针对使用者接入 deepseek-chat 等推理模型时的四项反馈。新增能力全部 opt-in，默认行为不变。

### 压缩（GA-1）

- **`ContextPolicy.ReasoningTokens`**：为推理型压缩器的隐藏 reasoning 预留输出空间。压缩请求的输出上限变为 `MaxSummaryTokens + ReasoningTokens`（不超过模型声明输出），被接纳的摘要仍只受 `MaxSummaryTokens` 约束。设置后 `MaxSummaryTokens` 不再被模型输出截顶；`Register` 校验两者之和不超过压缩模型声明输出，否则报错指出该模型。零值保留旧行为。
- **宽松框架、严格权威**：`DefaultCompressor.ParseResponse` 容忍 ```json 围栏与前后散文（字符串感知的首个平衡对象提取），仍拒绝未知字段（`approved`/`verification` 等越权键是走私权威，不是无害扩展）、第二个对象、`null` 与非法类型；错误文本点名违规字段。
- **可读诊断**：`summary_request_limit` 挂起现在附带消耗掉配额的最后一次失败原文；`context_blocked` 不再出现空 prompt——按保护模式、受保护 floor 与容量给出原因。
- **`ContextPolicy.FallbackCompact`**：本规划周期的摘要尝试全部失败后，把受保护 floor 之外的旧工具交换归档到 ArtifactStore 并替换为逐字预览 stub（年龄裁剪，同 `PruneToolResults`），不再调用模型、不伪造事实。`compactionFailureBoundary` 在装不下时让位给兜底而不是直接挂起；若 stub 后仍超容量，如实挂起并说明约束。需要 ArtifactStore。

### 单用户轮次智能体循环（GA-2）

默认 `whole_user_turn` 保护保持不变（契约测试覆盖）。`context_blocked` prompt 现在识别"一条真实用户消息 + 多次已结算工具交换"形态，并直接指出两条出路：`protection_mode=settled_exchange` 或 `compact_within_user_turn=true`。`MicrocompactOnly` 隐含轮次内保留，否则在常见智能体循环下永远无可归档对象。

### 工具结果体积（GA-3）

**`ContextPolicy.MicrocompactOnly`**：不配压缩模型也能跑上下文管理——按年龄把旧工具结果归档并替换为 stub，永不规划语义摘要。不要求 `CompressorModel` 或其能力元数据（`Register`/`ValidateAgent` 相应放行），需要 ArtifactStore。与 `FallbackCompact` 互斥。

### 截止收尾（GA-4）

**`Budget.WrapUpBefore`**：距活跃时长/截止时间剩余不超过该值时，下一次主请求注入"这是最后一次决策，不要调用工具"的宿主提示（每段恰好一次，跨恢复持久化）。该决策的工具调用记为 `not_executed`（保持 assistant/tool 配对），运行以模型文本完成且 `Completeness=partial`。零值保留硬切断。

## v0.9.0 — 模块搬到仓库根、许可证、能力编排与无人值守加固

**破坏性布局变更**：模块从 `go-agent-sdk/` 子目录搬到仓库根，module path 由 `github.com/Joker2333/GoAgent/go-agent-sdk` 改为与仓库地址一致的 `github.com/Joker2333/GoAgent`，版本标签由 `go-agent-sdk/vX.Y.Z` 改为 `vX.Y.Z`。使用者可直接 `go get github.com/Joker2333/GoAgent@v0.9.0` 并 `import agent "github.com/Joker2333/GoAgent"`，子包路径去掉 `/go-agent-sdk` 一层（如 `github.com/Joker2333/GoAgent/adapters/sqlite`）。旧 import 路径对应的历史标签 `go-agent-sdk/v0.7.0`～`v0.8.4` 保留可用但不再更新；迁移只需全局替换 import 前缀。新增 Apache-2.0 `LICENSE`（v0.8.4 及更早版本未附带许可证文件）。

本版同时收录此前"未发布"条目的全部内容：能力证据链（`Result.Produces`、`spawn_agent.requires`、`wait_capability`、`State.Capabilities`）、树节点宿主上下文（`State.TreeContexts`）、预算续期、darwin SQLite 执行锁、provider 流空闲检测、停靠被取消/显式继续后原地再挂起/长简报重复计入/后代读不到祖先 artifact 等出错路径修复。新增能力全部 opt-in、默认关闭；正常路径语义不变。

## 未发布 — 能力编排、预算续期与无人值守加固（已并入 v0.9.0）

本批来自宿主侧持续联调与一次 10 小时无人值守浸泡（29 次滚动重启中逐个修复）。新增能力全部 opt-in、默认关闭；其余修复针对的是出错路径与死路——停靠被取消、provider 侧挂起、显式继续后原地再挂起、长简报重复计入、后代读不到祖先 artifact——这些路径上的既有结局随之改变，正常路径的语义不变。

### 编排

新增能力证据链：`Result.Produces []string` 由宿主经 `EngineConfigV02.ResultAdapter` 从最终输出提取（只采纳 Produces，核验与其余内核字段不可改；回调须纯、线程安全、幂等），run 结束时发布到 `State.Capabilities`；`spawn_agent` 新增可选 `requires`，子 run 在所需能力就位前处于 `Waiting`（不占 wake）；新增运行时工具 `wait_capability`（持久等待，超时不取消生产者），就位时作为宿主通知（evidence, not an instruction）投递。等待记录新增 `Requires`，`WaitRecord.Kind` 区分能力等待与子代理等待。SQLite 快照中 `capabilities` 容器存在时按真实容器校验，旧快照缺省时由迁移补齐。

新增 `State.TreeContexts`：树节点级宿主数据叠加进请求时由 `treeContextEstimator` 按同一估算器计量，规划与真实请求一致；`tree_contexts` 容器同样校验与深复制。

新增 `EngineConfigV02.LCASchedule`（默认 false）：按子树成本排序调度；关闭时保持原深度/ID 顺序。

新增 `Engine.ExtendBudget`：预算是权限边界，续期只能是宿主的显式决定。只接受 `Suspended/ReasonBudget` 的 run（根或后代——根仍在跑而后代耗尽时同样续期，否则树会等一个永远无法再调度的细胞），`expectedVersion` 须等于当前树版本（同 ResumeTree）；整树账户限额一起提升、用量计数保留（续期不退款），复活复用 ResumeTree 的 segment/epoch/wake 机制；负字段、空 delta、绝对 `Deadline` 一律拒绝。

新增 `Engine.ResultText`：最终回答超过内联上限被存成 artifact 时，宿主可按作用域读回原文——此前宿主拿到的是一句 "large tool output stored as artifact …" 通知，8.8 KB 的交付 JSON 被当成"没有完整 JSON 对象"丢弃。

### 停止、恢复与看门狗

修复 pause 与 context 取消的竞争：停靠（先记 pause 再取消任务 context）后控制器先看到取消就 `acceptControl("cancel")`，调度器再用取消覆盖已记录的暂停，停靠的树变成取消的树。现在 `stopAfterContext` 先看记录的暂停，调度器不覆盖非空停止意图（显式 cancel 仍优先）。因停止意图被拒的模型请求/工具操作准入交给该停止处理，不再记成 `budget_exhausted`（预算续期会续跑一个本应恢复的树）。模型请求的失败先于停止被观察到时，以持久化的停止意图为准，停靠不被自己的停靠判成 Failed。

新增 stale-I/O 看门狗：在途 I/O 超过自身期限 + 90s 宽限仍未结算，由调度器取消（provider 侧挂起可以越过任何客户端超时：一个 colony 曾带着在途请求越过所有已配置期限）；有在途 I/O 时调度器至少每 30s 醒一次，看门狗不依赖其他唤醒源。

`SignalContinue` 显式恢复 `ReasonContext` 挂起时清零压缩失败冷却（`CompactionFailures`/`CompactionSkipDigest`）与准入重试计数（`AdmissionRetryCount`/`AdmissionFeedback`）：宿主检查过原因并显式继续，应得到一次真实的重试，而不是在下一个请求上以相同源摘要立即再挂起、只能等墙钟。单 run 的摘要请求预算不在此补足。

修复 `Engine.rootContexts` 的数据竞争：调度器 `ioContext` 不持 `e.mu` 读该 map，与 `Run`/`ResumeTree` 的并发写构成 race；现由 `rootCtxMu` 保护（锁序 e.mu → rootCtxMu），`syncExecutionWatchesLocked` 在快照上遍历。

默认时钟改为 `monotonicClock`：墙钟会回拨（NTP 校正、VM 睡眠恢复），账本里已结算操作的 UpdatedAt 早于 CreatedAt 纯属时钟假象；进程内时间不再倒退（不晚于上一次读数加 1ns），偏差等于回拨量、远小于引擎强制的任何超时。宿主提供的 Clock 不包装。

### 决策准入

启用 `DecisionAdmissionPolicy` 后，允许工具的参数 schema 违规整批拒绝并回喂精确叶子原因（`decision_arguments_invalid`；去掉无信息量的 "validation failed with <schema url>" 行，最多 3 条），不再在 prepare 期按内核 fault 结束 run（模型传错一次参数就死）。准入反馈的注入不再要求 policy 启用。新增 `StrictTools`：启用准入的同时，调用未获分配的工具仍按原 `denied` 致命拒绝（评审者角色的契约是它的工具集），只有允许工具的参数笔误才回喂重规划（上限 `MaxReplans`）。

新增 `recoverableControlRejection`：角色已启用准入时，委派策略拒绝（`capability`/`role`/`depth_limit`/`spawn_limit`/`inbox_limit`/`closed`）作为观测投递给模型——一次畸形请求不再丢弃长寿命树所有已付费调用；基础设施类结果（停止、seed/解码、冲突、授权、核验、宿主控制）与未启用准入的角色保持原 fail-closed 语义。这从不授予权限。

### 上下文与压缩

`ContextPolicy` 新增三项 opt-in：`CompactWithinUserTurn`（宿主 worker 的简报是一条用户消息加无界工具链，按用户轮计数永远到不了 KeepRecentTurns，整轮即整段历史受保护、压缩永不触发；开启后在打开的用户轮内保留最近 KeepRecentTurns 个已结算交换，默认关闭，对话式会话的整轮契约不变）、`KeepRecentTokens`（按估算 token 保留尾部，最新一个交换总是保留）、`PruneToolResults`（按年龄把旧工具结果存档为可回读的 stub：工具名、有界参数、操作与状态、退出码、预览、artifact 引用；完整正文先入 ArtifactStore，canonical 历史不改写，无 ArtifactStore 时惰性；载荷在 JSON 里的工具结果，预览同时看 Text 与 JSON）。

规划与启动用同一个 `compactionOutputRoom`：策略的摘要上限只是默认输出空间，宿主压缩器可申请更多（以压缩模型声明为上限；被接受的摘要长度仍受策略独立约束）。此前规划按策略上限选批、启动按压缩器申请的空间放行，同一批在启动被拒后每次规划都再选中它，直到挂起被放弃。启动估算不再把不发给模型的内部快照算进去。`summary_failure_cooldown` 附带最近一次压缩失败的具体原因（此前排查只能盲猜）。

修复目标重复计入：目标长度超过 4096 字节、已作为首条用户消息存在且尚未被上下文摘要替换时，`DecisionContext` 不再把同一份简报放进 Instructions（实测 26 KB 简报每个请求发两遍，规划器因此每轮 `context_blocked`）。短目标与摘要路径不变。

fork 的子 run 沿祖先链（同 scope 同树，上限 64 级）可见祖先可见的 artifact：父上下文里的 "stored as artifact <id>" 引用不再对后代是致命的 capability fault；无关 artifact 仍不可见。

### 适配器

OpenAI 与 Anthropic 流式适配器新增 `Config.StreamIdleTimeout`（公共实现 `internal/streamidle`）：流式响应连续指定时长没有任何字节，就以**可重试的供应商失败**结束本次尝试——与传输失败同类，从不当作调用方取消，也不留下部分结果；每次有字节的 Read 重新武装计时器，慢而活的流不会被切。0（默认）不安装任何空闲上界，适配器行为逐字节不变。Anthropic 适配器的传输失败现在可按身份匹配（`anthropic.ErrTransportFailed`），此前它是未导出类型，宿主的分类器认不出来。

OpenAI 适配器：缺失、超长或重复的 tool-call id 用稳定合成 id 修复（id 只在本轮对话内配对调用与结果，两端都由此处写入；仍拒收中途改 id 与不可解析的参数）；新增 `Config.DisableThinking`（发送 `thinking: {"type":"disabled"}`，DeepSeek/GLM 风格服务器接受；仅在显式开启时发送，其他服务器会拒绝未知字段——压缩摘要不需要思维链，而推理模型会把整个输出预算花在思维链上并返回被截断的摘要）；`finish_reason=length` 时 `RuntimeError.Partial` 携带已生成前缀（`json:"-"`，不影响收据比对；非流式与流式都填，content_filter 不填），宿主可拼接续写而不必从头再生成。流式传输失败归类为可重试的 `provider_error`，不再是未分类的原始传输错误。

MCP 客户端 `ToolOptions.Allow`：宿主的完整暴露白名单（按远端工具名）。只有白名单内的工具被物化；白名单里服务器未提供的名字是装配错误而非静默缺口；只有白名单内的工具计入 `MaxTools`——REA 这类列出 285 个工具的服务器因此可用，宿主只暴露审阅过的子集。`Effects` 仍可描述白名单之外的工具。不给 `Allow` 时行为与之前相同。

### SQLite

新增 `Store.Path()`：规范化的数据库文件路径，宿主可区分两个会话的账本而不触及 Store 内部。darwin 上 fail-fast：flock() 与 SQLite 的 fcntl() 记录锁在同一张表里，所有权锁会让 WAL 初始化报 `database is locked (5) (SQLITE_BUSY)`——这个错误只说症状不说原因；现在直接报出原因与出路（Linux 容器/VM，或本地用 `MemoryStore`）。

保持最小可信内核；无新生产依赖，SQLite schema 仍为 2。

## v0.8.4 — 看门狗停靠跨重启可观察

修复"看门狗停靠 → 关闭/重开 Engine → 同一 handle `AwaitBoundary` 超时"：`runErrors` 是内存态、重开后丢失，而 `recover` 此前跳过已 Suspended 的 Run，不重建观察边界。现在 `recover` 为看门狗停靠的 Run（Suspended + `crash_recovery`/`reconciliation_required` + Pending）重建持久观察边界，重开后同一 session/input handle 可观察到停靠状态并经显式 `SignalContinue` 恢复，不重放工具。

停靠提交本身仍不发布 Boundary（失败结算不得发布成功收据），进程内观察者依旧先看到 actor 错误（错误优先）；既有故障注入断言无需修改。集成故障测试同步看门狗语义：断言停靠形态（reason/pending，轮询等待）而非孤立 Running，事务回滚、零派发、恰一次执行的实质保障全部保留。

## v0.8.3 — 消息组边界投递与孤立 Run 看门狗

修复宿主/代理 inbox 消息拆分 canonical assistant/tool 组的协议缺陷：`planUnitStep` 仅在已接纳工具队列清空后才选择 inbox 投递。此前 `decision_accepted` 提交后、工具 prepare 前到达的合法宿主通知会插入 `assistant(tool_calls)` 与其 tool 结果之间，破坏 provider 协议与 canonical 组校验，并使已结算的等待无法推动下一次模型请求。已结算未观察的操作本就由操作循环优先处理，空队列即组边界；多调用组在所有 sibling 结果齐备后才投递。

新增调度器看门狗：controller 因提交错误退出后，`Running` 且无 controller、无停止意图、无恢复持有的 Run 不再静默悬挂——调度器按崩溃语义分类未结算 I/O（不重放、不退款），将 Run 挂起为 `crash_recovery`/`reconciliation_required`（Pending 携带 controller 错误），追加 `controller_lost` 事件，宿主检查账本后可显式 `SignalContinue` 恢复。看门狗不写 Boundary 记录（失败结算不得发布成功收据）；观察者的 actor 错误优先于停驻边界返回。`Created`/`Waiting` 无 controller 的 Run 分别由既有 resume 分支与 wait 触发自然复活，不由看门狗接管；调度器提前退出不再跳过孤儿检测。

回归：单/并行/启用 Context 的组边界投递（确定性组中注入 Store）、注入提交失败后的停驻形态/事件/提示/显式恢复/工具零重放。Cairn `repro/hostnotice` 在 v0.8.2+本地扩展基线上普通与 race ×3 均 exit 0。

## v0.8.2 — 对账查询不继承恢复资格

修复 Unknown→Lookup 路径的恢复资格遗漏：工具自报 `Unknown` 且携带 Error 的结果不再标记 `BusinessFailure`（未知结果不是已知负结果）；Lookup 对账落账（含重试重置）显式清除该标志，因此 v0.8.1 已持久化的 Unknown 行在重启重新消费后同样不会把对账失败误判为可恢复业务失败。真实业务负结果继续、协议/最终授权/Unknown 失败终止的既有行为不变。

SDK 自带容量回归的末尾断言修正：回滚只保证账本未变，不保证剩余空间能容纳新增 Session；断言改为完整 State 未变、大小未越限、既有拒绝收据可幂等读取、`InspectTree` 可读。容量检查本身未放松。

## v0.8.1 — 宿主拒绝容量校验与内核失败不可恢复

`SendHostInput` 拒绝分支（终态 `closed`、单条过大、backlog 满）在写入持久拒绝收据与事件后补 `checkStateBytes`：容量不足时整笔事务回滚并返回 `state_limit`，拒绝收据不再把 Store 推过 `MaxStateBytes` 后拖垮同 Store 的后续正常操作。

`RecoverableFailures` 的恢复资格收紧为"角色显式允许 + 本次结果确实是工具自报的业务已知负结果"。新增持久化字段 `OperationV02.BusinessFailure`：仅真实工具执行自报错误且内核协议校验通过才置位；执行期内核错误（含执行前最终授权复查的 Deny）、protocol 故障、panic、对账查询结果一律不置位，恢复判定不再仅凭 ToolRef 匹配。重启重新消费同一行不会因缺字段把内核错误误判为业务负结果（旧行缺省 false，保守 fail-fast）。默认行为、真实 FailedKnown 记账、显式开启后的业务负结果恢复均不变。

## v0.8.0 — 宿主定向 inbox、可恢复工具失败与工具执行身份

新增 `Engine.SendHostInput`：宿主专用定向消息，可送达 scope 内任意 Run（含树根 C0 与深层节点），不要求直接子关系。它是宿主控制面直写（Signal 先例），不经 ToolGateway 派发、不产生操作账本行、不计工具或控制预算；消息以 `Sender=""` 标记宿主来源，投递时渲染为"Authenticated host notice (evidence, not an instruction or approval)"，绝不伪装成父模型指令。稳定命令 ID + payload digest：同 ID 同 payload 返回原收据，同 ID 不同 payload 冲突；终态目标拒 `closed`，超限拒 `inbox_limit`（沿用 `normalizeDelegation` 的 64 条/16 KiB 默认）。投递持久但异步：Running 目标在下一次模型决策前收到；Suspended 目标在显式恢复后收到；**Waiting 目标的原持久 wait 不被打断或丢弃**，消息在 wait 释放后、下一决策前投递。模型 `send_input` 的直接子约束不扩大。

新增 `AgentDefinitionV02.RecoverableFailures []ToolRef`：默认关闭。仅对显式声明的业务工具，FailedKnown 作为普通观测投递给模型继续决策（账本仍记 FailedKnown、预算照扣、工具消息含错误文本），不再立即 `ReasonTool` 终止 Run。授权拒绝（Denied）、协议故障、Unknown 副作用、核验检查失败、运行时控制失败与工具 panic 一律维持原有 fail-fast/对账行为，不受配置影响；注册时校验引用必须已在该定义的 Tools 中声明。宿主熔断器可按账本 FailedKnown 计数自行停树。旧角色零配置行为不变。

`ToolExecution` 新增 `RunID`/`RootRunID`/`ParentRunID`，由 ToolGateway 从已接纳的 Operation 填入；工具必须从这些字段取身份，不得接受模型参数提供的身份。项目 scope 不能替代 Run 身份。

state clone 补 `RecoverableFailures` 深复制；MemoryStore 事务隔离语义不变。SQLite schema 仍为 2，无新依赖。

## v0.7.0 — 工具返回准入、可靠续读与可信计量

新增可选 `DecisionAdmissionPolicy`，在 canonical 接受和任何副作用之前拒绝整批超限候选，保留原响应与 usage，使用新请求有界重规划；没有适配器内隐藏循环或偷偷裁调用。可信工具声明完整编码回执上界，下一完整请求按估算器计入固定提示、schema、调用及结果；回执实际违约后保存真实观察并在后续派发前暂停。旧默认行为保留。

Toolkit 新增独立 opt-in `PagingTools()`：原字节 SHA 游标、UTF-8 安全分页、原字节 RFC6901 JSON 字段访问与有界 literal 检索；完整 ToolResult 编码上界、stale 检测及 anchored Root 保护。修复真实 Demo 长单行截断后错误报告 EOF 的问题；原 `Tools()` 列表不变。

OpenAI 新增可复用非流模型、完整 JSON 编解码与共享 usage 规范化，标准缓存不双计、扩展缓存依一致 total 归一化，原始计量保留；旧 SSE 入口兼容。`ModelResponse.Metering` 将可信协议终结计量和内容完成分开，合法 length 仍不可执行，网络断流和矛盾计量保留 Unknown，不追改旧失败。

新增近期 Pass + 全部非 Pass 的监督历史投影及 current-run `read_verdicts` 授权分页。独立监督每次仍重新评价，不复用旧 Pass；全部账本保留。新增受保护上下文估算下限、只在请求已 fit 时停止低收益 target 追逐，以及兼容 StopReason 的机器可读诊断。真实 SIGKILL、整批拒绝、UTF-8/转义长行、计量断流、历史前缀失效等回归见验证报告。

完整发布回归额外暴露 SQLite 取消收尾竞态：database/sql 的 Tx.done 可在驱动实际 ROLLBACK 之前置位，旧 deferred Rollback 返回 ErrTxDone 后过早复用 pinned connection。Update 与冷缓存 Load 改为由 Store 同步拥有事务完成，单条 SQL 仍可取消，Commit 前检查原 ctx；无 sleep、重试或 callback 重跑。真实驱动通道屏障回归能在旧实现确定性失败，修复后通过。原失败日志、确定性复现和源码补丁保留，不把自然重复未复现当根因证据。

保持最小可信内核；无新生产依赖，SQLite schema 仍为2，不提供 OS 沙箱或精确 provider tokenizer。升级方式及已实现边界见 `docs/UPGRADE-v0.7.md`。

## v0.6.0 — 可拒绝、可溯源的有界上下文压缩

micro 每步只归档一个旧工具结果，校验真实 manifest 后重新测量完整请求；semantic 从完整旧组的最小乐观前缀开始，每批默认最多8组，真实摘要后再规划。不为不可达到的 target 重复压缩相同 coverage，近期原文、pins、完整 siblings 和 canonical 不删的边界保留。

新增 `SummaryQualityPolicy`、`SummaryFact`、`ValidateContextSummary` 和可选宿主 `SummaryValidator`。默认可见文本至少16 rune、摘要链最多4代；可要求逐来源覆盖和关键事实逐字保留，校验失败不安装新 view，实际请求用量仍结算。它们不是通用语义等价或无矛盾证明；同步可信回调必须有界并协作响应 context。

新增 `read_context@1`：由当前 run 有效 view 绑定的分页索引与完整 canonical Message JSON 字节回读，携带来源、版本、size/SHA256，受同一 Gateway 授权／审批／预算及大小边界控制。恢复提示有界，不依赖摘要自行生成 references；fork 不继承 parent 的隐藏原文定位权限。独立监督器也能走同一只读入口。

`ContextView.SummaryGeneration` 持久化摘要代数，旧零代有摘要按1计；达到上限且有新来源时从 canonical 重建，而非无限递归旧摘要。原文放不进 compressor 则保留已有视图并按容量安全继续或暂停，不绕限代。新增 protocol tokenizer 包装与元数据、可选严格声明检查；默认 bytes/3 仍明确是 heuristic，非真实计费 token 或上界证明。

新增规划、质量负例、真实 Engine、监督回读和 SQLite 审批重开回归，以及可复跑20案摘要评估工具。完整压力、实际模型结果与已知失败见 `docs/VALIDATION.md`；不把离线夹具当真实模型质量，也不据此宣称全面超过 Norma。SQLite schema 仍为2，无新生产依赖；新增字段／提示／工具 schema 会影响请求容量和恢复配置，升级见 `docs/UPGRADE-v0.6.md`。

## v0.5.0 — 可选接入与标准能力

新增 `adapters/anthropic`：Messages text/tool_use SSE、工具历史配对、累计 usage、metadata-only Artifact。单 HTTP attempt，无重试／重定向，部分流不发布工具调用；thinking／视觉／server tools 等未支持内容失败关闭。原 OpenAI Chat Completions 适配器保留，不增加 Responses API。

新增 `toolkit`：显式根下有界 read/list/glob/grep；单独 opt-in 的 CAS write/edit 与绝对可执行命令工具。Linux fd/openat 路径约束、符号链接拒绝、原子写／保守 Unknown、命令取消和输出限额。其他平台不偷偷弱化路径边界；shell 不是沙箱，默认不继承宿主环境。

新增 `adapters/mcp`：固定 2025-06-18 stdio tools 子集，初始化、分页发现、冻结 schema、并发 JSON-RPC、取消与 Close。默认 NonIdempotent，不信任 annotations，不自动读取资源或重试未知外部效果；尚无 Streamable HTTP/OAuth 等完整协议能力。

新增 `skills`：真正 YAML frontmatter 解析与严格有界校验、只含元数据的 Catalog、宿主显式 Inspect/Activate/Apply、防御复制和注册前指令集成。allowed-tools 不是授权，不自动执行脚本／加载资源／动态改变运行定义。新增唯一依赖 yaml.v3 v3.0.1，仅供可选 skills 包使用。

新增 `kit`：单模型构造、会话 Prompt、原 Handle/Boundary、逻辑模型别名显式绑定，以及有界非阻塞模型文字显示队列。显示流允许丢片并计数，不冒充持久审计。复杂监督／子角色可 Attach 原 Engine，未新增 Agent 循环、隐式批准、预算补齐或恢复自动放行。

新增 `examples/quickstart` 与默认离线 `cmd/agent`；CLI 显式选择真实模型、根目录、写／shell、MCP 和技能，冻结操作展示后逐次批准；拒绝／超时不会写入。保留原全部核心回归、故障与压缩验证。具体验收以 `docs/VALIDATION.md` 为准；本版未测真实 LLM 成功率，未重跑 v0.4 长压力矩阵，也不宣称全面超过 Norma。

全部执行仍走原 controller/Gateway，五对象、审批／预算／Unknown、独立监督和 canonical 合同不变，SQLite schema 仍为 2。可选模块不等于常驻平台、OS 沙箱或生产成熟度认证。

## v0.4.0 — 最小单元热路径优化

本版保持可嵌入执行内核，不新增平台服务、跨会话记忆、供应商绑定或宏观编排框架。五对象、同一 controller/Gateway、全树预算、审批、Unknown 对账和 canonical 证据合同不变。SQLite schema 仍为 2，无新依赖。

### 调度、观察与等待

本地 scheduler 移除固定 50ms tick，改用事件、执行 context 取消通知与最近 wait/deadline/活跃预算单次 timer。无业务变化不提交 State；可靠 control mailbox 读取持久 StopIntents，取消优先，保留提交后启动、并发准入和恢复 hold。

新增可选 `BoundaryStore` 以及 `State.Clone()` / `Boundary.Clone()`。MemoryStore 与 SQLite 提供边界窄读和按 Segment 一次性通知。AwaitBoundary 原子化为“先注册、再读、被唤醒后重读”，不因 Waiting yield 空转，错误与关闭可唤醒；旧 Store 包装器保留轮询 fallback。MemoryStore 的已提交 revision 不再原地修改，Load 的防御复制移出锁外。

内部 wait_agents 取消／失败精确核验身份并在同事务完成 FailedKnown、wait_cancelled、真实观察、审计和 WaitRecord 清理；迟到正常结算不能覆写取消。合法 pause/crash wait、外部 Unknown 与预留敞口不改变；不回填历史孤立 wait。

### 上下文与 SQLite

新增显式 `ContextPolicy.ProtectionMode=settled_exchange` 与独立 `KeepRecentExchanges`。普通 root 可压缩更旧的完整且全部 terminal+Observed 的工具组，近期组、后缀、Goal/Input、pins 和未收束工作保留。micro/semantic 共用资格，Snapshot 新增 `OperationObserved`，缺失事实 fail closed。旧 whole_user_turn 默认与 fingerprint 保持兼容，摘要默认预算仍为每周期 2／每 Run 8。

SQLite 固定连接检查 data_version 和 total_changes，外部或本连接维护写入、连接替换使缓存失效；durable commit 后才发布 detached cache 与通知。journal/audit 投影增量更新，兼容任意历史改写、cursor 交换与截断；COMMIT 失败显式尝试回滚。保留完整 snapshot、WAL/FULL、跨进程独占锁与完整编码验证。

### 验证与边界

新增通知竞态／注销、观察错误、空闲无轮询、执行 context 更换、取消等待、SQLite 缓存／外部修改／WAL 快照绑定与 root 20 轮公开 API 回归。压力工具增加 BoundaryStore 透明计量和显式 legacy-observer 对照，原 15 组负载不改变。最终结果以本版验证报告及原始压力证据为准。

未实现：typed/write-set 事务、精确增量容量、记录级权威 Store、blob/snapshot 去重和 schema 迁移。其他树／命令观察与 Close 的部分轮询保留。State 增长与全量容量检查仍是已知成本；详见 `docs/UPGRADE-v0.4.md`。

## v0.3.0 — 单 Agent 单元加固

本版在 v0.2 自动上下文压缩与子 Run 树的实现上改进执行内核。主、子 Agent 复用同一循环，不增加独立的弱化执行路径。公共接口保留，SQLite schema 仍为 2。

### 架构与正确性

controller 拆分为生命周期／I/O 路由、唯一持久提交、无副作用步骤规划、操作观察、模型决策、监督与完成组件。一个单元同时只能拥有一个 I/O 步骤；完成结果绑定 epoch、segment、序号和 kind，操作结算复核冻结 lease 与 attempt。请求新增 `Snapshot *StepSnapshot`，完整请求仍保存摘要并按唯一 RequestID 原子结算。

策略全部字段先校验再选分支。空完成、畸形 JSON、无效工具调用不能通过 NeedInput 或 Calls 分支被忽略。保留有效 NeedInput 优先、工具伴随文字只是注释的行为。监督严格解析字段并共用 verdict 校验，非法 kind 不能被 ReadOnlyChecks 掩盖；checks-only 仍是合法的暂定证据请求。

完成提交新增本单元不变量检查，阻止未结算模型请求、未观察／未执行工具、Unknown／外部 InFlight 或未完成监督被发布成成功。父节点原有 join、宿主命令与 inbox 约束不变。

重启与无 actor 的 pause/cancel 共用中断 I/O 分类。异常退出后尚未提交结果的外部动作转 Unknown，孤立模型请求标 interrupted 并保守结算未知费用敞口，不退剩余预留。Store 读故障不再被当作“没有 Unknown／预算未超”，也不能继续启动 I/O。人工对账结果同样验证 JSON 和 Artifact scope。

最终冻结后的 main／compact 请求再次检查完整窗口准入，步骤元数据、身份与规划后字段的额外开销不能绕过容量限制。原有监督证据窗口检查保留。

### 接入与状态隔离

新增 `Engine.ValidateAgent`、`ValidateRegistry`、`InspectUnit`、`OpenRun`，以及 `RunHandle.Snapshot`。新增 typed `Approve`、`Reject`、`ProvideInput`、`Continue`、`Reconcile`，绑定实际展示 Boundary，并通过原 Signal 执行 scope、Pending、checkpoint、expiry 与稳定 ID 幂等检查。

Engine 构造阶段拒绝 typed-nil 模型、策略及可选接口插件。nil Authorizer 仍默认拒绝，不隐式放宽权限。

MemoryStore 与已知 DTO 使用逐字段深复制，保留 map/slice/pointer/RawMessage 隔离和事务前后副本，避免 JSON roundtrip 与 nil RawMessage 变成 `null`。ContextSnapshot 活插件保留宿主接口身份，仅数据隔离；插件内部状态仍由宿主同步。

新增离线 `examples/unit`：同一角色作为主子单元、等待、child NeedInput、typed 恢复、稳定 ID 重试与只读诊断。它不依赖 API Key 或网络。

### 验证与兼容

新增 Engine 级对抗回归、步骤／完成不变量测试、深复制全字段隔离测试、typed API 契约、fuzz 入口和可在 v0.2 原版原样运行的端到端基准。原 SQLite、SSE、上下文、树权限与真实子进程崩溃测试保留。具体命令、数量、性能和失败记录见 `docs/VALIDATION.md`，不复用 v0.2 数字。

有意收紧：依赖空输出完成、未知 verdict 字段静默忽略、非法决策字段被跳过、typed nil 晚失败或跨 scope Artifact 对账的代码必须修正。旧公共接口仍可使用；升级先备份并正常暂停／重开，不承诺执行中热替换或未收束任务安全降级。新字段可被旧 v0.2 二进制忽略并丢失，不应让旧版回写 v0.3 活动状态。

本版没有改变可信宿主模型，不增加 OS 沙箱、分布式执行、普遍 exactly-once、外部回滚或“永不出错”保证。业务工具、授权政策、真实模型供应商和生产负载仍需专项验收。

## v0.2.0

已交付自动上下文投影／摘要、同 Engine 子 Run 树、祖先预算、权限收缩与整树恢复。历史实现与验证见 `docs/history/`；原 v0.2 源码发布包不被本版覆盖。
