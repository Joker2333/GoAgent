# v0.6：压缩够用即停，错误摘要可以拒绝，原文可以受权找回

v0.6 直接改进最小 Agent 单元的上下文管理，不引入记忆平台或第二套执行循环。五对象、唯一 ToolGateway、祖先预算、SQLite 操作账本、Unknown 保守恢复及独立监督继续保留。新增能力旨在降低过度压缩的风险，不承诺一般无损摘要或任何模型永不犯错。

## 选择更少的旧内容，而非追求更高压缩率

micro 每一步最多归档一个合格旧工具结果，优先较大正文；Artifact 实际写入并验证后，用真实 manifest 和恢复提示重新计算完整请求，只有确实缩减才安装 replacement。循环达到 target 即停。若显式 RequiredFacts 在预览中丢失，跳过该预览，转语义压缩；可能留下未引用的已写 Artifact，宿主仍须管理保留与清理。

semantic 按旧到新选择完整且可压缩的消息组，工具 decision 和所有 sibling result 不拆开。用完整请求的乐观短占位摘要找到最小可能够用的前缀，单批 `MaxGroupsPerBatch=0` 默认最多8组；实际候选通过后再测量和规划，受每周期／每 Run 摘要次数限制。这是有界策略，不是对未知未来摘要长度的预测，也不保证全局数学最小。

近期原文、pins、Goal/Input、未收束操作和不完整组继续保护。没有新增合格组时，不会为追逐不可达到的 target 重复重压相同 coverage。旧视图仍能装进实际模型窗口时可继续 main；已经装不下、压缩不可行时暂停。完整请求包括工具 schema、恢复提示、指令和输出预留，因此升级后容量边界可能更早到达，不能按固定轮数判断回归。

## 质量门先检查，再提交视图

`ContextPolicy.Quality` 指向 `SummaryQualityPolicy`。nil、显式空对象和只配 facts 的策略均默认 `MinSummaryRunes=16`、`MaxSummaryGenerations=4`；零值使用默认，负数拒绝。最短长度只计算摘要及 attempted/progress/failures/open_questions/inferences 的可见 Unicode 文本，不把 references 或 JSON 元数据算成内容。它是低成本退化防护，不等于保证摘要足够完整。

可选 `RequireSourceCoverage=true` 要求每个选中来源有明确 message_id 引用，不能只用 operation_id 代替。可选 `RequiredFacts` 为宿主声明的逐字保留要求：

```go
quality := &agent.SummaryQualityPolicy{
    MinSummaryRunes: 24,
    RequireSourceCoverage: true,
    MaxSummaryGenerations: 4,
    RequiredFacts: []agent.SummaryFact{{
        ID: "budget-limit",
        SourceMessageIDs: []agent.MessageID{"known-source-id"},
        ExactText: "预算上限为120元；未经批准不得付款。",
    }},
}
// def.Context.Quality = quality // AgentDefinitionV02 内的 Context 字段
```

每项 fact 只在它声明的来源全部被选中时适用。ExactText 必须在所指 canonical Message 的 Text、原始 JSON 或调用 Arguments 的单独字段里真实存在；候选的某个可见文本字段须逐字含有它。不能从另一消息借用、拼接字段或只藏在 references。应选择完整的数值／单位／否定／条件文本，而不是孤立数字。

定义在 Register 后冻结。静态 RequiredFacts 适用于宿主已知稳定来源 ID 的场景，不应为运行时新生成 ID 偷改已注册策略。动态业务约束可由 `EngineConfigV02.SummaryValidator` 在校验输入的 canonical snapshot 中识别并核验。该接口为：

```go
type SummaryValidator interface {
    Validate(context.Context, SummaryValidationInput) error
}
// agent.SummaryValidatorFunc 可包装同签名函数。
// SummaryValidationInput 含 Input CompactionInput 和 Candidate ContextSummary。
```

宿主 validator 在内建门通过之后调用，返回错误即拒绝；panic 被捕获，输入是防御复制。请以稳定 Fingerprint() 版本标识配置变化，回调应有界且协作响应 context。它是受信的同步 Go 插件，SDK 不能强占一个故意忽略取消的阻塞实现，也不提供 OS 隔离。

拒绝摘要会记录失败、保留 canonical 和已接受旧 view，不用错误候选覆盖历史；模型请求、已知 usage 与未知费用敞口仍按原账本结算。次数或失败预算到达上限、实际窗口不足时可能暂停，不能把拒绝当成免费重试。公开入口 `ValidateContextSummary` 与 Engine 使用同一质量门；`context_quality_example_test.go` 是可编译示例，候选明确由人工编写，不冒充模型输出。

逐字子串存在仍可能伴随矛盾、错误语境或未声明事实丢失。`SummaryValidator` 能补领域检查，但没有任何内建门证明一般语义蕴含、全局保真或无矛盾。摘要仍是不可信历史数据，不更新审批、预算和运行权威状态。

## 原文恢复是受控工具，不是扩大历史权限

启用 Context 或 Delegation 的角色可发现 `read_context@1`。真正执行仍要求当前 run 存在有效 view，并通过同一 Gateway 的授权、策略、审批与预算。只读不等于默认允许，nil Authorizer 继续拒绝。独立监督器可以通过相同只读工具验证被压缩证据，不产生绕过主执行内核的新入口。

投影自动附加 Origin=`context_recovery` 的短提示，含精确 view_id/revision、覆盖数量与操作示例；不附全部历史 ID，最多带最近4个去重 micro artifact manifests。即使摘要漏掉所有 references 或只有 micro replacement，恢复入口仍存在。

先分页发现来源：

```json
{"action":"index","view_id":"提示中的精确ID","revision":7,"offset":0,"limit":8}
```

index 仅列当前 view 覆盖或 replacement 绑定的 canonical 消息，并返回每项 message_id、role、operation_id、完整 JSON Message 的 size/SHA256、artifact manifests，以及 next_offset/eof。limit 默认8、最大32。整个 index JSON 服从 `RuntimeLimits.MaxArtifactReadBytes`，必要时缩页，不截断 manifest；连单项都容不下时明确 `context_limit`，不假装 EOF。

随后有界回读：

```json
{"action":"read","view_id":"提示中的精确ID","revision":7,"message_id":"index返回的ID","offset":0,"length":4096}
```

offset/length 是 `json.Marshal(canonical Message)` 的字节区间，不是工具正文偏移；默认4096字节、最大65536且受 MaxArtifactReadBytes 限制。返回完整 size/SHA256、实际 bytes/offset/eof；分段切断 UTF-8 字符时编码为 base64，不能静默吞字节。可以逐段拼接后按 SHA256 核验。

响应绑定 view_id、revision、source_digest、config_fingerprint。旧 view、错误 revision、另一个 run 即使同 scope、未覆盖的普通 suffix、撤权、停止或配置不符均不能读。该工具不是任意历史查询 API，不接收 run_id，不实现跨会话记忆。新 view 提交后，旧定位可能失效，应使用当前恢复提示，不猜测 `current` 别名。

fork_projection 不继承 parent 隐藏原文的 locator 或权限。继承提示转换成 `fork_context_notice`，只保留明确可见的 artifact evidence；child 如需其他证据应向 parent 请求，并遵守 grant 求交。普通投影恢复提示不写入 canonical；fork notice 作为明确继承的说明是有意的例外。

## 限代重建，而非无限摘要的摘要

`ContextView.SummaryGeneration` 随摘要提交持久化，micro revision 不增加代数。旧记录有摘要且代数为0按第一代解释。普通递归摘要逐次加1；达到 `MaxSummaryGenerations` 后，只有选中至少一个新完整组时才启动重建，把旧 coverage 与新来源的完整 canonical 原文交给 compressor，代数重新从1开始。

质量门验证 `RebuildFromCanonical` 确实包含全部旧 coverage 和 selected 原文，不能只设置布尔标记就绕过限代。原文重建可能显著增加输入 token、延迟和费用；压缩模型窗口放不下时失败关闭，保留旧 view，按实际主请求容量继续或暂停，不悄悄改为无限递归。要长跑，宿主须为重建提供足够窗口及预算，而不是只扩大主模型窗口。

## token 估算明确声明信任级别

默认 `ByteTokenEstimator` 仍是完整 SDK JSON bytes/3 heuristic，不是生产 tokenizer、计费 token、普遍上界或供应商容量认证。`DescribeTokenEstimator(estimator, model)` 返回 heuristic/protocol/unknown、ProtocolFingerprint 及实现 Fingerprint；元数据 panic 降为 unknown。

宿主可用 `NewProtocolTokenEstimator(version, protocolByModel, count)` 包装可信完整请求 tokenizer。count 必须匹配实际供应商 wire 编码、工具和指令开销，逻辑模型别名也应映射到正确协议；SDK 不自动下载编码表，不从模型名字推断，也不会把此声明认证为绝对精确。

`ContextPolicy.RequireProtocolEstimator=true` 在注册、规划及最终派发前拒绝 heuristic、unknown 或协议不匹配。metadata 依然来自可信宿主；不能把 bytes/3 函数换个 Kind 名字就视为真实 tokenizer。供应商返回的实际 usage 单独结算，不用估计冒充真实费用。

## 升级已有 SQLite 任务

SQLite schema 仍为2，无新生产依赖。新增质量策略和 validator 身份进入上下文配置指纹，默认摘要 prompt 与工具 schema 也改变请求体积；零值兼容字段不强行填入旧 JSON。模板 JSON 格式标识仍为 `agent-context-json-v1`，它不是 prompt 全文或整个 SDK 的源码哈希，不能仅据这个标识认定跨版本可恢复。本版不承诺活动任务跨版本透明续跑，更不应让旧二进制回写含新字段的状态。

先按原规则暂停并检查整树边界、审批与 Unknown，备份数据库及外置 Artifact，保留原二进制与配置。对重要未收束任务，优先用原版本完成；迁移前先在备份副本验证实际身份和兼容性。策略／模型映射／validator／工具根变更需版本化并开匹配会话，不应为了恢复而删除旧 view 或更改 source digest。新增字段的 JSON roundtrip 与 SQLite 关闭重开回归不等于任意旧活动任务均可无缝升级。

## 可复跑证据

完整验证命令仍是 `RESULT_DIR=test-results/local-v06 bash scripts/verify.sh`。本次实际结果见 [当前验证报告](VALIDATION.md)，旧报告归档到 `history/VALIDATION-v0.5.md`。原15组压力负载不应默默降低，默认8次摘要限制是预期安全边界，不把暂停冒充任务完成。

`stress/qualityeval/README.md` 描述20个人工公开非生产场景、62项显式关键事实的真实模型评估。它直接走 DefaultCompressor 与源码质量门，不使用 LLM judge；人工离线 golden 只能验证门，不能证明模型质量。所有连接失败、模型拒绝、超时和依赖跳过均保留，实际 usage 与 bytes/3 估计分开记录。没有同条件 Norma 稳定性、性能或保真对跑，不能据功能数量或测试数宣称全面领先。
