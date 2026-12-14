# 单 Agent 单元：v0.3 实现与接入契约

v0.3 优化的是已有 SDK 的执行内核，不是再套一层 Agent 框架。主 Agent 与子 Agent 仍由同一个 controller 执行，仍使用相同的 Gateway、模型派发入口、预算和恢复账本。原有上下文压缩及多 Agent 树能力保留。

这份说明对应实际源码；验证数量与性能数据见 `VALIDATION.md`。v0.2 的完整机制说明保存在 `history/IMPLEMENTATION-v0.2.md`，没有把旧数字当作新版本验收结果。

## Session、Run 与采样步骤分层

`Session` 持有会话历史、累计用量和单活跃 Run 约束。`Run` 对应一次有不可变目标、独立预算与明确终止边界的任务，可包含多轮模型采样、工具观察、人工输入、压缩和独立监督。v0.3 不另建一个与既有 Run 语义重叠的持久 Turn 对象。

一次模型采样是一个冻结的步骤：`ModelRequest.Snapshot` 记录 ExecutionEpoch、Checkpoint、目标、checklist 版本与内容，以及授权快照摘要。完整请求还包含当次实际消息、工具 schema、模型与用途，原样保存在 RequestRecord 并计算 SnapshotDigest。适配器收到防御性副本，不能通过修改传入请求改变已保存的上下文或授权。

Checkpoint 表示构造请求时的账本位置，不保证响应回来时仍相同：暂停等控制允许在 I/O 中到达。响应接纳检查 Run、Segment、ExecutionEpoch、请求归属和完整摘要；不会仅因正常停止控制增加了 Checkpoint 就丢掉真实模型费用。主请求、独立监督与压缩都沿用这一个入口。

## 执行循环的职责边界

`controller.go` 只负责 actor 生命周期、控制优先、单 I/O 所有权与完成路由。`controller_commit.go` 是活动 Run 的唯一写入口，负责 segment/epoch 围栏、原子审计、预算活动计时和容量限制。它不被业务插件绕过。

`controller_step.go` 包含无副作用的 `planUnitStep`。它从一次 Store 快照决定下一步，再由执行器执行：停止意图优先，随后检查时间预算和操作账本；Unknown 查询、审批、已准备工具派发以及已结算结果观察优先于下一次模型。之后处理宿主命令、等待、inbox、deferred finish、监督与工具队列。规划本身不写账本、不调用模型、不执行工具。

`controller_operation.go` 管理工具准备、授权、结果结算与观察；`controller_model.go` 管理模型费用结算与决策接纳；`controller_verification.go` 负责独立监督证据与 verdict；`controller_finish.go` 只在满足本单元与子树约束后发布终态。拆分后没有第二条简化执行循环，也没有子 Agent 专用的弱化路径。

每次外部 I/O 都有 actor epoch、segment、步骤序号和 kind。一个单元同时只能拥有一个 I/O 步骤。陈旧或重复完成不能结算新步骤；操作结果还检查 OperationID、RunID、scope、状态、冻结摘要、工具版本、幂等键和 attempt 序列。恢复后延续既有操作时允许操作原 Segment 早于当前 actor Segment，不能因此换键重做。

## 决策不是成功证明

模型响应必须完整，usage、JSON 和工具调用先通过协议验证。策略也不是可信执行入口：自定义策略产生的全部 Calls 与 JSON 都要先验证，再决定 NeedInput、工具还是 final 分支。空决策、空白回答且没有有效结构化结果、或仅 JSON `null` 的空回答不能变成 Completed。

兼容 v0.2：NeedInput 与有效 Calls 同时存在时，NeedInput 优先，Calls 不执行也不留在待执行队列；Calls 与文字同时存在时，文字仅为本轮注释，不被当成最终回答。无论走哪个分支，其他字段里的畸形 JSON 或调用都不能被掩盖。JSON `{}`、`[]`、`false` 或 `0` 仍是明确结构化结果；语义是否达成目标应由 acceptance 和独立监督判断，而非靠非空检测。

监督模型输出使用严格 JSON 字段解析，拒绝未知字段和尾随内容。Verifier 和监督模型共享 `validateVerdict`：非法 kind 不能藏在只读检查请求旁边。仅 ReadOnlyChecks 的 provisional 请求仍合法，但不是 Pass。核验工具继续走同一个 Gateway，只读分类、授权、预算和观察账本不变。模型返回 Calls 及结构化 verdict JSON 时，JSON 也必须有效；普通工具注释文字不要求伪装成 verdict JSON。

监督证据引用必须真实存在、属于当前 Run，并处于成功且已观察状态。主模型或 child 的结论仍不是业务成功的证据。

## 完成与中断必须守住的条件

`Completed` 的事务内检查要求：没有未结算模型请求，没有 Unknown 或外部 InFlight，没有未观察操作，没有 Prepared 操作或待执行工具，没有待完成监督。原有 guardFinish 继续阻止父节点跳过未结束孩子、待处理宿主命令和未处理 inbox；自动 join 后仍需重新决策。

失败和取消可以明确终止未执行队列，但不能把未知外部效果当作已回滚。工具已经返回而提交失败时，外部效果可能已发生；SDK 不会因抛错就重放。

v0.3 将异常退出的分类抽成 `unit_recovery.go`，重启与无 actor 的 pause/cancel 共用。外部 InFlight 转 Unknown 并发布 reconciliation 边界；孤立的 in-flight 模型请求标 interrupted，UsageSettled 原子完成并保守记录未知敞口，剩余 token 预留不退款。这样“actor 已退出，再请求暂停”也不能绕过对账或漏记费用。

Store.Load 失败不再在 Unknown 或时间预算检查中被吞成“没有风险”。无法读取预算账本时不启动新的 I/O；无法提交时向观察者返回错误，保留最后已提交状态。故障修复后需要重新检查、暂停／对账或重开恢复；不是自动无限重试。

人工 SignalReconcile 也要验证 ToolResult 的 JSON 与 Artifact scope。认证身份可以提供外部观察结果，但不能把另一个租户的 Artifact 引入当前历史；合法 Artifact 引用与结果一起落账。

## 更少手填字段的接入方式

注册全部角色后，调用 `ValidateRegistry()`；对尚未注册的定义可调用 `ValidateAgent(d)`。这些是无 I/O 的配置预检，检查角色闭包、模型和工具注册、必要容量及插件空值，不承诺未来证据一定装得下。构造 Engine 时已提前拒绝 typed-nil 模型、策略及可选接口插件；nil Authorizer 仍保持默认拒绝，不自动放宽权限。

`InspectUnit(ctx, runID, authenticatedScope)` 或 `RunHandle.Snapshot(ctx, authenticatedScope)` 返回当前单元的一致快照，包括 Run、当前边界、活跃请求、Unknown、队列、等待、inbox、宿主命令、祖先预算、RecoveryHold 和建议宿主操作。它不 ACK、不唤醒，也不批准。`OpenRun` 只获取已有 root/child 的当前观察句柄。

人工恢复推荐使用 typed helper，显式绑定**实际展示给人的 Boundary**：

```go
b, err := h.AwaitBoundary(observeCtx)
if err != nil { return err }
if b.Run.Reason == agent.ReasonInput {
    // executionCtx 是宿主拥有的执行生命周期，不是短命 HTTP context。
    next, err := h.ProvideInput(executionCtx, authenticatedScope, b,
        "stable-input-123", "已核实的补充信息")
    if err != nil { return err }
    _ = next // 后续观察新 Segment。
}
```

同类方法是 `Approve`、`Reject`、`Continue`、`Reconcile`。全部仍调用原 Engine.Signal，保留 scope、checkpoint、Pending、expiry、幂等与 recovery-hold 检查；没有新的批准通道。相同句柄、原 Boundary、稳定 ID 与相同 payload 可重试；换 payload 必须冲突。不要为重试重新加载最新 Pending，也不要用旧审批去批准下一个 operation。`Continue` 不回答输入、不批准、不清 Unknown，也不增加预算。

完整零网络示例：`go run ./examples/unit`。它用同一角色定义运行主子单元，展示 spawn、wait、child NeedInput、typed 恢复、稳定 ID 重试与诊断；模型为确定性离线夹具，不是真实 LLM。

## 状态隔离与性能

内存 Store 仍在 Load、事务前和成功提交后进行深复制。v0.3 对已知持久 DTO 实现逐字段复制，保留 nil 与非 nil 空集合的区别，不再把 nil RawMessage 变成 JSON `null`，也不通过 JSON marshal/unmarshal 复制整棵 State。slice、map、指针、RawMessage 和嵌套请求快照均需要独立存储。

ContextSnapshot 中标为 `json:"-"` 的 Estimator/Compressor 是活宿主依赖，不是可复制的数据。复制上下文时保留其接口身份，只隔离数据；常规压缩计划在持久化前清掉这些接口。插件必须自行保证并发安全，SDK 不会复制 mutex、闭包或插件内部状态来伪造隔离。

这一优化首先减少 MemoryStore 与活动 actor 的快照成本。SQLite 仍使用全量 JSON snapshot 和操作账本 SQL 重写，schema 保持 2；不能把复制微基准的倍数当成 SQLite 吞吐或真实 LLM 速度。端到端与复制微基准的具体输入、命令和结果分别保存在验证证据中。

## 兼容与责任范围

现有 Engine/Session/RunHandle/Signal、Model/Strategy/Tool 接口保留，新增 API 为 additive。SQLite 未升级 schema，v0.2 的记录缺少 StepSnapshot 时保持可读；恢复会分类未知状态，不重演已提交副作用。升级先备份数据库与 Artifact，再使用正常暂停、重开和整树恢复步骤；不要在执行中热替换二进制，未收束任务不承诺安全降级。

严格校验属于有意收紧：依赖空输出完成、非法 verdict 字段被忽略、typed nil 被晚发现或跨 scope Artifact 对账的接入需要修正。业务代码只应依赖公共 API，不应依赖 controller 私有文件或内部步骤类型。

这一版没有给进程内插件添加 OS 沙箱，也不提供普遍 exactly-once、外部回滚、无损摘要或永不出错保证。真实供应商行为、业务工具的去重承诺、授权政策、磁盘与网络故障、生产负载仍需要宿主专项验收。v0.3 的价值是把可验证的不变量放到执行边界并用回归守住，让问题更早被拒绝、可观察并可恢复，而不是把失败掩盖成成功。
