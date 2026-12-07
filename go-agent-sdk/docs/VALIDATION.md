# Go Agent Runtime SDK v0.7.0 验证报告

最终源码全库：462个顶层组，含子项1456通过、0失败；SDK覆盖率87.4%，核心86.0%，含宿主全仓69.9%。七项兼容压力为6完成＋1预期安全暂停；最终真实任务补测2/3端到端完成。第一轮真实任务0/3亦完整保留。

## 命令与原始证据

环境：2026-12-07，Ubuntu Linux/arm64，Go1.27.3，最低Go1.23.12实际全库执行。

```bash
RESULT_DIR=test-results/v07-20261207/validation-final bash scripts/verify.sh
```

不缓存普通全库测试、race×2、vet、覆盖率、最低Go、无CGO、四个示例和离线CLI均退出0。两个父进程crash helper跳过；真实子进程故障由父集成测试启动，不将跳过说成未执行所有崩溃验证，也不将fuzz seed计为长时fuzz。最终汇总见 [summary.json](../test-results/v07-20261207/validation-final/summary.json)，同目录保留每条命令日志及完整coverage.out。

新增回归覆盖：整批拒绝零副作用/有界计费重规划；回执违约真实效果保留；length结算和断流Unknown；UTF-8/SHA字节分页/JSON原值/检索续扫；监督历史前缀变更/隔离/授权审批/预算/重新final；受保护下限和fit内低收益；SIGKILL恢复Unknown零重放；SQLite真实驱动同步取消回滚。

首轮coverage命令中的SQLite失败未删除，归档见 [SQLite结论与修复报告](../test-results/v07-20261207/sqlite-cancellation/结论与修复报告.md)。最终源码重新运行完整verify而不是仅重跑该失败测试。源码与原输入冻结清单在test-results/v07-20261207；文档更新不改变冻结的运行源码。

## 压力矩阵

|负载|真实结局|轮次 / 摘要|墙钟秒|采样峰值MiB|
|---|---|---:|---:|---:|
|memory-c064|完成|64任务 / —|40.03|98.9|
|sqlite-c016|完成|16任务 / —|10.01|47.4|
|memory-tree-c008|完成|8任务 / —|20.02|82.6|
|context-memory-semantic-64|完成|64 / 63|68.05|376.7|
|context-sqlite-semantic-40|完成|40 / 39|118.05|295.9|
|context-default-limit8|预期安全暂停（非完成）|10 / 8|1.00|0.4|
|context-memory-10min|完成|230 / 45|605.29|356.1|

完整汇总见 [matrix/REPORT.md](../test-results/v07-20261207/matrix/REPORT.md) 与 [analysis.json](../test-results/v07-20261207/matrix/analysis.json)。limit8仍退出1、pass=false、child暂停、parent等待，不冒充完成。十分钟同一连续树230轮/45摘要，是离线确定性夹具而非真实模型质量。State和账本仍增长，资源值是采样峰值；本轮任务重叠，不作受控加速比较。

七项对应第一冻结源码；SQLite取消修复后的最终源码额外复跑sqlite-c016与context-sqlite-semantic-40，两者完成，证据在sqlite-after-fix。两轮实际binary SHA/build info与首次源码快照保留，不能混称同一个二进制。

## 真实任务

第一轮Demo v3：

|任务|SDK状态 / 监督|独立验收|模型 / 工具|耗时秒|端到端完成|
|---|---|---:|---:|---:|---|
|log-summary|suspended / unverified|8/8|30 / 23|65.527|否|
|parser-fix|suspended / unverified|17/18|25 / 10|75.422|否|
|sdk-audit|suspended / unverified|6/57|42 / 17|123.641|否|

唯一针对性补测Demo v3.1：

|任务|SDK状态 / 监督|独立验收|模型 / 工具|耗时秒|端到端完成|
|---|---|---:|---:|---:|---|
|log-summary|completed / verified|8/8|17 / 9|46.809|是|
|parser-fix|completed / verified|18/18|21 / 11|62.362|是|
|sdk-audit|suspended / unverified|6/57|55 / 22|181.741|否|

目标、schema、六份audit原文、oracle与模型/工具/token/时间/窗口预算不变。v3.1明确修正重复监督提示和历史小页指导，并将压缩触发/目标70/50调整为80/65；不以补测覆盖第一轮。audit仅6份输入SHA正确绝不计为完成。完整新报告和匹配Demo证据单独交付；旧v0.6原始20案摘要数据只是历史证据，不算本轮新增模型质量成绩。

## 边界和历史

当前功能/API与使用限制见 [UPGRADE-v0.7.md](UPGRADE-v0.7.md)。默认启发式估算、未实现跨episode外部文件缓存、canonical/State增长、OS隔离及一般exactly-once边界均不改变。没有Norma同任务对照、断电认证或生产SLA承诺。

旧报告完整保存在 [history/VALIDATION-v0.6.md](history/VALIDATION-v0.6.md)；旧包不覆盖。外部报告与打包验收以随包核对记录为准，不把旧版本数字当作v0.7结果。
