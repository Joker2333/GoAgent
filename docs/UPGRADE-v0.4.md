# v0.4 升级与接入指南

本版只优化最小 Agent 单元内部的调度、边界观察、内部等待生命周期、上下文候选策略和 SQLite 访问路径。没有新增跨会话记忆、分布式编排平台、后台摘要服务或模型供应商绑定。职责边界见 [SDK-BOUNDARY.md](SDK-BOUNDARY.md)。

## 不改配置即可获得的变化

本地 scheduler 从固定 50ms 周期改为提交事件、执行 context 取消事件与最近到期的单次 timer。没有业务状态变化时不提交完整 State。祖先活跃时间并集、持久 StopIntents、commit-before-launch、MaxConcurrent 与 RecoveryHold 保持原有约束。一次调度事件仍可能完整读取、扫描 State，不是记录级调度器。

MemoryStore 和 SQLite 实现可选的 `BoundaryStore`。公开 `RunHandle.AwaitBoundary` 会在适配器支持时先注册一次性通知，再读取指定 Segment 的防御副本；通知只是提示，返回结果以已提交账本为准。回滚不通知、无关提交不广播，观察 context 取消会注销通知。actor 或 scheduler 异常和 Engine/Store 关闭会唤醒观察者。Waiting 让出 actor 并不等于边界完成。

内部 `wait_agents` 在取消或失败时会精确核验账本身份，写入 `FailedKnown` / `wait_cancelled`，真实追加观察、收据与审计，再在同一事务内覆盖或删除 WaitRecord。迟到的正常结算不能覆盖已取消结果。暂停或 crash 后仍合法的等待不被提前关闭；外部 Unknown、未知费用敞口不被自动改成成功或退款。本版不迁移修复历史孤立 wait。

SQLite 保留 schema 2、WAL/FULL 与进程独占锁。完整 snapshot 仍是权威数据；缓存避免反复解码，operation_journal 与 audit_events 仅更新发生变化的投影，任意旧事件改写和截断仍受支持。缓存只在成功提交后发布，读仍返回防御副本，版本与连接变化会失效缓存，损坏不会回退旧缓存。首次读取、外部改动和 Update 的完整编码验证成本仍在。

## 普通 root 的长目标：显式选择 settled_exchange

旧配置继续保护整个当前 user turn。一个 user Goal 内持续执行工具，仍可能因为没有可压缩旧 user turn 而安全暂停；本版没有悄悄改变它。

如果宿主允许在同一 Goal 内压缩已经完成且已观察的工具组，可显式设置：

```go
p := agent.DefaultContextPolicy()
p.CompressorModel = "compact"
p.ProtectionMode = agent.ContextProtectionSettledExchange
p.KeepRecentExchanges = 3
// p.MaxRequestsPerRun 默认仍为 8；长负载需由宿主显式配置摘要预算。

worker := agent.AgentDefinition{
    ID: "worker", Version: "1", Model: "main",
    AgentDefinitionV02: agent.AgentDefinitionV02{Context: p},
}
```

主、压缩、监督模型的可信容量元数据仍按原合同配置。新模式对根和子单元使用同一套内核规则，不新增第二条 I/O 路径。

- `ProtectionMode` 零值或 `ContextProtectionWholeUserTurn`：旧规则。显式 whole_user_turn 归一化为旧零值，旧默认策略 JSON 与 fingerprint 保持兼容。
- `ContextProtectionSettledExchange`：保留最近 N 个完整且 settled 的 exchange 及其后缀。`KeepRecentExchanges` 零值归一化为 3，与旧 `KeepRecentTurns` 独立。
- 完整组中的每个 Operation 都必须明确 terminal 且 Observed。Unknown、Prepared、InFlight、未观察、缺失状态和不完整配对不能成为候选，也不能挤占最近 settled 组的名额。
- Goal、Input、pin、人工新指示、独立控制或 inbox 材料保留。microcompact 与 semantic compact 使用相同候选资格。来源、摘要引用、CAS、请求冻结和 digest 检查不放松。

`ContextSnapshot.OperationObserved` 是新模式需要的真实账本事实。宿主自定义 context 插件若自行构造 Snapshot，不能虚构此字段；缺失观察事实会 fail closed。新策略与保留数量纳入配置 fingerprint。默认摘要上限仍为每周期 2 次、每 Run 8 次，实际还受请求、token、活跃时间等预算约束。

公开 API 的 20 工具轮回归显式设置了 `MaxRequestsPerRun=64`：旧模式第 5 次工具后 context_blocked，新模式完成 20 轮并调用 9 次摘要。这个结果证明新候选策略可工作，不证明默认 8 次摘要足够所有长任务，也不构成真实 LLM 摘要质量保证。原始结果见本版验证与压力目录。

## 自定义 Store 的兼容方式

原有 `Store` 接口不变。只实现 `Load` / `Update` / `Close` 的 Store 或包装器继续走旧的 5ms 全量读取 fallback，不会被内核偷偷解包绕过故障注入、计量或授权包装。

想启用窄读观察，包装器必须真实转发整个可选接口：

```go
type BoundaryStore interface {
    LoadBoundary(context.Context, SegmentID) (Boundary, bool, error)
    WatchBoundary(SegmentID) (<-chan struct{}, func())
}
```

它不是订阅事件日志：Watch 为一次性提示，调用者必须在读取前注册、唤醒后重读，并调用返回的 cancel。实现应只对成功提交后发生变化的指定边界发提示；Close 唤醒全部。返回 DTO 必须隔离，不能泄露内部 map/slice/pointer。`State.Clone()` 和 `Boundary.Clone()` 提供 SDK 已知 DTO 的字段级防御复制。

SQLite Watch 是进程内提示，不主动监控绕过 Open 独占锁的非法外部写者。之后的 Load、LoadBoundary 或 Update 会检查数据库版本并发现外部修改；它不提供跨进程消息总线或跨进程缓存一致性订阅。

本轮只替换 AwaitBoundary 的热路径；AwaitTreeBoundary、typed WaitAgents、命令收据和 Close 的部分观察轮询仍在，不能将本版称为“全部无轮询”。

## 升级与剩余工作

先备份，再正常暂停、关闭并使用新版重开。schema 仍为 2 不代表可把使用新策略的活动状态交给旧二进制回写；旧程序可能忽略新字段。没有执行中热替换或未收束任务安全降级保证。

本轮不宣称实现了 typed/write-set 事务、精确增量容量账、记录级权威 Store、blob / frozen snapshot 来源去重或 schema 迁移。canonical、完整请求、摘要输入快照和历史 ContextView 仍保留，因此长任务 State、复制、编码和容量检查仍会增长。它们属于下一阶段内核优化，不是把它们划给上层就算解决。

`finishStoppedWait` 当前镜像通用非 Completed 终态的 bookkeeping；以后修改通用 finish 时必须同步或收敛成公共内部 hook。真实 timer 仍使用 `time.NewTimer`，Clock 接口未扩为可注入 timer 工厂。

验证命令及实测结果见本版 [验证报告](VALIDATION.md) 和 `test-results/optimization-v04-20261207/`。所有离线压测数字只反映指定夹具、机器和测量方法，不是生产 SLA。
