# Scheduler / 内部 wait 交接

实现修改限定为 `scheduler.go`、`orchestrator.go`、`controller.go`、`engine.go`。新增 `scheduler_v04_test.go`、`wait_cancel_v04_test.go`、`integration/wait_cancel_v04_test.go`。未修改 Store、SQLite 实现、schema、旧数据库、`controller_commit.go`、`controller_finish.go`、`tree_api.go`、`context.go`。

## 实现

移除 scheduler 的 50ms ticker，使用提交事件、执行 context 的 `AfterFunc` 通知，以及最近 wait/deadline/活跃祖先预算到期的单次 timer。无业务状态变化时不做全量 Update，事务内竞态导致无变化时回滚预算 tick。保留全量扫描、原 `budgetRefreshActivity` 算法、`Engine.mu`、commit-before-launch、祖先 MaxConcurrent 和 RecoveryHold。

Waiting/Created 同样注册执行 context 取消监听；context/epoch/segment 更换、终态及关闭时注销。actor 新增容量1的控制提示 mailbox，消息不携带可丢失的 pause/cancel payload，而是读取持久 StopIntents，保证忙 actor 仍能收到取消且 cancel 优先。仅投递停止通知不会做全量 Update。

内部 wait 取消精确校验 WaitRecord/OperationID/run/scope/tool/kind/grant/root/CallID/targets 的关系，写 FailedKnown + wait_cancelled + Unknown=false，再实际追加本地观察/host receipt、写 runtime_wait_aborted 审计，并与 WaitRecord 覆盖/删除同事务。暂停与恢复不关闭合法 wait，外部 Unknown 及未知预算敞口不变。settleWait 在事务中重新验证当前记录及 InFlight 状态，不覆盖先关闭的取消结果。父代理提供的观察信号已接入；依父代理后续要求，公开 AwaitBoundary 已改成 `return h.awaitBoundary(ctx)`。

## 修前复现

五次无进展 schedule 产生五次 Update；180ms 空闲发生四次 Load；cancel-drain 覆盖和终态取消均保留 InFlight/未观察的 wait；迟到结算将 FailedKnown(wait_cancelled) 覆盖为 Succeeded。对应修前失败均记录于 scheduler-agent.txt。日志还保留两次已纠正的测试编译错误（嵌入 Limits 字段和不存在的 ReasonModel）；不应把它们解释为生产实现故障。

## 最终测试

| 命令 | 结果 |
|---|---|
| `go test . -run 'Test(SchedulerV04|WaitCancelV04)' -count=25` | PASS，12.095s |
| `go test ./integration -run TestWaitCancelV04 -count=10` | PASS，1.209s |
| `go test -race . ./integration -count=1` | PASS，主包19.224s、integration11.470s |
| `go test -race . ./integration -run 'Test(SchedulerV04|WaitCancelV04)' -count=5` | PASS，主包4.323s、integration7.319s |
| `go vet .` | PASS，无诊断 |
| 最终 `go test ./... -count=1` | 全包PASS，主包3.266s、SQLite2.255s、integration3.098s |

首次并行开发期间全库测试仅 SQLite 新增缓存回滚测试失败；最终共享工作区全库已通过。原日志中并行测试输出可能交错，上表明确对应结果。

## 保留风险/范围说明

1. 事件到来仍会完整 Load/扫描，包括普通 controller commit；没有实现 dirty-root/dependency 索引或 scheduler 窄读。预算计时算法刻意不改。
2. timer 仍用真实 `time.NewTimer`，Clock 接口仍只有 Now；已测试确定性的最近到期计算，但未添加 timer 注入工厂。
3. 为维持四个实现文件的独占范围，orchestrator.go 的窄路径 `finishStoppedWait` 镜像了 controller_finish.go 的非 Completed 终态 bookkeeping，保证 abort 与终止同事务。以后修改通用 finish 时需同步该路径，或经授权重构为 finish callback hook。
4. 未修复历史孤立 wait、未引入迁移、跨进程/跨会话/分布式能力或新依赖。
5. tree_api / closeTrees 其他观察与关闭轮询维持原样，不在本次 scope。
