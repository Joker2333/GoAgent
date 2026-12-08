# 变更记录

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
