# Go Agent Runtime SDK v0.3：并发与长任务压缩压测

本轮确认：**并发执行的正确性检查通过，但共享 Store 的吞吐扩展较弱；反复压缩能控制模型输入，却没有控制账本处理成本，长任务越跑越慢。**普通根 Agent 在单个用户目标下持续调用工具，还存在近期用户轮保护阻止压缩的可用性限制。因此，目前不能把这个版本称为已经适合高并发、无限长任务的运行时。

本轮没有修改 SDK 生产源码。新增的是可复跑的负载工具、执行器、观测和报告。与原始 v0.3 源码 ZIP 中的 77 个 Go／module 文件逐字节比对，差异为 0；证据见[原始发布包代码对照](original-release-source-comparison.json)。压测后的 `go test ./... -count=1` 全库回归通过。作者：Manus AI；日期：2026-12-07。

## 并发任务能正确完成，但加并发没有换来相称的吞吐

每组使用同一个 Engine 和同一个 Store，不为每个任务新建 Store。离线模型每个任务调用工具四次再完成，工具结果为 1 KiB；逐项检查结果原文、操作次数、请求结算和预算账本。MemoryStore 每组固定 64 个根任务，SQLite 每组固定 16 个根任务。

MemoryStore 的 1、8、32、64 并发四组全部通过。吞吐依次为 **1.224、1.415、1.594、1.758 个完成任务／秒**。从 1 增加到 64 并发，吞吐仅为原来的 **1.44 倍**；观察到的任务 P95 从 **1.556 秒**升至 **36.232 秒**。这是吞吐接近饱和后，更多任务在共享执行路径上争用的表现，不是接近线性扩展。

SQLite 的 1、8、16 并发三组全部通过，完成后的数据库关闭重开与完整 State 比对也通过。吞吐依次为 **0.366、0.507、0.584 个任务／秒**，P95 依次为 **5.328、24.001、27.383 秒**。该组每组总任务数与 MemoryStore 不同，不能据此做两个 Store 的严格容量排名。

![并发阶梯的吞吐和 P95](concurrency.png)

另外两组确认真实的 I/O 重叠与子树调度路径：

- 32 并发、32 个任务、每次模型和工具调用加入 20 ms 离线延迟，全部通过，实际观察到最多 **14 个模型调用同时在途**。零延迟组的模型回调非常短，观察到的峰值为 1，不能把“64 个根任务在途”写成“64 个模型调用同时执行”。
- 8 个根任务各生成 4 个子 Agent，共 40 个 Run，全部通过。使用真实 `spawn_agent`、`wait_agents` 和 scheduler，核对父子身份、结果汇合及整树预算。整组任务从释放到边界约 **15.247 秒**，不是绕过内核的 goroutine 演示。

原始数据：[Memory 64 并发](memory-c064/result.json)、[SQLite 16 并发](sqlite-c016/result.json)、[带 I/O 延迟](memory-io-c032/result.json)、[多 Agent 子树](memory-tree-c008/result.json)。

这里的任务延迟从获取执行槽后、调用 `Start` 前开始计时，不包含等待压测器 semaphore 的排队时间；吞吐包含从统一释放到全部观察到边界的时间。使用真实公开 `AwaitBoundary`，所以其全量状态轮询成本包含在并发结果内。P95/P99 是这些有限样本的观察值，不是服务 SLA。之前的单 Agent 毫秒级微基准没有保留这么多任务账本，也排除了轮询间隔，不能直接拿来推算本轮吞吐。

## 64 轮反复压缩：窗口有效，执行成本明显累积

这一组是同一个自主子 Agent 在同一个 Run 内连续执行 64 轮，每轮包含两个不可拆分的 4 KiB 工具结果。父 Agent 真实等待并汇合。没有为每轮重建 Engine、清历史或删除账本，没有人为推理延迟。

三种模式都完成，原文、引用、工具组、最近后缀、预算和已知 usage 结算检查通过：

- **语义压缩**：64 轮，128 个 payload，**63 次摘要提交，0 次压缩失败**。child 运行约 **141.44 秒**；完整 State 为 **43.13 MiB**，原始 Run 历史约 573 KB。主请求最大估算输入 **3,686 tokens**，低于配置的 7,000-token 窗口。
- **微压缩优先**：真实保存与回读 Artifact，必要时仍进行语义压缩；**126 个 Artifact、62 次摘要提交、0 次压缩失败**。child 运行约 **192.22 秒**，State **38.22 MiB**。该模式不是“只做微压缩”，也没有在本组变得更快。
- **关闭压缩的本地成本对照**：约 **46.69 秒**，State **20.33 MiB**。但主请求最大估算输入达 **190,763 tokens**，远超另外两组的 7,000-token 窗口。关闭模式按 SDK 当前语义不执行该窗口准入，离线模型仍会接收请求；真实小窗口模型不能照此运行，不能据此建议关闭压缩。

![同轮数的压缩成本对照](context-comparison.png)

语义压缩组的相邻主模型入口间隔，从前四分之一平均 **0.201 秒**增加到末四分之一平均 **4.776 秒**，约 **23.8 倍**。微压缩优先组从 **0.248 秒**增加到 **6.573 秒**，约 **26.5 倍**。关闭压缩组也明显变慢，说明瓶颈不只是摘要调用本身，还包括随着历史增长而反复处理完整 State 的基础路径。

这些间隔包含工具循环、Store、调度和压缩，不只是几乎零耗时的离线模型回调。结果不代表真实摘要模型的语义质量或网络耗时。

原始数据：[语义压缩](context-memory-semantic-64/result.json)、[微压缩优先](context-memory-micro-64/result.json)、[关闭压缩](context-memory-disabled-64/result.json)。

## 同一任务实际运行十分钟：压缩正确，但资源成本不稳定

长运行组使用一个 root 和一个持续执行的 child，child 从首次模型入口起运行约 **604.04 秒**，完成 **212 轮工具循环、212 个 payload、29 次摘要提交**，压缩失败数为 0，最终父子均 Completed。没有中途清历史或换 Run。

该组每轮显式加入 **2 秒离线推理延迟**，模拟长期任务中的等待；不是十分钟满速吞吐测试。每个结果 2 KiB，主窗口 12,000 tokens，保护最近两个完整工具 exchange。

最终检查通过：payload 次数和哈希准确；摘要不进入 canonical history；引用来源有效；原文与最近后缀保留；主请求窗口准入、整树预算、usage 和 reservation 结算一致；无 Unknown 或未结算模型请求。主请求最大估算输入为 **7,919 tokens**。

![十分钟持续任务的上下文、状态和资源曲线](context-longrun.png)

但“能完成”不等于“性能稳定”：相邻主模型入口间隔前四分之一平均约 **2.10 秒**，末四分之一约 **3.79 秒**，人为延迟始终是同样的 2 秒。最终 State 达 **24.31 MiB**，原始 Run 历史只有约 **0.50 MiB**；外部进程观测峰值 RSS 约 **227.9 MiB**。

Go `TotalAlloc` 的采样增量约 **500.4 GiB**，GC 增量 **19,695 次**。累计分配表示这十分钟反复分配并回收的总量，**不是同时占用了 500 GiB 内存**。这说明分配与 GC 开销很重，但不能仅凭 RSS 上升就宣称存在内存泄漏。图中的 RSS 来自运行内每秒采样，外部峰值还包含最终校验与报告输出阶段。

本组显式将每 Run 压缩次数上限提高至 10,000，将 State 容量上限配置为 256 MiB；不是原样默认配置长跑通过。默认压缩次数边界另有实测，见下文。

原始数据：[十分钟结果与逐次指标](context-memory-10min/result.json)、[外部资源采样](context-memory-10min/resources.jsonl)。

## SQLite 长压缩未完成目标，普通根 Agent 也暴露了边界

**SQLite 反复压缩组没有通过。**目标是 40 轮，每轮两个 4 KiB 结果，8 分钟 host deadline。超时时已实际执行并观察 **39 个完整工具轮、78 个 payload，38 次摘要提交且压缩失败为 0**，但未完成第 40 轮与父任务汇合。相邻主模型入口间隔前四分之一平均约 **1.45 秒**，末四分之一约 **26.36 秒**。

原始 checker 面向正常完成路径，会把超时当时的半完成工具组、等待中的父任务和活跃预算账户列为失败；这是未完成工作负载，不应把这些日志全部解释为账本损坏。尤其原报告拿“关闭前仍在活动的 State”与“Engine.Close 后的 State”比较，得到不相等，不能单凭此断言持久化不一致。

为此又对已停止数据库做了独立只读诊断：两次 Store 关闭重开得到相同 State 哈希，**78 个 payload 均能匹配成功、已观察的 operation 与原始工具消息**，无 Unknown，80 个模型请求均已结算。根与子任务最终均为 Cancelled。不过数据库仍残留一个 **`wait_agents` 内部控制操作为 InFlight、未观察**。它不是未知的外部业务写入，但这是本轮实际观察到的取消收尾账本问题，不能称“取消后所有操作都已收束”；需要补最小回归并明确其终止语义。本轮没有修改或清理它。

证据：[原超时报告](context-sqlite-semantic-40/result.json)、[关闭后的独立诊断](sqlite-timeout-postclose.json)、[残留操作原文](sqlite-timeout-leftover-operations.json)。保留的 SQLite 数据库在原报告 `retained_data_directory` 指向的目录中。

**普通单 Agent 根任务还复现了更直接的可用性限制。**用普通用户 Goal 启动 root，不委派子 Agent；在 7,000-token 窗口、`KeepRecentTurns=1` 的配置下，希望运行 20 次 4 KiB 工具循环，实际在第 **5 次工具结果后**进入 `Suspended/context_blocked`，摘要请求 **0 次**。Goal 与原文保留、请求已结算，没有越窗继续调用模型；但当前用户轮整体受保护，旧工具结果没有成为可压缩来源。

所以，上面自主 child 的持续压缩通过，**不能推广成普通 root 的单个长用户目标也能持续压缩**。这是特定保护策略造成的安全暂停与长任务可用性缺口，不是模型上下文自动变成无限长。复现：[普通 root 边界](root-context-boundary.json)。

另外，`MaxRequestsPerRun=8` 的默认压缩次数边界实测正确：8 次摘要提交后以 `summary request limit reached (cycle/run)` 暂停，没有静默绕过限制。此组原始程序非零退出是预期负向边界，**不是正常完成通过，也不是压缩器随机崩溃**。证据：[默认次数边界](context-default-limit8/result.json)。

## CPU 热点给出的优化顺序

第一优先级是**减少没有新业务进展时的全量状态处理**。`scheduler.go` 使用 50 ms ticker；存在 Waiting 父任务时，即使 child 正在等待模型，也会进入 Store.Update，刷新预算活动时间并检查整个 State。十分钟组 scheduler 的累计 CPU 样本占比约 **66.3%**，`checkStateBytes` 约 **69.5%**。两者存在调用包含关系，不能相加。应该设计事件驱动唤醒、按最近 deadline 定时检查以及明确边界的预算结算，而不是简单删除预算检查或关闭容量限制。

第二优先级是**增量化 Store 与容量核算**。Memory 64 并发组 `checkStateBytes` 累计 CPU 样本约 **47.2%**；64 轮语义压缩组约 **71.0%**。该函数为检查大小每次 `json.Marshal` 完整 State。MemoryStore 本身还持锁做全量复制。只优化状态深复制，无法消除这个后续成本。

SQLite 40 轮组 `decodeState` 累计 CPU 样本约 **66.0%**。SQLite 的 Load/Update 反复解码全量快照，Update 又重写快照、operation journal 和 audit 投影。应改为保持一致性合同的增量读取与事务写入，不能把 WAL 或连接数调整当成已证明的主要解法。

第三优先级是**压缩账本的来源保存方式**。`CompactionRecord.Input` 保留整个 `ContextSnapshot`，其中包括 canonical messages 和 request；历史 view 和请求也持续保存。模型输入投影变小，不代表这些数据变小。可以考虑不可变内容寻址的 source、去重快照与分层冷热存储，保留 digest、引用、审计和恢复语义；不能直接删除原始证据来换性能。

同时应处理普通 root 当前用户轮的可压缩边界，并为超时取消后的内部 wait 操作补回归。否则即使吞吐优化成功，用户仍可能在一次长任务中被保护策略挡住，或看到取消后残留的活动操作。

CPU 原始证据：[Memory 并发](memory-c064/cpu-top-cumulative.txt)、[64 轮语义压缩](context-memory-semantic-64/cpu-top-cumulative.txt)、[SQLite 压缩](context-sqlite-semantic-40/cpu-top-cumulative.txt)、[十分钟长任务](context-memory-10min/cpu-top-cumulative.txt)。所有矩阵组均保存了原始 `.pprof`。

## 实际执行范围与复跑

主矩阵串行运行约 **29.78 分钟**，共 15 组：**13 组正常完成并通过，1 组预期默认上限暂停，1 组 SQLite 目标超时失败**。另补普通 root 边界、SQLite 超时后只读诊断、压测器自身的小负载 race 校验和全库回归，均保留原始结果。最初 smoke 的两类夹具错误——漏给父级读工具 grant，以及误把 AgentLink.Closed 当作普通 join 标记——只修正了压测夹具，没有放宽运行时；失败原始资料没有改写为成功。

环境为 Linux/arm64、Go 1.27.3，Go 可见 CPU 数与 GOMAXPROCS 为 6；不是独占生产硬件。模型和摘要都是确定性离线夹具，不使用付费供应商；tokens 为 SDK ByteTokenEstimator 的启发式估算和相应夹具 usage，不是供应商 tokenizer 或账单。高压缩频率由小窗口配置刻意触发。每组只测一轮，没有跨机器重复、24 小时浸泡、真实 LLM 语义质量或生产 SLA 认证。

并发工具包含公开边界轮询，压缩工具则通过 Store.Update 已有回调低频采集状态标量，不额外高频 Load；每秒资源采样、最多每十秒额外序列化一次 State、CPU profiling 和工具 receipt 文件同步也有成本。报告保留这些口径，不把被测工具自身当成零开销。

复跑需使用新结果目录，不覆盖本次证据：

```bash
go build -o stress/concurrency/concurrency ./stress/concurrency
go build -o stress/context/context-stress ./stress/context

python3 scripts/make_stress_manifest.py test-results/stress-NEW
python3 -u scripts/run_stress_suite.py \
  test-results/stress-NEW/manifest.json test-results/stress-NEW
python3 scripts/analyze_stress.py test-results/stress-NEW

# 普通 root 的单用户长循环边界：
go run ./stress/rootcontext -out test-results/stress-NEW/root-context-boundary.json
```

负载执行器的退出码只说明矩阵执行器是否完成，**不是所有 case 通过**；必须读每组 `result.json`、`execution.json` 与最终分类。SQLite 超时后的诊断入口为 `go run ./stress/inspect -db <已停止数据库> -original <原结果JSON> -out <新诊断JSON>`，不会创建 Engine、恢复任务或重放工具。

可机读汇总见 [summary.csv](summary.csv) 与 [analysis.json](analysis.json)，完整命令见 [manifest.json](manifest.json)，顺序和时间见 [suite.log](suite.log)。源码未改证明见 [runtime-unchanged.txt](runtime-unchanged.txt)，全库回归见 [post-stress-tests.txt](post-stress-tests.txt)，测量器 race 小负载见 [harness-race.json](harness-race.json)。
