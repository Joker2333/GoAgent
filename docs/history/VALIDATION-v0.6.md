# Go Agent Runtime SDK v0.6.0 验证报告

v0.6已补齐够用即停的压缩选择、可拒绝的摘要质量门、当前run受授权的原文索引／分段回读、限代canonical重建及tokenizer信任声明。最终冻结源码通过426个顶层测试／示例／fuzz seed组，含子项共1281项、0失败；原15组压力矩阵得到14组完成、1组预期安全暂停。另以真实模型完成20个公开人工摘要场景，全部通过源码质量门，62项显式关键事实均逐字保留。

这次主要补强防止过度压缩的机制，不是全面性能优化。相比前版同参数实测，压缩路径的运行时间、状态体积和分配量有所增加。没有同条件Norma对跑，不据此宣称全面领先或一般无损。

## 冻结源码的全库验收

环境为2026-12-07，Ubuntu Linux / arm64、Go 1.27.3、6 CPU。实际执行最低工具链Go 1.23.12，而不只是修改go.mod。命令为：

```bash
RESULT_DIR=test-results/context-v06-20261207/validation-final bash scripts/verify.sh
```

模块校验、不缓存全库普通测试、全库 `-race -count=2`、`go vet`、覆盖率、Go 1.23.12全库测试、`CGO_ENABLED=0` 全库测试、四个可运行示例和默认离线CLI均退出0。两个父进程crash helper按既有环境门控跳过，对应真实子进程故障场景仍由集成测试执行。没有把race轮次或fuzz输入重复累加到1281项，也没有把本次seed测试说成新增的长时fuzz。

SDK语句覆盖率87.5%，核心运行时86.2%；SDK口径排除examples、stress、cmd宿主，合并重复coverage block。可选包分组保留，没有把kit/skills/toolkit合成核心。原始证据是 `validation-final/unit.jsonl`、`race.txt`、`vet.txt`、`coverage.out`、`go1.23.txt`、`no-cgo.txt`、示例／CLI日志和 `summary.json`，路径均在 `test-results/context-v06-20261207/` 内。

`source-provenance.json` 与 `source-provenance-check.json` 证明验收和完整压力期间167个Go／依赖／验证脚本文件不变。实际压力二进制独立构建至 `/home/ubuntu/sdk-v06/bin/`，路径、SHA256和Go build info在 `actual-binaries.json`；旧执行文件移到外部保留，源码包不混入可被误运行的旧压力二进制。重新跑压力需先在自己的目录编译，不能照抄原机器绝对路径。

## 新增回归覆盖的执行合同

规划回归验证完整旧组的最小乐观前缀，显式batch1/2和默认8，pins、近期后缀与所有工具siblings保留；micro每步一个body并基于真实manifest重新计量，非缩减不安装。一个可控fixture中10个合格body只需写7个便达到目标，随后不再归档。RequiredFacts会阻止丢失关键文本的micro预览，semantic读取canonical，而不是把预览当原文。

质量回归验证短但JSON／引用合法的摘要拒绝，数值、否定或来源错误拒绝，references不能冒充可见事实，逐ID覆盖和复合引用归属正确；默认零值16 rune／4代，旧summary generation=0按1；canonical重建防伪、超容量阻断、无新来源不重复重压。真实Engine中的质量拒绝不派发下一main、不安装坏view，但实际请求／usage／预算仍只结算一次。宿主validator拒绝、panic、防御复制和context协作取消均有覆盖，不能据此声称可强占恶意阻塞插件。

回读回归通过真实NewEngine和SQLite公共路径：index分页、总JSON字节限额、完整Message JSON/SHA256、UTF-8切断后base64、准确offset/eof；旧view、错误revision、同scope跨run和未覆盖suffix拒绝；授权、逐次审批、撤权、停止与预算仍有效。SQLite审批暂停后关闭重开再批准，原文读取与摘要代数恢复均不重复收费。独立SupervisorModel真实完成index→read→verification，allow、两次独立批准和拒绝read均经过原Gateway；拒绝不得被标verified。fork不继承parent隐藏原文locator。

这些定向日志和模块交接保存在 `development/quality-agent*`、`plan-*`、`read-agent*`、`supervision-*`。全库最终结果优先于研发阶段的定向结果。

## 原15组负载复跑

`matrix/generated-original-manifest.json` 来自原 `make_stress_manifest.py`。实际执行仅把binary路径换为本轮独立构建目录，所有负载flags、timeout与RSS保护值保持不变，逐组验证在 `matrix/parameter-parity.json`。所有案例串行执行、保留相同CPU profile采样，未让真实模型评估与压力矩阵竞争资源。每组是单次本地离线负载，不是生产SLA或统计显著性检验。

Memory并发阶梯1/8/32/64，四组每组64任务均完成；最高配置64时吞吐约2.06任务/秒。SQLite并发1/8/16，三组每组16任务均完成；配置16时约1.89任务/秒。32路IO等待与8个root各4个child的树负载也完成。单一共享Engine／Store不具备线性扩展证据，两个Store的任务数不同，不做跨Store容量排名。

Memory semantic 64轮完成，63次摘要提交、0摘要失败、128个payload工具操作；child耗时67.35秒。Memory micro+semantic fallback 64轮完成，126个artifact、63次摘要、0摘要失败，耗时110.50秒。这不是纯micro路径，不能把所有缩减归因于归档。SQLite semantic 40轮完成，39次摘要、0摘要失败，耗时112.92秒，关闭重开后的State一致。disabled 64轮也完成，但不实施同样的模型窗口准入，只是本地成本对照。

最后一组是同一连续child Run，不用重启短任务拼接时长：child运行604.83秒，整个进程606.30秒，完成230轮、45次摘要、0摘要失败，parent wait_all/join真实观察并完成。成功场景验证canonical正文不变、工具结果完整、近期原文保留、summary不写入canonical、来源／窗口／本地与祖先预算以及请求结算正确；成功结束没有Unknown操作和未结算请求。

默认摘要上限8的案例原始退出码为1、`pass=false`，不可改写成任务完成。它完成10个payload轮并提交8份摘要后，child停在Suspended/context_blocked，原因是 `summary request limit reached (cycle/run)`；parent仍等待，因此完成与join断言不满足，快照里也保留了当时在途的父级join。这是预设安全边界，不是第15个成功任务，更不是把原始错误隐藏后声称全绿。

完整原始数据是 `matrix/*/result.json`、`execution.json`、`stdout.log`、`resources.jsonl`、`cpu.pprof` 和保留的fixture收据／SQLite／artifact目录。`analysis.json`、`summary.csv` 汇总全部15组，不丢弃非零退出。历史 `compare_stress.py` 的图例固定标v0.3，不适用于本次v0.4基线，因此本次另用 `development/plot_v06_comparison.py` 生成正确标签的 `v04-v06-comparison.png`；数值对照仍来自同一JSON。

![并发阶梯与真实吞吐](../test-results/context-v06-20261207/matrix/concurrency.png)

## 缩减口径与保真保护的成本

按每个已提交semantic记录，计算同一完整主请求投影 `1 − Σafter/Σbefore`，Memory 64轮的估算输入缩减为41.64%，SQLite 40轮为41.61%，十分钟组为47.84%。这是默认JSON bytes/3 heuristic计数，不是实际计费token、质量评分、所有历史的总体压缩率或实际费用节省。恢复提示与新工具schema计入开销，不为了提高数字省略恢复入口。

micro组的同一指标仅是已经micro投影后的后续semantic步骤的增量缩减，约13.67%，不是micro整体压缩率，因此不能与上面的semantic数字或旧版另一口径直接排名。原压力简化的compactMetric没有保存generation/rebuild标志，不能把字段缺失误报为0次重建；世代提交、限代重建与SQLite恢复由专门回归证明。

相同参数的v0.4实测基线中，Memory semantic 64轮耗时59.54秒，本轮67.35秒，增加13.11%；最终State从43.29增至51.66 MiB，增加19.34%。micro+fallback从79.50增至110.50秒，增加38.99%；SQLite semantic 40轮从96.62增至112.92秒，增加16.87%。未重复多轮排除系统噪声，不能把百分比推广成普遍定律，但它们足以说明本轮并非更快或更省内存的版本。

长期组最终完整State为44.78 MiB，而canonical历史只有约0.54 MiB；外部一秒采样的进程高水位RSS约356.50 MiB，内部采样RSS峰约300.41 MiB，采样口径不同，不能混用。累计分配约206.03 GiB是整个运行反复分配的总量，不是同时驻留206 GiB。末段主模型入口间隔均值为初段的1.58倍，包含每轮模拟2秒延迟；状态、容量JSON、snapshot和canonical重建成本仍存在，没有被上下文投影解决。与旧版同为十分钟的244轮相比本轮230轮，也不能据稳定完成就说吞吐提升。

![v0.4与v0.6同负载的成本](../test-results/context-v06-20261207/matrix/v04-v06-comparison.png)

![连续任务的上下文与完整State增长](../test-results/context-v06-20261207/matrix/context-longrun.png)

## 真实模型的有限摘要质量验证

使用本任务实时目录中的 `gpt-6.1-sol`，通过Sandbox提供的OpenAI-compatible端点；`reasoning.effort=low`、`max_completion_tokens=900`，不发temperature/top_p。链路直接调用仓库 `DefaultCompressor.BuildRequest` → 真实非流HTTP → `ParseResponse` → `ValidateContextSummary`，不是手写替代摘要器，也不是用LLM judge给自己评分。它不等于完整Engine真实业务任务成功率，亦不是官方供应商两个流式适配器的认证。

数据为20个人工公开非生产场景，共62项显式host exact facts；包含数值／单位、否定／条件、路径、失败原因、未决事项、收据不等于授权以及尝试不等于确认。策略开启逐来源覆盖，最少24 rune、最多3代。q20只看到q19实际通过质量门的生成摘要和新增消息，不重新发送被覆盖原文；但exact facts仍作为显式保留要求，所以这不是无提示纯记忆实验。

修复后的单次完整批次：20次模型响应、20/20解析和质量门通过、62/62逐字事实匹配，q19→q20第二代也通过。20份usage全部可用，合计9542输入token、2442输出token；端到端中位延迟1743.06ms，最大2357.09ms。这些是服务返回usage，与压力工具的synthetic usage和bytes/3估计分开，不拿估计补造真实费用。

首次批次不能省略：19次连接尝试全部未获得HTTP响应，q20依赖跳过，usage未知，不能当零费用，也不能当模型保真失败。定位是Go克隆Transport禁用HTTP2 handler后仍可能协商HTTP2，导致HTTP1解析器读到HTTP2帧；评估器现显式限制ALPN为HTTP1.1，保留证书校验，新增本地TLS回归。第一次TLS测试还曾对合法无ALPN回退断言过严，修正后通过，未触发那一轮在线调用。之后才执行新的完整20案批次，没有逐案隐藏重试或换模型。两个批次累计39次HTTP派发尝试、20份模型响应，所有失败均保留。

原始成功批次为 `development/quality-eval-gpt-6.1-sol-v2.json`，首次失败为同目录 `quality-eval-gpt-6.1-sol.json`；`quality-summary.json` 汇总。记录包含完整SDK输入、实际模型输出、provider envelope、usage、finish reason、延迟、facts和每步校验结果。另有离线人工golden 20/20与242项正反检查，只证明质量门能拒绝已知遗漏／伪造，不能冒充真实模型质量。

逐字事实保留仍可能包含错误语境或附近矛盾，不能证明通用语义等价、未声明事实全保留或生产任务成功率。需要领域宿主validator及目标任务样本进一步验收；不通过更高压缩率来掩盖这类不确定性。

## 保留失败与交付边界

修改前v0.5全库基线通过。第一次整合失败涉及旧投影断言、精确nil/空slice复制及Prepared只读回读回执；修复后全库通过。首次离线12轮smoke还暴露同coverage重复重建产生无效摘要请求（真实provider下可能计费），以及旧checker不认识恢复提示；修复后新路径12轮smoke有11次摘要、0失败，原失败未覆盖。研发日志均在 `development/`，旧v0.5验证报告归档至 `docs/history/VALIDATION-v0.5.md`。

所有新增读取继续走原授权／审批／预算入口，不提供跨run或跨会话任意历史。SQLite schema仍为2，无新生产依赖；配置、身份和容量可能变化，按 [升级指南](UPGRADE-v0.6.md) 备份并在副本验证，不承诺活动任务透明跨版本续跑。默认估算器仍是heuristic，protocol声明依赖可信宿主的完整wire tokenizer；同步validator不能强占不合作Go代码。

未实现记录级权威Store、snapshot/blob去重、跨会话记忆、平台级编排、分布式执行、OS沙箱、普遍exactly-once或取消回滚。本次没有Norma同条件失败率／性能／保真对跑，也没有断电认证、外部安全审计或生产负载保证。逐文件和全包SHA256及解压后测试另行提供；旧发布ZIP不覆盖。
