# RFC v0.1 到 SDK v0.1.0 的实现说明

本实现以 `docs/RFC-v0.1.md` 为依据，新建 Go 执行内核，没有复制 Norma 的 Session/Query 循环。首版优先验证执行契约；未完成的外围能力在本文明确列出，不把“已有扩展点”说成“已有完整产品功能”。

## 对象与策略

`types.go` 定义 AgentDefinition、SessionRecord、Run、Operation 与 Artifact。`Session`、Engine 和 RunHandle 是带所有权的具体对象，其余 Model、Tool、Strategy、Authorizer、Verifier、Store 与 ArtifactStore 是小接口。

AgentDefinition 注册时进行配置检查并复制可变字段；同 ID/version 的不同内容会冲突。Run 接纳后保存定义副本、固定工具版本与请求标识。主策略默认 ReAct，`inputStrategy` 测试展示替换策略而不替换内核；策略只能返回 Decision，不能取得 gateway 的私有执行方法。Go 扩展本身是受信代码，不构成插件隔离。

Session 的 scope 由宿主赋予，不取自模型。暂停 Run 保持 Session 占用；不同 Session 通过不同 controller 并发运行。历史、Store 读取和配置均返回副本。最终回答、已确定动作和未执行工具的合成结果都进入规范历史，下一 Run 不会仅因上一 Run 取消而遗忘已确定的修改。

## 单写入者与执行段

`controller.go` 实现显式状态转换。一个 Run 只有一个 controller 提交状态。模型调用、授权和工具在异步任务里执行，controller 接收结果后提交状态与审计事件。工具派发必须发生在 InFlight 成功提交之后；持久化失败时不继续发送动作。

`engine.go` 将接纳事务与 goroutine 启动分开，输入 ID 可用于幂等接纳。Signal 同时检查运行身份、scope、待满足请求和 checkpoint；相同信号重复提交返回原执行段，竞争信号只有一个获胜。旧 handle 的 Boundary 保持稳定；恢复后 RunID 不变而 SegmentID 变化。

网络 I/O 不占用 controller 的控制消息循环；SQLite 事务和本地 Artifact 文件 I/O 仍是同步操作，不承诺这些后端永久阻塞时控制 API 仍即时响应。进程内恶意/不合作扩展不能安全强杀。

## 工具安全和账本

`gateway.go` 是唯一受管执行路径，执行方法不导出。工具先解析冻结的名字/版本，经受信 Normalize 后生成规范 JSON 和 SHA-256，再由维护中的 JSON Schema 实现执行 draft 2020-12 校验。外部 schema 加载默认关闭。作用域或 URL/路径的语义限制属于宿主授权职责。

每次执行前检查冻结摘要、当前策略和必要批准。批准引用绑定 Operation、scope、subject、工具版本、参数摘要和有效期；schema 摘要作为 Operation 完整性条件再次验证。当前 Deny 不会被旧批准覆盖。没有 Authorizer 时默认拒绝，授权异常和 panic 也失败关闭。

Prepared、InFlight、Succeeded、FailedKnown、Unknown 和 Denied 写入操作账本。Operation 不采用 provider tool-call ID 作为唯一主键，幂等键绑定 scope、Run、Operation 和工具身份，多次尝试使用新 Attempt ID。工具输出会复制并校验结构；非法 JSON 和越域 Artifact 引用不会作为正常观察落库。`history.go` 负责给终结或放弃的工具调用提供明确结果，不把未派发动作说成已执行。

## SQLite 与故障恢复

`adapters/sqlite` 提供本地 WAL/FULL 存储。快照、operation_journal 和 audit_events 在一个事务内更新；回调、编码、SQL、取消和 panic 导致事务回滚。路径规范化、进程级 flock、数据库 inode 锁和硬链接拒绝共同界定同机执行所有权。Engine 还防止同一个 Store 身份被重复接纳；自定义 Store 或包装器必须正确实现/转发其执行所有权契约，不能隐藏同一个底层执行资源。

启动恢复时，InFlight 保守转成 Unknown，未结算模型请求保留原 Request ID 并标记用量未知。Prepared 可继续，成功结果直接观察而不重新执行。Unknown 优先通过 QueryableTool.Lookup 查询；查询也要走当前只读授权。只有只读工具或仍处于明确去重窗口的幂等工具，才可以用原键重试，最多三个执行尝试。非幂等 Unknown 停在对账边界。

取消是持久意图。若动作结果未知，不释放 Session；人工提供确定对账结果后，取消收束，不重新进入模型循环。重启需要宿主重新提供版本兼容的模型、策略和工具实现，SDK 不序列化 Go 闭包或凭据。宿主不得在 Engine 仍执行时自行释放 Store 锁。

SQLite 采用整体状态快照与规范化账本镜像，是明确的首版正确性实现，不是完整 event sourcing，也不是已经完成优化的增量数据库模型。它不支持多机共享执行或分布式 fencing。

## 独立监督与 ReAct

业务动作先经过完整模型决策与授权执行，再形成 Observation；StrictSupervision 必须评估上一个动作后才能推进下一个动作。监督模型使用不同配置引用和独立客户端，只接收 EvidenceBundle，不接收主模型全量上下文。

监督调用进入与主调用相同的 RequestRecord 和预算。确定性 Verifier 用于本地检查；外部核验须通过 ReadOnlyChecks 请求同一个 gateway，并以独立 purpose 记录 Operation。监督核验的读结果进入 EvidenceBundle.Checks，而不混入主 Agent 的对话。只读限制由受信工具元数据检查，不接受监督器自称只读。业务流程和最终回答分别请求新核验结果，不复用错误阶段的旧证据。

Pass、Retry、Replan、NeedInput 与 Unachievable 是策略输入。controller 检查预算、修订次数和副作用状态。修订清单有版本，原始 Goal 不变；已提交修改的核验不通过时暂停求助，不因 Retry 自动重放。监督器断连、超时、无效响应或核验工具失败均不当作通过。

SDK 只能保证自己传给监督器的证据范围和可见能力，不能证明宿主的两个客户端没有隐藏共享内存，也不能保证两个模型不会犯相同错误。

## 请求、预算与事件

ModelResponse 是完整决策的权威来源，文本增量不是执行命令。`adapters/openai` 组装交错工具调用，要求有效 finish_reason 与完整 `[DONE]`；EOF、截断、非法 JSON、重复工具 ID 和 HTTP 错误均受夹具测试。`protocol.go` 在复制前检查返回结构，`extensions.go` 隔离模型和策略 panic，保留正确 Request ID 与已知 usage。

每个请求保存不可变 snapshot、摘要、目的、Attempt、估计输入和结算用量。监督计入总预算；暂停不重置累积值。未知 usage 不当作零，后续依赖 token 余量的准入会停止。本版不自动重试模型请求，因此不会隐去 adapter 内多次付费请求。

事件与状态提交后才可从 Store 游标读取。订阅有界，慢消费者得到 LagError；断开观察不影响执行。诊断查询只读取记录，不执行真实副作用。ModelDelta 尚未暴露为 RunHandle 的实时 token 流。

## Artifact 与保留

本地 ArtifactStore 提供作用域检查、精确引用校验、随机 ID、SHA-256、受控目录、符号链接拒绝和写入同步。大工具结果先转为内容，再提交引用；故障留下的孤儿文件由宿主管理。ID 和路径都不是访问授权。

默认未实现参数加密、自动秘密脱敏、保留期限清理和审计删除政策。真实业务应使用宿主凭据代理、保护目录与数据库，并补充符合业务要求的备份/恢复策略。

## 尚未声称完成的 RFC 外围能力

本版没有自动摘要、可插拔上下文压缩、长期记忆/RAG、向量数据库、MCP/A2A、子代理共享预算、分布式调度、进程沙箱、遥测 exporter、多模态或供应商私有 reasoning 状态回显。已有唯一工具入口不代表上述集成已经写好。

费用只计请求和 token，没有币种、价格版本和货币预算模型。token 准入使用保守估计而非供应商精确 tokenizer，不是账单硬上限。已过期审批与预算加额没有管理型更新 API。

未用真实 API Key 进行供应商冒烟测试，也没有进行断电存储测试、外部安全审计、生产负载或跨平台文件系统认证。验证结果应按 `VALIDATION.md` 所列的本地环境和夹具理解，不能扩张成 exactly-once、取消回滚、所有函数永无缺陷或生产就绪的承诺。
