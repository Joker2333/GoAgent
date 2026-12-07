# Go 通用 Agent SDK：架构设计 RFC v0.1

我准备将它设计成一个嵌入式 Go 运行时：业务 Agent 是声明与策略，Engine 是可信执行内核。核心提供可追踪、可暂停和可受控恢复的模型—工具循环；不把任何单一业务、特定供应商或多代理框架当作地基。

**第一版优先保证执行契约正确，而不是功能齐全。**我不会声称这是所有场景的最优架构；它是一套可由测试逐条验证、可以长期演进的起点。语言确定为 Go，本文件只设计，不表示已经实现或完成性能与安全验证。

作者：Manus AI。日期：2026-12-06。状态：建议稿，待确认后进入接口原型与实现。

## 1. 核心取舍

采用新内核，不直接 fork Norma 的 Session/Query 作为核心。借鉴它的工具适配与测试思路，但不继承已经暴露问题的执行入口和状态语义。若复用源码，保留相应许可证与声明。[1]

采用显式状态转换，不把所有逻辑塞进一个无限 for 循环；也不要求用户把每个 Agent 画成图。默认策略是普通 ReAct，你的推荐配置提供独立监督的 SupervisedReAct。其他策略通过受限接口提出决策，不能直接修改 Engine 状态或绕过工具授权。

采用状态存储加操作账本，不从第一版做完整 event sourcing。审计记录与状态提交需要一致，UI token 流不承担恢复职责。调试重放复用已记录结果，不重新执行真实副作用。

采用单进程 Engine、多 Session 并发、单 Session 单活跃 Run。暂停的 Run 仍占据该 Session；第一版不实现对话分支合并和同一 Session 的隐式任务排队。持久化基线为独占本地 SQLite Store，内存 Store 用于测试和显式非持久化模式。

采用流式展示、完整响应后执行工具的保守基线。暂不为降低首个工具延迟而在不完整模型流里提前执行。后续若实测值得优化，必须通过同一工具提交契约实现。

## 2. 五个核心对象

### AgentDefinition：版本固定的代理定义

定义包含 Agent ID、版本、指令模板、模型配置引用、允许使用的工具引用、决策策略、上下文策略和验证策略。它不保存会话消息、任务 goroutine 或可变运行状态。

注册时校验配置并复制可变切片、map 和 schema，不能让调用者事后修改 Go map 悄悄改变正在执行的 Agent。工具及策略实现本身是受信 Go 代码，其并发安全与版本需要明确。

Run 接纳时冻结定义与工具版本。暂停后部署了新版 Agent，旧 Run 不自动改成新版语义；需要原版本可用，或者显式迁移。权限策略则在实际执行前重新检查，版本冻结不能使旧授权越过当前的新禁令。

### Session：有作用域的会话事实

Session 保存规范消息、任务状态引用和 Run 关系。身份包含宿主提供的主体与命名空间，不接受模型自报租户或用户身份。默认不同 Session 不共享历史。

Session 不是一个任意塞数据的全局 map，更不等于本次模型请求。向外读取历史返回不可变视图或副本，不暴露内部 slice 给宿主随意修改。第一版不提供语义含糊的 Reset；创建新会话、清理展示记录和归档旧会话分别命名。

### Run：一次目标执行的稳定身份

Run 记录目标、输入、预算、当前状态、请求历史、操作引用和结果。它可以因为人工审批而跨多个执行段存在。

Run ID 在恢复时不变。每次从检查点继续，产生新的 Segment ID；每次模型调用还有 Request ID 和 Attempt ID。这样不会把重试、恢复和新用户任务混成同一件事。

### Operation：一次逻辑动作

Operation 是工具执行和副作用恢复的单位。它关联模型 tool-call ID，但不直接使用 provider ID 作为唯一主键。模型重新请求同一动作，也不自动意味着原动作可以重试。

它保存目标工具版本、最终参数摘要、作用域、权限依据、幂等键、执行尝试和结果。敏感参数可以使用受保护的版本固定引用，不要求明文放进日志。

### Artifact：独立于提示词的大内容

工具文件、图片、大表格和长日志保存为有类型的 Artifact。消息只携带摘要和引用。Artifact 由宿主存储访问授权控制，ID 或文件路径不是访问许可证。

引用应包含内容类型、大小、校验信息和保留策略。第一版可用本地受控目录，后续接对象存储。系统明确哪些引用可跨重启使用，哪些是执行环境临时产物。

## 3. 结构与依赖方向

```text
宿主应用：CLI / HTTP服务 / 定时任务入口 / 桌面程序
                      │
          Engine + AgentDefinition + Session
                      │
              RunController 单状态写入者
                      │
        ┌─────────────┼─────────────────┐
        │             │                 │
 ContextBuilder   决策策略/Model      Verification
        │             │                 │
        └────── 规范化 Decision ─────────┘
                      │
                ToolGateway
          参数校验 → 权限 → 审批 → 记账
                      │
        Tool adapter → 本地/隔离/远端执行设施
                      │
             结构化 Observation
                      │
               下一步或终结

持久化：Store、Operation Journal、Checkpoint
大内容：ArtifactStore
观察：事件订阅、诊断、可选遥测 exporter
```

图中是职责边界，不要求每一格都成为公开包、接口或独立服务。验证器若需要额外模型请求，要使用同一请求预算与记账设施；它不是图外的免费调用。

核心依赖小型领域类型和必要端口，供应商 SDK、SQLite driver、MCP client、向量数据库及 telemetry exporter 放在适配层。先单仓库、少量包；真正出现依赖隔离需求时再拆模块。

## 4. Run 的状态、暂停与取消

Run 的主状态建议为 Created、Running、Suspended、Cancelling、Completed、Failed、Cancelled。停止原因独立记录，例如 BudgetExhausted、AwaitingApproval、NeedInput、NoProgress、ProviderError。不要用一个庞大的枚举同时表达运行阶段、业务成功程度和验证结果。

结果另外包含 Completeness 与 Verification：工作可能是 partial，也可能尚未验证。Completed 表示配置的执行流程正常结束，不自动证明现实业务目标正确；通过指定验收器的结果才标明 verified。对 SDK 使用者清楚暴露这一区别。

### 单一状态写入者

一个活跃 Run 只有一个 controller 可以提交状态。模型响应、工具结果和取消请求通过内部消息到达 controller，不能直接并发改状态。controller 不阻塞于网络 I/O；异步调用带身份返回，再由 controller 检查是否仍属于当前执行段。

重复或迟到结果按 Operation/Attempt ID 去重，不因恢复而重复累计用量。终态不能被一个迟到 callback 随意覆盖；需要保留的后续证据以受控的操作对账记录追加。

### 暂停必须落在安全边界

等待审批、缺少用户输入或需要人工对账时，保存检查点、待满足请求和版本，再进入 Suspended，释放模型连接与运行 goroutine。第一版不依赖一个一直挂着的 channel 等待人类。

Resume 接受宿主鉴权过的类型化 Signal。信号包含 request ID、signal ID 与预期 checkpoint 版本，校验目标和有效期；重复信号幂等，竞争恢复只能提交一次。同一 Run ID 继续，新执行段有独立 ID。

暂停前不允许有尚未收束的本地写操作。外部动作结果未知时，进入专门的对账暂停，不把它当作一个普通“等用户输入”问题跳过。

### 取消是一项请求，不是回滚承诺

取消一经 controller 接纳，不再派发新的模型请求或工具。正在执行的请求协作取消，外部业务动作则可能已经成功；结果未确定时标记 unknown。

Go 无法安全强杀任意 goroutine。不遵守 context 的进程内工具，可能使 Run 保持 Cancelling，并阻止同一 Session 继续产生冲突动作。隔离进程可由执行器终止，但远端副作用仍需要查询或对账。调用者的等待可以超时，SDK不能因此谎报工具已停止。

取消与派发在 controller 中有明确顺序；操作已提交派发后发生的取消，不能保证请求尚未到达远端。这个竞态必须如实记录。

## 5. Go 公共 API 的形状

下列为签名草案，不是已编译实现。Engine、Session、RunHandle 倾向使用具有明确所有权的具体类型；只有 Model、Tool、Store、Authorizer 等扩展点使用小接口。业务类型保持类型化，不设计一个以 `map[string]any` 贯穿所有层级的框架。

```go
func NewEngine(cfg EngineConfig) (*Engine, error)

func (e *Engine) Register(def AgentDefinition) error
func (e *Engine) OpenSession(ctx context.Context, spec SessionSpec) (*Session, error)
func (e *Engine) Signal(ctx context.Context, runID RunID, signal Signal) (*RunHandle, error)
func (e *Engine) RequestCancel(ctx context.Context, runID RunID) error
func (e *Engine) Close(ctx context.Context) error

func (s *Session) Start(ctx context.Context, in Input) (*RunHandle, error)
func (s *Session) Run(ctx context.Context, in Input) (Boundary, error)

func (h *RunHandle) RunID() RunID
func (h *RunHandle) SegmentID() SegmentID
func (h *RunHandle) AwaitBoundary(ctx context.Context) (Boundary, error)
func (h *RunHandle) Subscribe(ctx context.Context, cursor Cursor) (*Subscription, error)
```

Start 在请求已接纳并分配身份后返回，不等待模型完成。若接纳记录未提交，不启动外部动作；超时导致接纳结果不确定时，宿主可用输入请求的幂等 ID 查询是否已经创建 Run。

Run 是 Start 加 AwaitBoundary 的便利封装，不另写一套循环。AwaitBoundary 等当前执行段到达暂停或终态；Suspended 不是 Failed，也不是整个逻辑 Run 已完成。旧 handle 永远绑定旧段，不在恢复后悄悄改为等待新段。

Start 的 context 控制该执行段的生命周期；取消它相当于提出停止该段工作的请求，controller负责收束。AwaitBoundary 和 Subscribe 的 context 仅控制观察，停止等待或关闭订阅不取消任务。需要跨 HTTP 请求继续运行时，由宿主提供应用级 run context，而不是使用 HTTP handler context。

预期业务终止放在 Boundary 中，包括拒绝、预算结束和工具失败；error 用于接纳、读取结果或基础设施失败。终态的运行错误也保留在结构化结果中。两者边界要通过 API 示例固定，不让调用者只能看 `err == nil` 猜成功。

## 6. 模型抽象：归一化决策，不抹平协议

Model 的概念接口如下：

```go
type Model interface {
    Generate(ctx context.Context, req ModelRequest,
        emit func(ModelDelta) error) (ModelResponse, error)
}
```

emit 面向 runtime 内部，负责接收展示用增量，不直接调用可能阻塞的用户订阅者。返回的 ModelResponse 才是完整决策的权威来源；partial error 仍可携带已知 usage、provider request ID 和部分诊断。

每个工具调用按 ID/index 独立组装。v1 等待整个响应完整、必要结构有效后再执行，不在流结束前先做副作用。截断或非法 JSON 不默认变成空参数；已经完成的文本可作为 partial 展示，但不等于工具执行已获准。

规范内容支持文本、结构化 JSON、tool-use/tool-result 和 Artifact 引用。模型特有的 opaque signature 或 reasoning 状态带 provider/model 来源，按 capability profile 决定回显，不能随意跨模型复用或作为普通文本压缩。

不要求模型暴露完整内部思维链。ReAct 记录的是目标、行动意图、可观察结果和下一步选择。对没有 tool calling 能力的模型，可以有显式结构化文本 adapter，但不能静默假装与原生协议具有相同可靠性。

网络重试在 adapter 内统一，可分类、可观察且有次数上限。已消费的内容和已知 usage不能因重试丢失。中途断流不自动重放已提交动作；未获得 usage 的调用标记 unknown/estimated，不记成零。

## 7. 唯一工具入口与安全边界

工具的受信定义包括身份版本、schema、效果类别、并发约束与重试能力。它们由宿主注册，不能采用模型或远端自报信息作为安全依据。MCP annotation 是参考信息，不自动成为授权证明。

建议的固定流程：

```text
解析工具身份与作用域
 → 受信参数归一化/默认值
 → 冻结最终参数
 → 完整 schema 校验
 → 宿主策略授权
 → 必要的人类批准
 → 执行前复核策略与批准
 → 持久化操作状态
 → 调用工具
 → 持久化结果/unknown
 → 规范化并限制输出
```

采用维护中的 JSON Schema validator，明确支持的 dialect 和拒绝行为。不再手写一个静默忽略约束的“完整 schema”替代品。schema 校验不代替 URL、路径或业务权限检查。

批准绑定主体、工具和 schema 版本、最终参数摘要、Operation ID、有效期及批准依据。之后任何会改变含义的参数变换，都重新走校验和授权；当前 deny 永远不能被旧批准覆盖。

权限模型至少区分可见工具集合与可调用能力。技能加载与 deferred 搜索只改变发现/上下文，不改变授权。策略错误默认拒绝，不尝试“为了继续工作”而切换到直连、扩大目录或放开工具。

任意 Go 宿主代码本来就能绕过 SDK 调用网络；SDK保证的是所有由它管理、由模型发起的路径使用同一 gateway，不把进程内不可信插件伪装成可隔离代码。不可信代码需独立执行环境。

### 工具执行与执行设施不要混成一个巨型接口

Tool 负责业务语义，运行时负责授权与记账。文件/命令工具可依赖 Workspace、ProcessRunner 和受控 HTTP client；业务 API 工具可以在可信宿主侧使用凭据代理执行。不是所有 Go 闭包都能自动序列化到容器里。

隔离执行器需要明确可打包的工具协议。第一版本地执行与沙箱执行不能通过同一个布尔开关暗示等价安全性。local executor 必须明确显示为非沙箱。

## 8. 操作账本和崩溃恢复

最低操作状态为 Prepared、InFlight、Succeeded、FailedKnown、Unknown。Denied 等未执行结果也要留下受控记录。一个逻辑动作只有一个稳定 Operation ID，多次执行尝试另有 Attempt ID。

先提交 Prepared；调用前提交 InFlight；返回后提交确定结果。必要状态提交失败，不发送新动作。即使 InFlight 已提交、请求还未发送，崩溃后也只能保守认为结果不确定。

恢复依次检查操作结果、查询远端状态，以及工具的幂等能力。只有明确支持原键、作用域与去重期限的动作才能按同一幂等键自动重试。超出期限、工具版本不兼容或没有查询能力时，暂停对账。非幂等 unknown 不自动再发一次。

确定性计算失败可按策略重试；只读网络请求也可能有成本，但通常不具有相同业务副作用。重试分类由受信工具契约和具体错误决定，不只依据“超时”这个词。

**不承诺 exactly-once，不承诺取消回滚。**若远端提供事务、幂等与状态查询，适配器可以提供更强语义，但不能扩展成整个 SDK 的绝对保证。

### Store 的第一版选择

默认提供本地 SQLite adapter，关键状态变更与关联审计记录在事务中提交；配置明确同步强度与文件系统前提。Artifact 内容先写入并校验，再提交引用，孤儿内容由显式清理机制处理。

同一持久化 Store 由单 Engine 独占；同机第二进程启动执行时拒绝，而不是只凭 Go mutex 保护。锁对应规范化存储身份，限制可靠本地文件系统，不支持多个主机共享执行。SQLite 的写锁本身不等价于整个任务期间的执行所有权。

不以 v1 引入分布式 lease。未来多机执行，需要条件写、租约和 fencing；旧 executor 的远端请求若不受 fencing 约束，仍可能提交副作用，因此不能仅靠 Store token 解决。

required 模式是有副作用任务的推荐默认；显式选择内存 Store 时应标为非持久化运行模式，不宣传为崩溃恢复。Store错误不能静默退化成“内存里看起来成功”。

## 9. 上下文与预算从第一天分开

规范历史是完整事实来源，本次模型输入是投影视图。ContextBuilder 读取消息、任务状态和获准证据，生成不可变 RequestSnapshot，不在过程中偷偷改操作账本。

Snapshot 至少关联请求 ID、视图版本、策略版本、消息和 schema 摘要、provider profile、预算估计及输出预留。provider usage 关联发送时的 snapshot，不能把压缩前请求的数字贴到压缩后的状态。

第一版保留必要指令、当前目标、未完成动作及最近交互，旧大输出使用 Artifact，摘要保留来源。摘要和记忆不能把 unknown 动作改写成成功，也不能删掉仍需对账的事实。

计量分别维护 request footprint、各 attempt 已知用量、run累计、session累计和未来父子总量。内部监督、摘要、重试等额外调用都记账，不因不是主模型调用就忽略。

预算配置明确 ModelRequests、ToolOperations、ActiveDuration、可选绝对 Deadline 和 tokens；不要含糊地叫 MaxTurns。暂停时间不计 ActiveDuration，绝对 Deadline 不因暂停重置。新执行段继续扣原 Run 预算。

成本使用明确币种、价格版本及定点金额，不用浮点作为财务比较依据。调度前预留可估算额度，执行后结算；未知供应商用量无法保证绝对不超支。不能满足严格上限的 provider，只能提供保守准入与停止后续调用，不宣传为外部账单硬上限。

每次请求前校验完整请求预算，包括 system、tools、协议开销和预留输出。没有精确 tokenizer 时标明估计和安全余量；无法容纳时明确返回，不靠无限摘要或重试掩盖。

## 10. 独立监督如何进入你的默认配置

你的推荐 Agent 模板采用 SupervisedReAct：明确本步目标，执行一个受控动作，观察实际结果，再由独立 verifier 给出判定；未观察和评估上一步，不进入下一业务动作。

监督器使用独立模型客户端/配置与独立上下文，不共享主 Agent 的全局记忆。它只接收必要证据包：目标、验收条件、动作和结果引用、已验证任务状态，以及历史监督结论。避免既传入完整主代理历史，又声称监督独立。

先运行确定性检查，例如 schema、数值核对或外部状态查询；再让模型处理相关性、覆盖程度和无法简单编码的判断。监督器可以申请只读验证，但仍走 gateway，不能直接读全部宿主文件或扩大授权。

监督结果包括 Pass、Retry、Replan、NeedInput、Unachievable，附证据引用和未满足条件。模型判断只是策略输入，controller检查剩余预算、重复失败与权限，才决定是否继续。修订任务清单带版本，不能删除原用户目标以制造完成假象。

特别注意：Retry 不等于重复副作用。业务动作已经提交后，即使监督器不满意，也先查询与对账。撤销或补偿是新的明确动作，需要新的授权，不是重放原操作。

监督器不可用、超时或证据不足时，严格监督模式暂停，不当作通过。有限重试仍无进展或判断在已授权条件下无法完成时，暂停并返回原因、已尝试路径及继续所需条件。

SDK本身保留普通ReAct、关键步骤监督和最终验收模式。逐步监督会增加延迟和费用，应通过任务评估测量收益；独立模型不保证不犯相同错误。[2] [4]

## 11. 记忆、RAG 与技能的位置

参考你指定的 Hello-Agents 第八章：借鉴工作记忆、情景记忆与语义记忆的职责划分，以及记忆和外部检索分别建模的思路；不照搬某一套向量/图数据库组合。[6]

Run任务状态是当前进度；操作账本是动作事实；长期记忆是跨Run可检索知识；RAG提供外部证据。它们不能共享一个任意写入的“global memory”。

记忆带来源、作用域、时间和稳定ID。冲突、更正和删除应可表达；遗忘记忆不等于删除审计事实。若宿主有删除要求，需要覆盖原文、索引、摘要、缓存和保留策略，而不只是删一条向量。

技能是可信来源的过程指导，不是权限凭证。技能版本进入Run定义或加载记录，其工具建议仍受授权。MCP和未来A2A是边界adapter，不反向定义核心状态机。

第一版不要求向量数据库、知识图谱或自动记忆反思。先提供稳定读写与获准检索接口，再依据使用效果增加后端。

## 12. 事件、错误与可观测性

状态变更与必须审计的记录先提交，再发布事件。事件包含 Run/Segment/Request/Operation 的关联ID；关键事件有持久序号，订阅可以从游标续读。文本增量是可丢弃展示流，不要求每个 token 持久化。

订阅队列有界；慢消费者合并文本或收到明确的 lag/cursor 错误，不能拖住 controller，不能悄悄丢失必要状态事件。超出保留窗口返回明确游标过期，结果仍可从 Store 查询。

关闭订阅不改变运行。UI若希望断开即取消，显式调用 RequestCancel，而不是通过 iterator break 的隐藏副作用实现。确定性审计从Store读取，不能依赖遥测exporter送达。

不提供一个可以任意修改状态与参数的万能Hook。区分受信参数变换、授权、验证和纯Observer，并固定顺序与超时。Observer默认不接收秘密或全部工具正文，失败不改变业务授权；必须送达的审计通过Store事务处理。

错误至少区分 provider、协议、schema、授权拒绝、执行、持久化、预算和取消。错误可重试与动作可重试分别表达。恢复诊断说明结果未知的操作和缺失资源，不让宿主只能读一段错误字符串。

## 13. 子代理与程序化编排的预留

子代理未来是一个新的受控Run，不是递归创建的随意Agent对象。父Run关系、预算分配、取消策略、工具能力子集和workspace必须显式。子代理默认没有父代理的全部历史、记忆与凭据。

返回结构化结果与终止原因，不用空字符串加nil error表示成功。父级总预算共享预留账本，不能让多个孩子各自认为还剩全部余额。父级暂停、取消和子任务运行的组合，必须先定义再实现。

程序化调用未来使用同一ToolGateway，可在代码中处理大中间结果，但每个动态目标仍被校验授权。代码环境没有直接暴露工具执行函数或宿主秘密。相关实践可以借鉴，不把产品实验功能当作SDK的既成能力。[5]

v1 不实现分布式调度、Agent群聊框架或动态图编辑器；这些可以构建在Run与Operation之上，而不挤进基础执行循环。

## 14. 实施顺序与验收标准

### 第一阶段：先证明状态机

用fake模型、fake工具、可注入时钟和ID源实现定义、Session、Run与controller。完成Start、边界等待、取消、输入暂停和信号恢复。暂不依赖真实供应商。

必须验证：同Session不会有两个writer；旧段handle不跟随新段；断开订阅不影响执行；暂停没有悬挂执行资源；重复信号不会恢复两次；取消后不接纳新派发；不合作工具不能被虚假标记为已停止。

### 第二阶段：工具、授权与操作账本

实现唯一gateway、schema adapter、拒绝/允许/需批准策略、SQLite存储和Artifact。默认串行工具。

在Prepared提交前、InFlight提交后、远端成功后和结果保存前分别注入崩溃。验证unknown不会自动重放，授权不能被wrapper/deferred路径绕过，已批准参数不能被暗改。把Norma审查中的相关复现转化为期望正确行为的测试。[1]

### 第三阶段：模型与监督闭环

先完成一个真实adapter，再增加另一种协议，建立交错参数、EOF、错误usage和reasoning保真的fixtures。接入RequestSnapshot、计量和独立监督模式。

用本地假业务服务验证一次实际流程：查询事实，提出修改，暂停审批，重启恢复，执行带幂等键的动作，监督查询真实状态。通过后再接真实业务工具。

### 第四阶段：验证通用性与演进

用搜索证据任务、结构化数据任务和模拟业务操作检验相同内核；任务评估检查最终结果和环境状态，不只看模型宣称完成。[4]

比较普通与监督模式、不同上下文策略的完成率、错误动作、耗时和用量。只有明确提高目标指标的复杂度才进入推荐配置；没有基准前，不默认加入NOA、多层反思或并行子代理。

发布前通过单元、协议fixture、race、故障注入和Store/Model/Tool适配器契约测试。安全保证注明环境假设；不宣称所有函数永远无bug，而是把已知错误路径和关键不变量做成持续回归。

## 15. 我建议现在确定和暂缓确定的内容

现在确定 Go、单进程嵌入式Engine、新内核、单Session单活跃Run、完整响应后执行工具，以及显式暂停恢复。确定所有工具路径同授权、计费与上下文分开、unknown保守处理；这些契约改变成本高，应先固定。

项目名称、module path、确切Go最低版本、SQLite driver和具体模型SDK可以在开始实现前按依赖支持再定。默认本地SQLite是建议，不代表锁定某个driver。不会为这些外围选择提前扩大公共API。

目录结构、内部结构体、缓存和索引保持内部可改。公开接口在0.x阶段通过真实接入验证，提供版本化schema、变更说明和适配器契约测试；不把第一份草图当作不可变的1.0。

**这套基础的核心价值应是：以后添加新的Agent时，主要改变目标、工具能力与验证方式，而不必重新实现授权、取消、预算和崩溃恢复。**

## References

[1]: https://github.com/Autumn-27/Norma/tree/d79faab3c2ae4dd27484f7f9934449edd3196bf5 "Norma 本次审查的固定源码版本"
[2]: https://www.anthropic.com/engineering/harness-design-long-running-apps "Harness design for long-running application development"
[3]: https://openai.com/index/the-next-evolution-of-the-agents-sdk/ "The next evolution of the Agents SDK"
[4]: https://www.anthropic.com/engineering/demystifying-evals-for-ai-agents "Demystifying evals for AI agents"
[5]: https://www.anthropic.com/engineering/advanced-tool-use "Advanced tool use：工具搜索与程序化调用"
[6]: https://github.com/datawhalechina/hello-agents/blob/main/docs/chapter8/%E7%AC%AC%E5%85%AB%E7%AB%A0%20%E8%AE%B0%E5%BF%86%E4%B8%8E%E6%A3%80%E7%B4%A2.md "Hello-Agents 第八章：记忆与检索"
