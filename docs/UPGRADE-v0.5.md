# v0.5：补齐接入层，不增加第二套 Agent 内核

v0.5 把模型协议、常用工具、MCP、技能加载和便捷会话入口做成可选 Go 包。原来的 Engine、controller、ToolGateway、Store、审批、预算、上下文压缩和子 Run 树继续执行全部任务。没有引入常驻服务、跨会话记忆系统、容器平台或宏观编排框架。SQLite schema 仍为 2。

这些模块针对此前对标 Norma 时发现的“现成接入不足”。它们不是对真实 LLM 任务成功率或全面优于另一 SDK 的证明；本版验收使用本地协议服务器、真实子进程和确定性模型。完整验证结果见 [验证报告](VALIDATION.md)。

## 先跑一个完整单元

在源码根目录运行：

```bash
go run ./examples/quickstart
go run ./cmd/agent -prompt '验证接入' -stream
```

第一个示例组合了文件工具、显式激活的 SKILL.md、宿主只读授权和 `kit.Session.Prompt`。文件读取确实经过原 Gateway，随后从操作账本核对成功。第二个命令是默认离线的开发者 CLI。两者都不需要 API Key，不会请求真实模型，输出用量是合成夹具，MemoryStore 不耐久。

`examples/quickstart/main.go` 是可复制的完整 Go 接入代码。已有三个示例继续保留：`examples/demo` 展示业务审批和独立监督；`examples/v02` 展示上下文压缩及整树恢复；`examples/unit` 展示同一角色作为主／子单元与 typed 控制。

## 模型协议：OpenAI 与 Anthropic

现有 `adapters/openai` 继续支持 Chat Completions SSE。新增 `adapters/anthropic` 支持 Messages SSE 的文本与原生 `tool_use`。二者都实现同一个 `agent.Model`，只提出调用，不执行工具；一次 `Generate` 只做一次 HTTP 请求，没有隐藏重试或重定向。自定义 HTTP Transport 也必须遵守单次尝试约定。

Anthropic 构造器是 `anthropic.New(anthropic.Config{BaseURL, APIKey, Model, Client, MaxRetries, APIVersion})`。API base 默认 `https://api.anthropic.com/v1`，追加 `/messages`；默认稳定版本头为 `2023-06-01`，可显式配置，不等于宣称支持所有新版/beta 功能。`ModelRequest.Model` 优先于构造配置。适配器处理工具历史配对、文本和参数增量、累计 usage、流中错误与完整的 `message_stop`。缺失结束、异常截断或不支持内容不会把局部工具参数发布为完整调用。[1]

只支持已经实现的文本／工具协议子集。Anthropic thinking、视觉、server tools、缓存控制配置等不在本版接入范围；OpenAI Responses API 也未新增。Artifact 只发送有界元数据清单，模型适配器不自动读取正文。缺失 usage 或失败请求保留已知计数并标 `Unknown`，不将其解释为零费用。

CLI 联网必须显式选择供应商和实际模型名：

```bash
# 先在自己的环境安全设置 OPENAI_API_KEY；MODEL 是你实际有权限使用的模型 ID。
go run ./cmd/agent -provider openai -model "$MODEL" -prompt '解释这段需求'

# 同理，使用 ANTHROPIC_API_KEY；不在命令参数传秘密。
go run ./cmd/agent -provider anthropic -model "$MODEL" -prompt '解释这段需求'
```

`-base-url` 可接宿主选定的兼容端点；CLI 不会把 Sandbox 自带的兼容代理地址隐式当成官方地址。使用本地兼容端点是否需要 Key 由服务决定。API Key 不进入账本或诊断输出；提示、工具内容和持久请求仍可能包含业务敏感数据，应按宿主安全策略保护。

### 不要把逻辑注册别名发给供应商

基础入口 `kit.New` 要求显式 `ModelName`，并以该实际 ID 注册模型。高级宿主如果用 `main`、`compact`、`supervisor` 作为注册别名，应显式绑定：

```go
wire, err := openai.New(openai.Config{APIKey: os.Getenv("OPENAI_API_KEY")})
if err != nil { return err }
main, err := kit.BindModel(wire, actualProviderModel)
if err != nil { return err }
// EngineConfig.Models["main"] = main
```

`BindModel` 只改传给适配器的值副本中的 Model 字段，保持一次调用和全部请求身份。账本仍记录逻辑别名，宿主应持有稳定的绑定配置，并为实际账户／部署／模型提供正确 `ModelCapabilities` 和非秘密 `ProviderIdentity`。独立监督仍应创建独立客户端；包装不等于证明独立性。不要在恢复旧任务时悄悄把同名注册换成另一模型、账户、工具根或凭据环境。

## 文件工具与显式开启的命令工具

`toolkit.New(toolkit.Config{Root: absoluteRoot})` 默认只注册 `toolkit_read`、`toolkit_list`、`toolkit_glob`、`toolkit_grep`。`Tools()` 返回普通 `[]agent.Tool`，并不注册、授权或执行。`AllowWrites` 才注册 write/edit，`AllowShell` 才注册 shell，两个开关独立。所有工具仍需要宿主 Authorizer，nil Authorizer 连只读工具也拒绝。

Linux 文件路径以目录 fd 与逐段 `openat/O_NOFOLLOW` 约束，拒绝路径穿越和符号链接逃逸，不用先检查路径、随后无保护 open 的伪边界。读取、输出、遍历、文件体积和深度都有界。写入必须明确 create-only 或期望 SHA256；edit 还要求旧文本精确唯一匹配。临时文件、同步和重命名分阶段处理已知／未知效果，CAS 只承诺实例内串行及校验，不抵抗同一可信工作区外的恶意并发进程或硬链接。非 Linux 的文件工具构造失败关闭，不静默降级成较弱的实现。

Glob 使用 Go `path.Match`，不是 shell glob，没有 `**` 扩展；Grep 是字面文字匹配，不是任意正则。Shell 使用绝对可执行路径及参数数组，不隐式插入命令解释器；默认子环境为空，不继承宿主秘密。开启 shell 后可通过显式命令执行任意代码，Root 只是工作目录，不是文件系统／网络／OS 沙箱。需要更强隔离应由宿主容器或独立执行环境提供。

`toolkit.Config.Version` 是宿主拥有的冻结身份，默认 `v1`。同一版本必须保持 Root、开关、执行环境和限额不变，不能重开同一个耐久 Store 后悄悄换根或凭据。CLI 提供 `-toolkit-version`；角色指令、模型映射或技能变更使用 `-agent-version` 并打开匹配的新会话。版本纪律仍由受信宿主执行，SDK 不会自动证明远端实现或外部配置没变。

```bash
# 仅读取显式根内文件，仍通过 CLI 的显式只读授权政策。
go run ./cmd/agent -root "$PWD" -read README.md

# 真实模型可提出写入，但每个非只读调用要展示参数、摘要和身份后手动批准。
go run ./cmd/agent -provider openai -model "$MODEL" \
  -root /absolute/approved/workspace -writes -prompt '创建一份说明文件'
```

CLI 的只读放行是这个示例宿主明确配置的政策，不是 SDK 默认。CLI 展示冻结操作后才接受 `approve`；其他回答或 EOF 拒绝。超时／Ctrl-C 会中断标准输入等待，并发起原运行取消；取消不是回滚。不要把该本地开发者 CLI 直接当成网络多租户服务。

## MCP：stdio tools 子集，默认按有副作用处理

`adapters/mcp.NewStdio(lifetimeCtx, StdioConfig{Command, Args, Dir, Env})` 启动受信宿主选择的子进程。其 context 管整个连接／进程生命周期，不能初始化后立即取消。`client.Tools(ctx, ToolOptions{Namespace, Version, Effects})` 做一次有界工具发现并冻结 schema；返回的工具名为 `mcp__命名空间__远端名`。把返回工具交给原 Engine；关闭 Engine 并收束操作后再关闭 MCP client。

本版明确支持 MCP `2025-06-18` stdio 工具子集：initialize／initialized、分页 tools/list、tools/call、取消通知、服务端 list_changed 失效和 Close 回收。逐行 JSON-RPC、并发请求、消息体、队列、发现页数和结果都有限额。工具调用可能已派发后断线／取消会保守返回 Unknown，不重连、不自动重放。[2] [3]

远端 annotations 不授予权限。未在宿主 `Effects` 中明示的远端工具一律 `NonIdempotent`；即使声明 readOnlyHint 也不能绕过审批。工具结果支持文本与结构化 JSON；资源 URI 不自动抓取，图片／音频不假装已经理解。工具目录变更后需重新连接、重新装配并更新宿主版本，不能直接用变化后的 schema 继续消费旧批准。

生成后的完整工具名还必须不超过 64 字节，超长明确拒绝，不有损改名。可选 outputSchema 本版不编译或执行，只检查 structuredContent 是有界 JSON 对象；不要依赖远端输出声明作为业务校验。Streamable HTTP、OAuth、资源读取、prompts、sampling、elicitation 等完整 MCP 能力本版未实现。MCP server 是宿主受信进程，不是隔离插件容器；默认环境为空，需凭据时由宿主显式传最小必要变量。

```bash
go run ./cmd/agent -provider openai -model "$MODEL" \
  -mcp-command /absolute/path/to/server -mcp-arg=one-argument \
  -mcp-version reviewed-v1 -prompt '使用已装配的远端工具'
```

CLI 不根据远端提示将工具降为只读，故远端调用默认都需要逐次批准。更精确的策略请在 Go 宿主中配置 Effects 和 Authorizer。

## Skills：显式选择正文，不通过元数据解锁权限

`skills.LoadDir` 读取 `root/name/SKILL.md`，`LoadFS` 和 `LoadRegistry` 支持宿主持有的虚拟文件系统或有界字节。使用真正 YAML parser，校验名称、目录匹配、描述、类型、重复字段、frontmatter 和资源上限；对 alias、merge、未知字段等采取严格子集，兼容限制见 [skills/README](../skills/README.md)。Linux 本地路径拒绝符号链接；其他平台可用受信稳定的 FS 或字节输入。

`Catalog()` 只提供 name/description；`Inspect()` 是宿主审核快照；`Activate(names...)` 仅渲染宿主明确选择的正文；`Apply(def,names...)` 在注册前返回有界的定义副本。加载时会解析并在内存持有有界正文，“渐进披露”指给模型的披露，并非磁盘懒读取。没有自动选技能、动态执行脚本、自动加载资源或运行中偷偷改指令。[4]

把正文升为 standing instructions 代表宿主已审核并信任它。第三方低信任内容不能因一句 allowed-tools 变成批准或 ToolRef；allowed-tools 只在 Inspect 元数据中保留，不渲染为权限。新指令仍进入现有 fingerprint，压缩只能改变历史投影，不得删掉原 Instructions。更换已注册技能正文应使用新的 AgentDefinition 版本。

```bash
go run ./cmd/agent -skills-root /absolute/reviewed/skills \
  -skill careful-reader -prompt '验证技能接入'
```

不加 `-skill` 就没有激活正文；不加 `-skills-root` 完全不读技能。模型窗口与 token 预算仍由内核控制，文件字节上限不是 token 容量保证。

## 会话、显示流与观察

`kit.New(kit.Config{Store, Model, ModelName, Instructions, Tools, Authorizer, ...})` 只为单模型场景减少注册样板。Store 必填，默认没有工具许可，Context 默认不自动开启。`OpenSession(ctx,id,scope)` 保留身份检查和同一会话单活动 Run；`Prompt(ctx,agent.Input)` 返回原 Handle 与实际 Boundary。到达 Boundary 不代表成功，必须检查 Run.State，暂停也不是错误对象就能概括的结果。

Prompt 的 context 同时控制执行和等待。需要观察者取消不影响执行时，直接用嵌入的 `Start(execCtx,input)` 和原 `h.AwaitBoundary(viewCtx)`。审批继续保存实际展示 Boundary，使用稳定 signal ID；不加载最新 Pending 替换旧批准，不自动 Continue、不补预算、不清 RecoveryHold、不把 Unknown 改成功。复杂多角色或独立监督直接配置原 Engine 后 `kit.Attach(e,ref)`，不用再学习一套执行机制。

`kit.Display.Wrap(model)` 捕获模型文字增量供 UI 显示。它有界、非阻塞、可丢弃，序号缺口及 `Dropped()` 明确揭示丢失；单片超过 64 KiB 也计入丢弃，不截断后冒充完整。关闭它只停止观察，不取消模型请求。文字可能来自失败请求，不能作为最终结果或工具成功证据；服务端还必须按已认证身份路由，Display 不是租户授权模块。

原 `h.Subscribe(ctx,cursor)` 是持久审计事件流，不是 token 流；积压会报 LagError，可按 cursor 重开，不静默丢审计。v0.4 的 BoundaryStore 窄读优化继续保留，但 Subscribe 本身仍有 5ms State 轮询，不在本版宣称所有观察路径已经事件化。诊断、Requests、Operations、InspectUnit 和 typed 恢复均复用原 API。

`Client.Close(ctx)` 关闭 Engine；Store、toolkit、MCP 等资源仍由宿主按顺序关闭。构造失败会释放已经建立的 Engine，不接管 Store 的终身所有权。插件、配置、存储和模型客户端都属于受信宿主边界。

## 升级与剩余事项

本版新增可选包，不要求旧宿主改用 kit 或 CLI；根运行时与 schema 没有重写。升级前保留 v0.4 数据和发布包，正常暂停并检查账本，不承诺未收束任务安全降级。模型映射、工具根、环境、schema 或技能正文变更都应由宿主版本化管理，恢复旧任务前先核对配置。

尚未补齐完整 MCP 传输／认证、多模态、Responses API、运行中动态技能目录、全生命周期可变钩子和生产部署矩阵。已有观察／诊断／授权扩展点可组合使用，但不以方便为由加入能篡改授权结果的“通用 hook”。真实供应商兼容、摘要质量、任务成功率、工具业务效果及生产多租户隔离，仍需针对目标应用验收。v0.4 已记录的全量 State、容量 JSON 和 snapshot 增长成本也未被本版消除。

## References

[1]: https://platform.claude.com/docs/en/build-with-claude/streaming "Anthropic Messages streaming"
[2]: https://modelcontextprotocol.io/specification/2025-06-18/basic/transports "MCP 2025-06-18 transports"
[3]: https://modelcontextprotocol.io/specification/2025-06-18/server/tools "MCP 2025-06-18 tools"
[4]: https://agentskills.io/specification "Agent Skills specification"
