# State 深复制优化与验证

## 范围与行为

状态复制子模块的变更仅涉及 `store.go`，新增 `state_clone.go`、`state_clone_test.go`、`state_clone_benchmark_test.go`。该子模块没有改变 SQLite adapter 或预算／权限策略；其他 v0.3 核心改动见单元架构文档。复制基线保留在本仓库 benchmark 中，与新实现同进程、同构建比较；备份 `/home/ubuntu/go-agent-sdk-pre-v03` 仅用于只读核对原文件。

`clone[T]` 针对 State、*State、Run、Message、[]Message、ModelRequest、ContextSnapshot、CompactionInput、CompactionRecord、json.RawMessage 使用显式复制；未知类型仍保留原 JSON roundtrip 行为。生产代码不使用 reflect，不遍历宿主插件、互斥锁或运行时对象。

State 的所有可变持久数据均独立复制，包括所有 v0.2 容器、Run.Roles、权限原始 JSON、操作结果和审批指针、信号 Resolution、边界 Run、预算 Operations map、Reservations.Accounts、上下文替换消息/摘要/引用、压缩输入及其 ContextSnapshot/ModelRequest。v0.3 新增 ModelRequest.Snapshot 的 *StepSnapshot 和 Checklist 切片也在覆盖范围内。多个字段原本共享的 buffer 在复制后亦分别独立。

nil map、slice、pointer 与非 nil 空集合保持区别。json.RawMessage 保持原始字节，nil 不变成 `null` 字节；不对 JSON 空白、转义、数字进行归一化。time.Time 直接值复制，保留 monotonic 信息与 Location。MemoryStore Update 继续在回调前和发布前各复制一次，未减少事务隔离；回调外保留的输入/状态指针和 Load 返回值不能修改已提交数据。

### 插件例外（明确而非隐式复制）

ContextSnapshot.Estimator / Compressor 是 `json:"-"` 宿主依赖，不是可复制的状态。定向 clone 保留这两个接口的**同一身份**（含 typed nil），不执行、不复制插件实现，不 panic，也不经 JSON 将其静默删除；其余数据全部隔离。正常压缩规划原本就会在持久化前清空接口。定制内存快照若保留接口，宿主仍负责插件内部可变状态的同步；Store 的数据事务回滚不回滚宿主插件副作用。曾经的拒绝插件方案已删除，当前测试验证身份保留，已有 `TestContextV02NonReducingSummaryRejected` 兼容通过。

## 实际验证

环境：2026-12-07，Go 1.27.3，linux/arm64，benchmark 名称显示 GOMAXPROCS=6。

以下命令均实际成功：

```sh
go test -count=1 ./...
go test -race -count=1 -run 'TestStateClone|Test.*Store|Test.*Copy|Test.*Isolation|Test.*Rollback|TestContext' ./...
go test -run '^$' -bench '^BenchmarkStateClone' -benchmem -benchtime=500ms -count=3 .
go test -race -run '^$' -bench '^BenchmarkStateClone$/(Small|History)/' -benchmem -benchtime=100ms -count=1 .
```

全量覆盖主包、artifact/openai/sqlite adapters、examples/unit、integration。定向 race 同样通过，包括新测试并发 Load、Update、逃逸回调状态突变的隔离检测。

测试递归填充/检查每个 State 可达字段：值完整性、全部 slice/map/pointer 地址隔离、源与副本双向突变、nil/空保留和 JSON 编码一致性；新增字段若未复制会直接失败。反射仅在测试中使用。另有共享原始 buffer 拆分、原始大整数/转义/空白保留、时间值、State 指针、StepSnapshot Checklist、插件及 typed nil、MemoryStore 成功/错误/取消/panic 回滚测试。

## 性能（普通构建，3 次中位数）

基准包含完整嵌套 State：小型 1 Run × 8 Messages；中型 8 × 32；历史型 32 × 64。JSON 体积分别为 76,292、1,854,601、14,022,739 字节；消息在 session/run/boundary/request/compaction 等真实记录中重复存在，并非仅一份 Messages。

| 操作 | JSON 基线 ms/op | 定向复制 ms/op | 加速 | 基线 B/op | 定向 B/op | allocs/op 基线 → 定向 |
|---|---:|---:|---:|---:|---:|---:|
| State 小型 | 1.046 | 0.0657 | 15.92× | 233,428 | 77,376 | 724 → 328 |
| State 中型 | 22.046 | 0.9738 | 22.64× | 9,948,975 | 1,582,693 | 13,526 → 5,921 |
| State 历史型 | 162.946 | 7.3648 | 22.12× | 88,182,157 | 11,822,526 | 96,434 → 42,415 |
| MemoryStore.Load 小型 | 1.069 | 0.0662 | 16.13× | 235,148 | 77,376 | 725 → 328 |
| MemoryStore.Update 小型 | 2.148 | 0.1363 | 15.75× | 471,381 | 154,945 | 1,452 → 657 |
| MemoryStore.Load 历史型 | 164.177 | 6.4048 | 25.63× | 74,515,334 | 11,822,526 | 96,411 → 42,415 |
| MemoryStore.Update 历史型 | 326.085 | 13.9529 | 23.37× | 149,032,632 | 23,645,243 | 192,835 → 84,831 |
| Run（32 Messages） | 0.3841 | 0.0165 | 23.32× | 90,650 | 31,024 | 254 → 117 |
| []Message（32条） | 0.2990 | 0.0116 | 25.80× | 73,065 | 24,192 | 202 → 87 |
| Raw JSON | 0.002155 | 0.000138 | 15.67× | 712 | 320 | 5 → 1 |

State 历史型 B/op 中位数下降 86.6%；MemoryStore 历史型 Update B/op 下降 84.1%。

### race 构建补测（1 次，短采样）

| State 规模 | JSON 基线 ms/op | 定向复制 ms/op | 加速 |
|---|---:|---:|---:|
| 小型 | 19.195 | 0.1638 | 117.16× |
| 历史型 | 3119.455 | 22.7323 | 137.23× |

race 数字仅用于展示序列化在检测构建中的开销，历史型 JSON 只有 1 个迭代，不应当作生产性能预测。

## 限制与 SQLite 影响

1. 仍为全量 State 的 O(总数据量) 复制，Update 两次复制并保持 MemoryStore 互斥锁；未实现增量状态或 MVCC。相同历史记录在多个逻辑字段中会分别复制，避免 alias 也意味着保留重复数据成本。
2. 目前未知泛型类型仍经过 JSON。新增持久字段需要显式补齐 clone；全面递归测试会提示遗漏引用。不可将本实现当作任意对象、Engine、sync 对象或插件深复制器。
3. clone 是复制，不是 JSON 验证器：非 nil 空或无效 RawMessage 会原样保留，不再因为 State clone 隐含序列化而 panic；实际 JSON 持久化仍由原有编码器执行并报错。预算、安全和有效载荷验证路径未改动。
4. 宿主插件身份是明确例外；完整隔离承诺覆盖所有持久数据，并不宣称复制外部插件内部状态。
5. SQLite Store 自己通过数据库解码/编码获得独立数据，本次未修改，也不会直接使用未导出的 clone。其 I/O、全状态 JSON 编码和 journal 重写成本不因本改动消失；采用 SQLite 的 engine 在内部 State/Run/Request/Message clone 路径可受益。持久 schema、JSON tags 与 adapter 校验保持不变；SQLite 原有 nil RawMessage 的 JSON `null` 语义仍由持久格式决定。
6. 微基准反映此环境与构造工作负载，不是端到端模型/工具吞吐量保证。大 JSON 的池化 buffer 和少量迭代使 B/op 波动较明显，报告使用独立指标三轮中位数。对照 MemoryStore 基线保留原互斥锁及每次 Update 两次 JSON 复制，只省去对成功路径无影响的 ctx/closed 分支；新实现测真实 MemoryStore 方法。

## 结果文件

- `../test-results/v03/clone/state_clone_test_results.txt`：实际全量测试及定向 race 输出。
- `../test-results/v03/clone/state_clone_benchmark_results.txt`：三轮原始基准与环境信息。
- `../test-results/v03/clone/state_clone_benchmark_summary.json`：由原始数据计算的中位数与比值。
- `../test-results/v03/clone/state_clone_race_benchmark_results.txt`：race 构建补充基准。
