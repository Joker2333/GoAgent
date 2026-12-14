# 同一个 Agent 单元：离线执行、NeedInput 与类型化恢复

在仓库根目录运行：

```sh
go run ./examples/unit
go test ./examples/unit
go test -run TestUsability .
```

该示例实际使用 SDK 的 controller、工具网关、角色委托、持久等待、Pending 和 Signal 路径，但 `Model` 是确定性的宿主 Go 函数，**不是真 LLM**。它不访问网络、不需要密钥、不调用外部工具；`NewMemoryStore` 明确表示非持久执行。

仅注册一个 `unit@1` 定义及一个 `offline` 模型，根和子都使用同一定义、模型与策略。根通过 `spawn_agent` 委托同单元子任务并 `wait_agents`；子返回 `Decision.NeedInput`。宿主观察树边界，展示子请求，用 `OpenRun` 得到子句柄，然后显式提交输入。子完成后根 join，并输出主子诊断。

```go
stopped, err := engine.AwaitTreeBoundary(ctx, root.RunID(), scope)
// Check err; present stopped.Node to the authenticated host.
boundary := stopped.Node // Keep the exact displayed boundary.
child, err := engine.OpenRun(ctx, boundary.Run.ID, scope)
// Check err.
resumed, err := child.ProvideInput(ctx, scope, boundary, "host-label-1", "blue")
```

恢复 helper 的共同约定：`ctx, scope, boundary, stableSignalID, payload`。`Approve` / `Reject` 的 payload 是审计 basis，`ProvideInput` 是非空文本，`Reconcile` 是明确且已知的 `ToolResult`；`Continue` 不带 payload，只能恢复非审批、非输入、非 Unknown 的 suspension。所有合法 helper 仍调用原 `Engine.Signal`，保留其原子 checkpoint、Scope、过期、回执、恢复 hold 及权限检查。`Approve` 不是输入或 Unknown 的替代品。

保留原句柄、原已展示 `Boundary`、稳定 ID 和相同 payload 重试，得到相同 segment；同 ID 改 payload 会冲突。**不能拿新 Snapshot 替换已展示边界，再重放一个旧批准**。新 `Pending` 需要新的宿主决策和 ID。helper 不会自动批准、ACK、补预算、移除 `RecoveryHold` 或重试未知外部效果。

`Snapshot(ctx, scope)` / `InspectUnit(ctx, id, scope)` 是只读的当前单元诊断；即使句柄已经旧了，也观察当前 Run，而不是句柄历史 segment。`AwaitBoundary` 仍然是历史 segment 绑定的 observer。诊断包含当前边界、活跃模型请求、Unknown operation、Run 内工具和验证队列、等待、inbox、宿主命令队列、叶至根预算账户、树版本与恢复 hold，并给出建议的宿主操作名。所有返回值都是独立副本；它不会把 inbox 消息标成已处理。预算账户统计各自整个子树，`Run.Counters` 仍然是该 controller 的本地计数；时间统计是已持久化值，不是实时估算。

可选的 `ValidateRegistry` / `ValidateAgent` 在 Start 之前只读检查角色依赖、模型/策略/工具、Context 与 compressor/supervisor 静态容量。它不会调用模型或授权器、创建 Run、保留预算或注册定义，不保证未来证据一定能装入模型窗口。角色可以按任意顺序 Register，完成注册后再 ValidateRegistry。未开启 Context 且未提供 supervisor 窗口的 v1 配置仍保留原兼容行为。
