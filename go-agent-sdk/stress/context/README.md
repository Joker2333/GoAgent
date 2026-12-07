# Context / compaction 离线端到端压测

独立 Go command，仅导入 `github.com/Joker2333/GoAgent/go-agent-sdk` 公开 API 与 `adapters/sqlite`、`adapters/artifact`。不调用网络或付费 LLM，不修改 runtime，不注入 State，不清 canonical 或 budget ledger。

## 编译与运行

从 module 根目录执行：

```bash
cd /home/ubuntu/go-agent-sdk
go build -o stress/context/context-stress ./stress/context
stress/context/context-stress -help

# 短 semantic：只有摘要压缩，不配 artifact adapter。
stress/context/context-stress -store memory -mode semantic \
  -turns 16 -payload-bytes 4096 -window 7000 -keep-recent 1 \
  -duration 100ms -step-delay 0 -timeout 30s \
  -out stress/context/results/semantic-NEW.json

# micro：先真实存 artifact、安装替换投影，必要时仍由默认 manager 发起语义摘要。
stress/context/context-stress -store memory -mode micro \
  -turns 24 -payload-bytes 4096 -window 7000 -keep-recent 1 \
  -duration 100ms -step-delay 0 -timeout 45s \
  -out stress/context/results/micro-NEW.json

# SQLite：完成后关闭 Engine/Store，再只重开 SQLite Store 比对完整 State SHA-256。
stress/context/context-stress -store sqlite -mode semantic \
  -turns 12 -payload-bytes 4096 -window 7000 -keep-recent 1 \
  -duration 100ms -step-delay 0 -timeout 60s \
  -out stress/context/results/sqlite-NEW.json
```

`-out` 是 JSON 文件，不是目录。文件以 `O_EXCL` 创建：同一路径再次运行直接报错，不覆盖已有结果。每次在报告相邻目录创建唯一 `context-data-*`，保留 SQLite、artifact 和独立工具执行账本；从不删除或清空以前的运行。memory store 的完整 State 只在本次进程中存在，报告保留指标、逐请求和逐压缩记录与 payload hashes，而不是完整原文 State dump。SQLite 保留完整 State。

### 父任务可串行执行的 10 分钟长 run（本次未执行）

```bash
# 固定为一个 root + 一个 child，在同一个 child Run 内至少执行 40 轮，
# 且从 child 第一次模型入口起持续至少 10 分钟；两者同时满足才能正常完成。
# 2 秒 pacing 仍持续真实调用工具；不是 sleep 到 duration 后伪报轮数。
stress/context/context-stress -store memory -mode semantic \
  -turns 40 -duration 10m -timeout 12m -step-delay 2s \
  -siblings 2 -payload-bytes 4096 -window 7000 -keep-recent 1 \
  -summary-window 262144 -compact-limit 10000 \
  -request-budget 20000 -tool-budget 20000 -token-budget 1000000000 \
  -history-limit-bytes 16777216 -tree-history-limit-bytes 33554432 \
  -request-limit-bytes 8388608 -state-limit-bytes 268435456 \
  -artifact-read-limit-bytes 8388608 \
  -cpuprofile stress/context/results/full-semantic-NEW.cpu.pprof \
  -out stress/context/results/full-semantic-NEW.json
```

SQLite 可替换 `-store sqlite` 串行执行；其事务每次加载/重写 State 与 journal/audit，单位轮耗时可能远高于 memory。micro 使用 `-mode micro`，其他参数同理。不要并发运行三组来比较资源曲线。

这不是保证满 10 分钟成功的命令。历史、request 和 `CompactionRecord.Input.Snapshot.Messages` / `Snapshot.Request` 均持续保留；重复 compact 会复制此前完整 source，使 **compaction ledger 可能近似二次增长**。当 256 MiB State 上限、预算、容量或 summary 限制先触发时，本工具保留真实 `observed_stop`、`run_outcomes[].state/reason/pending/result`，返回非零；不会重建 Engine、清历史、修改状态或把安全暂停计为成功。`-timeout` 限定自主运行阶段；最终验证、关闭与 SQLite 重开需要额外有限时间。

### 默认 8 次 compact 安全暂停

```bash
stress/context/context-stress -store memory -mode semantic \
  -turns 30 -duration 0 -step-delay 0 -payload-bytes 4096 \
  -window 7000 -keep-recent 1 -compact-limit 8 -timeout 45s \
  -out stress/context/results/compact-limit-8-NEW.json
```

预期是**非零退出**及 child 的真实 `context_blocked` / `summary request limit reached (cycle/run)`。工具的默认 `-compact-limit 10000` 是显式 host override，不是改动 runtime 默认值 8；`-compact-limit 8` 原样测试该默认安全边界。cycle 默认上限仍为 2（compact-limit=1 时降为 1 以形成有效策略）。

## 工作路径与参数

root 的真实用户 goal 只负责 `spawn_agent`，child 使用默认 pinned `delegation_brief`、`SeedIsolated`，因此没有普通 user goal 把整个自主 loop 保护起来。child 以 `-siblings` 个工具组成一轮完整 exchange，持续到 `-turns` 与 `-duration` 同时满足。root 真正调用 `wait_agents`，观察一个 Completed child 的 `WaitResult` 后才返回带 joined run ID 的最终结果。主模型进度由当前投影的工具 JSON 和摘要 progress 推导，不以隐藏轮数计数器跳过历史。

| 参数 | 默认值 / 含义 |
| --- | --- |
| `-store` | `memory`，或 `sqlite` |
| `-mode` | `semantic` / `micro` / `disabled` |
| `-turns` / `-duration` | `40` / `30s`；同一个 child Run 内的两个最小值 |
| `-payload-bytes` | `6144`，每个工具 Text 精确字节数；JSON metadata 另计 |
| `-siblings` / `-keep-recent` | `2` / `2`，完整 sibling group 与保护 exchange 数 |
| `-window` / `-summary-window` | `14000` / `262144`，可信 host window 配置 |
| `-compact-limit` | `10000`，Context.MaxRequestsPerRun 的显式 override |
| `-timeout` / `-step-delay` | `2m` / `20ms`，host/active-duration 上限与每轮工具决策 pacing |
| `-request-budget` / `-tool-budget` | 均 `20000`，root 与 child 均显式设置；root 还包含 spawn/wait 控制操作 |
| `-token-budget` | `1000000000`，root shared subtree 与 child 均显式设置，包含 compact |
| `-history-limit-bytes` | `16777216`，每 Run canonical JSON history |
| `-tree-history-limit-bytes` | `33554432` |
| `-request-limit-bytes` | `8388608` |
| `-state-limit-bytes` | `134217728` |
| `-artifact-read-limit-bytes` | `8388608` |
| `-out` | `stress/context/results/result.json`，独占创建 |
| `-cpuprofile` | 空；若设置，同样独占创建 |

所有 RuntimeLimits 必须大于 0 且不超过 256 MiB。它们限制序列化对象而不是 Go 进程 heap/RSS。large-output `MaxInlineBytes` 显式设为 payload+2048，保证原文真正进入 canonical；不会让 `limitResult` 预先归档从而冒充上下文 microcompaction。

`semantic` 不配 artifact store，默认 ContextManager 使用 DefaultCompressor 的真实 JSON prompt 与 parse。`micro` 配 durable artifact adapter，默认 ContextManager 自行 Put/Get 验证并投影，后续允许 semantic fallback。`disabled` 关闭 context manager 路径，作为保留原文的比较组；不宣称它仍受 child `-window` 准入检查（SDK 的禁用语义如此），但仍受显式请求/历史/State/预算上限保护。

## 可观测性与检查

离线 summary 模型只解析 **DefaultCompressor 提供的源 JSON**，保留确定性 progress fixture，引用一个当前选中、真实存在、字段绑定一致的 message/operation（如来源有 artifact 则同时引用）。严格 version-1 schema 由 DefaultCompressor 再验证。没有语义摘要质量的主张。

报告包含每次 compact 的 input/output estimate、main before/after、来源 digest/消息数/JSON bytes、延迟、references、状态与 error；每个 main/compact 模型入口的 request bytes、完整 ByteTokenEstimator estimate、消息数、summary/micro 数量、fixture latency、同一 Run 主模型入口间隔。入口间隔包含 runtime/store 工具循环开销，便于看逐步耗时变化，不只是几乎零耗时的 fixture 模型调用。

每秒采样 Go heap/inuse/objects/total alloc/sys、RSS（Linux `/proc/self/statm`）、GC/累计 pause、goroutine。每 10 秒打印 progress。Store wrapper 从 runtime 已经提供的 Update State 中每秒取轻量 history/count 数值、至多每 10 秒序列化一次完整 State，提交失败不发布该样本。没有 `AwaitBoundary` 每 5ms 全量 Load；最后只主动 Load 一次做完整验证。资源采样本身不读 State。每组指标提供 count/min/median/p95/max/mean、首尾四分之一均值和比率；短 smoke 的资源样本不足以得出长期泄漏结论。

验证检查：

- 每个工具执行有不可覆盖 `turn-*-sibling-*.json` 账本 receipt；原始 Text 与 JSON 重生成并精确比对 op result、canonical tool message、SHA-256、账本计数。重放、丢失、重复/突变失败。
- summary/micro projection 不进 run/session canonical；每个 request 等于其真实 canonical prefix 的 `ProjectContext`，保护最近 exchange 原文，完整 sibling groups 不拆分。
- 当前与历史 views 的 source IDs/digest、immutable source snapshots、summary references 与 reduction、全部已派发窗口准入。
- main/compact 均一次已知 usage settlement，无未知 exposure / remaining reservation；每个 Run 的 local counters、每层 ancestor subtree account、操作 receipts 和 reservation leaf→root path 一致。
- artifact 可按 scope 精确读取，size/SHA/body 与 canonical 工具原文相同，且 manifest 在 State 注册。
- 一个 root + 一个 child；真实 parent wait、child Completed、parent joined ID。`AgentLink.Closed` **不是**正常 join 标记：只有显式 `close_agent` 才设置它。
- SQLite 完成关闭后只重开 Store，比对完整 State hash；不为清历史重建 Engine。

当前 checkout 的 ownership hook 名为 `Acquire() error` / `Release()`，不是 `ClaimEngine` / `ReleaseEngine`；wrapper 精确转发这两个实际 hook，保留 SQLite 的 lifetime lock/ownership 语义。

## 本次实际 smoke 与限制

只执行三组短 smoke，没有 full stress、没有分钟级循环。原始报告均完整保留在 `smoke/`，不可静默改成成功。

| 组 | child 轮 / payload operations | compact committed/attempts/failed | artifact | State bytes | 耗时 |
| --- | ---: | ---: | ---: | ---: | ---: |
| semantic memory | 16 / 32 | 15 / 15 / 0 | 0 | 3,927,564 | 3.76s |
| micro memory | 24 / 48 | 22 / 22 / 0 | 46 | 6,914,860 | 13.10s |
| semantic sqlite | 12 / 24 | 11 / 11 / 0 | 0 | 2,484,257 | 26.71s |

三组全部完成 child 与 parent、settlement/窗口/原文计数/hash/source/group/recent 检查；SQLite reopen hash 相同。原始 smoke `pass=false` 的**唯一错误**是工具初版误把 `AgentLink.Closed=false` 当作 join 失败；生产代码明确只在 `close_agent` 设置 Closed（`orchestrator.go` 的 `wait_agents` 和 `close_agent` 分支）。检查器现已修正为真实 Completed + WaitResult + root joined ID，仍要求 parent 曾 Waiting。为遵守“各一次 smoke”，修正后仅重新编译，未再启动任何 Run；因此不声称修正版已经重跑通过，详见 `smoke/REVIEW.md`。

观察到 **投影窗口受控与持久账本增长是两回事**：semantic memory 的 child main 最大 estimate 3,686 tokens，同时 canonical run histories 145,047 bytes，完整 State 3,927,564 bytes；micro memory 最大 4,397 tokens，而 histories 216,393 bytes、State 6,914,860 bytes。这些增加包含保留 canonical、请求、views 和压缩 source snapshots，不能据此叫作内存泄漏。

未测试：真实 provider/tokenizer/summary质量、进程强杀/crash 恢复、并发多 root、长期 full stress、disabled 与 compact-limit=8 实际运行。工具遇到 runtime 设计/实现问题时保留具体 boundary/error/配置，不修改生产源码。
