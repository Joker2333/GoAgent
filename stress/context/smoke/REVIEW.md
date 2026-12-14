# 三组一次性 smoke 审计说明

执行命令使用同一个已编译二进制，仅各一次：

```text
-mode semantic -store memory -turns 16 -payload-bytes 4096 -window 7000 -keep-recent 1 -duration 100ms -step-delay 0 -timeout 30s
-mode micro    -store memory -turns 24 -payload-bytes 4096 -window 7000 -keep-recent 1 -duration 100ms -step-delay 0 -timeout 30s
-mode semantic -store sqlite -turns 12 -payload-bytes 4096 -window 7000 -keep-recent 1 -duration 100ms -step-delay 0 -timeout 30s
```

报告和 stdout/stderr 分别在同名 `.json` / `.log` 文件，账本、artifact、SQLite 在报告中的 `retained_data_directory`。未运行 full stress。

三组原始退出码均为 1，原始 `pass=false` **没有被改写**。每组唯一错误原文为：

```text
child_completed_parent_joined: root=completed/ child=completed/ link_closed=false
```

这是工具初版自己的错误断言，不是 SDK 未完成子任务。源代码 `orchestrator.go` 中 `wait_agents` 分支只持久 wait/返回 ChildResult；`Closed=true` 仅由 `close_agent` 分支设置。正常完成的 child 不需要被显式 cancel/close。初版在此错误后仍继续验证真实 WaitResult、root 最终 joined ID 和 parent 曾处于 Waiting；没有对应第二项错误，其他 12 类检查全为 true。

当前 `verify.go` 已删除“正常 join 必须 Closed”的要求，但继续要求两方 Completed、一个真实已完成 child 的 WaitResult、root 最终 joined ID 和实际 parent Waiting。修正后只重新编译，没有额外启动 Run，所以这里不把旧报告宣称成新二进制的通过结果。

| 指标 | semantic-memory | micro-memory | semantic-sqlite |
| --- | ---: | ---: | ---: |
| 实际 child 完整轮数 | 16 | 24 | 12 |
| payload 精确操作数 | 32 | 48 | 24 |
| 已派发/已结算请求 | 35 | 50 | 27 |
| main 请求 | 20 | 28 | 16 |
| compact committed / attempts / failed | 15 / 15 / 0 | 22 / 22 / 0 | 11 / 11 / 0 |
| unknown operations / unsettled requests | 0 / 0 | 0 / 0 | 0 / 0 |
| 已注册 artifact | 0 | 46 | 0 |
| 完整 State JSON bytes | 3,927,564 | 6,914,860 | 2,484,257 |
| canonical run history JSON bytes | 145,047 | 216,393 | 109,377 |
| child main 最大估算 input tokens | 3,686 | 4,397 | 3,686 |
| wall time | 3.76 s | 13.10 s | 26.71 s |

SQLite `state_sha256` 与关闭重开后的 `reopened_state_sha256` 均为：

```text
567959170a111f4eaf5847be474086cd581d54c99ad9b408be16a7baad1a771c
```

`sqlite_reopen_equal=true`。memory 的该字段 false 只是未使用 SQLite，不是尝试重开失败。

micro 组原始工具版本对所有历史 view 的重复 manifest 都读取，因此 `verified_artifact_reads=1102`，不是 1102 个不同 artifact；不同 artifact 46。账本与 artifact 原文完整性都通过。

这些仅是短 smoke 证据。无法据此推断 10 分钟持续性、稳定 heap、真实模型摘要质量或 runtime 无限可扩展。投影窗口下降，但 canonical、requests、compaction source snapshots 持续累积，尤其 Snapshot.Messages/Request 全历史副本会放大 State；这是保留/序列化数据增长而非自动等同于内存泄漏。
