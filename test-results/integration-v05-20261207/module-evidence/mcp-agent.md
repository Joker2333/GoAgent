# MCP stdio adapter v0.5 验收结果

已在 `/home/ubuntu/go-agent-sdk/adapters/mcp/` 完成可选 MCP stdio tools 客户端，仅支持明确实测的协议版本 `2025-06-18`。没有新增依赖，没有修改 root、`go.mod`、`go.sum` 或其他生产目录；按任务要求另行写入本结果目录的 API 说明和原始日志。

## 公开 API 与 CLI 接入

完整字段及使用说明见 [mcp-api.txt](/home/ubuntu/sdk-v05/results/mcp-api.txt)。公共入口为 `NewStdio(ctx, StdioConfig) (*Client, error)`、`(*Client).Tools(ctx, ToolOptions) ([]agent.Tool, error)`、幂等并发安全的 `Close() error`，以及有界诊断 `StderrTail() string`。

`ToolOptions` 要求显式 `Namespace` 和宿主 `Version`。`Effects` 按远程原名索引，未声明的工具一律 `agent.NonIdempotent`，不信任任何 server annotations。返回名字严格为 `mcp__namespace__name`，不做有歧义的字符替换；不安全名字、重复名和分页循环直接拒绝。CLI 可把 `-mcp-command`、重复 `-mcp-arg` 直接映射到 `Command`、`Args`，并把返回工具追加到正常 `EngineConfig.Tools`。

构造时 context 管理整个子进程生命周期，不能初始化完成后立刻取消。`Env` 是完整允许列表，nil 表示空环境，不继承宿主全部秘密。正常关机先关闭 Engine，再关闭 MCP client。

## 实现文件

- [client.go](/home/ubuntu/go-agent-sdk/adapters/mcp/client.go)：标准库逐行 JSON-RPC、initialize / initialized、协议与 tools capability 验证、并发请求 ID 路由、有界帧/队列/进行中请求、超时与取消通知、stderr 隔离、Close 强制回收直接子进程并等待所有 transport/lifetime 协程。
- [tools.go](/home/ubuntu/go-agent-sdk/adapters/mcp/tools.go)：一次有界分页发现、冻结 schema 和宿主 effect、普通 Tool 包装、有界 text / structuredContent、已知 `isError` 业务失败和保守 Unknown。
- [client_test.go](/home/ubuntu/go-agent-sdk/adapters/mcp/client_test.go)：真正本测试 binary 子进程 fixture 与协议/并发/生命周期回归测试，没有使用 httptest 或真实外网。
- [engine_test.go](/home/ubuntu/go-agent-sdk/adapters/mcp/engine_test.go)：真实 Engine Gateway 的审批、读授权、schema、预算、FailedKnown 和 Unknown 集成测试。
- [README.md](/home/ubuntu/go-agent-sdk/adapters/mcp/README.md)：接入、安全边界、生命周期、限制及官方协议来源。

没有新增 agent loop。工具 schema 原样冻结并由既有 Engine Gateway 编译和校验，审批前完成本地 schema 验证；没有另一套 schema validator。`Execute` 只做 JSON 对象/重复键/UTF-8 等传输保护，不重新发现工具。`list_changed` 会使后续工具调用和装配失败，必须重新连接并由宿主装配新版本。

可能已派发后的 transport/protocol 错误、取消或 JSON-RPC 错误均返回 Unknown，不假定“RPC error 就没有副作用”。`isError:true` 返回已知业务失败，不返回 Go transport error。MCP 不提供可靠操作状态查询或操作幂等 token，因此工具包装提供本地 `QueryableTool.Lookup` 不可用错误，不发送远程请求，使既有 Engine 保留 Unknown 对账边界，并阻止其默认 ReadOnly 自动重放策略再次调用 MCP。没有另写对账或审批流程。

## 验收

实际工具链为 `go version go1.23.12 linux/arm64`。以下均退出码 0：

```text
GOTOOLCHAIN=go1.23.12 go test -count=5 -v ./adapters/mcp
ok github.com/crawford/agent-runtime/adapters/mcp 5.191s

GOTOOLCHAIN=go1.23.12 go test -race -count=1 -v ./adapters/mcp
ok github.com/crawford/agent-runtime/adapters/mcp 3.710s

GOTOOLCHAIN=go1.23.12 go vet ./adapters/mcp
EXIT_STATUS=0
```

原始日志分别为 [普通测试](/home/ubuntu/sdk-v05/results/mcp-test.log)、[race](/home/ubuntu/sdk-v05/results/mcp-race.log) 和 [vet](/home/ubuntu/sdk-v05/results/mcp-vet.log)。每份日志含实际 Go 版本、运行命令和退出状态。

真实子进程覆盖初始化顺序、版本与 capability 拒绝、初始化超时、分页及冻结、重复名/不安全名字/循环/计数和字节限制、text/structuredContent、业务错误/RPC error、非法结果与 `isError:null`、进程死亡、ctx 取消及取消通知、晚响应隔离、64 次并发 ID 路由、并发 Tools 单次发现、Close 并发/生命周期 context/真正忽略 EOF 的子进程、停止读取 stdin 后的满管道与有界队列、坏帧/重复 JSON key/未知 ID/截断/超大帧、不重试、stderr 上限和环境不继承。

真实 Engine 证明：写工具在审批前没有远程调用；审批后只有一次调用并留下一个成功操作和一次预算计费；server `readOnlyHint` 不改变默认写 effect；显式 ReadOnly 在无 Authorizer 或 Deny 时仍无法调用；非法参数在授权前被原 Gateway 拦截；非法或外部引用 schema 被原 Gateway 拒绝；第二个操作被原预算阻止；业务失败进入 FailedKnown；写和读的 JSON-RPC 不确定结果均进入 Unknown / reconciliation，远程调用只有一次。

## 明确边界

这是 stdio tools 子集，不是完整 MCP SDK。不实现 HTTP、prompts、roots、sampling、elicitation 或资源读取。图片、音频、resource link 和 embedded resource 被替换为明确省略标记，不自动创建 artifact、不获取或执行 URI。未支持的 server request 明确返回 JSON-RPC `-32601`。可选 `outputSchema` 不编译/强校验；structuredContent 仅保证有界且为 JSON 对象。Close 拥有并回收直接子进程，不宣称提供任意后代进程监督或 OS sandbox。跨 Client 的新版本纪律由宿主负责；本地冻结也无法证明远程端没有未通知的实现变化。

## References

[1]: https://modelcontextprotocol.io/specification/2025-06-18/basic/transports "MCP 2025-06-18 transports"
[2]: https://modelcontextprotocol.io/specification/2025-06-18/server/tools "MCP 2025-06-18 tools"
[3]: https://modelcontextprotocol.io/specification/2025-06-18/basic/lifecycle "MCP 2025-06-18 lifecycle"

实现采用 stdio UTF-8 newline JSON-RPC 和 stdout/stderr 分离要求。[1] 工具发现分页、structuredContent、isError 与不受信 annotations 依据工具协议。[2] 初始化顺序、协议协商及 capability 验证依据生命周期协议。[3]
