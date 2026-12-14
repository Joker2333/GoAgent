# kit：可选薄入口与显示流

这个包不实现另一个 Agent 循环。`New` 建立、注册并预检原 Engine；`Attach` 绑定宿主已经建立的 Engine。模型提案、工具执行、审批、持久化、预算、上下文压缩和恢复全部由根包处理。

## 一个会话到一个真实边界

完整可运行代码见 `../examples/quickstart/main.go`。核心调用如下；下面的 model、store、tools、auth 均由宿主提供。

```go
client, err := kit.New(kit.Config{
    Store: store, // 必填；不暗选 MemoryStore
    Model: model, ModelName: actualProviderModelID,
    Instructions: reviewedInstructions,
    Tools: tools, Authorizer: auth, // nil 仍拒绝全部工具
})
if err != nil { return err }
defer client.Close(context.Background())
session, err := client.OpenSession(ctx, "conversation-id", authenticatedScope)
if err != nil { return err }
turn, err := session.Prompt(ctx, agent.Input{ID: "stable-input-id", Goal: "task"})
if err != nil { return err }
// 必须检查 turn.Boundary.Run.State；到边界不等于 Completed。
// 保留 turn.Handle 和实际显示的 turn.Boundary，用于 typed 审批及稳定 ID 重试。
```

Config 的 Context 默认不开启。启用时必须显式提供 Capabilities，不根据模型名猜窗口。复杂多模型、独立监督、可达子角色、自定义 Store/Context/Compressor 等配置直接用原 `agent.NewEngine`，然后 `kit.Attach(e, agent.AgentRef{ID,Version})`。Attach 不注册、不启动、不自动清恢复 hold。

`Session` 嵌入原 `*agent.Session`，Start、Run、Snapshot 等保持原语义。Prompt 的 context 同时拥有执行与等待；观察者取消要独立时，用 `Start(execCtx, input)` 再 `handle.AwaitBoundary(viewCtx)`。Prompt 的等待出错时仍返回已获得的 Handle，不自动重试输入或任务。

`Client.Close` 关闭原 Engine，包括 Attach 绑定的 Engine；它不关闭 Store、文件工具、MCP 连接或供应商资源。宿主先收束 Engine，再关闭这些自己拥有的资源。并发关闭遵循根 Engine 原合同。

## 实际模型名称与逻辑注册别名

基础 Config.ModelName 会进入 ModelRequest.Model，必须是供应商实际模型 ID，不能随便写 main。高级配置中要使用 main/compact/supervisor 别名时，`BindModel(model, actualModelID)` 返回显式绑定包装：只覆盖发给适配器的 Model 字段，一次 Generate 对应一次调用，原始逻辑请求和账本不被修改。

包装不自动验证供应商身份或保证独立监督。宿主应保留稳定绑定和实际 ModelCapabilities/ProviderIdentity，独立监督使用独立客户端，不在恢复旧运行时静默改变账户、模型或部署。

## 可丢弃的显示文字，不是执行审计

`NewDisplay(capacity)` 建立有界队列，不启动 goroutine；`display.Wrap(model)` 返回同接口模型包装。UI 可读 `Frames()`，每个 DisplayDelta 记录序号及 Run/Segment/Request/Attempt/Purpose 与文字。消费者缓慢时不阻塞执行，而是增加 `Dropped()`；单片超过 64 KiB 也明确计为丢弃，不截断伪装完整。最大队列片数为 65536，由宿主选择合适的内存上限。

Display.Close 只关闭观察，不取消模型请求；缓冲仍可排空。包装透传原回调错误、usage、Complete、工具调用和结果，不自己作执行判定。显示文字可能来自最终失败的流，不能作为最终回答、批准或操作成功证据。模型文字可能含敏感业务内容，多租户服务应由认证宿主按 RunID 路由，Display 不是授权模块。

耐久观察继续用原 `RunHandle.Subscribe`：它输出审计 Event、有游标并在积压时返回 LagError，不是 token 流。读取 Requests、Operations 或 InspectUnit 同样不重放执行。
