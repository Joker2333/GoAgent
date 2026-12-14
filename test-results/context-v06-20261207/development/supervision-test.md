# v0.6 独立监督器 read_context 回归

已完成并冻结：2026-12-07 14:30（UTC+8）。工作区内仅新增 `/home/ubuntu/go-agent-sdk/context_read_supervision_v06_test.go`，未修改生产文件或已有测试。未发现需要生产改动的问题。

测试：`TestReadContextSupervisionV06IndependentModel`，包含 `allow`、`approve`、`deny-read` 三个子场景。复用 `contextReadV06Manager`、`contextTestCaps`、`contextTestPolicy` 及公共 NewEngine fixture；没有用 private reader 代替实际运行时执行。

## 真实调用链与断言

主模型通过真实 seed_context 工具生成 canonical 原文，ContextManager 安装隐藏原文的视图。主模型确认 projected messages 不含原文，并将自己收到的精确 view locator 放入 final JSON，作为明确提供给独立监督器的证据。独立的 SupervisorModel（`independent`，FinalSupervision）只收到一个 EvidenceBundle 消息；不从 store 或共享变量偷取 locator。

监督器每次请求均验证能发现合法 `read_context@1` schema，然后发起 index，从成功的 verification Checks 中解码索引及 provenance，再选择 tool Message 发起 read。最终从第二个 verification result 解码完整原始 Message，检查角色、原文、原始 tool call ID、UTF-8、EOF 和 SHA256 后才返回 pass。

AfterPrepared / AfterToolReturn fault hook 直接断言成功的 runtime read 从 Prepared、ReadOnly、RuntimeControl、purpose=verification 执行；ledger evidence 必须 Succeeded、Observed、无 Error/Unknown。所有读取均保留原 run GrantID、scope 和网关 policy revision，且验证结果不得写回主模型 canonical history。

- allow：两次工具读取、三次监督器调用，最终 Completed/verified；总计 5 次模型请求、3 次工具操作。
- approve：index 与 read 各自独立暂停在 ReasonApproval，审批前操作保持 Prepared、无结果数据、无提前执行；通过公共 Signal 分别批准，审批绑定各自 OperationID 与 Digest，最终继续到 Completed/verified。
- deny-read：index 正常到达监督器后 read 被网关拒绝，无 read 执行回执、没有第三次监督器调用，最终 Suspended/ReasonSupervisor，不能标为 verified。已有网关语义是在 prepare 时直接生成 Denied，而不是先生成 Prepared；测试对此作显式区分。

## 运行证据

```text
go test . -run '^TestReadContextSupervisionV06' -count=1 -timeout=45s -v
PASS
ok github.com/crawford/agent-runtime 0.055s

go test -race . -run '^TestReadContextSupervisionV06' -count=1 -timeout=60s -v
PASS
ok github.com/crawford/agent-runtime 1.426s
```

日志：
- `/home/ubuntu/sdk-v06/results/supervision-test.log`
- `/home/ubuntu/sdk-v06/results/supervision-race-test.log`

冻结文件共 203 行，SHA256：`fa60a321aeabe20deaf6d62268c401348a598ebdc8254af1722c173174584310`。

仅执行此边界定向测试，没有泛审、全库追赶或重新研究。测试依赖父代理已落地的 supervision.go runtime read-only whitelist 与 controller_operation.go Prepared runtime-read 回执支持。
