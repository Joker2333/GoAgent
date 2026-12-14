# v0.6 压缩健康性补齐

从已交付 v0.5 备份开始，本轮只改 SDK 单元内上下文路径，不改历史 ZIP，不引入平台/长期记忆服务。

父代理负责 context.go / compaction.go / engine.go / state_clone.go 及必要既有测试兼容调整：micro 单项按真实完整请求检查够用即停；semantic 按完整旧组选择到足够的最小保守前缀，不再以压缩模型容量为唯一上限；候选不足目标时按真实结果扩批，保留周期/Run预算；摘要默认最多4代，到界限从 canonical 原文受控重建，无法安全装入则暂停。

质量子任务拥有 context_quality.go / context_quality_v06_test.go / EngineConfigV02 SummaryValidator 字段：可信宿主的明确事实与覆盖检查，独立可拒绝 validator，panic/取消/防御复制。不宣称通用语义无损。

回读子任务拥有 capability.go / orchestrator.go / context_read.go / context_read_v06_test.go：read_context 只读运行时工具，run-local grant/scope 授权，稳定索引分页+canonical Message字节分段。父代理在投影追加有界恢复提示，不能依赖模型自己写references。

评估子任务拥有 stress/qualityeval/：20次以内真实模型摘要评估工具，可离线自检；人工编写的测试场景必须标明非生产样本。父代理选择并运行真实模型，不把小样本或确定性测试包装成生产质量认证，不冒充Norma公平性能对照。

必须保持：canonical不删、pins/Goal/Instructions/未收束/Unknown保护、完整工具组、唯一Gateway、最终参数审批、祖先预算、usage结算后验收、CAS、失败旧view可用、旧包保留。

验证：基线全库已通过；实施后先全库+定向负面与SQLite重开，再race/vet/Go1.23/无CGO；实际复跑并发与长上下文压力，保存全部失败；最后新版本交付源码/证据/校验与升级说明。没有无条件领先Norma、无损摘要或永不出错承诺。
