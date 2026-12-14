# Go Agent Runtime SDK v0.4.0 验证报告

## 执行正确性验收

最终冻结版本通过 **254 个顶层测试／fuzz seed 组，含子项共 736 个通过项，0 失败**。这些数量来自不使用缓存的 `unit.jsonl`，不是把每轮 race 或 fuzz 输入重复相加。普通父进程跳过两个受环境门控的 crash helper；真实故障场景仍在子进程中运行它们。

环境：2026-12-07，Ubuntu Linux / arm64，Go 1.27.3，6 CPU / GOMAXPROCS=6。最低工具链 `go1.23.12`、关闭 CGO、三个离线示例均通过。未调用真实付费模型、未推送 Git、未运行参考 Codex 或上传 Claude 样本的代码。

最终证据目录为 `test-results/optimization-v04-20261207/validation-final/`。完整命令：

```bash
RESULT_DIR=test-results/my-v04/validation bash scripts/verify_v04.sh
```

脚本实际执行了：

| 项目 | 结果与证据 |
|---|---|
| gofmt 与 go mod verify | 通过；`modules.txt`、`run.log` |
| 全库不缓存测试 | 通过；`unit.jsonl`、`summary.json` |
| `go test -race ./... -count=2` | 通过，无 race；`race.txt` |
| `go vet ./...` | 通过，无诊断；`vet.txt` |
| 合并语句覆盖率 | 实际 profile；`coverage.out`、`coverage-functions.txt` |
| Go 1.23.12 全库测试 | 通过；`go1.23.txt` |
| CGO_ENABLED=0 全库测试 | 通过；`no-cgo.txt` |
| demo / v02 / unit | 三个示例均完成；对应 demo 日志 |
| 新增通知、隔离、上下文、调度、wait 专项 race ×10 | 通过；`v04-repeated-race.txt` |
| 实际 MemoryStore 读取微基准 ×3 | 完成；`boundary-benchmark.txt` |
| 三个压力二进制构建 | 成功；`run.log` |

合并语句覆盖率按重复 block 取最大执行计数后计算。**SDK（排除 examples 和 stress 夹具）85.81%，核心运行时 85.04%，SQLite 86.15%，OpenAI 97.49%，Artifact 77.72%，内部通知器 100%。** 这些比例不是正确性保证。`coverage-classified.json` 给出了每项分子和分母；旧汇总脚本将后来新增的 stress 程序并入“核心”，其 63.0%／66.3% 不能用作实际核心／SDK 覆盖率。原值保存在 `summary-as-executed.json` 和 `run.log`；主矩阵结束后修正了汇总脚本，从未变动的测试日志与 profile 重新生成当前 `summary.json`。没有重写测试结果。演示和压力程序主要由独立命令执行，不计入普通测试代码覆盖。

## 新增回归守护的合同

### 本地调度与执行 context

无进展调度不提交完整 State，空闲 scheduler 不再每 50ms 读 Store。等待条件、绝对 deadline 与活跃祖先预算用最近到期 timer 驱动，祖先 active duration 仍取区间并集。Created/Waiting 的执行 context 取消也能唤醒调度；替换 epoch/segment/context 时注销旧监听。可靠控制 mailbox 合并提示，读取持久 StopIntents，cancel 优先于 pause。提交后启动、并发上限和 RecoveryHold 的既有回归保留。

合并复核另新增 `TestSchedulerV04LoadErrorRetiresExpiredTimer`：先在未修实现上真实失败，再清除每轮过期 timer，最终全库与十轮专项 race 通过。否则一次到期后的 Load 失败可能反复重用旧时间产生零间隔重试。错误仍向观察者报告，不自动把副作用回滚或重放。

### 边界观察与状态隔离

`internal/notify` 验证共享 key、一次性唤醒、并发 cancel、重复 cancel、Close 与释放订阅。MemoryStore/SQLite 的可选 BoundaryStore 验证 register-before-read 窗口、无关提交不唤醒、成功提交才通知、回滚／取消事务不通知、DTO 防御复制、观察取消、actor/scheduler 错误与 Engine/Store 关闭。Waiting yield 后不对关闭的 done channel 忙等。

MemoryStore 已提交 revision 不再原地修改；Load 在锁内捕获不可变 revision、在锁外复制。原回调逃逸、双向突变、panic/error/cancel 回滚、RawMessage 与全可达字段隔离测试继续通过。旧 Store 包装器不被偷偷解包，仍保留可观察的全量 Load fallback。

### 内部等待取消

取消／失败精确匹配内部 wait 的 run/scope/tool/kind/grant/root/call/targets，FailedKnown、wait_cancelled、真实 observation、host receipt 与审计在同一事务写入。迟到 settleWait 不覆写已取消结果。pause/crash 合法等待继续恢复，外部 Unknown 和费用敞口不改变。Memory 与 SQLite/重开回归均覆盖。没有对旧数据库静默回填历史孤立 wait。

### 普通 root 的显式压缩模式

旧默认 policy JSON 有字节级兼容测试；显式 whole_user_turn 归一化为旧默认，fingerprint 不变。新 settled_exchange 与独立 KeepRecentExchanges 进入 fingerprint。全部 siblings 必须完整且 terminal+Observed；缺观察事实、未收束和不完整配对失败关闭，且不挤占最近完整组名额。Goal/Input、pins、人工指示和后缀保留，micro/semantic 共用候选资格。

公开 Start/AwaitBoundary/Requests 的真实 root 回归：旧模式在第 5 次工具后 context_blocked；新模式完成 20 个工具轮，21 次主请求、9 次摘要，canonical 42 条，30 个 request/reservation 全部结算。测试显式给 `MaxRequestsPerRun=64`；SDK 默认仍为 8。检查原始 Goal/Input、pin、完整 canonical、工具配对、summary 来源、冻结 digest、局部／根预算与零 reserved。离线计费夹具不是供应商账单或摘要质量评估。

### SQLite 缓存与增量投影

保留所有旧测试，新增防御复制、callback error/cancel/panic、SQL/COMMIT error、Close/reopen、同连接与外部改动／损坏、连接替换、外部 writer 冲突不重跑 callback、任意历史改写／cursor 交换／截断、订阅竞争、WAL read snapshot 与 data_version 绑定等回归。真实 deferred FK COMMIT failure 检查回滚且不发布缓存／通知。

适配器单独 `-race -count=5`，WAL 版本绑定专项 `-race -count=50` 均通过，随后又包含在最终全库两轮 race 中。缓存与增量投影仍保留完整 schema-2 snapshot、完整写入验证、WAL/FULL 和独占锁，不是记录级 Store。

## 性能验证与证据

原 15 组离线压力负载在同一环境串行复跑，保留相同 CPU profiling、正确性检查、负载、配额及超时。比较时 Memory 64 个任务和 SQLite 16 个任务只各自对照旧版，不跨 Store 作容量排名。十分钟组每轮包含 2 秒人为推理延迟，完成工作量可不同，必须按 payload／轮次解释分配，不把最终 State 或 RSS 的差异直接当内存优化。

完整结果与限制见 `test-results/optimization-v04-20261207/REPORT.md`、`analysis.json`、`comparison.json`、逐组 `result.json` / `execution.json` / `resources.jsonl` / `cpu.pprof`。默认摘要上限 8 的负向安全组和实际超时必须单独解释，不能用执行器退出 0 冒充全部 case 通过。源码与二进制指纹为 `source-provenance.json`，结束校验为 `source-provenance-check.json`。

## 开发记录与交付边界

`validation/` 是修复过期 timer 前已通过的整库预验收，不是最终版本。`validation-final/` 才是上述最终计数与命令。`development/` 保留并行文件尚未齐时的编译失败、旧行为复现、专项及微基准原始记录；不能把它们混作最终失败或抹去不报。v0.3 的历史验证报告保存在 [history/VALIDATION-v0.3.md](history/VALIDATION-v0.3.md)。

未验证真实付费模型质量、生产常驻服务、物理断电、所有恶意插件或分布式文件系统。Go 扩展仍是受信宿主代码，不是 OS 沙箱。没有永不出错、普遍 exactly-once、外部回滚、无损摘要或绝不超窗保证。

本轮未实现 typed/write-set 事务、精确增量容量、记录级权威 Store、blob/snapshot 去重。完整账本、请求、快照与历史 view 仍增长；其他树／命令观察和 Close 的部分轮询仍在。详细新 API、升级注意事项和维护风险见 [UPGRADE-v0.4.md](UPGRADE-v0.4.md)。
