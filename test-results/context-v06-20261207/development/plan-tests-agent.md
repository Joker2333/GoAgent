# Context v0.6 新增测试证据

## 交付范围

只新增/编辑以下 SDK 测试文件，未编辑 production、现有文件或其他代理新文件：

- `/home/ubuntu/go-agent-sdk/context_plan_v06_test.go`：18 个顶层测试，本次详细执行共 46 个 test/subtest。
- `/home/ubuntu/go-agent-sdk/integration/context_v06_test.go`：2 个顶层 SQLite integration 测试。

没有执行全库测试，没有调用 paid models，没有研究、产品文档或 ZIP 工作。

## 最终执行结果

| 定向命令 | 结果 | 证据 |
|---|---|---|
| `go test . -run '^TestContextV06' -count=1 -v -timeout=90s` | PASS，0.117s | `plan-unit.log` |
| `go test -race . -run '^TestContextV06' -count=3 -timeout=120s` | PASS，5.212s | `plan-unit-race.log` |
| `go test ./integration -run '^TestContextV06' -count=1 -v -timeout=90s` | PASS，0.328s | `plan-integration.log` |
| `go test -race ./integration -run '^TestContextV06' -count=3 -timeout=120s` | PASS，15.089s | `plan-integration-race.log` |

证据路径均位于 `/home/ubuntu/sdk-v06/results/`。

## 核心行为覆盖

### 最小计划、完整组与原文保护

可控 estimator 下，6 个完整交换中 5 个 eligible，达到 target 所需的最小乐观前缀为 3 个，断言只选择这 3 个，而不是全部 eligible。逐个检查更短前缀仍然超过 target。每组包含 assistant decision 与 2 个工具 siblings，源 IDs 必须完整且 canonical 顺序不变。

实际 summary 比 placeholder 大时，后续 planning 边界继续只扩下一个完整组。显式 batch 1、2 和默认 8 的上限分别验证。Pinned siblings 整组保留，最新交换保留；append-only 后缀逐 Message 深相等，后加 pin 会恢复整组 canonical originals。

### Microcompaction

第一次计划只请求一个 Artifact body，不产生 view；验证 Artifact 后下一次计划只 install 一个 replacement。使用实际 `ByteTokenEstimator` 对完整实际请求及 rendered manifest 计数，要求投影实际变小。另用大 manifest + 短 body 证明非缩减 replacement 不 install，也不污染 snapshot。

RequiredFacts 位于 body 尾部且 preview 会丢失时，micro 跳过该 body，仍可投影另一个安全 body；semantic input 对比 canonical Message 深相等，必须包含完整尾部 exact fact，不能使用 micro preview 当原文。

controller 测试跨越 7 次单 body write/install：初始估计 8900，每次节省 650，target 4900；7 个 replacements 后实际 4350。10 个 eligible bodies 只写 7 个 Artifact，恰有 7 个 immutable views，没有多写第 8 个，也没有额外 semantic 请求。

### 摘要世代与 canonical rebuild

planning 和实际 `observeCompaction` commit 均覆盖首次 1、legacy persisted generation 0 按 1 算后续为 2、续代至 4、达到默认 limit 后 canonical rebuild 重置为 1。显式正上限 6 可以覆盖默认 4。真正 rebuild 必须增加至少一个新完整 eligible 组，同时完整包含旧 coverage 的所有 canonical originals，输入不能含旧 summary。过大的旧 canonical 前缀必须 blocked，不再 summary-of-summary，不改变旧 view 或 generation。

父代理追加的专项问题已固定为回归：

- `TestContextV06GenerationLimitWithoutNewEligibleGroupBlocks`：generation=4、`ContinueToTarget=true`、main input 9000 在 capacity 9800 内但超过 target 4900；分别覆盖全部 eligible 已 covered，以及剩余旧组被 pin 的情况。两者都要求 `blocked`、无 Compaction/View/ArtifactWrites，并保持原 view 完全不变。
- `TestContextV06ControllerKeepsFittingViewWhenNoNewRebuildSource`：同一 cycle 已有 committed summary，确保 controller 仍 `ContinueToTarget`。没有新组时沿用能装下的旧 view，继续 main，不新增请求或 compaction、不记 failure、不收费、不改 canonical。
- `TestContextV06ExplicitZeroQualityUsesSixteenRunesAndFourGenerations`：nil、显式空 Quality、只有 RequiredFacts 的 Quality 都默认 min16/maxgen4，host 原 policy 不被 defaulting 改写。实际 Engine 另有显式零 Quality 的短摘要拒绝 + usage 结算测试。

### Clone、质量失败和 ledger

对 Run.Definition、Run.Roles、Boundary.Run、ContextView.Configuration、Compaction.Snapshot.Configuration、Compaction.Snapshot.View.Configuration 六条路径，比较 `cloneState` 与 JSON roundtrip 的持久化内容，并逐一修改 Quality 指针、RequiredFacts 切片和嵌套 SourceMessageIDs，确认原 State 不变。nil 与显式空 Quality 指针形态分别保留。

controller helper 验证质量失败时保留已有真实 summary、coverage 和 generation。实际 Engine 覆盖默认短摘要、显式零默认短摘要、exact fact 缺失、host validator 拒绝四类失败：不 dispatch main、不 install candidate，但 compact usage `{input:37, output:11}`、root budget、reservation 都恰结算一次；错误持久化为 `compaction_quality`。

### SQLite 重开与恢复

先真实 semantic compaction，再于工具审批边界关闭 Store/Engine，重新打开 SQLite。断言旧 summary generation=1、CompactionInput generation=1、view 内容、pending approval 和既有 counters 完全保留。审批后通过公开 `read_context` index/read 恢复 bounded canonical JSON 原文。

最终：summary requests=1，main requests=4，model requests=5，tool operations=3，usage `{input:73, output:19}`，所有 reservation settled 且 remaining=0。重发同一审批 signal 仍返回同一 segment，不重复调用 main/compact，也不重复付费。另一个 SQLite 元数据 roundtrip 测试保留 legacy generation=0、generation=4、canonical rebuild flag、嵌套 quality facts 及加载 clone 隔离。

## 发现并已验证解决的问题

本测试最初复现正常 `read_context` 正在执行时，当前 assistant tool decision 尚无返回结果，`contextReadMessages` 全历史验证触发 `context_view: incomplete tool result group`。当时证据保留在 `plan-integration-diagnostic.log`。

该问题由其他生产代码拥有者并行修复，本代理未改 production。最终同一测试及三次 race 重复全部通过。目前新增测试没有未解决失败。

## 最终测试文件校验值

- `context_plan_v06_test.go` SHA-256：`2fde2c766a67e89e54022e2e61e43535bea279f658b2dc5b1bcb137fce24c06c`
- `integration/context_v06_test.go` SHA-256：`df5ad05cef1dd393e315b5af1c84442b98af3c36e4c2122ed270fd6c2e9fab3a`
