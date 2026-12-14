# Go Agent Runtime SDK v0.1.0 验证报告

验证日期：2026-12-06。最终一轮验证开始于 UTC 14:58:50，即北京时间 22:58:50。环境为 Ubuntu Linux/arm64，主工具链 Go 1.27.3；另外实际运行了 Go 1.23.12 兼容性测试。全部业务系统和模型响应均使用本地确定性夹具，没有执行真实用户业务修改，也没有调用外部付费模型。

95 个顶层测试通过；将顶层与各层子测试一起统计，共有 321 个通过项，失败为 0。这里的 321 包含测试分组和子项，不代表 321 个相互独立的业务场景。唯一正常跳过项是环境门控的 `TestCrashHelper`：它在普通父进程中跳过，但由崩溃测试作为子进程真实启动并执行异常退出。

全库语句覆盖率为 80.6%，包含未由 `go test` 覆盖的演示程序。排除演示程序后的 SDK 覆盖率为 **87.3%**；核心运行时为 86.8%，OpenAI 适配器为 97.3%，SQLite 为 81.4%，Artifact 为 77.7%。覆盖率不等于正确性证明，未覆盖代码和已覆盖代码仍可能存在缺陷。

## 最终执行命令

项目根目录执行 `./scripts/verify.sh` 可以复现相同的验证流程。脚本会生成 `test-results` 下的原始日志和机器可读摘要；验证依赖已启用的 CGO race 工具链，普通运行本身不需要 CGO。

```bash
go mod verify
go test ./... -count=1 -timeout=60s -json
go test -race ./... -count=2 -timeout=120s
go vet ./...
go test ./... -coverpkg=./... -coverprofile=test-results/coverage.out -count=1 -timeout=60s
GOTOOLCHAIN=go1.23.12 go test ./... -count=1 -timeout=60s
CGO_ENABLED=0 go test ./... -count=1 -timeout=60s
go run ./examples/demo
```

上述各命令均已实际通过。`go vet` 无诊断；`go mod verify` 返回 `all modules verified`。race 检查重复两轮，没有报告数据竞争。Go 1.23.12 与无 CGO 模式都通过全部包测试。仓库内还提供 GitHub Actions 配置，但没有创建远端仓库或在 GitHub 上实际触发工作流。

## 状态机、并发和人工控制

单元测试验证显式状态转换和终态不可再写，同 Session 单活跃 Run、相同输入的幂等接纳以及不同 Session 并发执行。测试还验证注册配置、Session 和 Store 读取不暴露可变内部切片。

输入暂停与信号恢复验证 request ID、scope、checkpoint 和信号 ID；不同信号争抢同一个边界只允许一次恢复。重复相同信号返回原 Segment，旧 handle 始终观察旧执行段，不跟随新段。已过期信号、越域信号和与待满足请求不匹配的类型均不能恢复。

观察和执行生命周期分离：停止等待和关闭订阅不会取消任务，Start 的 context 取消会提出收束请求。慢订阅者得到显式 LagError，而不是拖住 controller 或静默丢失审计事实。

不合作工具测试在接纳取消后仍保持 Cancelling，阻止同 Session 开始冲突动作，直到本地执行实际返回。确定成功仍保留成功账本；不确定写入则暂停对账。对账前取消不会释放未知副作用所在 Session；宿主给出确定结果后，保留的取消意图会结束 Run，而不是再进入业务循环。

可注入时钟测试另外验证：暂停一小时不会消耗一秒的活跃预算，但绝对 deadline 仍会过期；恢复不重置预算。缺少请求或工具预算时不会派发下一项动作。

## 唯一工具入口与授权

Gateway 契约测试覆盖 draft 2020-12 的类型、边界、数组、组合、附加属性、format 和内部引用约束，拒绝不支持的 dialect 与未授权外部引用。最终参数在归一化后冻结；批准后改参、换工具/版本、换 scope 或篡改摘要均不能执行。

没有 Authorizer、策略拒绝、策略错误或 panic 都失败关闭。当前 Deny 能阻止此前已批准的业务修改。工具发现/包装路径不能让不在冻结 AgentDefinition 中的工具得到执行能力。

业务工具和监督核验共享同一 gateway。监督器只得到读工具的 schema；即使它明确请求写工具，controller 也暂停而不执行。核验读请求同样授权、记预算、写操作账本，并以 `Purpose=verification` 与主业务操作区分。

工具 panic、写入超时、明确已知失败和取消后的明确成功分别有测试。畸形模型/工具 JSON 不会因复制失败被误当成成功，也不会触发未完成工具调用。模型与策略 panic 会结算到原始 Request ID，保存已知 usage 或明确标记未知部分。

终结历史还验证：最终回答进入下个 Run 的规范历史；未执行的队列尾部得到 not_executed 结果，取消或授权拒绝不会留下伪成功或无法配对的 provider 工具消息。

## 三类通用任务

### 搜索证据任务

`TestSearchEvidenceTaskUsesSharedKernel` 使用本地 HTTP 搜索夹具与读工具，通过同一内核取得证据，再由独立确定性核验检查引用和结论。真实夹具返回的证据可以完成验收，编造的引用会被拒绝。测试重点是“工具观察能否支持结论”，不是模型自称已搜索。

### 结构化数据处理

`TestStructuredDataTaskUsesSharedKernel` 处理类型化行数据，使用整数分计算金额，独立核对分类、记录数和汇总值。业务计算工具和最终结构化回答分别接受监督检查；没有用浮点金额或仅检查模型文本。

### 带审批的业务修改

`TestBusinessWorkflowApprovalSQLiteRestart` 启动本地 HTTP 服务，完成：查询实际状态 → 核验查询 → 归一化修改参数 → 暂停审批 → 关闭 Engine/SQLite → 使用同版本定义重开 → 同一 Run、新 Segment 接受批准 → 带原幂等键执行修改 → 独立只读核验实际状态 → 最终验收。

正常回执和“远端成功但回执丢失”两个变体均通过。后者通过 QueryableTool.Lookup 查询成功，而非再次提交修改。测试确认修改计数为 1，并检查独立核验读操作的授权、purpose 和账本记录。另有专门用例确认旧批准不能覆盖新的 Deny。

监督结论 Retry/Replan 对已提交副作用不会触发自动重放，而是要求人工指引或外部状态核对。监督器不可用、非法结论、缺少证据、NeedInput、Unachievable 和无进展上限都有暂停路径验证。

## 真实子进程故障注入

`TestCrashRecoveryNonIdempotent` 通过测试子进程的 `os.Exit(71)` 制造不运行 defer 的异常退出，而不是仅返回一个模拟错误。父进程还在子进程存活时验证数据库独占锁，退出后重新取得锁并检查持久结果。

五个注入位置分别为 BeforePrepared、AfterPrepared、AfterInFlight、AfterToolReturn 和 BeforeResultCommit。Prepared 前崩溃没有派发动作；Prepared 后可以从账本安全继续。InFlight 后即使尚未真正发送请求，也保守恢复 Unknown。远端已成功而结果尚未保存的窗口，实际副作用保持已发生，账本进入 Unknown，不会冒充未执行或自动重放。

父进程对非幂等 Unknown 多次发起继续请求，确认它仍停在对账边界，副作用计数不增加。`TestCrashRecoveryIdempotentNotFoundRetriesSameKey` 则验证明确支持幂等且查询未找到的工具使用同一逻辑 Operation 和同一键重试、新建执行 Attempt；真实副作用仍只发生一次。

`TestStoreCommitFailurePreventsToolDispatch` 对 Prepared 和 InFlight 事务提交注入真实 Store 失败，检查操作/审计/Attempt 更新回滚，工具 Execute 未被调用，重开后才安全继续。

这些测试验证了当前文件系统上的进程异常退出语义，不是物理断电、磁盘写缓存失效、损坏介质或网络文件系统认证。

## SQLite 与 Artifact 后端

SQLite 测试包含状态和账本重启、复制隔离、回调/编码/SQL/panic/取消回滚，以及审计与操作的事务一致性。执行锁覆盖同进程、相对路径、符号链接、硬链接拒绝、子进程竞争和进程死亡后的释放；Store 的 Acquire/Release 也有契约验证。

Artifact 测试包含持久化重读、跨 scope 访问拒绝、伪造引用、校验和篡改、符号链接/目录替换、受控文件读写、并发调用和元数据边界。大内容引用不作为授权凭证。孤儿清理和最终业务保留政策仍是宿主职责。

## 可运行演示结果

最终 `go run ./examples/demo` 输出：同一个 Run 在审批前后保持身份，恢复时新建 Segment；远端修改计数为 1；通过 gateway 进行了两次新鲜的状态核验；最终结果是 `{"status":"approved","revision":2}`，标记 verified，并生成 204 字节的持久收据 Artifact。该次演示记录了 34 条审计事件。

随机 ID、临时目录、摘要会因运行变化，具体结果保存在 `test-results/demo.txt`。示例明确说明：夹具内的一次派发不等于 SDK 对所有外部服务提供 exactly-once 保证。

## 原始证据与剩余限制

`test-results/summary.json` 是机器可读统计；`unit.jsonl` 是逐项测试记录；`race.txt`、`go1.23.txt`、`no-cgo.txt` 和 `modules.txt` 保存相应结果；`coverage.out` 与 `coverage-functions.txt` 给出覆盖率依据；`verify.log` 包含最终一轮完整流程。

仍未验证真实供应商服务、实际付费计量、生产吞吐、长历史内存成本、独立安全审计或其他操作系统文件系统语义。本版仅有一个真实协议适配器，未实现完整上下文压缩、长期记忆、子代理、分布式 lease/fencing 或沙箱执行设施。SQLite 整体快照实现也仍需性能演进。

这份报告说明已执行的测试和当前不变量，不承诺所有函数无错误，不承诺取消回滚，不承诺远端 exactly-once，也不将原型标为生产就绪。首版的可交付价值是：新增业务 Agent 可以主要替换定义、工具和核验，而复用同一套授权、暂停、取消、账本与恢复契约。
