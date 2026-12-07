# v0.5 本轮补齐范围与协议依据

用户要求补齐对标 Norma 所缺的接入体验与标准能力。保持现有可信执行内核、唯一 Gateway、审批、预算、Unknown、canonical 和根/子同一 controller；本轮不重写内核，不加入跨会话记忆服务或分布式平台。

计划分为四个独立可选模块：adapters/anthropic（Messages text/tool-use SSE），adapters/mcp（stdio 2025-06-18 tools 客户端，作为普通 agent.Tool 接入），toolkit（根目录约束的文件工具与显式 opt-in shell），skills（SKILL.md 加载、目录与显式激活，不执行脚本、不通过元数据授权）。主代理负责 kit 便捷 Session/Run 接口、诊断/事件接入、真实可运行示例与 CLI、文档和统一验收。Go 最低版本1.23，不改现有root生产文件及Store schema，新增依赖仅必要可选模块使用。

改造前 v0.4 基线已保存在 baseline/source-v04.tar.gz，不含巨大历史压力结果和二进制；baseline/go-test.txt 全库不缓存通过。

## 已读取官方来源

- https://platform.claude.com/docs/en/build-with-claude/streaming
  - SSE message_start -> content blocks start/delta/stop -> one or more message_delta -> message_stop。
  - message_delta usage为累计快照。ping可穿插，流中error必须失败。成功不能由EOF或局部tool JSON推断。
  - 当前文档示例anthropic-version为2026-10-21；实现应明确支持的版本，不谎称全部最新功能（thinking/server tools等超出本轮范围）。
- https://modelcontextprotocol.io/specification/2025-06-18/basic/transports
  - stdio为子进程stdin/stdout UTF-8 JSON-RPC逐行消息；stdout不得混日志，stderr可记录。
  - HTTP是独立可选传输，本轮先stdio，不谎称完整MCP SDK。
- https://modelcontextprotocol.io/specification/2025-06-18/server/tools
  - initialize工具capability；tools/list有分页；tools/call content、structuredContent、isError；JSON-RPC错误与工具错误分开。
  - annotations是未受信数据，不能据此扩大权限。资源URI不能自动取回。
- https://agentskills.io/specification
  - SKILL.md为YAML frontmatter+Markdown。name 1-64，lowercase alnum/hyphen，无开头/末尾/连续hyphen，匹配目录；description 1-1024。
  - optional license、compatibility≤500、metadata string map、experimental allowed-tools。
  - 渐进披露：目录metadata -> 激活正文 ->按需资源。allowed-tools本SDK仅保留元数据，绝不当运行授权；正文仅宿主显式激活为可信配置，不自动执行脚本。

前次Norma核对main仍为d79faab3c2ae4dd27484f7f9934449edd3196bf5，SDK定位与现成功能见 https://github.com/Autumn-27/Norma 。只作为功能参考，不复制其实现、不开其服务、不宣称已全面超越。
