# 摘要质量评估工具交付

已完成，所有实现均在 `/home/ubuntu/go-agent-sdk/stress/qualityeval/`；未新增 Python wrapper，未修改根生产源码、其他 tests/docs 或 ZIP。另按要求写本说明。**未运行任何付费模型，外部模型调用数为 0。**

## API 与数据

独立 Go 命令：`go run ./stress/qualityeval`。输入为内嵌 `cases.json`，有稳定 `schema_version: 1` 和 `cases.schema.json`；可选 `--cases PATH`。20 个公开、人工写的非生产自然语言回归场景，共 62 项 expected exact facts，README/输入/输出均明确不能称为真实业务基准，也不能推断通用保真。

实际链路：`DefaultCompressor.BuildRequest` → `genericOpenAICompatible.Generate`（原生 HTTP、非 stream）→ `DefaultCompressor.ParseResponse` → `ValidateContextSummary(ctx, input, candidate, policy, nil)`。只用 Go SDK 源码 gate，没有 Python 复制 gate，没有 regex/fixture-key 摘要生成，没有 LLM judge。当前接入已按最终 `context_quality.go`：policy 值类型；`Snapshot.Configuration.Policy.Quality` 为指针；`ContextView.SummaryGeneration` 表示递归代数。

默认策略：`MinSummaryRunes:24`、`RequireSourceCoverage:true`、`MaxSummaryGenerations:3`，另带每案 RequiredFacts。已验证 20 案全部由 SDK 默认 prompt 原生输出 `host_required_facts`；没有评估专用 prompt 替换或附加。若未来此原生接入丢失，preflight 在任何付费调用前失败。

q19→q20 为两代连续摘要：q20 读取 q19 **实际生成且 gate 接受**的摘要 + 新消息；原文只在 canonical snapshot 供来源检查，模型请求不重新给出被覆盖原文。exact facts 仍作为显式 host 保留要求，故不应宣传为纯记忆测试。q19 失败即记录 q20 dependency skipped，不用 golden 偷换。每案一次调用，完整成功路径总计 20 次。

## 已完成的零付费自检

```bash
cd /home/ubuntu/go-agent-sdk
go test ./stress/qualityeval
go test -race ./stress/qualityeval
go vet ./stress/qualityeval
go run ./stress/qualityeval --offline --out stress/qualityeval/offline-selfcheck.json
```

上述命令全部通过：**20/20 人工 golden 接受，242 项正反检查全部通过，0 HTTP/外部模型调用**。其中对全部 62 项 exact fact 各做一次遗漏反例，另覆盖 source coverage、伪造引用、长度、代数、parser incomplete/tool calls/尾随 JSON。Go tests 另用本机 `httptest` 协议 stub 验证非流请求、usage、finish reason、HTTP 200 fatal error、无重试和取消；这些 stub 明确不是模型质量证据。

离线结果：`/home/ubuntu/go-agent-sdk/stress/qualityeval/offline-selfcheck.json`，全部 `prompt_policy_mode=sdk_native_policy`。离线结果只证明工具链/源码 gate 自检，不证明任何 LLM 摘要质量。

## 建议父代理在线执行命令（尚未运行）

调用者确认当前 live catalog 和付费授权后，在现有环境变量已配置的情况下运行，不要打印 key 或 env：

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

模型显式参数，不绑定服务。默认读取 `OPENAI_API_KEY` / `OPENAI_API_BASE` 仅供内存 HTTP 调用；无 temperature/top_p，GPT cap 使用 `max_completion_tokens`。其他兼容服务可显式选 `--token-parameter max_tokens`、`--reasoning-effort omit`，但需调用者先核对该模型支持的参数。

串行（满足 bounded workers 要求）；global/per-request timeout；最大 20 POST attempts，禁用 application retry、HTTP/2 透明重放、body replay、重定向。credit/quota、鉴权、unsupported、单次预算致命错误立即停止后续派发。失败、超时、跳过仍完整保留 20 案记录，逐案原子 checkpoint。

报告保存完整输出和 response envelope（仅 key/base 异常回显会脱敏）、usage/finish reason、总/HTTP latency、parser/gate 执行及接受/拒绝、每项 expected exact fact 召回、SDK request/input/policy、dataset 与可读核心源码哈希。SDK bytes/3 token estimates 与 provider usage 分列，usage 缺失为 unknown，不用估计伪造计费。`finish_reason=length` 即使 JSON 可解析仍拒绝。退出码：0 全案通过；1 已完成但存在失败/跳过；2 参数、preflight、环境或报告错误。

详细说明见 `/home/ubuntu/go-agent-sdk/stress/qualityeval/README.md`。不要仅统计成功样本，不要把 exact-substring recall 或 gate 接受称为语义无损证明。无 Norma 比较。
