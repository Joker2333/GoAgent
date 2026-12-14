# SDK 高负载与长期上下文压缩测试

本目录是 v0.3.0 的补充测试工具，不是新发布版本。生产内核没有为压测而改动。正式结果见 `../test-results/stress-20261207/REPORT.md`；不要把执行器退出码 0 当成所有工作负载通过。

## 本轮结果

串行主矩阵 15 组，约 29.78 分钟：13 组正常完成且正确性检查通过，1 组默认 8 次摘要限制的预期安全暂停，1 组 SQLite 反复压缩超过 8 分钟目标时间。另有普通 root 单用户长工具循环的安全暂停复现，以及 SQLite 超时后的只读诊断。原始失败没有改成成功。

并发吞吐扩展较弱；反复压缩时，完整历史、请求、view 和压缩来源账本持续增长。十分钟持续任务完成 212 轮及 29 次摘要，但步骤变慢且累计分配／GC 成本很高。普通 root 的当前用户轮保护，以及取消后遗留内部 `wait_agents` InFlight，也需要后续处理。详细数字和口径以报告为准。

## 复跑完整矩阵

需要安装 Go 与 Python。工具不调用真实模型；Go 模块依赖通过现有 `go.mod` / `go.sum` 安装。绘图另需 matplotlib 和可用的中文字体。

```bash
# 从 SDK module 根目录执行；应为本轮可见的 6 核环境预留足够资源。
go build -o stress/concurrency/concurrency ./stress/concurrency
go build -o stress/context/context-stress ./stress/context

# 使用新目录；已有结果不会被执行器覆盖。
python3 scripts/make_stress_manifest.py test-results/stress-NEW
python3 -u scripts/run_stress_suite.py \
  test-results/stress-NEW/manifest.json test-results/stress-NEW
python3 scripts/analyze_stress.py test-results/stress-NEW
```

`make_stress_manifest.py` 按当前 checkout 路径生成命令。本轮保存的 `manifest.json` 刻意保留当时的绝对路径，供核对事实，不应直接复制到另一台机器执行。主矩阵串行运行，默认 8 GiB 外部 RSS 保护，不启动常驻服务；十分钟组每轮包含 2 秒推理 pacing，并非十分钟满速负载。

`run_stress_suite.py` 会记录每组命令、退出码、日志、每秒进程资源和外部超时／内存保护。每个 Go 工具保存自己的正确性结果及 CPU profile。主矩阵中默认次数上限组会非零退出；SQLite 组是否超时取决于硬件，应查看实际结果而不是预先写定成功。

## 四个入口

- `concurrency/`：同一 Engine/Store 下多 Session 阶梯并发，以及真实子 Agent spawn/wait。`-tasks` 是根任务总数，不是每 worker 的任务数。任务延迟不含压测器执行槽排队；吞吐含整组时间。
- `context/`：同一个自主 child Run 内持续大结果工具循环，真实 DefaultContextManager、DefaultCompressor、Artifact、模型派发与预算账本。`micro` 是微压缩优先并允许摘要 fallback。保留原始 receipt 文件，检测重放、原文改变、引用、工具组、窗口和预算问题。
- `rootcontext/`：普通 root 单用户长工具循环的边界复现。运行 `go run ./stress/rootcontext -out <新JSON路径>`；安全暂停复现会返回 0，但不是长期任务完成通过。
- `inspect/`：只读检查已停止 SQLite 压测数据库，不创建 Engine、不继续任务、不执行工具。运行 `go run ./stress/inspect -db <DB> -original <原压缩结果JSON> -out <新诊断JSON>`，核对关闭后稳定快照和已执行 payload。

最初 context smoke 曾误要求正常 join 后 `AgentLink.Closed=true`，已仅在 checker 中修正，后续正式矩阵验证通过。最初 concurrency tree smoke 漏配置父级读工具 grant，已只修复夹具授权；正式子树组通过。旧 smoke 原始失败与说明保留，不能用它们宣称生产代码有相同错误。

## 测量边界

结果是实际离线执行的测量，不是合成的性能数字；但确定性摘要不评估真实 LLM 的语义质量。启发式 token 估算不等于供应商 tokenizer。峰值 RSS、HeapAlloc 与累计 TotalAlloc 是不同指标；累计分配大不代表同一时刻占用相同内存。容量上限与压缩次数显式配置记录在每组 JSON 中。没有 24 小时浸泡、生产 SLA 或普遍 exactly-once 保证。
