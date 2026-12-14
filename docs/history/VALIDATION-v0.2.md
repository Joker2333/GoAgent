# Go Agent Runtime SDK v0.2.0 验证报告

验证日期：2026-12-07（北京时间）。最终完整批次始于 `UTC 2026-12-06T16:41:06Z`，环境为 Ubuntu Linux/arm64、Go 1.27.3；另实际执行 Go 1.23.12 兼容性测试。本报告对应本次交付的实现，不复用 v0.1 的测试数量或覆盖率。模型、搜索及业务系统均使用本地确定性夹具，没有调用真实付费模型或修改真实用户业务。

## 1. 最终结论与统计口径

`./scripts/verify.sh` 最终完整执行成功，退出码为 0。**170 个顶层测试通过；包含各层子测试共 547 个通过项；失败为 0。** 547 包含分组和子项，并非 547 个相互独立的业务场景。

普通父进程跳过两个环境门控 helper：`TestCrashHelper`、`TestTreeV02CrashHelper`。它们由实际崩溃测试以子进程启动并执行 `os.Exit(71)`；普通运行的 skip 不表示没有执行崩溃场景。两个 example 包没有独立 `_test.go`，其可执行程序在同一验证脚本中另行真实运行并执行集成断言。

| 覆盖率口径 | 语句覆盖率 |
| --- | ---: |
| SDK，排除两个 example 程序 | **84.0%** |
| 核心运行时 | 83.0% |
| OpenAI adapter | 97.5% |
| SQLite adapter | 84.8% |
| Artifact adapter | 77.7% |
| 全部代码，包含未被 go test 执行的两个 example | 75.7% |

覆盖率来自 `-coverpkg=./...` profile，将跨包重复块按实际覆盖合并后统计；不是将各包百分比简单平均。每个包测试行上的“of statements in ./...”也不是该包自身覆盖率。examples 由 `go run` 运行的部分没有合并进 go test 覆盖率。覆盖率不是正确性或安全证明。

## 2. 最终执行命令

在模块根目录运行 `./scripts/verify.sh`，或 `make verify`，可复现以下流程。脚本先检查 `gofmt -l .` 必须为空，再生成原始证据。

```bash
go mod verify
go test ./... -count=1 -timeout=60s -json
go test -race ./... -count=2 -timeout=300s
go vet ./...
go test ./... -coverpkg=./... -coverprofile=test-results/coverage.out -count=1 -timeout=60s
go tool cover -func=test-results/coverage.out
GOTOOLCHAIN=go1.23.12 go test ./... -count=1 -timeout=60s
CGO_ENABLED=0 go test ./... -count=1 -timeout=60s
go run ./examples/demo
go run ./examples/v02
go test ./... -list .
python3 scripts/summarize_validation.py
```

上述命令均在最终批次实际通过。`go mod verify` 输出 `all modules verified`；`go vet` 无诊断；race 重复两轮没有报告数据竞争。最终 race 核心包耗时 `190.965s`，integration 包 `85.358s`，这不是非 race 生产性能指标。race 需要支持的 CGO 工具链，SDK 普通运行及无 CGO 全库测试均通过。

README 的接入函数还被提取到临时独立模块，以本地 `replace` 指向本 SDK 后实际编译通过；其匿名嵌入配置写法不是仅凭文档推断。README、实现说明和 RFC 的本地链接及代码围栏已检查。源码包含 GitHub Actions 配置，但没有创建远端仓库、推送提交或实际触发远端 CI。

## 3. 自动上下文压缩验证

主要证据：`context_v02_test.go`、`v02_regression_test.go`、`final_v02_test.go`，以及组合示例。

测试覆盖可信容量元数据与策略规范化、完整请求估算、触发／目标阈值、可配置摘要次数、稳定消息 ID、canonical 不被投影覆盖，以及平行工具调用与全部 sibling 结果不可拆分。pin、unsafe、Prepared、InFlight、Unknown、未观察结果和近期完整交互不能被压缩。

隔离子代理仅有 pinned `delegation_brief`、没有普通用户回合时，默认策略按已明确收束的完整 tool exchange 保护最近 `KeepRecentTurns` 轮。只有每个结果均有 OperationID 且状态为 Succeeded、FailedKnown 或 Denied 才可计入；缺失状态不猜测为完成。测试覆盖近期轮数、并行 siblings、pins、不安全／未知状态、独立 assistant 文本、不完整组及普通用户回合规则不退化。组合示例直接使用 `DefaultContextManager`，不安装预写视图或 example-local 压缩策略。

微缩验证先存储并回读校验原文，再提交替换引用；存储失败、内容篡改、越权读取和区间越界不能伪装成成功。当前有效 view 中即使已被后续 summary 覆盖的 Replacements 引用仍可受权回读，但无效 view 或仅同 scope 的其他 Artifact 不授予权限。公开 manifest 使用 id、scope、content_type、size、sha256 白名单。

摘要由统一请求入口真正调用 Model 接口，强制零工具，参与预算。空摘要、非法 JSON、工具调用、未知字段、编造引用、无实际缩减、过期来源／配置／revision 均不安装为新视图。CAS 验证原前缀并保留追加 suffix；不把全局 checkpoint 当作来源证明。主请求超硬容量、保护内容过大或摘要限额耗尽时有明确暂停路径。

监督 EvidenceBundle 也有独立窗口准入回归：启用 Context 或显式注册监督窗口时，完整证据按监督模型自己的容量、输出上限及 headroom 检查；超限或可信容量缺失时，在调用监督模型前暂停。不删除证据、不借主摘要替代、不自动 Pass。正常证据仍通过独立监督。未启用 Context 且未注册监督窗口的 v1 兼容接入不新增窗口检查保证。

OpenAI 本地 SSE 测试覆盖 Artifact 文本 manifest 的真实编码路径与有界字段；仅严格结构化 `error.code=context_length_exceeded` 分类为 `context_window_exceeded`。普通 400、429、超时、断流不误判。已证实超窗只暂停，不在 adapter 或运行时隐藏自动付费重试，已知用量和 Unknown exposure 不丢失。

## 4. 子代理编排、权限与共享预算验证

主要证据：`orchestration_v02_test.go`、`tree_security_v02_test.go`、`budget_v02_test.go`、`v02_regression_test.go`。

真实 Engine/Gateway/controller/scheduler 闭环验证两个子 Run 派生、wait-any／wait-all、固定目标、并发上限、单槽嵌套 coordinator、父 Waiting 释放槽位、同 Segment 的新 ExecutionEpoch、自动 join 和终态前重新决策。累计 spawn／depth 配额不因 close 返还，不支持 detached 后代。

角色与版本在根接纳时冻结；默认 isolated，只传任务简报及显式证据。fork 只复制来源验证后的投影。子工具取交集，默认只读；业务写要求父有效 grant、父和子定义都显式允许，并且通过当前 Gateway 授权及必要审批。测试验证版本、scope、资源账户交集、审批绑定和当前 Deny 优先；模型 schema 过滤不能替代执行时检查。

typed 宿主控制通过持久 HostCommand 接纳并走同一 Gateway；稳定 ID 重试返回原收据、同 ID 换 payload 冲突。观察 context 取消不撤销已接纳命令，WaitAgents 只观察、不取消孩子。inbox 的 accepted、delivered、processed 分开持久记录；NeedInput 决策与 processed 在同一个事务提交。父输入不能替 child 批准，也不清掉独立暂停。

树级暂停／取消与恢复验证 stop intent、版本栅栏、子审批保留、ResumeTree 只清 recovery hold、不吞审批／Unknown、暂停后的新执行 context 和子树恢复。Unknown 子节点阻止根提前释放 Session；宿主对账后继续保留取消意图，不重进业务循环。

预算测试验证 leaf→root 所有祖先原子准入、共享根上限、Run 本地计数独立、同 reservation 恰一次结算、失败／未采用摘要仍记账、known 释放剩余预留、unknown 保留已知 usage 及剩余 exposure、actual overrun 阻止新准入。无 token 上限的兼容模式仍记录 unknown 债务，但不虚构必须依赖的精确余额。活跃时间按子树执行墙钟并集计量，人工暂停不重置预算，绝对 deadline 不暂停。

新增回归还验证序列化请求／历史／状态上限、reserved runtime 名称、spawn 嵌套严格 schema、大最终回答的 Artifact 与 Session 历史引用，以及 actor 持久化失败向树观察者返回错误。提交失败不会发布伪成功边界，也不会释放尚未解决的 Session；到达状态上限不保证还能提交额外 Suspended 状态。

## 5. 真正进程异常退出，不只模拟错误

`integration/fault_test.go` 保留 v1 的真实子进程 `os.Exit(71)`：BeforePrepared、AfterPrepared、AfterInFlight、AfterToolReturn、BeforeResultCommit。检查 SQLite 所有权、原 OperationID／幂等键／Attempt、副作用计数，以及非幂等 Unknown 不自动重发。另有 Store 事务失败测试，检查 Prepared／InFlight 提交回滚后未派发工具。

`integration/tree_fault_v02_test.go` 新增三类多代理窗口：

| 故障窗口 | 关键恢复断言 |
| --- | --- |
| spawn 已原子提交、child 尚未启动 | 原 child／AgentLink／控制收据保留；重开不自动执行；显式 ResumeTree 后沿原身份继续，不重复 spawn |
| root 已持久 Waiting，child 等审批 | 原 WaitRecord、child Pending、OperationID 和未派发状态保留；ResumeTree 不代为批准 |
| root Waiting，child 业务已返回但结果未提交 | 外部 InFlight 恢复 Unknown；非幂等动作不自动重发；认证对账后沿原 Operation 收束，真实副作用为一次 |

这些测试不运行 defer 来模拟“正常关闭”，但也不是物理断电、存储损坏、NFS、内核崩溃或磁盘写缓存认证。不能据有限故障点推导所有压缩／消息提交窗口均已覆盖。

## 6. SQLite 迁移、备份和 Artifact

SQLite 测试对真正 schema 1 数据库执行事务迁移，保留原操作身份、Pending、Unknown、信号、历史、预算用量等；验证稳定消息身份和幂等 UpgradeState。迁移错误回滚版本、snapshot、operation_journal、audit_events；拒绝未来 schema，schema 2 缺失必需容器不静默重建。

显式迁移前备份和 `Store.Backup` 验证包含已提交 WAL、目标不覆盖、取消／错误清理、源所有权和更新串行。空 Options 不自动备份。数据库快照不包含外置 Artifact，宿主仍需协调内容目录备份。

原有路径／inode 锁、符号链接／硬链接限制、子进程竞争、事务回滚和事件一致性测试继续通过。Artifact 保留 scope、metadata、SHA-256、内容篡改、目录替换、并发和受控文件操作回归。范围限可靠本地文件系统，不支持多主机共享执行。

## 7. 两个可运行示例的最终观察

### 7.1 原 v1 工作流

`go run ./examples/demo` 通过：同一个 Run 关闭重开后以新 Segment 恢复，业务修改计数为 1，Gateway-backed verifier 做两次新鲜状态核验，最终 `{"status":"approved","revision":2}`、verified，生成 204 字节收据 Artifact。本轮观察到 35 条审计事件，随机 ID／调度审计数量可随运行变化。原始输出为 `test-results/demo.txt`。

### 7.2 默认策略的 v0.2 组合演示

`go run ./examples/v02` 的真实运行路径为：root 派生两个 isolated worker → 各执行四轮 fetch → 自动摘要 → 两个独立业务审批暂停 → root 请求整树暂停并确认非终态节点全部 Suspended → Close／SQLite 重开 → 检查并解除 RecoveryHold → 对原 root 显式 Continue → 分别批准原 child → 自动 join 完成。

| 本轮观察项 | 结果 |
| --- | --- |
| root／两个原 child | 均 completed，child／commit OperationID 不变 |
| committed compactions | 2 次，每 worker 1 次；各 2681 → 1309 estimated tokens |
| root 本地请求／工具 | 3 / 3 |
| 整树请求／工具 | 17 / 13，包含 2 个 summary 请求 |
| root 本地 known usage | 6338 input + 384 output = 6722 |
| 整树 known usage | 29278 input + 1216 output = 30494 |
| 根 token 上限／剩余预留／unknown | 1000000 / 0 / false |
| 业务副作用与执行 Attempt | 每 worker 各 1 次 |
| 审计事件 | 120 |

两个 worker 都等待审批时，实际业务文件为零；只批准 worker-a 后恰有一个效果，worker-b 仍 awaiting_approval。模型从当前 Messages 和 summary 标记决策，不以进程局部步数跳过工作；第四次主决策使用真实提交的 ContextView，保留 part_1／part_2。所有 Request／Reservation 均结算，逐 Run 本地计数之和等于根共享账户。

这是确定性 Model 实现、合成 JSON bytes/3 usage 的离线演示，不是真实供应商 token 计量、语义摘要质量或 kill/crash 测试，也不声称演示了 microcompaction。业务 ledger 的 O_EXCL／Sync 及本夹具一次效果不构成普遍 exactly-once 保证。随机临时目录和 ID 以 `test-results/demo-v02.txt` 为准；目录仅是本次 sandbox 现场，不是可移植交付依赖。

## 8. 未隐藏的失败与校准

最终成功前曾发生以下可复现问题，未将其混入最终“0 失败”统计：

- 示例初次 root 返回整个 WaitResult，使合成输出 usage 超过配置上限；已改为验证完整结果后只返回紧凑汇总。`examples/v02/run-initial.log` 保留初次失败。
- 初版默认只按 user 轮保护，孤立子代理的单个 pinned 简报令整个自主工具循环不可压。曾使用公开 ContextManager 扩展校准；随后修复内核的保守 settled-tool fallback，添加回归并移除示例策略。最终默认路径真实产生两个 committed compaction；`run-calibration.log` 仅作历史校准，不能替代最终证据。
- 一次完整预检查发现 `orchestrator.go` 未 gofmt，统一格式后重新执行。正式验收前的格式检查现由脚本强制运行。
- 首轮 race 中，嵌套单槽用例继承的 3 秒观察期限过短，且两轮包级 120 秒期限不够。隔离运行显示 race 下需要约 6 秒；将该用例的观察期限设为 15 秒后，连续三次耗时 6.30、6.08、5.83 秒并通过全部原断言，运行时预算／调度实现未为此放宽。两轮包级期限改为 300 秒，最终全库 race 两轮通过。首次超时堆栈和隔离复现保存在 `test-results/prior-failures/`，不是被宣称为已通过的旧批次。

race 下耗时和当前全量 State 复制／序列化成本值得后续优化。这不是实时性、吞吐或任意负载下必在 15 秒内完成的承诺。

## 9. 当前范围与未完成项

本次交付实现了两项主要能力及其共享内核：自动微缩／摘要投影、持久子 Run 树、权限交集、树预算、调度等待、独立审批、受控恢复和迁移备份。但不把 RFC 每项建议都说成已有保证：**跨下一 Run 自动复用上一 Run 的 summary 尚未提供**，下一 Run 仍从 Session canonical 建立状态；Artifact-only summary 缺少宿主加载时明确拒绝。监督证据可检查完整请求窗口，但没有自动分片／按需证据规划。

没有后台推测压缩、provider-native compaction、provider 超窗自动重试、distributed／detached／任意 DAG、自治长期团队、OS sandbox、恶意 Go 插件隔离、货币成本预算或生产存储性能承诺。上下文投影不删除规范历史，SQLite 全量 snapshot、请求快照、view 和审计仍会增长；状态字节限制不是磁盘或 RSS 的严格上限。

尚未完成真实供应商付费冒烟、真实 tokenizer 校准、长时间生产负载、外部安全审计、其他操作系统／文件系统或断电认证。取消不回滚，Unknown 不能当未执行，摘要不保证无损，Completed 不自动等于 verified。凭据、目录权限、加密、脱敏、孤儿清理、备份保留和业务对账由宿主负责。本报告不承诺“所有函数无错误”或普遍 exactly-once，也不将 SDK 标为生产就绪。

## 10. 原始证据索引

源码包包含以下可复核文件；相对路径从项目根目录计算：

| 文件 | 内容 |
| --- | --- |
| `test-results/environment.txt`、`modules.txt` | 最终批次环境、模块校验 |
| `test-results/unit.jsonl`、`test-list.txt` | 逐项测试事实与清单 |
| `test-results/summary.json` | 本报告数量和覆盖率的机器统计 |
| `test-results/race.txt`、`vet.txt` | 最终两轮 race 和静态检查 |
| `test-results/go1.23.txt`、`no-cgo.txt` | 最低版本及无 CGO 实测 |
| `test-results/coverage.out`、`coverage-functions.txt`、`coverage.txt` | 可重算的语句覆盖率依据 |
| `test-results/demo.txt`、`demo-v02.txt` | 本轮两个 executable 的实际输出 |
| `test-results/verify.log` | 最终完整命令流程输出 |
| `test-results/prior-failures/` | 首轮 race 超时、隔离复现及三次通过记录 |

实现与运维合同见 [IMPLEMENTATION.md](IMPLEMENTATION-v0.2.md)，使用入口见 [README.md](../../README.md)。历史 [v0.1 验证报告](../VALIDATION-v0.1.md) 单独保留，不代表当前 v0.2 的结果。
