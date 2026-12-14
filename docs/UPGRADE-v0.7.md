# v0.7：工具返回准入、可靠续读与可信计量

本版在原五对象、controller、唯一 ToolGateway 与 SQLite 账本上增加最小契约，没有新增平台服务或第二套 Agent 循环。最低 Go 1.23，SQLite schema 仍为 2。普通定义的零值保持旧准入、上下文和监督历史行为；旧 OpenAI SSE 构造入口不变。发布验收以 [VALIDATION.md](VALIDATION.md) 为准。

## 在产生副作用之前拒绝超大决策

`AgentDefinition.DecisionAdmission` 是可信宿主策略，不是模型参数。`MaxCalls` 限制一轮整个候选的调用数；`MaxBatchResultBytes` 限制已声明回执之和。`ToolDefinition.MaxResultBytes` 是完整 `json.Marshal(ToolResult)` 的上界，必须包含错误和 Artifact 元数据。零表示未声明。`RequireResultBounds` 可拒绝缺上界的工具，`CheckNextRequest` 必须与其同时开启，且须配置可信模型窗口。

```go
def.DecisionAdmission = agent.DecisionAdmissionPolicy{
    MaxCalls: 1,
    RequireResultBounds: true,
    CheckNextRequest: true,
    MaxReplans: 2,
}
```

检查发生在 `decision_accepted` 之前。拒绝的是整个候选：不追加 canonical assistant tool calls，不创建操作，不派发任何工具，也不伪造未执行工具的结果。原 ModelResponse 和 usage 保留在请求账本，`RequestRecord.DecisionRejection` 给出原因，事件为 `decision_rejected`。每次重规划使用新的请求 ID，正常消耗请求和 token 预算。连续拒绝超过 `MaxReplans` 后暂停；零表示立即暂停。接受候选后连续计数清零，总拒绝数仍保留。

下一请求预测保留当前完整投影、固定提示、工具 schema、assistant 参数和每个结果的 framing，并为宿主声明的编码大小预留额外 JSON 转义层。它是依赖估算器的资源规划，不是数学上保证供应商 token 数不超窗。默认仍为 JSON bytes/3 heuristic；协议 tokenizer 的既有接口继续可用。旧历史、完整工具组与最近组保护没有放宽。对无法预测的工具，应由宿主返回小回执和可分页正文，不应随意填一个很小的数字。

每个新 Prepared 操作冻结静态 `ResultBoundBytes`，结算记录 artifact 化之前的 `ResultBytes`。开启准入的运行中，若工具实际违反声明，真实观察仍入账，已提交效果不改成失败或回滚；消费该结果后、下一次派发前以 `tool_result_bound_breached` 暂停。宿主应检查效果、取消该运行并修复工具，不可盲目 Continue 重放。旧操作没有上界时不追补虚构计量。内建 `read_context` 的准入上界依据内核范围与限制计算；未提供声明的其他工具在严格模式下会被拒绝，不会凭空获得上界。

## 文件游标不再丢长行尾部

Toolkit 原 `Tools()` 列表不变，新增独立可选 `PagingTools()`。三种工具沿用相同 Root descriptor 与 Linux 无符号链接路径保护，不另建弱文件访问通道。

```go
tk, err := toolkit.New(toolkit.Config{
    Version: "my-tools-v2", Root: workspace,
    MaxReadBytes: 256000,
    MaxOutputBytes: 3200,
    PageBytes: 1800,
})
// 显式加入 EngineConfig.Tools，并显式授权。
tools := append(tk.Tools(), tk.PagingTools()...)
```

`toolkit_read_page` 接收 `path`、可选 `offset`、`length`、`expected_sha256`。首次通常从 0 开始，后续必须按实际 `next_offset` 续读，且 offset>0 必须提供完整文件 SHA。返回 `content/offset/next_offset/total_bytes/sha256/has_more/eof`；只有到真正末尾才是 eof。页尾停在合法 UTF-8 边界，不用替换字符隐藏丢字节。文件变化返回 `toolkit_stale`。原字节上限不等于编码结果上限，工具会测量完整 ToolResult 后缩页。

`toolkit_json` 额外接收 RFC6901 `pointer`，返回选定值的原始连续字节，而非重编码 JSON；精确保留大整数、空白和转义。首次省略 offset，从 `range_start` 开始；续页仍用原文件绝对字节坐标和同一 pointer。这里 eof 指所选值的 `range_end`，`total_bytes` 仍为完整文件长度。重复目标键歧义明确失败。

`toolkit_find` 额外接收非空 literal `query`，支持重叠与跨页匹配，返回原字节匹配范围。每次扫描的候选起点范围也受 length 限制；`complete=false/has_more=true` 绝不意味着已搜索全文，必须继续同 query 与 SHA。匹配和输出上限不会静默省掉尚未消费的起点。

`PageBytes` 默认 2000，`MaxPageResultBytes` 默认 `min(4096, MaxOutputBytes)`。后者是完整 ToolResult 的硬编码上界，新工具的 `MaxResultBytes` 与其一致。每页为计算完整 SHA 和验证 UTF-8，仍最多读取 `MaxReadBytes` 的完整文件；本版不是 TB 级随机读取接口，超大文件明确失败。Root 只是路径边界，不是执行 Python/shell 的 OS 沙箱。

## 内容失败不再必然等于账目未知

`ModelResponse.Metering` 新增 `MeteringSettled`、`MeteringPartial`、`MeteringUnknown`，另保留 `RawUsage`。Settled 是可信适配器对协议终结和完整一致 usage 的断言，不是模型自述。零值保持旧错误保守规则；Partial/Unknown 会保留未知敞口。内容是否可执行仍只由完整响应、协议校验、策略和授权决定。

合法完整 HTTP/JSON 的 `finish_reason=length`、拒绝或过滤可以是 `Complete=false + error + Calls=nil`，但账目已结算。缺终结、网络断流、超时、计量缺失、矛盾和溢出仍是未知，不退还未知 reservation，也不事后清理旧失败的 Unknown。内容截断绝不会因此变成工具执行成功。

`adapters/openai.NewNonStream(NonStreamConfig)` 是可复用非流适配器，provider `Model` 显式指定，不把 SDK 的 main/supervisor 路由别名发给供应商。`ReasoningEffort`、`MaxCompletionTokens`、`ParallelToolCalls *bool` 均为显式参数，不假定所有兼容端点行为一致。单 POST、无自动重试与重定向，完整 request/response 有 2 MiB 上限；默认独立、验证证书的 HTTP/1.1 传输。自定义 RoundTripper 的 TLS、协议和不隐藏重试责任由宿主承担。

共享 `NormalizeUsage`、`EncodeNonStreamRequest`、`DecodeNonStreamResponse` 可供需要自有审计传输的宿主复用。标准 cached_tokens 视为已包含子集，不双计；扩展 cache creation/read 只有与 total 完整一致时才归一化，别名重复不叠加，矛盾/缺失/溢出保持 Unknown。旧 `New(Config)` 仍默认 SSE，完整 finish + framed DONE 才能结算，只有长度事件但缺 DONE 不算已终结。

## 监督历史可缩投影，但不能删否决或复用旧 Pass

`AgentDefinition.SupervisionHistoryRecent=N`（N>0）让当前 `EvidenceBundle.Previous` 只投影最近 N 个 Pass，同时保留所有非 Pass 裁决。canonical `Run.Verdicts` 不删除，不自动推断早先否决已解除。零值继续传全部历史。Operation/Checks 仍是完整真实账本证据，监督仍每次独立评价，不缓存或合成“通过”。

`EvidenceBundle.History` 给出冻结前缀的 RunID、认证 Scope、Total、Digest、PolicyVersion。新增 `read_verdicts@1` 经同一 Gateway、授权、审批、预算和操作账本读取当前 run 的历史 JSON 数组。offset/next_offset 是字节坐标；UTF-8 边界切断时返回 base64，按 encoding 解码重组后核验 Digest。前缀追加稳定，改写/重排/截短失效；同 scope 跨 run 仍拒绝。一次页读是一次真实工具操作，不是免费隐式访问。

这实现的是有界活跃历史和不可变前缀回读，不是通用证据缓存服务。当前文件是否变化仍须宿主重新核验 SHA，不能把旧文件观察或旧 Pass 当成本次完成证明。全部非 Pass 增长仍可能超窗，届时保持原容量暂停，而非静默删除未决问题。

## 压缩收敛和诊断

`ContextPolicy.DiagnoseProtectedFloor=true` 时，若当前请求已超容量，另测完整固定开销和所有不可压缩组构成的估算下限。该下限也超窗则以 `protected_context_capacity` 停靠，不继续花摘要请求去压更旧材料。它依赖当前估算器，不声称证明供应商精确 token。

`MinSavingsPercent`（0关闭，1..100）在最近一次已安装摘要收益过低时停止追 target，但只在当前完整请求已经 fit 时生效。仍超窗时绝不因为收益低而继续发送。质量门、source coverage、RequiredFacts、代数/次数限制、冷却与 canonical 重建全部保留。

`Run.Diagnostic` 与每条请求的拒绝诊断提供机器可读 code，区分未知 usage 暴露、token 预算不足、摘要请求次数、受保护上下文、监督证据容量和决策重规划限制。上下文计划诊断还包含 capacity、完整请求估算、固定提示、受保护部分、估算器来源与建议动作。旧 StopReason 继续使用原值。

## 升级和恢复注意

已有数据库无需 schema 迁移。旧定义默认不开新策略；不要让恢复中的同一 ToolRef.Version 静默改变 Root、环境、输出限额或 schema。宿主配置变化应使用新工具和 Agent 版本。冻结审批仍绑定原 Boundary、Run/Operation、参数 digest、Scope 与策略，不重新读取一个新 Boundary 冒充原展示。

SQLite 的更新和冷缓存读取取消收尾修复默认生效。内部 BeginTx 不再让 database/sql 异步取消回滚抢占 Store 的同步 Rollback；实际 SQL 仍使用原 ctx，提交前显式检查取消。Store 在释放自己的互斥锁前完成底层回滚，不重试事务，不重跑回调，不借 Ping 认定事务已退出。这是一个可复现的事务完成调度竞态修复，不是已证实的驱动永久泄漏或 SQLite 重写。

完整原文和历史账本仍会增长，本版没有无限历史承诺。没有新增生产 tokenizer、跨进程调度平台、OS/容器隔离或一般 exactly-once 保证。真实任务、离线夹具、进程 SIGKILL 与合作式重开分别计量，不能互相替代成绩。
