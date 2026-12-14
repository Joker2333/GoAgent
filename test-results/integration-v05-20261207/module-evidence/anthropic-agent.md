# Anthropic agent.Model 适配器交付记录

完成目录：`/home/ubuntu/go-agent-sdk/adapters/anthropic/`。仅新增本独占子包文件，未修改 root、go.mod、go.sum、Store schema 或其他代理目录。无新增依赖，不复制 Norma，不构建平台。

## 公开 API

```go
func New(Config) (*Model, error)
type Config struct {
    BaseURL string
    APIKey string
    Model string
    Client *http.Client
    MaxRetries int
    APIVersion string
}
```

`*Model` 实现 `agent.Model`。默认 API base 为 `https://api.anthropic.com/v1`，追加 `/messages`；默认稳定协议版本明确为 **2023-06-01**，可覆盖版本 header，但不扩大支持的 feature 范围。`req.Model` 覆盖配置 model。`MaxOutputTokens=0` 默认 4096，负数拒绝。`MaxRetries` 必须为零，客户端 shallow-copy、强制不跟随 redirect，并清空请求 `GetBody` 防止标准 Transport 对 replayable POST 做透明重放；自定义 RoundTripper 不得隐藏重试。早期定稿已写入 `anthropic-api.md`。

## 完成能力和安全合同

标准库 `net/http` Messages text/tool_use SSE。支持 instructions/leading system、user/assistant 文本、JSON 作为文本、assistant 原生 tool_use 与 root SDK `Role: tool` 的完整 tool_result 配对。并行多个结果合并为同一 user turn 的多个 tool_result。历史 orphan/重复/缺失/被打断配对、复用 ID、非 object 参数在联网前拒绝。

Artifact manifest 只编码白名单 metadata（id、scope、content_type、size、sha256），不含 retention/private 字段，不读取或上传 body，不解析/获取 ID 指向的文件或 URL。逐字段 1024 bytes、每消息 128 条/64 KiB JSON、整请求 1 MiB framed manifest 上限；超限失败而非截断。

消息顺序、content block 顺序和单活跃块严格检查。只有完整 framed `message_stop` 且 stop_reason 为匹配 calls 的 `end_turn`/`tool_use` 时才 Complete。EOF、未 framed 终结、max_tokens 截断、refusal、pause_turn/其他 stopreason、协议错误、上下文取消、emit 错误及流 error 均 fail closed。工具参数先私有完整拼装并验证合法、无重复 keys 的 JSON object；任何失败的返回均 `Complete=false`、`Calls=nil`、`Usage.Unknown=true`。模型文字仅 display-only，不能执行。

兼容边界明确区分：ping、注释、id/retry/未知 SSE metadata 和无已知语义结构的合法未知 event 可忽略；未知 event 不能完成响应。未知 block/delta 一律失败。Thinking/signature/redacted-thinking、vision、citations、server tools/results 等未支持功能不会被静默扔掉。已知 block/delta/message/index 结构若出现在错误事件也失败。

有界 decompressed SSE：1 MiB 每 line/event、16 MiB 整响应、32768 framed events、256 blocks、128 calls、1024-byte identities、1 MiB 完整参数、128 JSON 嵌套层。支持 LF/CRLF/bare CR、BOM、multiline data。HTTP error body 最多读取 64 KiB，仅提取已知 usage，不将 body/key 放入 error string。状态错误公开 `*HTTPError{StatusCode, ProviderRequestID, Retryable}`，仅 429/5xx 分类可重试但不执行重试。transport 字符串脱敏，errors.Is/As 仍保留原因；context、callback、ErrStreamIncomplete 身份保留。

Usage 按非负整数累计快照处理，稀疏更新保留已知值、分量不许回退。`InputTokens = input_tokens + cache_creation_input_tokens + cache_read_input_tokens`，缓存 breakdown 不重复计数；optional cache 缺省按零，required input/output 缺失仍 Unknown。失败保留安全已知计数；总和溢出失败，避免 `Usage.Tokens()` 发生溢出。

## 源文件

生产代码：`anthropic.go`、`request.go`、`json_usage.go`、`stream.go`。

测试：`request_test.go`、`stream_test.go`、`integration_test.go`、`hardening_test.go`。

用法和完整兼容/限制：`/home/ubuntu/go-agent-sdk/adapters/anthropic/README.md`。

## 验证结果

仅运行本包，未运行/修改共享编译中的其他可选模块。

| 验证 | 结果 | 原始日志 |
|---|---|---|
| `go test -count=1 -v -coverprofile=... ./adapters/anthropic` | PASS；94.7% statements | `/home/ubuntu/sdk-v05/results/anthropic-go-test.log` |
| `go test -race -count=1 ./adapters/anthropic` | PASS | `/home/ubuntu/sdk-v05/results/anthropic-race.log` |
| `go vet ./adapters/anthropic` | PASS，exit 0 | `/home/ubuntu/sdk-v05/results/anthropic-vet.log` |
| `go test -count=10 ./adapters/anthropic` | PASS，10轮 | `/home/ubuntu/sdk-v05/results/anthropic-repeat.log` |
| `GOTOOLCHAIN=go1.23.12 go version/test/vet` | PASS，实际最低版本验证 | `/home/ubuntu/sdk-v05/results/anthropic-go123.log` |
| `GOTOOLCHAIN=go1.23.12 go test -race -count=1 ./adapters/anthropic` | PASS | `/home/ubuntu/sdk-v05/results/anthropic-go123-race.log` |

当前默认工具链为 go1.27.3 linux/arm64；也明确在 **go1.23.12 linux/arm64** 下通过 test/race/vet，无修改 go.mod 工具链要求。

共 28 个顶层测试、最终 verbose log 中 158 次顶层/子测试执行。覆盖率逐函数输出为 `anthropic-coverage.txt`，原始 profile 为 `anthropic-coverage.out`；源清单和 SHA256 为 `anthropic-source-manifest.txt`。

真实 httptest HTTP/SSE 测试覆盖请求 headers/编码、并行工具配对、混合工具与文本、缓存 usage/回退/溢出、HTTP 状态无重试、无 redirect、不修改 caller client、GetBody 禁重放、错误脱敏、EOF/malformed/truncation、cancel/emit/error、事件/响应/参数/调用/块上限及多种恶意消息序列。Live SSE 测试要求 callback 先发生后服务器才发送 terminal frame，避免仅用预缓存响应冒充渐进流。

`TestEnginePublicAPIFullParallelToolLoop` 通过 `agent.NewEngine` → `Register` → `OpenSession` → `Session.Run` 走完整循环：第1次请求返回两次 native tool_use 和伪工具文字；只执行两次经 Gateway 授权的真实工具；第2次请求携带两个 tool_result（含 JSON 和 artifact metadata）；最终完成 `all done`，2次 model requests、2次实际 executions、2个 operations，usage 输入20/输出12。Gateway 按现有合同可在多个边界重新授权，测试不误将授权次数当执行次数。

第一次探索日志 `anthropic-go-test-first.log` 保留；其中三个失败均是 fixture/断言问题（UTF-8 分片切断 code point、整请求 manifest 样本尚未超限、将 Gateway 重授权误断言为仅两次），已修正，最终全部通过。

## 来源与未做事项

先阅读 types.go、现有 adapters/openai 的模型/失败/usage/manifest 合同和 `/home/ubuntu/sdk-v05/SCOPE-AND-SOURCES.md`。协议依据为父代理已读取并记录的 Anthropic 官方 https://platform.claude.com/docs/en/build-with-claude/streaming 。本子任务未额外检索或复制外部实现。

未做真实 Anthropic 付费 API 调用（不需凭据）；未声称支持所有版本、新 beta、thinking/vision/server tools；未扩展 root runtime、自动重试、执行器或平台。当前无阻塞。
