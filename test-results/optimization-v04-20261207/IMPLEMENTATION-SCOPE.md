# v0.4 本轮实现边界

用户于2026-12-07明确：SDK应是最小Agent单元，用来支撑完整系统，不要把宏观架构都塞进SDK。

本轮只改已有执行单元的内部路径：事件驱动本地调度、按segment观察、内部wait生命周期、root安全压缩候选策略、SQLite解码与增量投影。维持五对象、同一controller/Gateway、预算/审批/Unknown恢复、canonical不删。基线源码已备份，基线全库不缓存测试通过。

不引入跨会话记忆服务、wiki/dreaming、planner/generator/evaluator框架、分布式调度/容器平台、持久消息中间件，也不捆绑Anthropic专属API。已有子Agent原语保留，不扩展宏观编排。

本轮优先交付可独立验证的小改动。完整typed事务、精确增量容量账、记录级权威Store、blob来源去重和schema迁移，若未实施将明确列为下一阶段，不能把当前快照格式的过渡优化说成已经全部增量化。
