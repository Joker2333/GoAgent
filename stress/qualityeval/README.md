# 可复跑摘要质量回归工具

此目录中的 **20 个场景、62 项 expected exact facts 和离线 golden 均为人为编写、公开、非生产的测试数据**，不是生产样本，也不是“真实业务基准”。这些小样本不能证明通用语义保真、无矛盾或系统安全。工具不做 Norma 比较，不使用 LLM judge。

## 评估什么

在线链路直接调用仓库中的 `DefaultCompressor.BuildRequest` → 非流 HTTP 模型 → `DefaultCompressor.ParseResponse` → `ValidateContextSummary(ctx, input, candidate, policy, nil)`。质量 gate 使用 Go SDK 源码，不存在 Python 复制实现。

输入是自然语言历史消息，不是按 fixture key / 正则拼接摘要。每案的 exact facts 是可信 host 提出的**显式保留要求**，经 `Snapshot.Configuration.Policy.Quality` 交给 SDK；`BuildRequest` 默认 prompt 中必须原生带出 `host_required_facts`，否则付费前的 preflight 失败。工具不修改默认 prompt，也不把人工 golden 发给模型。

固定策略为 `MinSummaryRunes=24`、`RequireSourceCoverage=true`、`MaxSummaryGenerations=3`，以及每案的 `RequiredFacts`。案例覆盖中英文否定与条件、数值/单位、POSIX/Windows 路径、失败原因、未决事项、收据与授权区别、尝试与确认区别，以及多代摘要。

q01–q18 各一次调用；q19 为第一代，q20 为第二代。在线 q20 仅接收 q19 **实际生成且通过 gate 的摘要**和一条新消息，不重新发送被覆盖的原文；canonical originals 仍留在 snapshot 供源码 gate 验证。q20 的 host exact requirements 仍显式给出，故这不是“不提供提示的纯记忆”实验。q19 失败时 q20 保留为 dependency skipped，不拿人工 golden 偷换，也不额外调用。总调用数至多 20。

## 离线自检：零外部调用

从仓库根目录执行：

```bash
cd /home/ubuntu/go-agent-sdk
go test ./stress/qualityeval
go test -race ./stress/qualityeval
go vet ./stress/qualityeval
go run ./stress/qualityeval --offline \
  --out stress/qualityeval/offline-selfcheck.json
```

`--offline` 完全不创建 provider，未读取 API 环境变量，不访问网络。人工 golden 会明确记录为 `human_authored_offline_golden_not_llm`，不能作为模型质量结果。20 案都调用真实 parser 与源码 gate，并执行 **242 项**正反检查：人工 golden 接受、每个 required fact 分别遗漏拒绝、source coverage 缺失拒绝、捏造 reference 拒绝、可见文本过短拒绝、超过摘要代数拒绝，以及 parser 的完整性/尾随 JSON/tool calls 检查。

Go tests 还使用明确标注的 `httptest` **本机协议 stub**验证请求参数、usage/finish reason、HTTP 200 error envelope、fatal 停止、无重试和取消。它们不是 LLM 调用，不提供摘要质量证据。

## 在线执行：由调用者显式授权

仅使用调用者已配置的 `OPENAI_API_KEY` 和 `OPENAI_API_BASE`；工具不打印值，不保存环境快照或凭据，不把 key 放到 CLI 参数。`OPENAI_API_BASE` 需是包含服务 API 前缀的 base，例如以 `/v1` 结尾；工具追加 `/chat/completions`（若已是该完整路径则不重复追加）。只走直接 HTTP，不使用环境 proxy，不跟随重定向。

模型必须显式指定，不硬绑任何付费服务。下列是可复跑命令；本次已由主任务运行，结果和失败记录见仓库 `docs/VALIDATION.md`：

```bash
cd /home/ubuntu/go-agent-sdk
go run ./stress/qualityeval \
  --model gpt-6.1-sol \
  --max-calls 20 \
  --max-completion-tokens 900 \
  --reasoning-effort low \
  --timeout 10m \
  --request-timeout 75s \
  --out /home/ubuntu/sdk-v06/results/quality-eval-gpt-6.1-sol.json
```

此模型 ID、`low`、无 temperature 和 `max_completion_tokens` 已按本任务提供的 live catalog 检查。换模型时由调用者先核对自己的 live catalog；其他兼容服务可选 `--token-parameter max_tokens` 或 `--reasoning-effort omit`。不要把上述 GPT 参数机械用于不支持它们的模型。

调度为**串行**。每案只尝试一次，不做应用重试、流式请求或自动降级。HTTP/2 透明重放和 request body replay 被禁用。`--max-calls` 只能设 1–20；cap 只能设 512–1200；全局与单请求 timeout 均有界。credit/quota、鉴权、unsupported model/parameter 或单次预算致命错误立即停止后续派发；全部未执行案例仍写入报告。服务返回 `finish_reason=length` 即使可解析也按不完整拒绝。

本次第一次批次19次连接均未获得HTTP响应，第20案因依赖跳过，usage为unknown，不能当成0费用或模型质量失败。诊断为Go克隆Transport在禁用HTTP2 handler后仍可能协商HTTP2；现显式限制TLS ALPN为HTTP1.1（允许无ALPN的合法HTTP1回退），证书验证不关闭。新增本地TLS回归通过后，单独进行一次新的20案批次，20/20接受、62/62显式fact逐字保留，q19→q20使用实际前代摘要。原失败未覆盖，没有逐案隐藏重试；两个批次累计39次HTTP尝试，获得20份模型响应。每次复跑仍可能计费，请自行控制总批次数。

## 输入和输出契约

`cases.json` 为嵌入的默认输入，`cases.schema.json` 声明 schema v1。`--cases PATH` 可读取同版本的 20 案文件；loader 拒绝未知字段、尾随 JSON、不稳定 q01–q20 ID、事实不在所指自然语言源中，以及改变 predecessor canonical source 的输入。输入内含人工 `golden`，但仅 preflight / offline 使用，绝不发给在线模型。

每次运行写出 schema v1 JSON，完成每案即原子 checkpoint，并记录 dataset SHA256、可读取的 SDK 核心源码 SHA256、显式非敏感配置、开始/结束时间和完整 20 案（失败/超时/跳过不丢弃）。每案包括：

- canonical snapshot、实际 compaction input、SDK 默认 request、quality policy、predecessor 与摘要代数；
- `full_output`、完整 `provider.full_response`、HTTP status、finish reason、provider 原始 usage（含 reasoning 等细分）及 usage 是否可用；API key/base 如被异常回显会脱敏；
- 总 latency 与 HTTP latency；parser / source gate 是否执行、接受或拒绝及错误；线上每案预期 gate 接受；
- 每项 expected fact 的原文、来源 ID 和 case-sensitive exact recall；只有成功 parse 的 summary / attempted / progress / failures / open_questions / inferences 计入，reference 不计入；
- `token_estimates` 为 SDK `ByteTokenEstimator` 的 JSON bytes/3 heuristic，包括 SDK envelope，不等于 provider tokenizer，也不是计费 token。`provider.usage` 和 `sdk_usage_from_provider` **单独列出**，缺失时保持 unknown，绝不拿估计补造 usage。

`fact_recall` 是公开的字符串诊断，不是蕴含判定。文本保留 exact substring 仍可能包含错误上下文或矛盾，gate 接受不意味着全局保真。parse 失败或未执行时不应将初始化的 0 recall 当成独立语义评分；请结合 `parse_evaluated`、`parse_valid` 和 case status 阅读。

退出码：`0` 表示全部 20 案接受且离线 probes（若启用）全通过；`1` 表示报告已完成但存在拒绝、错误或跳过；`2` 表示参数、preflight、环境或报告写入错误。线上失败仍可能计费，不能仅统计成功样本。所有重跑均需调用者重新控制总体付费预算。
