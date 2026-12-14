# Go Agent Runtime SDK v0.5.0 验证报告

最终冻结版本通过 **363 个顶层测试／fuzz seed 组，含子项共 1102 个通过项，0 失败**。这些数量来自一次不使用缓存的 `unit.jsonl`，不重复累加 race 轮次或 fuzz 输入。普通父进程跳过两个受环境门控的 crash helper；相应故障场景仍由真实子进程测试执行。

验收环境为 2026-12-07，Ubuntu Linux / arm64，Go 1.27.3，6 CPU。实际最低工具链 Go 1.23.12、无 CGO、四个示例以及默认离线 CLI 全部通过。没有调用真实付费模型、推送 Git、发布线上服务或运行 Norma 代码。模块路径仍是源码交付用的暂定路径，不表示 GitHub 仓库已经发布。

## 最终命令和证据

在项目根目录复验：

```bash
RESULT_DIR=test-results/local-v05 bash scripts/verify.sh
```

本次最终证据目录为 `test-results/integration-v05-20261207/validation-final/`。脚本执行 `go mod verify`、全库不缓存测试、`go test -race ./... -count=2`、`go vet ./...`、合并覆盖率、实际 Go 1.23.12 全库测试及 `CGO_ENABLED=0` 全库测试，全部退出 0。对应证据为 `modules.txt`、`unit.jsonl`、`race.txt`、`vet.txt`、`coverage.out`、`go1.23.txt`、`no-cgo.txt` 与 `run.log`。

四个可运行示例为 demo、v02、unit、quickstart，日志分别为 `demo.txt`、`demo-v02.txt`、`demo-unit.txt`、`demo-quickstart.txt`。新增 CLI 的输出及显示／状态诊断分别在 `cli-offline.txt` 和 `cli-offline-diagnostics.txt`。全部是确定性离线夹具，不代表真实模型推理质量、供应商费用或真实摘要质量。

另做 shell 取消／超时／进程组退出专项 `-race -count=50`，通过。原始日志为 `development/shell-race-50.txt`。模块独立的协议测试、race、最低工具链、fuzz 和跨平台编译证据保存在 `module-evidence/`；它们是研发证据，最终合并结果仍以上面的 validation-final 为准。

## 新增模块守护的合同

### 模型协议

Anthropic 使用真实本地 HTTP SSE 服务器测试文本增量、native tool_use、严格工具历史配对、缓存相关累计 usage、缺失 usage、HTTP/流中错误、断流、取消、callback 错误、异常顺序、重复字段和各种畸形输入。未获得完整结束标记前不会发布可执行工具调用；失败保持 Complete=false、Calls=nil、Usage.Unknown=true，并保留已知用量。两个原生工具提案到两个真实 Gateway 结果，再到最终回答的 Engine 公共 API 循环通过。

既有 OpenAI 全部回归保留。新增 CLI HTTP 集成通过真实 OpenAI-compatible SSE 端点提出文件写入，确认实际模型名称而非虚构别名被传到服务端。供应商请求仍只有一次 HTTP attempt，不隐藏重试或重定向。没有通过 Sandbox Key 冒充真实供应商认证。

### 文件与命令工具

临时目录测试覆盖 read/list/glob/grep、路径穿越、内部／外部符号链接、真实 symlink 交换竞争、根目录替换后的 fd 锚定、FIFO 不阻塞、读取／输出／遍历限额、取消、CAS 冲突及并发单赢家。写入测试包含精确唯一 edit、重叠匹配拒绝、临时文件同步／关闭、rename 前后、父目录同步和 cleanup 故障注入，验证 known/Unknown 分类不混淆。

shell 默认不安装。显式开启后测试字面 argv、精确环境、cwd、输出边界、非零退出、超时和取消后的进程组退出，均使用本地安全夹具，不提供后台服务模式。真实 Engine 验证：无 Authorizer 时只读工具也被拒绝且不执行；写在批准前没有效果，批准后一次执行，重试原批准信号不重复执行；缺 CAS 参数在授权之前被原 schema 验证拒绝。

Linux 文件工具及本地 Skills 目录采用 fd/openat/O_NOFOLLOW；其他平台失败关闭。模块有 Darwin／Windows 交叉编译证据，但不能据此宣称在这些系统运行过完整 SDK，亦不表示文件工具在那里可用。Root、CAS、process group 都不是 OS 沙箱或对所有恶意并发进程的隔离证明。

### MCP stdio

使用实际编译的测试二进制作为真实 MCP 子进程，验证初始化、固定协议版本、分页发现、工具冻结、并发 ID 路由、结构化结果、业务错误、进程死亡、畸形帧、取消、晚响应、队列／输出限额与 Close 回收。不是用普通 HTTP 代替 stdio 测试。

真实 Engine 集成证明写审批前零调用，批准后恰一次；readOnlyHint 不能授予 ReadOnly，未声明 effect 默认 NonIdempotent；读取仍需授权，schema 和预算仍在原 Gateway 准入。派发后失败／取消可能已产生效果，保持 Unknown；本地不可查询的 Lookup 阻止即便只读调用也被自动重放。没有自动执行资源 URI。

父代理在组合阶段补了生成工具名不超过 64 字节的边界测试，超长名称明确拒绝，不有损改名。MCP 仅实现已声明的 2025-06-18 stdio tools 子集，不实现 Streamable HTTP、OAuth、资源、prompts 或可选 outputSchema 执行，不能当作完整 MCP SDK 验收。

### Skills 与便捷入口

SKILL.md 使用真正 YAML AST，测试名称／目录匹配、多行文本、Unicode、重复／未知字段、类型、alias／merge／多文档、深度／节点／字节上限、路径／符号链接、重名、激活顺序及防御复制。Catalog 不披露正文或工具提示，正文只由宿主显式选择提升为指令。allowed-tools 没有变成工具注册或权限。

Engine+Context 集成证明激活指令经过压缩仍保留，现有配置指纹覆盖正文；同 ID/version 的定义变更冲突；窗口和 token 总预算仍能在派发前阻断。恶意 allowed-tools 暗示不能触发工具执行。额外的 Skills 10 秒 fuzz 证据保留在模块日志中，不计入 1102 项统计。

kit 测试覆盖原会话历史、稳定输入去重、Scope 冲突、原 Handle/Boundary 的展示后批准、稳定信号重试、缺省拒绝和观察取消不影响执行。显式模型绑定不修改逻辑请求、只转发一次调用并保留错误；有界显示流关闭／积压不取消模型，不把半截流标为成功。CLI 组合测试验证批准写入、拒绝不写、审批超时不写、技能加文件读取以及 SQLite 会话关闭重开。

## 覆盖率与源码一致性

合并重复 coverage block 后，**SDK 语句覆盖率为 86.9%**，排除 examples、stress 和 cmd 宿主。新增包单独分组，不混进核心运行时。核心运行时为 85.2%；Anthropic 94.7%、MCP 88.1%、kit 96.1%、Skills 92.4%、toolkit 85.2%。CLI 自身为 81.6%，不计入 SDK；示例主要由独立命令运行，不把普通测试中的 0% 当作没有验收。

汇总为 `summary.json`，原始 profile 和函数明细为 `coverage.out`、`coverage-functions.txt`。测试数量和覆盖率都不等于正确性证明，也不能作为全面优于 Norma 的证据。

`source-before.json` 与 `source-check.json` 证明验收前后 148 个 Go／验证脚本／依赖文件一致。对编码前 v0.4 源码备份逐文件比对，35 个根内核生产 Go 文件完全不变，证据为 `module-evidence/core-provenance.json`。新增执行能力是可选包，不是另造内核。新增生产依赖为 yaml.v3 v3.0.1；原已有 x/sys 因文件工具直接使用而改为 direct，未升级其版本。SQLite schema 仍为 2。

## 发现并修正的问题

首次合并验收的不缓存测试通过，但全库 race 的 shell 取消测试在子进程退出后读取 `/proc/<pid>/stat` 时遇到 ESRCH。旧测试只把 ENOENT 当作进程已消失，因而误报失败。已修正为同时认可不存在／ESRCH／僵尸或死亡状态，并有界等待异步 SIGKILL 真正送达；可执行进程若仍存活仍然失败，没有删掉进程清理断言，也没有改 shell 的生产取消实现。

首轮完整日志保存在 `validation-initial/`，修正后先跑 50 轮专项 race，再重跑整套验证得到当前最终结果。模块内部初始调试日志也保留，不把研发失败混作最终结果，不覆盖为全绿。

## 未做的验证和能力

本轮没有重跑 v0.4 的 15 组长压力矩阵，因为未修改根内核或存储热路径；旧性能结论仍以 v0.4 报告及其工作负载为准，不能宣称 v0.5 速度进一步提升。完整 State、容量 JSON、历史 view 和 snapshot 增长成本仍在，长任务和并发边界仍需宿主容量规划。

没有真实付费供应商冒烟、真实 LLM 任务成功率／费用对照、摘要语义质量比较、生产常驻多租户认证、所有操作系统运行、物理断电认证或外部安全审计。未补齐多模态、完整 MCP、Responses API、动态技能运行服务和可篡改授权的通用生命周期 hook。Go 插件和部署配置仍是受信宿主代码；版本变更、凭据、工具根和远端实现须由宿主核对。没有普遍 exactly-once、取消回滚、无损摘要、永不超窗或永不出错保证。

原 v0.4 完整验证报告归档在 [history/VALIDATION-v0.4.md](history/VALIDATION-v0.4.md)，原发布 ZIP 没有被覆盖。v0.5 交付源码／证据 ZIP 配有逐文件 SHA256 清单、全包 SHA256 和独立的解压后测试收据。接入方式与完整子集边界见 [升级指南](UPGRADE-v0.5.md)。
