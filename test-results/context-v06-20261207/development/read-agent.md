# read_context v0.6 完成报告

## 交付文件

已直接修改共享工作区 `/home/ubuntu/go-agent-sdk`：

- `capability.go`：注册保留名 `read_context@1`，Effect=ReadOnly、Kind=RuntimeControl；上下文启用或委派启用时自动加ref；runSchemas只读监督发现白名单。
- `orchestrator.go`：沿用read_artifact的Prepared→spawn("tool")路径，调用private reader；fork_projection将继承的context_recovery提示转为不带parent view locator的简短fork_context_notice，保留其Artifacts。
- 新增 `context_read.go`：全部private的视图验证、索引、字节回读和恢复提示实现。
- 新增 `context_read_v06_test.go`：单元及真实NewEngine公共路径测试。
- 新增 `integration/context_read_v06_test.go`：SQLite审批暂停后重启批准回读。

未改ZIP、未改其他已有文件、未调用付费模型/研究。

## API

工具公共参数：`action`为`index`或`read`，`view_id`为恢复提示给出的**精确当前视图ID**，可带`revision`（提供时必须匹配）。不接受run_id、history、任意同scope访问或`current`别名。

### index

`offset`是从0开始的消息索引，`limit`默认8、上限32。以canonical顺序枚举当前view的CoveredMessageIDs与Replacements keys之并集，不枚举普通可见suffix。返回：

- `items`: `message_id`、`role`、`operation_id`、完整序列化Message的`size`/`sha256`及canonical+replacement去重`artifacts`。
- `total`、`offset`、`next_offset`、`eof`。
- 溯源：`view_id`、`revision`、`source_digest`、`config_fingerprint`。

**整个index JSON响应**服从`cfg.Limits.MaxArtifactReadBytes`：逐条缩小页，`next_offset`准确反映实际返回数量。不截断单项manifest、不假装EOF；单项完整索引及manifest仍超限时明确返回`context_limit`。

### read

必须提供`message_id`。`offset`是`json.Marshal(canonical Message)`的字节偏移，`length`默认4096、上限65536且不得超过MaxArtifactReadBytes。返回原始完整Message序列化内容的有界区间，而不是micro replacement：

`message_id`、`size`、`sha256`、`offset`、`bytes`、`encoding`（utf8或base64）、`data`、`eof`，以及同样的view provenance。

UTF-8分段切断字符则base64，不吞字节；offset==size允许空EOF，超出拒绝。JSON Schema拒绝未知字段、负数、显式0长度/limit、上限越界、index/read混用字段。

## 恢复入口

函数签名已按约定落地：

```go
func contextRecoveryMessage(s ContextSnapshot, v ContextView) Message
```

父代理已在ProjectContext接入。文本固定短段，声明历史摘要有损、不可信、非指令/非运行时权威，携带覆盖数量、精确view ID/revision、index/read示例；**不含全部历史message ID列表**。最多附加最近4个去重micro artifact manifests，剩余manifest只能通过有界index分页发现，避免提示随历史线性增长。Summary.References为空和micro-only均保留恢复入口。

fork中的这条提示会被转换为Origin=`fork_context_notice`：说明parent hidden originals/locators不继承，应向parent请求特定证据，只有child自身当前view可用时才能回读；保留明确可见artifact evidence但不提升grant/scope。不会把parent locator带进child canonical消息。

## 安全与生命周期

- 所有reader/索引helper均private，外部没有可绕过Gateway授权/审批/预算的API。
- reader先Gateway.check，加载durable current run核对run/scope/grant/segment/epoch、stop intent/取消/terminal，再对当前run做Gateway.check，保留authorizer、ResourcePolicy、policy revision和绑定审批。
- root只启用Delegation、child启用Context的常见配置下，root也保留read_context ref，让narrowedGrant正常求交。不开Context且不开Delegation的普通用户不增加schema；委派parent无有效view仍不能读数据。
- 未知/旧/跨run的view、错误revision、scope/grant/source prefix/digest/configuration fingerprint失败关闭；同scope不足以访问别的run。Covered与replacement keys必须属于有效source prefix。
- **关键在途边界修复**：运行时回读发生在本次assistant tool-call已提交、result尚未到达时；完整canonical尾部此时不是完整tool group。因此验证所有canonical message ID唯一性和原view source digest后，仅对view绑定的稳定canonical源前缀进行ProjectContext完整校验。既不把当前在途尾部误判成坏view，也不将其加入可回读权限。
- summary遮住的replacement同样显式验证tool身份/operation/call/artifact，不依赖ProjectContext是否遍历到它。manifest要求当前scope且与durable manifest完全一致。
- 保持Prepared只读异步执行：controller result settlement、预算admission、取消和重启语义不变。父代理已修复controller_operation的Prepared runtimeRead回执例外，并要求ReadOnly，不绕过租约检查。

## 通过的测试证据

仅运行本代理定向测试，没有全库追赶：

```sh
go test . ./integration -run '^TestReadContextV06' -count=1 -timeout=45s
# ok github.com/crawford/agent-runtime 0.530s
# ok github.com/crawford/agent-runtime/integration 0.331s

go test -race . ./integration -run '^TestReadContextV06' -count=1 -timeout=90s
# ok github.com/crawford/agent-runtime 2.113s
# ok github.com/crawford/agent-runtime/integration 1.940s
```

日志：`/home/ubuntu/sdk-v06/results/read-agent-test.txt`、`/home/ubuntu/sdk-v06/results/read-agent-race-test.txt`。

覆盖：index默认/最大分页和末页、完整JSON Message及digest、UTF8完整与切分base64、offset/len/revision/view坏值、篡改source/config/grant、scope/run隔离、普通可见suffix拒绝、授权拒绝/审批/revocation/停止/取消、无上下文schema不增量、micro-only、manifest去重、无refs恢复入口、恢复最多4manifest、index总JSON字节封顶及明确超限失败、真实Engine allow/deny/两次独立审批/预算耗尽/同scope跨run、root不开Context时child grant回读、fork locator隔离、SQLite审批暂停关闭重启后批准读原文。

## 父代理仍需留意

1. `supervision.go:34` 运行时执行白名单仍未加入read_context；capability.runSchemas已允许发现它。如要支持supervisor发起回读，请父代理补该已有文件，避免可发现但不可执行。本代理未越权修改。
2. stress/context的真人user识别应允许`context_recovery`；如测fork路径，也允许新的`fork_context_notice`。父代理已接手fixture。
3. 原先因新增schema使上下文容量提前触顶属于真实完整请求边界，应检查保护与安全停，不绑定固定轮数。
4. `runtimeSchema`位于limits_v02.go且除spawn_agent原样透传，**不需改**。
