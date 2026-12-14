# Go Agent Runtime SDK v0.4：最小单元优化与复测报告

日期：2026-12-07。结论基于本地真实执行，不是设计承诺或生产 SLA。

## 1. 结论先行

本轮已把优化落到代码，同时遵守“SDK 是最小 Agent 单元”的边界：没有引入跨会话记忆服务、分布式编排平台、供应商绑定框架或额外依赖。五对象、同一 controller / ToolGateway、审批、祖先预算、Unknown 对账与 canonical 证据保留。

**14 组正常压力任务全部通过，另 1 组按预期触及默认摘要预算并安全暂停。** 旧版同矩阵是 13 组正常通过、1 组 SQLite 超时、1 组预期暂停。主矩阵前后 108 个源码／脚本文件与 3 个二进制的指纹一致；负载、配额、超时和 profiling 参数与旧矩阵一致。

主要实测结果：

- Memory 64 并发吞吐从 1.7582 增至 2.0461 任务/s，提升约 16%；改善有限，尚未解决全量 State 下的扩展性瓶颈。
- SQLite 16 并发吞吐从 0.5843 增至 1.8833 任务/s，约 3.22 倍。
- 同一 child、64 轮语义压缩从 141.44s 降至 59.54s，约 2.38 倍；最终 State 并未变小。
- SQLite 40 轮从旧版约 8 分钟仍未完成，改为 96.62s 完整完成；不是相同完成工作量的严格倍数比较。
- 十分钟同一任务完成 212→244 轮；累计分配 500.38→154.46 GiB，每 payload 归一化后降低 73.2%。但外部峰值 RSS 227.94→249.79 MiB，最终 State 24.31→31.84 MiB，不能宣传“内存占用全面下降”。
- 普通 root 新 opt-in 压缩策略完成 20 工具轮；旧默认仍保持第 5 次工具后安全 context_blocked，不暗改旧语义。

![同负载前后对照](before-after.png)

## 2. 实际改了什么

| 内部路径 | 本轮实现 | 保留的安全与兼容边界 |
|---|---|---|
| 本地 scheduler | 固定 50ms tick 改为提交／取消事件和最近到期 timer；无业务变化不 Update | 原祖先 active duration 并集、commit-before-launch、MaxConcurrent、RecoveryHold 不变 |
| 执行取消与控制 | Created/Waiting 也监听执行 context；替换执行时注销旧监听；可靠合并 control mailbox | 持久 StopIntents 为准，cancel 优先；不丢忙 actor 的停止提示 |
| AwaitBoundary | 可选 BoundaryStore、按 Segment 窄读、一次性定向通知、错误／关闭唤醒 | register-before-read 防丢唤醒；回滚不通知；旧包装器不偷偷解包，保留 fallback |
| MemoryStore | 不可变已提交 revision；Load 捕获 revision 后锁外防御复制 | Update 前后隔离、callback 逃逸／error／panic／取消回滚合同保留 |
| 内部 wait_agents | 精确身份核验后，同事务 FailedKnown / wait_cancelled、真实观察／收据／审计与等待清理 | pause/crash 合法 wait 保留；迟到结算不覆写取消；外部 Unknown 和未知费用不改 |
| root 压缩候选 | 显式 settled_exchange，独立 KeepRecentExchanges；只压更旧的完整 terminal+Observed 组 | 旧默认 fingerprint 不变；Goal/Input、pin、人工指示、近期组、后缀和未收束工作保留 |
| SQLite | durable commit 后发布解码缓存；data_version / total_changes / 连接变化校验；journal/audit 增量投影 | schema 2、WAL/FULL、独占锁、任意 callback、完整 snapshot 与编码验证保留 |

新接口与可运行接入方式见 [升级指南](../../docs/UPGRADE-v0.4.md)，职责划分见 [SDK 边界](../../docs/SDK-BOUNDARY.md)。

合并复核额外发现并修复：到期触发的一轮 schedule 如果读失败，不能继续使用已过期 schedulerNext 创建零间隔 timer。新增测试先真实复现失败，修复后纳入最终全库与重复 race。

## 3. 测量方法与限制

基线是本轮改造前的 v0.3 源码，322 个文件完整备份与逐文件哈希保存在 `baseline/`，编码前全库不缓存测试通过。旧压力证据保留在 `../stress-20261207/`，没有覆盖旧 ZIP 或旧结果。

环境为 Ubuntu Linux / arm64、Go 1.27.3，6 CPU / GOMAXPROCS=6。主矩阵在完整测试结束后串行执行，使用离线确定性模型，不调用真实模型供应商。所有组保持 CPU profiling；并发工具的计量包装透明转发新增 BoundaryStore，不改变负载和正确性检查。`workload-equivalence.json` 验证 15 组原参数、外部超时、RSS 保护相同。

每组只运行一次，不提供置信区间。受控微基准另取三次中位数，不可将微基准倍数外推真实 Agent 端到端收益。机器时段、GC、随机 ID 长度等仍可能带来波动。比较同时包含调度、存储和观察优化，不能把所有收益归因于单一接口。

并发吞吐包含完整 release-to-boundary 时间；单任务延迟不包含进入并发信号量前的排队。Memory 每组 64 个任务，SQLite 每组 16 个任务，**不能跨 Store 用这个矩阵作容量排名**。Store 平均耗时包含锁等待，不能把并发调用累计耗时相加当墙钟时间。

十分钟组每轮有 2 秒人为推理延迟，同一个持续 child Run 运行至少十分钟，不是反复启动短 Run。持续时间组完成轮数可不同，因此比较每 payload 分配，同时公开绝对值与内存反向指标。

## 4. 高负载并发

每任务 4 次工具调用、每次 1 KiB 结果、无网络推理延迟；全部 7 组正确性通过，SQLite 重开数据一致。

| Store / 并发 | 吞吐旧→新（任务/s） | 新／旧 | P95旧→新（s） |
|---|---:|---:|---:|
| memory / 1 | 1.2238 → 1.4720 | 1.20× | 1.556 → 1.262 |
| memory / 8 | 1.4154 → 1.7471 | 1.23× | 10.186 → 8.545 |
| memory / 32 | 1.5936 → 1.8241 | 1.14× | 29.217 → 25.882 |
| memory / 64 | 1.7582 → 2.0461 | 1.16× | 36.232 → 31.155 |
| sqlite / 1 | 0.3661 → 1.4512 | 3.96× | 5.328 → 1.308 |
| sqlite / 8 | 0.5074 → 1.6472 | 3.25× | 24.001 → 7.331 |
| sqlite / 16 | 0.5843 → 1.8833 | 3.22× | 27.383 → 8.495 |

Memory 64 并发全量 Load 从 5,885 降到 4,064，另有 128 次边界窄读；完整 Update 仍有 2,177 次。最终累计分配 41.59→37.69 GiB，外部 RSS 峰值 84.28→91.85 MiB，后者不是改善。**同版 64 对 1 并发吞吐仅 1.39 倍，旧版约 1.44 倍，不能说扩展性曲线已被根治。**

其余两组：32 并发、32 任务、20ms I/O 延迟为 8.91→7.70s；8 个并发根、每根 4 个 child 的树负载为 15.25→13.47s。均检查完成数、单 I/O、payload、请求／预算结算与父子 join。

![本版并发阶梯与延迟](concurrency.png)

### 旧包装器兼容补测

主矩阵结束后用同一新版 binary 隐藏 BoundaryStore 能力，显式 `-legacy-observer`，顺序补测两组：

| 同版实现 | native AwaitBoundary | 旧 wrapper fallback | 结果 |
|---|---:|---:|---|
| Memory 64 并发 | 31.28s，4,064 full Load + 128 narrow | 32.63s，6,012 full Load，0 narrow | 两者通过 |
| SQLite 16 并发 | 8.50s，1,090 full Load + 32 narrow | 8.68s，1,707 full Load，0 narrow | 两者通过，重开一致 |

这里只能说明窄读减少全量读取、fallback 可兼容；单次时间差较小，不能用来证明稳定的独立因果倍数。SQLite 的显著总收益并非单靠观察器，解码缓存与投影写入也有贡献。原始数据在 `supplementary/`。

## 5. 固定 64 轮长上下文

同一个 child、每轮两个 4 KiB sibling 结果、窗口 7,000、保留 1 轮；无 2 秒人为延迟。三种模式均保留 canonical 与请求证据。

| 模式 | Child耗时旧→新（s） | 加速 | 累计分配旧→新（GiB） | 最终State旧→新（MiB） |
|---|---:|---:|---:|---:|
| semantic | 141.44 → 59.54 | 2.38× | 200.59 → 99.15 | 43.13 → 43.29 |
| micro + semantic fallback | 192.22 → 79.50 | 2.42× | 217.03 → 100.62 | 38.22 → 38.38 |
| disabled | 46.69 → 19.80 | 2.36× | 64.95 → 31.83 | 20.33 → 20.33 |

semantic 的摘要提交次数仍为 63，micro 为 62；不是靠减少实际压缩次数获得加速。新快照保存观察事实等元数据，State 略大，重复完整请求／快照没有消除。

**disabled 只是本地成本对照，不是建议关闭压缩。** 它没有实施相同的窗口准入，最大估算输入仍为 190,763 tokens，远超 7,000。semantic 最大估算主输入 3,686，micro 为 4,397。估算器不是精确 tokenizer，不据此承诺真实协议绝不超窗。

本版 semantic 的前四分之一平均入口间隔 0.106s、后四分之一 1.920s；虽然比旧版后段 4.776s 改善，历史增长造成的慢化仍很明显。

![固定轮数压缩成本与 State](context-comparison.png)

## 6. SQLite 40 轮

旧版 8 分钟超时，只有 39 个完整 payload 轮／78 个结果，38 次摘要；停止后仍存在一个内部 wait 的旧取消收尾缺陷。它不是正常完整完成，不能计算“同样 40 轮快了几倍”。

新版 child **96.62s 完成 40 轮／80 个结果，39 次摘要，83 个持久请求**，root 与 child 正常完成。主进程墙钟含设置／关闭约 98.04s。Unknown=0、未结算请求=0，数据库关闭后重开内容一致，所有既有正确性检查通过。累计分配 48.78 GiB，最终 State 18.22 MiB；旧版不完整工作量为 250.02 GiB，仅作原始事实并列，不作等量效率比。

当前取消专项另验证 Memory 与 SQLite/重开下的内部 wait 收尾，不通过读时篡改旧数据库修复旧证据。

## 7. 十分钟同一任务

配置：单 child、每轮一个 2 KiB payload、窗口 12,000、近期 2 轮、每轮 2 秒人为推理延迟。两版均正常完成与 join，Unknown 和未结算请求均为 0。

| 指标 | 优化前 | 优化后 |
|---|---:|---:|
| child 持续时间 | 604.04s | 603.17s |
| 完整 payload 轮 | 212 | 244 |
| 已提交摘要 | 29 | 34 |
| 累计分配 | 500.38 GiB | 154.46 GiB |
| 每 payload 累计分配 | 2.360 GiB | 0.633 GiB |
| GC 次数 | 19,695 | 6,178 |
| 外部采样 CPU | 602.01s | 179.37s |
| 外部进程 RSS 高水位 | 227.94 MiB | 249.79 MiB |
| 最终完整 State | 24.31 MiB | 31.84 MiB |
| 前四分之一平均步间隔 | 2.10s | 2.07s |
| 后四分之一平均步间隔 | 3.79s | 2.96s |

完成轮次增加 15.1%，总累计分配下降 69.1%，按 payload 归一化下降 73.2%。累计分配表示整段过程中分配过的总量，**不是同时驻留 154 GiB，更不是已证明的泄漏**。外部采样 CPU 是近似值，不等同于 pprof 样本秒数。

同时，RSS 峰上升 9.6%，State 上升 31.0%。工作量增加、完整历史与快照仍保留，不能仅看这些绝对值归因泄漏，也不能用“分配降低”冒充驻留内存下降。新版本完整 State 与 canonical Run 历史比仍达 55.22 倍，后段步耗时也继续上升，下一阶段仍需处理持久数据放大。

![十分钟真实趋势](context-longrun.png)

### CPU 热点是否真的变化

原 `cpu.pprof` 用 `go tool pprof -top -cum -nodecount=200` 导出，记录于 `profiles/`：

| 累计调用栈 | 旧版累计样本 | 新版累计样本 |
|---|---:|---:|
| schedulerLoop | 340.64s / 66.32% | 3.05s / 2.01% |
| checkStateBytes | 356.94s / 69.49% | 83.48s / 55.05% |
| MemoryStore.Update | 389.53s / 75.84% | 96.34s / 63.53% |
| cloneState | 42.58s / 8.29% | 18.70s / 12.33% |

累计调用栈存在包含关系，**不能相加**；两版总采样 CPU 也不同。cloneState 的绝对样本下降而百分比上升，不能解释成它变慢。scheduler 空转被大幅削弱，但 checkStateBytes 的完整 JSON 容量核算仍是大热点。

## 8. 普通 root：保守默认与新 opt-in

这不是 child autonomous fallback 的演示：工具在真实 root 的公开 Start / AwaitBoundary / Requests 路径执行。

| 模式 | 20 工具轮目标 | 主请求／摘要 | 结果 |
|---|---|---|---|
| 默认 whole_user_turn | 第 5 次工具结果后暂停 | 5 / 0 | context_blocked，旧默认兼容 |
| 显式 settled_exchange，近期 1 组 | 20 轮完整完成 | 21 / 9 | completed，全部工具结果精确、请求结算、Goal 保留 |

最终补测原始文件为 `supplementary/root-legacy.json` 和 `root-settled.json`。单测还核对 canonical 42 条、来源、pin、操作配对、冻结 digest 与预算。新模式显式给 `MaxRequestsPerRun=64`；SDK 默认仍为每 Run 8 次、每周期 2 次。9 次摘要的任务本来就超过默认摘要预算，不能隐瞒这一点。

原 15 组中的 `context-default-limit8` 仍在提交 8 次摘要后暂停，raw checker 的 `pass=false`／退出 1 是因为目标未完成；`expected_safety_boundary_observed=true` 表示确实到达预期安全边界，不是普通成功。父节点此时合法等待暂停的 child，内部 wait 尚未观察是未完成流程，不应为了让负向测试全绿而伪造完成。

## 9. 正确性与兼容验收

最终 **254 个顶层测试／fuzz seed 组，含子项 736 个通过项，0 失败**。全库不缓存测试、全库 race 两轮、go vet、Go 1.23.12、关闭 CGO、三个离线示例，以及通知／复制／上下文／调度／wait 专项 race 十轮均通过。原有 SQLite、SSE、业务审批和真实子进程 crash 场景保留。两个 crash helper 的普通父进程 skip 是环境门控，不代表未执行故障验证。

SDK 排除示例和 stress 的合并语句覆盖率 85.81%，核心 85.04%；覆盖率不是正确性证明。旧汇总脚本曾把新增 stress 代码算进核心，原 summary/log 保留；主矩阵完成后仅修正汇总分组，从不变的 profile 重新汇总。最终运行时及压力 Go 源码和二进制未修改。

主要新增契约：边界 register/read 竞争、无关／回滚提交、关闭与错误唤醒、监听注销、不可变 revision 与 DTO 隔离、无进展调度／idle 不轮询、context 替换、内部 wait 取消与迟到结算、SQLite callback／SQL／COMMIT 失败与 WAL 版本绑定、任意旧事件改写／cursor 交换、root 新旧保护模式。

微基准只用于定位：同一 binary / DTO 夹具三次，中等 SQLite FullLoad 8.1873→0.3389ms，metadata Update 31.9204→13.2773ms。仍要以本报告的端到端负载为准，不能拿微基准 24 倍承诺任务提速。适配器原始命令与结果在 `development/sqlite-agent.txt`，Memory 边界窄读三次原始结果在 `validation-final/boundary-benchmark.txt`。

详细测试口径、预验收、开发失败和原始文件索引见 [当前验证报告](../../docs/VALIDATION.md)。

## 10. 明确保留的瓶颈与下一阶段

本轮不是把上一份方案里的全部架构一次塞入 SDK，也不是把尚未做的内部优化划给宿主就算完成。

1. **完整 State 路径仍在。** scheduler 每次事件仍可能全量 Load/扫描，controller 提交仍可能触发调度读。Memory Update 仍复制、全局串行；checkStateBytes 和 history limits 仍大量全量编码。
2. **SQLite 仍是完整 snapshot Store。** 本轮只是解码缓存和 journal/audit 增量投影；Update 仍完整 marshal+decode 验证，首次读／外部变化需完整解码，缓存常驻一份 State。不是记录级权威 Store。
3. **证据放大没有去掉。** 完整 requests、CompactionInput/Snapshot、canonical 和旧 views 保留。typed/write-set、精确增量容量账、记录级数据、blob / 来源清单去重与 schema 迁移尚未实现；后续应小步带故障回归推进，不删除证据换性能。
4. **不是全部无轮询。** 本轮优先 AwaitBoundary；树观察、typed WaitAgents、命令收据和 Close 的部分循环仍旧。旧 Store 的 5ms fallback 是显式兼容选择。
5. **维护风险。** 内部 finishStoppedWait 暂镜像通用非 Completed 终态 bookkeeping，以后变更应同步或收敛为共同 hook。timer 仍为真实 time.NewTimer，Clock 未扩展 timer 工厂。未修复历史孤立 wait。
6. **真实模型与生产场景未认证。** 没有真实付费模型摘要质量评估、生产常驻压力、物理断电、外部安全审计或分布式文件系统认证。估算器不是绝对窗口上界，Go 扩展不是 OS 沙箱。

建议下一步继续只做单元内核：先处理容量编码和 snapshot／request 数据放大，再考虑更细的 Store 事务。跨会话记忆、产品工作流、跨机器队列和平台运营仍留给上层系统。

## 11. 复跑与文件索引

在源码根目录执行，所有输出目录需使用新路径，避免覆盖证据：

```bash
RESULT_DIR=test-results/my-v04/validation bash scripts/verify_v04.sh
python3 scripts/make_stress_manifest.py test-results/my-v04
python3 scripts/stress_provenance.py record test-results/my-v04/source-provenance.json
python3 scripts/run_stress_suite.py test-results/my-v04/manifest.json test-results/my-v04
python3 scripts/stress_provenance.py check test-results/my-v04/source-provenance.json
python3 scripts/analyze_stress.py test-results/my-v04
python3 scripts/compare_stress.py test-results/stress-20261207 test-results/my-v04

./stress/rootcontext/rootcontext-stress -mode whole_user_turn -out root-old.json
./stress/rootcontext/rootcontext-stress -mode settled_exchange -out root-settled.json
```

- `manifest.json` / `executed-manifest.json`：全部实参；迁移机器时重新生成 manifest，旧绝对路径保留作证据。
- 每组 `result.json`、`execution.json`、`stdout.log`、`resources.jsonl`、`cpu.pprof`：原始事实与采样。
- `analysis.json` / `summary.csv`：本版指标；`comparison.json` / `comparison.csv` / `calculated-comparison.json`：真实前后数据与比值。
- `source-provenance.json` / `source-provenance-check.json`：主矩阵源码及 binary 冻结；`delivery-source-check.json`：最终交付运行时代码核对，单独说明后处理脚本更正。
- `validation-final/`：最终整库与定向证据；`validation/`：过期 timer 修复前的预验收；`development/`：专项、修前复现及并行编码暂态失败，均保留。
- `baseline/`：改造前完整备份、SHA256、基线测试；`supplementary/`：旧 wrapper 兼容和两种 root 模式。

源码包还包含升级说明、全部测试、复跑工具、旧版压力证据和逐文件发布清单。该版本提高的是可验证执行边界与本地效率，不提供“从此不用担心任何 Agent 单元问题”的保证；新增工具、模型、授权规则和宿主环境仍应专项验收。
