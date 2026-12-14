# Go Agent Runtime SDK v0.3.0 验证报告

v0.3.0 最终全套本地验收通过：**213 个顶层测试／fuzz seed 组、含子测试共 641 个通过项、0 失败**。全库 race 连续两轮、go vet、Go 1.23.12、关闭 CGO 和三个可运行示例均通过。SDK 排除示例的合并语句覆盖率为 **85.0%**。这些是本轮实测，不是复用 v0.2 的数字；641 包含测试组与子项，不是 641 个独立业务场景。

## 最终代码与运行环境

环境为 Ubuntu Linux / arm64、Go 1.27.3。最终完整验证从 UTC 2026-12-07 02:23:50 开始，最低工具链实际使用 `go1.23.12`。没有调用真实付费模型供应商，没有运行参考 Codex 或上传 Claude 样本的代码，也没有推送 Git 或触发远端 CI。

本次核心改动与新用例涉及 28 个 Go 文件；原有业务、SQLite、SSE、上下文、子树安全和真实进程故障测试保留。生产代码与最终用例在完整复验启动前已完成，之后仅整理文档、发布脚本和证据目录。

最终主命令：

```bash
RESULT_DIR=test-results/v03 bash scripts/verify.sh
```

脚本实际成功执行：gofmt 检查、`go mod verify`、不使用缓存的全库 `go test -count=1`、`go test -race ./... -count=2 -timeout=300s`、`go vet ./...`、合并覆盖率、Go 1.23.12 全库测试、`CGO_ENABLED=0` 全库测试，以及 demo、v02、unit 三个示例。原始输出为 `test-results/v03/verify.log`；每项命令及逐测试事实分别保存在同目录的对应文件。

重构前 v0.2 另在独立备份上运行 `go test ./... -count=1 -timeout=90s` 并通过，证据为 `v02-baseline-uncached.txt`。不使用这次并发运行的整库耗时作性能比较。

## 原版缺陷与修复回归

`unit_adversarial_test.go` 的 9 个 Engine 级测试组被原样加入独立 v0.2 对照副本执行：**原版 8 组失败、1 组通过；v0.3 全部通过**。对照副本没有添加修复，也没有修改保留的原始备份。旧版结果为 `test-results/v03/v02-adversarial.txt`，新版通过记录在最终 `unit.jsonl`。

实际复现与修复的路径包括：空 provider／策略输出误完成；NeedInput 掩盖非法 Calls 或 JSON；Calls 掩盖畸形 final JSON；监督未知字段或非法 kind 借只读检查变成 verified；actor 退出后暂停／取消漏结算孤立请求；外部结果提交失败后经暂停／继续越过未决动作；人工对账引入另一个 scope 的 Artifact。合法 NeedInput 优先、checks-only 监督请求，以及停止期间已返回的真实 usage 作为兼容对照保留。

`unit_kernel_test.go` 检查无副作用步骤规划、停止／Unknown／审批／观察／监督的顺序、缺失与外来账本失败关闭、读故障阻止新 I/O、单 I/O 所有权、陈旧 epoch 与重复完成、终态事务不能放过未决工作，以及插件修改传入请求不改变冻结账本。最终冻结请求的额外元数据仍需通过主／压缩模型窗口准入。空白 JSON `null` 不能变成空成功，明确结构化 `{}`、`[]`、`false`、`0` 保持合法。

`usability_test.go` 验证 typed 人工 API 的 scope、实际展示 Boundary、Pending/checkpoint、过期、并发稳定 ID 幂等、晚到旧批准不能批下一操作、错误 kind、RecoveryHold、不隐式 ACK、只读诊断和配置预检。构造器比原预检更早拒绝 typed-nil 模型、策略及可选插件，测试已按此更强契约调整。

`state_clone_test.go` 递归填充并检查 State 全部可达持久字段的值完整性、地址无 alias、双向突变、nil／非 nil 空集合和编码一致性；另覆盖共享 buffer 拆分、StepSnapshot.Checklist、回调逃逸、错误／取消／panic 回滚及并发隔离。ContextSnapshot 活插件保留原宿主接口身份，只隔离数据，不复制 mutex 或假装回滚插件副作用。

## 真实故障、race 与模糊测试

原真实子进程 `os.Exit(71)` 故障测试继续通过，覆盖 BeforePrepared、AfterPrepared、AfterInFlight、AfterToolReturn、BeforeResultCommit。树故障继续覆盖 spawn 已提交但 child 尚未启动、root Waiting + child 审批，以及 child 动作已返回但提交前崩溃造成 Unknown。检查原 Operation／幂等键、收据、预算、恢复及不重复副作用。

普通父进程的 `TestCrashHelper`、`TestTreeV02CrashHelper` 两个入口仍按环境门控 skip，实际由故障场景在子进程中启动。它们的 skip 不表示没有做崩溃验证；有限进程故障点也不是断电、数据库损坏或所有消息／压缩窗口的认证。

最终 `-race -count=2` 全部通过，无 race 报告：核心包 21.211 秒，真实进程集成包 68.263 秒。这是每包两轮的输出，不是串行总耗时。此前完整预验收也通过，单独保存在 `preliminary-full/`，不混入最终计数。

额外实际运行：

```bash
go test . -run '^$' -fuzz '^FuzzUnitDecisionContract$' -fuzztime=20s -parallel=2
```

初轮执行 277,752 次输入并通过；最终代码再次执行 **296,523 次输入**并通过，输出为 `test-results/v03/fuzz-final.txt`。这仅覆盖决策验收入口，不代表整个 SDK 状态空间或所有插件都经 fuzz。普通测试只运行种子，种子组已包含在 213／641 中，不能再把 fuzz 输入数加进单元通过项。

## 覆盖率与示例

最终合并语句覆盖率：核心运行时 **84.3%**，OpenAI **97.5%**，SQLite **84.8%**，Artifact **77.7%**；排除 examples 的 SDK 合计 **85.0%**。包括所有示例为 77.3%。独立 examples/unit 为 74.8%；demo/v02 没有普通 `_test.go`，通过脚本实际运行而不计入单元覆盖率。

覆盖率按跨包 profile 的重复 block 取最大执行计数后合并，不简单平均各包百分比。原始 profile、函数覆盖及机器统计为 `coverage.out`、`coverage-functions.txt`、`summary.json`。覆盖率不是正确性证明，防御性错误分支与部分宿主异常路径尚未达到 100%。

demo 继续验证查询、审批、SQLite 关闭重开、唯一业务效果和独立核验；v02 继续验证默认压缩策略、两个 worker、独立审批、整树暂停／恢复、join 与预算。unit 新示例用同一角色作为主子单元，演示 child NeedInput、绑定真实 Boundary 的 typed 恢复、原 ID 重试和只读诊断。三个示例都是确定性离线模型，不是 LLM 能力或真实供应商计费测试。

## 性能：微基准与端到端分开看

端到端比较使用同一份 `unit_benchmark_test.go`，只依赖 v0.2 已有接口，在原版对照副本与 v0.3 顺序运行。它包含 MemoryStore／Engine 建立、注册、执行、结算、最终状态读取和关闭；两边均等待相同 actor done 通知，排除 AwaitBoundary 轮询间隔。没有网络、真实模型、SQLite 或磁盘写入。

```bash
go test . -run '^$' -bench '^BenchmarkUnitRoundTrip$' \
  -benchmem -benchtime=1s -count=3
```

三轮中位数：直接 final 的完整往返由 **6.385 ms 降为 2.534 ms，约 2.52 倍**；分配由 1,497,873 降为 925,348 B/op，减少 38.2%。四轮工具观察再 final 由 **72.937 ms 降为 13.192 ms，约 5.53 倍**；分配由 15,427,136 降为 6,370,584 B/op，减少 58.7%。新实现包含本轮新增的请求身份与验收开销。

原始三轮数据为 `benchmark-v02.txt`、`benchmark-v03.txt`，Python 取中位数与比值的结果为 `benchmark-comparison.json`。这些是单机有限工作负载观测，不是并发吞吐 SLA，也不能说真实 LLM 任务一定提速 5.53 倍。

复制微基准在同一 binary 保留原 JSON roundtrip。三轮中位数：76,292 B State 从 1.046 ms 降为 0.0657 ms；1,854,601 B 从 22.046 ms 降为 0.9738 ms；14,022,739 B 从 162.946 ms 降为 7.3648 ms。大 State 的 MemoryStore.Update 从 326.085 ms 降为 13.9529 ms。输入、分配量、原始日志及限制见 [STATE-COPY-v0.3.md](STATE-COPY-v0.3.md) 与 `test-results/v03/clone/`。

复制仍为 O(全量 State)，Update 仍两次复制且持锁。SQLite 的全量 JSON 编解码、I/O 和 journal 重写没有被去掉，不应把复制微基准倍数用于预测数据库吞吐。

## 证据与源码包完整性

`test-results/v03/` 根目录的 unit/race/vet/coverage/Go1.23/no-CGO/demo/summary/verify 是最终全套证据。`preliminary-full/` 为最终容量和空值用例补齐前的完整预验收，`development/` 为局部通过记录。`prior-failures/` 保留初期缺 context 导入、校验函数尚未加入及复制／typed-nil 测试契约收敛等真实失败。没有以删除原断言或降低运行时安全约束使结果变绿。

源码 ZIP 使用 `scripts/package_release.py`，生成逐文件 MANIFEST.sha256 与整个 ZIP 的 SHA256，默认拒绝覆盖已有版本。交付时再独立解压、验证全部清单并实际运行 `go test ./... -count=1`。特定 ZIP 的解压验收收据单独输出为 `Go_Agent_Runtime_SDK_v0.3.0.release-validation.txt`，避免将包含 ZIP 哈希的收据放进 ZIP 自身形成循环依赖。v0.2 原包与重构前备份不覆盖。

## 未验证与宿主责任

尚无真实付费供应商冒烟、生产长跑／压测、物理断电或恶意数据库损坏认证、外部安全审计、分布式或非本地文件系统验证。Go 插件仍是可信宿主代码，需自管并发安全；scope/grant 不等于 OS 沙箱。

本版提高的是可验证执行边界的拒绝、费用结算、可观察和恢复能力，不提供永不出错、普遍 exactly-once、外部回滚、无损摘要或永不超窗保证。后续业务可复用这个有回归守护的加固单元，但新增模型 adapter、工具、授权政策和运行环境仍需专项验收。详细接入见 [单元架构](UNIT-ARCHITECTURE-v0.3.md)，原 v0.2 验证保存在 [history](history/VALIDATION-v0.2.md)。
