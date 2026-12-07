#!/usr/bin/env python3
"""Render reports from completed immutable evidence; never performs model calls."""
from pathlib import Path
import json

H = Path('/home/ubuntu')
S = H / 'go-agent-sdk'
D = H / 'agent-sdk-real-demo'
W = H / 'sdk-v07'
T = S / 'test-results/v07-20261207'


def load(p):
    return json.loads(p.read_text())


def task_rows(base):
    rows = []
    for name in ['log-summary', 'parser-fix', 'sdk-audit']:
        rep = load(D / 'runs' / base / (name + '-journal/report.json'))
        val = load(D / 'runs' / base / (name + '-validation.json'))
        state = load(D / 'runs' / base / (name + '-journal/state.json'))
        run = state['runs'][rep['run_id']]
        ok = (rep['state'] == 'completed' and rep['verification'] == 'verified'
              and val['pass'] and all(val['checks'].values())
              and (name != 'sdk-audit' or len(val['checks']) == 57))
        rows.append({'task': name, 'report': rep, 'validation': val, 'run': run, 'ok': ok})
    return rows


def table(rows):
    a = ['|任务|SDK状态 / 监督|独立验收|模型 / 工具|耗时秒|端到端完成|', '|---|---|---:|---:|---:|---|']
    for x in rows:
        r, v = x['report'], x['validation']
        a.append(f"|{x['task']}|{r['state']} / {r['verification']}|{sum(v['checks'].values())}/{len(v['checks'])}|{r['counters']['model_requests']} / {r['counters']['tool_operations']}|{r['elapsed_ms']/1000:.3f}|{'是' if x['ok'] else '否'}|")
    return '\n'.join(a)


def main():
    first = task_rows('20261207-v07')
    final = task_rows('20261207-v07b')
    validation = load(T / 'validation-final/summary.json')
    pressure = load(T / 'matrix/analysis.json')
    analysis = load(D / 'evidence/v07-final-analysis.json')
    assert validation['failed'] == 0 and not pressure['incomplete']
    assert len(final) == 3 and all(x['report'].get('ended') for x in final)
    assert analysis['totals']['end_to_end_successes'] == sum(x['ok'] for x in final)
    assert all(not t['requests']['unknown_exposure']['account_unknown_exposure'] for t in analysis['tasks'])
    assert all(c['pass'] is True for t in analysis['tasks'] for c in t['requests']['checks'].values())
    assert all(not t['operations']['multiple_dispatch_operation_ids'] for t in analysis['tasks'])
    assert all(not t['operations']['result_bound_violations'] for t in analysis['tasks'])
    observed_ops = sum(t['operations']['dispatch_attempts_total'] for t in analysis['tasks'])
    unbounded_ops = sum(len(t['operations']['bound_uncovered_operation_ids']) for t in analysis['tasks'])
    approval_count = sum(t['approvals_and_reopen']['host_policy_approval_count'] for t in analysis['tasks'])
    issued_reads = sum(t['supervision_duplicate_reads']['issued_read_calls'] for t in analysis['tasks'])
    repeated_reads = sum(t['supervision_duplicate_reads']['issued_repeat_count'] for t in analysis['tasks'])
    totals = {'models': sum(x['report']['counters']['model_requests'] for x in final),
              'tools': sum(x['report']['counters']['tool_operations'] for x in final),
              'input': sum(x['report']['counters']['usage']['input_tokens'] for x in final),
              'output': sum(x['report']['counters']['usage']['output_tokens'] for x in final),
              'elapsed_seconds': sum(x['report']['elapsed_ms'] for x in final) / 1000,
              'success': sum(x['ok'] for x in final)}
    ptable = ['|负载|真实结局|轮次 / 摘要|墙钟秒|采样峰值MiB|', '|---|---|---:|---:|---:|']
    for x in pressure['cases']:
        detail = f"{x['completed_turns']} / {x['final']['compact_committed']}" if x['kind'] == 'context' else f"{x['counts']['completed']}任务 / —"
        outcome = '完成' if x['task_completed'] else '预期安全暂停（非完成）'
        ptable.append(f"|{x['name']}|{outcome}|{detail}|{x['wall_seconds']:.2f}|{x['sampled_peak_rss_mib']:.1f}|")
    outcomes = []
    for x in final:
        if not x['ok']:
            diag = x['run'].get('diagnostic') or {}
            outcomes.append(f"- `{x['task']}`：`{x['report'].get('reason', '')}` / `{diag.get('code', '')}`；{diag.get('message', x['report'].get('error', ''))}")
    if not outcomes:
        outcomes = ['三项均满足SDK completed/verified与独立oracle；这只是本次有限样本，不外推生产成功率。']
    restart = next(x for x in final if x['task'] == 'parser-fix')['report']['restart']
    sql_after = []
    for name in ['sqlite-c016', 'context-sqlite-semantic-40']:
        d = load(T / 'sqlite-after-fix' / name / 'result.json')
        e = load(T / 'sqlite-after-fix' / name / 'execution.json')
        success = d.get('success', d.get('pass'))
        assert success and e['returncode'] == 0
        sql_after.append(f"`{name}` 退出0、完成，墙钟{e['wall_seconds']:.2f}秒")
    report = f'''# Go Agent Runtime SDK v0.7 优化与验收报告

日期：2026-12-07。交付：SDK v0.7.0、通用宿主Demo v3.1、匹配源码与完整新证据。旧v0.6/v0.5发布ZIP及旧Demo原包不覆盖。

## 结论先行

本次已实际修改代码，而不是只提出建议。保持“最小可信Agent单元”的五对象、controller、唯一Gateway、SQLite账本和独立监督，不加入平台级调度、容器编排或跨会话记忆。新增准入、分页、计量和诊断默认兼容/opt-in，另修复发布回归暴露的SQLite取消收尾竞态。

最终SDK发布验证：**{validation['top_level_passed']}个顶层组、含子项{validation['passed_including_subtests']}项通过，0失败**；全库race×2、vet、Go1.23.12、无CGO、四个示例及离线CLI均退出0。SDK语句覆盖率{validation['coverage_percent_sdk_excluding_examples_stress_and_cmd']}%，核心运行时{validation['coverage_percent_by_package']['核心运行时']}%。

七项原参数离线兼容负载：**6项完成、1项符合预期的安全暂停**，不写成7项任务成功。十分钟是同一连续Run树的确定性摘要夹具，不是十分钟真实LLM质量认证。

最终三项真实任务补测：**{totals['success']}/3同时满足SDK完成/独立监督与产物oracle**。下面保留第一轮全部失败，不以补测覆盖首次成绩。

## 一、实际落地的改动

|层|实现|保留的边界|
|---|---|---|
|SDK决策准入|接受canonical调用前校验整批数量、可信回执上界和下一完整请求；有限、独立计费重规划|不偷偷裁掉调用，不伪造结果，副作用前拒绝，未知效果不重放|
|Toolkit可选工具|SHA绑定原字节分页、UTF-8边界、RFC6901原JSON字段、有界literal检索、完整编码回执限额|原Tools列表不变，Root/no-symlink保护不绕过，stale明确失败|
|模型适配器|可复用NewNonStream、共享严格usage规范化、RawUsage、无自动重试/重定向|原SSE入口兼容，不把provider缓存当额外成本无条件叠加|
|计量状态|内容完成和可信协议计量分离；合法length可settled但仍不可执行|断流/缺终结/计量矛盾Unknown；旧Unknown记录不清除|
|监督证据|近期N个Pass＋全部非Pass投影；完整历史前缀digest与read_verdicts授权回读|canonical裁决、完整Operation/Checks保留，最终重新评价，不复用旧Pass|
|上下文|受保护估算下限诊断、fit内低收益停止追target、typed Diagnostic|不能因为收益低而超窗，不取消质量门、最近完整组或事实保护|
|SQLite额外修复|Store同步完成取消回滚后再复用pinned连接；SQL仍可取消，提交前核验ctx|无sleep/隐藏事务重试/回调重跑，schema仍为2、无新依赖|
|Demo|小回执、最多1调用、明确消费已有监督Checks、256～512字节历史回读指导、结构化资料定向读取|独立客户端、严格监督、审批与预算不关闭|

新增API的完整使用方式见 `go-agent-sdk/docs/UPGRADE-v0.7.md`。`MaxResultBytes`必须由可信工具保证完整ToolResult的JSON编码上界；若真实违约，先保存真实效果和回执，再在后续派发前暂停，不假装撤销已经发生的效果。`MaxBatchResultBytes`单独只累计已声明值；需要排除未知上界时必须同时开启RequireResultBounds。准入预测仍依赖启发式估算，不是精确provider token证明。

### 原始长单行问题的验收

本轮原始schema仍为9836字节，SHA256 `23a1b13c8b341321c8cc87ccab4e89728d4131f6471e964d04c409f74331892d`。实际SDK字节读取经过6页，逐字节重组全部9836字节，包括末尾换行；JSON根选择也经过6页，精确重组9835字节的值范围，末尾换行不属于JSON值，EOF语义没有混淆。中文/控制字符/转义、空文件、变更SHA、越界与符号链接等另有回归。旧read_lines的6000字节后错误EOF已被回归锁定，v3主模型不再暴露它。

### 额外发现的SQLite问题

第一次发布验证在 `TestCanceledCallbackRollsBack` 出现 `cannot start a transaction within a transaction`。确定性诊断确认：database/sql可先置Tx.done，再执行真正驱动ROLLBACK；旧deferred Rollback此时返回ErrTxDone，不能证明底层回滚结束，Store可能过早开始下一个事务。不是已证实的modernc永久事务泄漏。

Update和冷缓存Load现在用WithoutCancel仅管理事务生命周期，单条SQL仍使用原ctx，显式提交前取消检查；Store锁释放前同步Rollback。真实modernc驱动＋通道屏障的新回归在旧实现确定性失败、修复后通过，另有race×100与Go1.23定向复验。完整发布重跑成功，原失败日志和精确补丁保留在 `test-results/v07-20261207/sqlite-cancellation/`。

## 二、三项真实任务：不删失败、不增预算

目标、acceptance、oracle、原schema和六份audit原文逐字节相同。窗口仍为主14k～16k、监督24k；每任务仍70模型、40工具、400000token、12分钟，请求120秒/工具25秒，输出主1200/监督600/摘要800，摘要最多8次/4代，Headroom512。没有为通过而修改oracle、自动续跑安全暂停或增加次数。

### v0.7第一轮（Demo v3，全部保留）

{table(first)}

第一项产物8/8，但监督反复请求相同audit，最终完整证据超窗，不能算运行完成。第二项公开与额外契约检查达到17/18，修复说明尚未产出，read_context多次要求过大返回，被准入拒绝后仍未收敛。第三项反复读取任务/庞大schema，在尚未产生报告/JSON时耗尽8次摘要；6/57仅为输入完整性，不是6项产物成功。这轮共97模型/50工具，归一化输入509184、输出15343，均保留在原账本。

### 唯一针对性补测（Demo v3.1，最终源码）

修正的是通用宿主策略：监督先消费本次final episode已有Checks，再索取缺失事实，避免递归重复取证；明确小页历史回读和定向JSON结构检索，避免每次摘要后重读未变TASK。压缩触发/目标从70%/50%调为80%/65%，减少提前摘要；这是明确披露的策略变化，不是窗口、模型/工具/token/时间预算扩张。旧Demo测试绝对路径改为包内冻结v0.6资料，seed/schema/oracle未改。

{table(final)}

最终这轮合计：{totals['models']}次模型、{totals['tools']}个工具操作，归一化输入{totals['input']}、输出{totals['output']}token，墙钟累加{totals['elapsed_seconds']:.3f}秒。不同轮次不合并成“首次全过”；调用计量使用供应商实际usage而不是估算器。严格单POST由适配器传输实现与单元测试约束，trace统计是应用已观察交换，不是网络抓包证明。

{chr(10).join(outcomes)}

第三项最终不是“摘要器失败”：8次摘要全部提交、最大代数4（1→2→3→4后从canonical重建，再1→2→3→4）；最后连续3个候选均请求VALIDATION的offset=1800、length=1800，因下一完整请求容量预测被拒，超过最多2次重规划，诊断为decision_replan_limit。最后一条估算13071、容量12288。只有六份输入完整性检查通过，48项事实/引用及3项JSON/报告检查未通过；findings.json和audit_report.md均未生成，不能把读取进展算作交付。该最终Run诊断的estimator kind/fingerprint仍为空，预测数值来自message，结构化诊断完整度也有改进空间。复杂审计任务在原窗口下仍未收敛，这是本版明确留下的能力缺口，而不是被安全停靠自动解决。

### 最终证据的只读对账

应用trace和SDK账本的{totals['models']}个请求ID逐项匹配，每项有一个已记录POST交换，原始usage、归一化usage与SDK结算一致；没有观察到Unknown exposure。{observed_ops}个工具操作各派发一次，没有观察到同Operation重复派发或回执上界违约。这里有{unbounded_ops}个监督demo_audit操作没有声明回执上界，分析器标unknown/未覆盖，不算上界检查通过。{approval_count}次宿主策略批准的checkpoint、operation和digest均对账。

监督器本轮发出{issued_reads}个只读取证调用，按相同工具与规范参数统计重复{repeated_reads}次；三任务的活跃Previous均不超过2个Pass，完整canonical裁决和History前缀digest核对一致。这不是不需要监督：本轮仍有{analysis['totals']['purpose_breakdown']['supervisor']['request_ids']}次监督请求。三任务没有非Pass裁决，因此“保留全部非Pass”的真实任务覆盖为not_covered，依赖定向回归而不是把0样本算通过。read_verdicts/read_context/read_artifact在最终轮未被调用，也不算真实覆盖。

真实分页的字节偏移、UTF-8、SHA续读和EOF检查均无失败；parser-fix包含修复前旧版本页，无法拿最终文件直接证明旧页仍是当前内容，相应项明确unknown，完整旧版本链的重组hash单独校验。原schema的完整6页回归来自前述独立固定测试，不冒充第三任务本身已完整有效消费并完成。分析器也保留缺少可选restart文件的覆盖空白。

parser-fix合作式关闭/重开的冻结Boundary、Run、Operation、digest保持记录：`{json.dumps(restart, ensure_ascii=False)}`。观察日志重订阅后的历史event重现不等于工具重新派发，应以operations.attempts对账。

旧v0.6首轮的前两项分别为20模型/13工具和33模型/24工具；audit首轮与补测均暂停。这里不把少数模型单次样本的延迟/调用量差异外推为普遍加速或稳定性提升比例，也没有同任务Norma对跑。

## 三、离线压力与长运行

以下七项来自原v0.6 manifest，除可执行与输出路径外flags不变，新opt-in能力另由定向测试和真实Demo覆盖。

{chr(10).join(ptable)}

默认limit8原始退出1、pass=false；10轮后8份摘要，child context_blocked，parent仍等待，所以完成/join检查不通过且保留在途join。窗口、预算、payload原文、近期组与摘要不进入canonical的相关安全检查满足预期，不把不满足的完成检查抹掉。

十分钟连续树完成230轮、45次摘要、0摘要失败；全量State约{next(x for x in pressure['cases'] if x['name']=='context-memory-10min')['final']['state_json_bytes']/1048576:.2f}MiB，采样RSS约356.1MiB。State、snapshot、来源和账本仍随历史增长，这不是常量内存承诺。夹具包含每步2秒模拟推理等待，不是provider吞吐或真实长期语义质量。原文完整、来源引用、窗口、本地与祖先预算、请求结算等是夹具验证项，不是普遍语义无损证明。

七项压力使用第一冻结源码；随后唯一SDK生产变更是SQLite取消收尾修复。为避免把旧二进制说成最终修复性能，最终源码又复跑两项SQLite负载：{'；'.join(sql_after)}。第一轮源码快照和两轮binary SHA/build info均保留。压力、全库测试和真实网络任务有重叠，本轮不作受控延迟增速比较。

## 四、发布验证与可复跑性

```bash
cd go-agent-sdk
RESULT_DIR=test-results/my-validation bash scripts/verify.sh

cd ../agent-sdk-real-demo
go test -race ./... -count=1
go vet ./...
go build -o agent-demo .
./agent-demo prepare --base runs/my-new --sdk suite/testdata/sdk-v0.6
./agent-demo run-suite --base runs/my-new
python3 analyze_v07.py --base runs/my-new --out evidence/my-new-analysis.json
```

包内suite/testdata的六份v0.6文档只是核查输入，不是需要重新安装的旧SDK。分析器无模型调用、不执行任务、不连接SQLite，拒绝覆盖已有输出；重跑oracle会执行可信检查子进程，应只在可信输入副本中使用。SDK当前暂定module path不代表已推送公共仓库。

最终verify包含不缓存普通测试、全库race×2、vet、覆盖率、Go1.23.12全库、CGO_ENABLED=0全库、四个示例及离线CLI。两个crash helper在父测试进程按环境门控跳过，其真实子进程路径由集成测试执行；新增SIGKILL在AfterInFlight/AfterToolReturn硬终止，恢复外部操作为Unknown、零自动重放，不以正常Close/reopen替代。

覆盖率口径：SDK排除examples/stress/cmd宿主为87.4%，核心运行时86.0%；全仓含演示与压力工具为69.9%。相比旧v0.6的87.5%/86.2%未宣称覆盖率提升；新增分支仍有未覆盖边界。Demo最终race含子项105通过、0失败，vet通过。测试通过不等于外部审计或生产认证。

完整证据包括SDK `test-results/v07-20261207/validation-final/`、`matrix/`、`sqlite-after-fix/`、`sqlite-cancellation/`，Demo两轮runs及 `evidence/v07-first-analysis.json`、`v07-final-analysis.json`，冻结源码/输入及单包、逐文件SHA。打包后再独立解压编译与关键race/oracle复核；打包核对记录单独交付，不循环修改已封装manifest。旧发布包哈希不变。

## 五、仍然不承诺的事项

对照原方案：P0分页与事前准入已落地；P1适配计量、压缩诊断和监督历史投影已落地，但“生产级协议精确计量”和“跨final episode外部文件证据缓存及其失效测试”没有完整交付，不能把本版说成原方案每一项均验收完成。历史locator前缀变更失效测试不等于外部文件缓存失效测试。

本版没有加入精确provider tokenizer、跨final episode外部文件证据缓存服务、旧Pass缓存、分布式调度、记录级权威Store或snapshot/blob去重。当前episode完整Checks可作为原观察再次判断，不能自动视作文件仍未变化；新文件状态应重新核验SHA。监督非Pass全部保留，长期增长仍可能触发容量暂停。

准入的最坏编码上界可能偏保守，小回执优于填虚假小上界；默认bytes/3不是token上界证明。分页每次为计算完整SHA读取至多MaxReadBytes的完整文件，不是超大文件流式索引。同步可信Go插件仍须有界、合作响应ctx，不能强占恶意插件。

Python固定路径、Toolkit Root及提示不是OS沙箱；执行不受信任代码须宿主提供OS/容器/VM隔离。SQLite WAL/FULL与进程SIGKILL不等于断电认证，不保证外部效果自动回滚或一般exactly-once。不承诺“以后不用担心Agent单元出问题”、生产SLA或优于Norma的同条件结论。

作者：Manus AI。
'''
    path = H / 'Go_Agent_SDK_v0.7_优化验收报告_20261207.md'
    path.write_text(report)
    validation_doc = f'''# Go Agent Runtime SDK v0.7.0 验证报告

最终源码全库：{validation['top_level_passed']}个顶层组，含子项{validation['passed_including_subtests']}通过、0失败；SDK覆盖率87.4%，核心86.0%，含宿主全仓69.9%。七项兼容压力为6完成＋1预期安全暂停；最终真实任务补测{totals['success']}/3端到端完成。第一轮真实任务0/3亦完整保留。

## 命令与原始证据

环境：2026-12-07，Ubuntu Linux/arm64，Go1.27.3，最低Go1.23.12实际全库执行。

```bash
RESULT_DIR=test-results/v07-20261207/validation-final bash scripts/verify.sh
```

不缓存普通全库测试、race×2、vet、覆盖率、最低Go、无CGO、四个示例和离线CLI均退出0。两个父进程crash helper跳过；真实子进程故障由父集成测试启动，不将跳过说成未执行所有崩溃验证，也不将fuzz seed计为长时fuzz。最终汇总见 [summary.json](../test-results/v07-20261207/validation-final/summary.json)，同目录保留每条命令日志及完整coverage.out。

新增回归覆盖：整批拒绝零副作用/有界计费重规划；回执违约真实效果保留；length结算和断流Unknown；UTF-8/SHA字节分页/JSON原值/检索续扫；监督历史前缀变更/隔离/授权审批/预算/重新final；受保护下限和fit内低收益；SIGKILL恢复Unknown零重放；SQLite真实驱动同步取消回滚。

首轮coverage命令中的SQLite失败未删除，归档见 [SQLite结论与修复报告](../test-results/v07-20261207/sqlite-cancellation/结论与修复报告.md)。最终源码重新运行完整verify而不是仅重跑该失败测试。源码与原输入冻结清单在test-results/v07-20261207；文档更新不改变冻结的运行源码。

## 压力矩阵

{chr(10).join(ptable)}

完整汇总见 [matrix/REPORT.md](../test-results/v07-20261207/matrix/REPORT.md) 与 [analysis.json](../test-results/v07-20261207/matrix/analysis.json)。limit8仍退出1、pass=false、child暂停、parent等待，不冒充完成。十分钟同一连续树230轮/45摘要，是离线确定性夹具而非真实模型质量。State和账本仍增长，资源值是采样峰值；本轮任务重叠，不作受控加速比较。

七项对应第一冻结源码；SQLite取消修复后的最终源码额外复跑sqlite-c016与context-sqlite-semantic-40，两者完成，证据在sqlite-after-fix。两轮实际binary SHA/build info与首次源码快照保留，不能混称同一个二进制。

## 真实任务

第一轮Demo v3：

{table(first)}

唯一针对性补测Demo v3.1：

{table(final)}

目标、schema、六份audit原文、oracle与模型/工具/token/时间/窗口预算不变。v3.1明确修正重复监督提示和历史小页指导，并将压缩触发/目标70/50调整为80/65；不以补测覆盖第一轮。audit仅6份输入SHA正确绝不计为完成。完整新报告和匹配Demo证据单独交付；旧v0.6原始20案摘要数据只是历史证据，不算本轮新增模型质量成绩。

## 边界和历史

当前功能/API与使用限制见 [UPGRADE-v0.7.md](UPGRADE-v0.7.md)。默认启发式估算、未实现跨episode外部文件缓存、canonical/State增长、OS隔离及一般exactly-once边界均不改变。没有Norma同任务对照、断电认证或生产SLA承诺。

旧报告完整保存在 [history/VALIDATION-v0.6.md](history/VALIDATION-v0.6.md)；旧包不覆盖。外部报告与打包验收以随包核对记录为准，不把旧版本数字当作v0.7结果。
'''
    (S / 'docs/VALIDATION.md').write_text(validation_doc)
    (W / 'report-summary.json').write_text(json.dumps(totals, ensure_ascii=False, indent=2) + '\n')
    print('WROTE', path, 'final successes', totals['success'])


if __name__ == '__main__':
    main()
