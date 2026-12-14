# Go Agent Runtime SDK v0.7

这是一个受信宿主内嵌的 Go Agent 运行时：模型和策略提出决策，Engine、单写入者 controller、ToolGateway 和 Store 管理授权、预算、执行与恢复。v0.7 增加副作用前的整批决策准入、SHA 绑定的字节分页/JSON/检索工具、可复用非流模型与缓存计量、内容完成和可信计量分离、监督历史投影与授权回读，以及更明确的上下文诊断。保留原摘要质量门、canonical 回读、限代重建和 token 估计信任声明。保持**最小 Agent 执行单元**的定位，不引入完整系统的编排平台或跨会话记忆服务。这是实际实现交付，不是生产成熟度认证。

最低 Go 版本为 1.23。module path 为 `github.com/Joker2333/GoAgent`，与仓库地址一致，直接 `go get github.com/Joker2333/GoAgent@v0.9.0` 引入；版本标签形如 `v0.9.0`。历史标签 `go-agent-sdk/v0.7.0`～`go-agent-sdk/v0.8.4` 对应 v0.9.0 之前的子目录模块布局（import 路径多一层 `/go-agent-sdk`），保留可用但不再更新。模型、工具、策略及其他 Go 扩展均是受信宿主代码；逻辑隔离不是 OS 沙箱。

## 许可证

Apache License 2.0，见 [LICENSE](LICENSE)。v0.9.0 之前的版本未附带许可证文件；如需在 v0.8.4 或更早版本上获得明确的许可条款，请以 v0.9.0 及之后的版本为准，或联系作者。

## 立即运行与阅读

在项目根目录执行：

```bash
go test ./...
go test -race ./...
go vet ./...
go run ./examples/demo
go run ./examples/v02
go run ./examples/unit
go run ./examples/quickstart
go run ./cmd/agent -prompt '验证接入' -stream
```

`examples/quickstart` 使用确定性离线模型，真实组合文件工具、显式技能激活、宿主授权、会话和操作账本，不需要 Key 或外网。`cmd/agent` 默认同样离线，显式 `-provider openai/anthropic -model 实际模型ID` 才联网；文件根、写、shell、MCP 和技能分别 opt-in。非只读操作须展示冻结参数后手动批准，shell 不等于沙箱。完整命令和 API 见 [v0.5 接入与升级指南](docs/UPGRADE-v0.5.md)。

`examples/demo` 保留 v1 的查询、独立核验、人工审批、SQLite 关闭重开与 Artifact 收据流程。`examples/v02` 是零 API Key、无外网请求的确定性组合演示：两个 isolated worker、上下文摘要、独立业务审批、整树暂停后重开、恢复并 join。其用量由夹具合成，不是供应商计费；合作式 Close/reopen 也不是进程崩溃测试。

`examples/unit` 展示同一角色作为主／子 Agent、只读诊断、NeedInput、显式 Boundary 的 typed 恢复和稳定 ID 重试。它同样使用离线确定性模型，不是真实 LLM。

默认策略已支持自主 tool 轮的保守 fallback：仅 canonical 没有非 `delegation_brief` 的 user 消息时，按完整且已收束的 tool exchange 保护近期 `KeepRecentTurns` 轮，只选更旧的已收束工具组；pin、unsafe、Unknown 和不完整组仍保护。普通用户会话保持原用户轮次规则。`examples/v02` 已移除自定义策略，两次打开 Engine 都直接使用 `DefaultContextManager`；最终全套验收仍以验证报告为准。

- [最小 Agent 单元职责边界](docs/SDK-BOUNDARY.md)：内核、策略与宿主各自负责什么。
- [v0.7 资源准入与升级指南](docs/UPGRADE-v0.7.md)：整批拒绝与有界重规划、可靠分页、非流计量、监督历史投影与诊断；新策略默认 opt-in。
- [v0.6 压缩质量与升级指南](docs/UPGRADE-v0.6.md)：保留事实、宿主 validator、受权 read_context、限代重建和 tokenizer 信任边界。
- [v0.5 接入与升级指南](docs/UPGRADE-v0.5.md)：双模型协议、工具、MCP、Skills、kit／显示流、CLI 与明确未支持项。
- [v0.4 升级指南](docs/UPGRADE-v0.4.md)：可选 BoundaryStore、settled_exchange、旧默认兼容与剩余瓶颈。
- [v0.4 优化与压力复测报告](test-results/optimization-v04-20261207/REPORT.md)：相同 15 组负载、十分钟任务、前后数据与尚存瓶颈。
- [单 Agent 单元架构与接入契约](docs/UNIT-ARCHITECTURE-v0.3.md)：v0.3 奠定的步骤／快照／完成不变量、API 和兼容边界。
- [变更记录](CHANGELOG.md)：实际修复和有意收紧行为。
- [详细实现与运维说明](docs/IMPLEMENTATION.md)：实际 API、事务边界、恢复步骤和限制。
- [当前验证报告](docs/VALIDATION.md)：最终命令、环境、原始证据与结果，以该报告为准，不在这里固化测试数量。
- [v0.2 RFC](docs/RFC-v0.2-context-multi-agent.md)：已接受的设计依据；保留文件中的历史草案措辞和选择性接口，不应据此照抄 API。
- 历史资料：[v0.1 RFC](docs/RFC-v0.1.md)、[v0.1 实现说明](docs/IMPLEMENTATION-v0.1.md)、[v0.1 验证报告](docs/VALIDATION-v0.1.md)。v0.2 说明和报告保存在 [history](docs/history/IMPLEMENTATION-v0.2.md)，所有旧统计均不代表 v0.3 验证结果。

## v0.3 更好用的宿主接入

全部角色 Register 后可调用 `e.ValidateRegistry()` 预检。`e.InspectUnit(ctx, runID, scope)` 或 `h.Snapshot(ctx, scope)` 从一次账本快照返回当前执行、未知操作、请求、队列、等待与祖先预算，不产生执行副作用。

人类操作不用再手填 Pending ID 和 checkpoint：先保存实际展示给人的 `Boundary`，再调用 `h.Approve(ctx, scope, boundary, stableID, basis)`、`Reject`、`ProvideInput`、`Continue` 或 `Reconcile`。它们仍走原 `Engine.Signal`，不绕过 scope／批准／预算／恢复 hold。重试必须复用原句柄、原 Boundary、同 ID 和同 payload；不能加载最新 Pending 来替换旧批准。已有 `Signal` 调用仍可使用。

本轮不会把空输出标成功；策略所有字段先验证，NeedInput 与 Calls 的合法旧优先级不变。监督 verdict 拒绝未知字段。actor 异常退出后的 pause/cancel 与重启共用未知 I/O 分类，不再漏结算孤立请求或跳过未确认业务动作。MemoryStore 改为逐字段深复制，事务隔离保留；SQLite schema 仍为 2。

完整复验：`RESULT_DIR=test-results/local ./scripts/verify.sh`。新增 seed/fuzz 契约可运行 `go test . -run '^$' -fuzz '^FuzzUnitDecisionContract$' -fuzztime=20s -parallel=2`。性能基准只反映本地受控工作负载，数据见验证报告，不代表网络模型速度。

## 最小接入：显式配置，先注册角色再 Start

宿主提供实际 Model、Store、Authorizer 和可信容量元数据。以下是保留的底层接口；单模型应用可选 `kit.New` 减少样板，多角色／监督继续配置原 Engine。以下函数使用真实公共类型；导入 `context` 和根包 `agent "github.com/Joker2333/GoAgent"` 即可纳入应用。函数参数可接本版可选模型适配器和工具；完整可运行夹具见上述 examples。使用逻辑模型别名时显式 `kit.BindModel`，不要把 main/compact 当成供应商真实模型 ID。

```go
func start(ctx context.Context, store agent.Store,
    mainModel, compactModel agent.Model, auth agent.Authorizer,
    mainCaps, compactCaps agent.ModelCapabilities,
) (*agent.Engine, *agent.RunHandle, error) {
    e, err := agent.NewEngine(agent.EngineConfig{
        Store: store,
        Models: map[string]agent.Model{
            "main": mainModel, "compact": compactModel,
        },
        Authorizer: auth, // nil 默认拒绝，包括 Agent 控制工具
        EngineConfigV02: agent.EngineConfigV02{
            ModelCapabilities: map[string]agent.ModelCapabilities{
                "main": mainCaps, "compact": compactCaps,
            },
        },
    })
    if err != nil { return nil, nil, err }
    fail := func(err error) (*agent.Engine, *agent.RunHandle, error) {
        _ = e.Close(context.Background())
        return nil, nil, err
    }
    worker := agent.AgentDefinition{
        ID: "worker", Version: "1", Model: "main",
        Instructions: "完成简报，只依据已观察的事实报告结果。",
        AgentDefinitionV02: agent.AgentDefinitionV02{
            Context: agent.ContextPolicy{
                Enabled: true, CompressorModel: "compact",
            },
        },
    }
    root := agent.AgentDefinition{
        ID: "coordinator", Version: "1", Model: "main",
        Instructions: "将任务交给 worker，等待结果后再作答。",
        AgentDefinitionV02: agent.AgentDefinitionV02{
            Context: agent.ContextPolicy{
                Enabled: true, CompressorModel: "compact",
            },
            Delegation: agent.DelegationPolicy{
                Enabled: true,
                AllowedRoles: []agent.AgentRef{{ID: "worker", Version: "1"}},
                MaxConcurrent: 2, MaxTotalSpawns: 4, MaxDepth: 1,
            },
        },
    }
    for _, d := range []agent.AgentDefinition{worker, root} {
        if err := e.Register(d); err != nil { return fail(err) }
    }
    session, err := e.OpenSession(ctx, agent.SessionSpec{
        ID: "conversation-123",
        Scope: agent.Scope{Namespace: "research", Subject: "authenticated-user"},
        AgentID: root.ID, AgentVersion: root.Version,
    })
    if err != nil { return fail(err) }
    h, err := session.Start(ctx, agent.Input{
        ID: "host-request-123", Goal: "分工整理证据并汇总",
        Budget: agent.Budget{ModelRequests: 32, ToolOperations: 24},
    })
    if err != nil { return fail(err) }
    return e, h, nil // 宿主负责观察、人工控制和最终 Close
}
```

`AgentDefinition` 匿名嵌入 `AgentDefinitionV02`，`EngineConfig` 匿名嵌入 `EngineConfigV02`。读取时可用 `d.Context`，但 Go composite literal **不能**写 `AgentDefinition{Context: ...}` 或 `EngineConfig{ModelCapabilities: ...}`；必须按上例初始化嵌入字段。两项新能力默认关闭，保持普通单 Agent 接入方式。

上例没有业务工具；实际接入在 Engine 的 `Tools` 注册实现，在父、子定义的 `Tools` 声明版本。启用 delegation 后内核补入控制工具引用；配置 ArtifactStore 后补入 `read_artifact`。这不等于自动授权。使用 `agent.NewMemoryStore()` 是显式选择非持久化；恢复测试和业务修改应使用 SQLite。`Start` 的 context 控制执行，不能把即将结束的 HTTP handler context 当长期运行 context。

## 上下文：改变模型视图，不改变事实

`Run.Messages` / Session 历史是 canonical；`ContextView` 只是带来源摘要、稳定 MessageID、配置指纹和 revision 的投影计划。先 microcompact 旧工具正文，再视容量生成语义摘要；近期完整交互、pin、未收束或未观察工具工作受保护。平行 tool calls 与全部 sibling results 是不可拆分的组。不会删掉 canonical 来“解决超窗”。

微缩正文先写并验证 Artifact，再事务提交引用；原文经唯一 Gateway 的 `read_artifact` 按可见性、scope、区间和字节上限读取。OpenAI 请求把 Artifact 编码成文本 manifest，不清空引用假装支持。Artifact 和 summary 都是**低信任数据**，不是 system 指令、批准或 Operation 成功证明；摘要不能清掉 Unknown、取消意图或预算。

启用压缩必须为主模型、压缩模型提供 `ModelCapabilities`：可信 `ContextWindowTokens`、`MaxOutputTokens`、`ProtocolFingerprint`，可加非秘密的 `ProviderIdentity`。启用 Context 的独立监督同样需要监督模型自己的容量；完整监督证据超限或容量未知会暂停，不删证据、不自动 Pass。v1 未启用 Context 且未登记监督窗口的兼容接入不新增窗口保证。不根据模型名猜窗口。指纹包含协议／provider、模型、模板、估算器／压缩器、策略、指令摘要、scope 和 grant；它用于发现不匹配，不是供应商身份认证或摘要质量保证。自定义有状态插件应提供稳定且能反映配置变更的 `Fingerprint() string`。

容量按 `窗口 - 最大输出 - HeadroomTokens` 计算，完整请求（含指令、工具 schema、manifest 等）参与估算。默认 `ByteTokenEstimator` 是 JSON 字节数向上取整除以 3，**不是精确 tokenizer，也不是可证明的上界**。建议提供匹配实际协议的估算器，不能据此承诺绝不超窗或账单绝不超额。

显式启用后的可配默认值：触发 80%、目标 50%、近期 3 轮、headroom 1024、摘要最多 1024 token、**每周期 2 次／每 Run 8 次摘要请求**；后两项是配置默认，不是不可修改的硬编码契约。默认微缩阈值 8 KiB、预览 512 字节，失败上限 3。摘要失败、过期来源或无缩减不替换旧视图；尚能装下时可继续一次主请求，否则暂停为 `context_blocked`。

供应商明确返回结构化 `context_length_exceeded` 时，OpenAI adapter 分类为 `context_window_exceeded`，主请求暂停为 `context_blocked`，**不会紧急压缩后自动重试**。普通 400、429、超时或断流不当作超窗。`MaxRetries` 必须为 0；显式恢复前先核对视图、容量和未知用量。

## 子树：冻结角色、默认隔离与权限交集

根 Run 接纳时冻结可达角色定义与版本。默认 `isolated` 只传 pinned 任务简报和显式证据；`fork_projection` 复制经来源／指纹／revision／scope／grant 校验的当前投影，不复制全量 canonical，也不继承父批准或后续消息。子 Session、历史和上下文独立，子结论仍需核验。

child 默认只读。业务写必须同时满足父有效 grant、父定义 `Delegation.AllowWrites`、子角色 `Delegation.AllowWrites`，还必须通过当前 Authorizer 和必要人工批准；根自身原有业务写权限不受这个 child 默认值替代。工具版本取交集，资源约束由受信 `ResourcePolicy.Intersect` 求父／角色／请求三方交集并在 Gateway 检查；无法理解的约束应失败关闭，工具名相同不代表资源权限相同。

模型控制工具是 `spawn_agent`、`send_input`、`wait_agents`、`close_agent`、`inspect_agent`、`read_agent_result`。spawn/send/close 能推动执行，不是只读。业务、监督核验、原文读取和控制动作均走唯一 ToolGateway，控制再由内核事务接纳，不在普通 Tool.Execute 中递归调用 Engine。

宿主对应使用 `SpawnAgent`、`SendAgentInput`、`CloseAgent`；命令先成为持久 `HostCommandRecord`，再由 controller 经同一 Gateway 处理。必须传认证 `Scope` 和稳定 command ID：相同父节点／ID／payload 返回原收据，改 payload 则冲突。观察 context 超时**不撤销已接纳命令**，用原 ID 重试查收据，不要换 ID 重做。

宿主另有 `SendHostInput`（v0.8）：不经 Gateway、不要求直接子关系，可送达 scope 内任意 Run（含树根与深层节点），消息以宿主证据身份投递，不计工具/控制预算；稳定命令 ID 与 payload digest 的幂等/冲突语义同上。投递持久但异步——Running 在下一决策前收到，Suspended 在恢复后收到，Waiting 保持原持久 wait 并在其释放后收到，不隐式打断等待。工具失败默认仍 fail-fast；`AgentDefinitionV02.RecoverableFailures` 可按工具显式声明"已知业务负结果"交给模型继续决策（账本仍记 FailedKnown），授权拒绝、Unknown、核验失败与 panic 不受影响。

`send_input` 是边界指导，不是 child 审批或复活终态任务。消息 accepted（入队）、delivered（进入历史）、processed（有效决策已接受）分别持久记录，processed 仍不代表工具成功。`wait_agents` 明确 any/all，等直接孩子终态；timeout 不取消孩子。typed `WaitAgents` 是只读观察，不把父 Run 停放，也不 ACK 消息。

## 状态、观察与独立审批

```text
Created -> Running -> Completed / Failed
                 -> Waiting -> Running（同 Segment，新 ExecutionEpoch）
                 -> Suspended -> Running（显式恢复，新 Segment）
                 -> Cancelling -> Cancelled / Suspended（未知副作用待对账）
```

单机 scheduler 从持久 WaitRecord、WakeIntent、队列和绝对超时重检条件。Waiting 释放执行槽，不是人工暂停，不会让 `AwaitBoundary` 提前返回；epoch 在事务提交时隔离旧 controller 回调，**不是分布式 fencing**。普通 `AwaitBoundary` 固定观察原 Segment；`AwaitTreeBoundary` 可看到孩子真实的人类边界。

`AwaitBoundary`、`AwaitTreeBoundary`、typed `WaitAgents` 和 HostCommand 的收据观察会返回已记录的 scheduler／退出 actor 错误，避免只等到超时。**错误不代表外部副作用回滚，也不保证失败的边界已持久化**；应 inspect 账本并按现场恢复，不能换 ID 重做。

收到 child 审批时，认证宿主对 **child RunID** 提交 `Signal{ID, RequestID, Checkpoint, Scope, Kind: SignalApprove}`，字段取自该 child 当前 `Pending`；需要时加 `TreeVersion` 做树版本校验。批准 spawn 或其中一个孩子，不批准另一个孩子。`SignalInput` / `SignalReconcile` 同样不能由父模型文字或 inbox 代替。Completed 也要看 `Result.Completeness` 与 `Verification`，普通 ReAct 是 unverified。

取消 `Start`／恢复执行的 context 会提出取消；取消 Await、Subscribe、typed Wait 的 context 只停止观察。根暂停／取消传播子树并阻止新派发，Unknown 会保留对账和 Session 占用；取消不是撤销或回滚。父模型漏 join 时内核先等待未结束孩子，再要求基于结果重新决策；不支持根结束后留下 detached child。

## 预算：本地统计与全树账户分开看

根 `Input.Budget` 约束整树。每个子树账户及所有祖先上限同时生效；child budget 零值继承父上限，不能重新获得一份默认配额。`Run.Counters` 只计本节点，`InspectTree(...).Budget` 给根全树账户，不能拿 root 本地计数当树总量。

主模型、child、监督与 compact 都在相同请求入口预留输入估算＋最大输出，写 RequestRecord 和 reservation 后才派发。失败摘要和未采用候选仍记请求／用量；工具次数包括业务、核验、原文读取及控制逻辑动作，另受控制操作上限约束。已知结算释放可释放的预留；Unknown usage 保留已知费用和剩余 exposure，不按零记账，不因取消退款。实际超估计记 overrun 并停止新准入。

根 active duration 取全树自主执行时间的并集，不把并行 worker 简单相加；父 Waiting 而孩子 Running 时仍计时。人工暂停不刷新预算，deadline 不重置。周期检查点缩小崩溃时间误差，但不保证精确恢复最后一次落账后的时长。根零值默认仍为请求／工具各 64、活跃 10 分钟、请求／工具超时各 30 秒；无货币成本模型或加额管理 API。

## SQLite、备份与安全重启

SQLite schema 为 **2**，WAL/FULL；v1→v2 在真实 SQL 事务中迁移快照、账本和版本，补稳定消息身份与树预算，保留 OperationID、幂等键、Pending 与未知状态。不是 Load 时临时补字段。旧二进制不能回写 v2，未收束任务不支持无损降级。

```go
store, err := sqlite.OpenWithOptions(dbPath, sqlite.Options{
    MigrationBackupPath: backupPath, // 必须是尚不存在的目标，父目录已存在
})
// 或在已打开 Store 上显式执行：err = store.Backup(ctx, newBackupPath)
```

以上使用 `github.com/Joker2333/GoAgent/adapters/sqlite`。**`sqlite.Open` 或空 Options 默认不自动备份**；宿主必须安排备份。备份用 SQLite `VACUUM INTO` 含已提交 WAL，不覆盖已存在目标；数据库备份不包含外置 Artifact 目录，宿主须另外协调保存，不能只复制活库主文件。

计划保存后退出：对 root `RequestPause` → 用 `InspectTree` 确认所有非终态节点都已 `Suspended`（保留孩子原审批）→ `Close` → 重开同一 Store 和 Artifact 目录并提供兼容实现 → `InspectTree` 取当前 Version → `ResumeTree(ctx, rootID, scope, expectedVersion)`。它只清 recovery hold 并恢复 crash-recovery 安全节点，**不清人工暂停、不批准、不输入、不对账**；原 root 人工暂停仍需 `SignalContinue`，child 审批仍逐一 Signal。

不要在 root 仍 Waiting 时直接 Close 并期待下次自然续跑：普通 Close 会停止接纳并取消活跃／排队／Waiting 树，等待真实执行收束。不合作的进程内工具无法安全强杀。外部 InFlight 重启后保守变 Unknown，优先受权 Lookup；仅只读或在声明去重窗口内的幂等动作可沿原键重试，非幂等 Unknown 不自动重发；内部控制按事务收据恢复，不重复 spawn。

执行锁限可靠本地文件系统，同一库的路径／inode 别名、重复 Store 所有权受限，硬链接拒绝；不支持 NFS、多主机共享或 distributed lease。当前仍保存全量 snapshot，账本／审计投影已有增量更新，但不等于记录级权威 Store；上下文变小不等于数据库变小。默认字节边界：单 Run 历史 4 MiB、树历史 16 MiB、请求 2 MiB、状态 64 MiB、单次 Artifact 读 64 KiB，可用 `RuntimeLimits` 配置；适合有界嵌入式验证，不是高吞吐或无限历史承诺。

达到状态上限或存储提交失败时，连暂停边界的提交也可能失败；运行时保留已提交现场并向观察者报错，不承诺“到上限总能暂停”。停止自动操作，inspect／recover，不能靠删除事实或重置任务继续。

## 保留的 v1 能力与范围

v1 的定义冻结、同 Session 单活跃 Run、幂等输入／Signal、审批绑定最终参数和 scope、draft 2020-12 Schema、Prepared/InFlight/Unknown 账本、确定性 Verifier、Strict/Final 独立监督、持久事件 cursor／慢消费者 LagError、Artifact 完整性和 OpenAI chat-completions SSE 均保留。完整响应而非 token 增量决定执行；监督核验只能读，经同一 Gateway 记账，reviewer 子结果不能自动当 Pass。RunHandle 的审计流不是 token 流；v0.5 可用 `kit.Display` 包装模型供实时显示，有界丢片且计数，不能当执行事实。

单元与本地 SSE／HTTP 集成验证合同；真实子进程 `os.Exit` 测试验证进程异常退出；offline demo 验证组合使用流程，三者不能互相替代。v0.6 另有20案真实模型摘要链路评估，但不等于完整真实 Agent 任务成功率或两个生产流式适配器的供应商认证。没有断电认证、外部安全审计或生产负载保证，具体证据看[验证报告](docs/VALIDATION.md)。

本版**没有** distributed 调度、detached worker、任意 DAG／peer 广播、OS sandbox、provider-native compaction、后台推测压缩、长期团队／向量记忆、A2A、多模态或供应商私有 reasoning 状态回显。MCP 仅实现明确的 stdio tools 子集，没有 Streamable HTTP/OAuth 或可选 outputSchema 执行。没有 exactly-once、取消回滚、无损摘要或恶意 Go 插件隔离保证。凭据、目录权限、磁盘加密、参数脱敏、孤儿清理、备份保留与删除政策由宿主负责。
