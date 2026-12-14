# v0.7 七项离线兼容回归

|负载|任务完成|预期安全暂停|负载预期满足|墙钟秒|采样峰值MiB|
|---|---|---|---|---:|---:|
|memory-c064|True|False|True|40.03|98.9|
|sqlite-c016|True|False|True|10.01|47.4|
|memory-tree-c008|True|False|True|20.02|82.6|
|context-memory-semantic-64|True|False|True|68.05|376.7|
|context-sqlite-semantic-40|True|False|True|118.05|295.9|
|context-default-limit8|False|True|True|1.00|0.4|
|context-memory-10min|True|False|True|605.29|356.1|

完成6/7，符合预期的安全暂停1，未完成采集0。

这是原负载参数兼容回归，不是本轮真实模型成功率，不把limit8暂停记为完成。所有结果保留原始退出码和未通过的完成检查。资源值是采样峰值，不是严格内存上限。

本轮与其他测试重叠，不作受控性能增速比较。第一轮冻结二进制与最终SQLite取消收尾修复的关系，见主验收报告。
