# v0.6 摘要质量校验交接

## 修改范围

新增 `/home/ubuntu/go-agent-sdk/context_quality.go`、`/home/ubuntu/go-agent-sdk/context_quality_v06_test.go`；只在 `v02_types.go` 的 `EngineConfigV02` 增加 `SummaryValidator SummaryValidator` 字段。未修改父代理拥有的 context.go、compaction.go、engine.go、state_clone.go 或 read_context 实现；未修改已发布 ZIP、未运行全库测试、未调用付费 LLM。

## API

```go
type SummaryValidator interface {
    Validate(context.Context, SummaryValidationInput) error
}
type SummaryValidatorFunc func(context.Context, SummaryValidationInput) error

type SummaryValidationInput struct {
    Input     CompactionInput `json:"input"`
    Candidate ContextSummary  `json:"candidate"`
}

type SummaryQualityPolicy struct {
    MinSummaryRunes        int           `json:"min_summary_runes,omitempty"`
    RequireSourceCoverage  bool          `json:"require_source_coverage,omitempty"`
    RequiredFacts          []SummaryFact `json:"required_facts,omitempty"`
    MaxSummaryGenerations int           `json:"max_summary_generations,omitempty"`
}

type SummaryFact struct {
    ID               string      `json:"id"`
    SourceMessageIDs []MessageID `json:"source_message_ids"`
    ExactText        string      `json:"exact_text"`
}

func ValidateContextSummary(ctx context.Context, in CompactionInput,
    candidate ContextSummary, policy SummaryQualityPolicy,
    validator SummaryValidator) error

func NormalizeSummaryQuality(*SummaryQualityPolicy) (SummaryQualityPolicy, error)
```

同时提供父代理要求的精确内部辅助签名：

```go
func normalizeSummaryQuality(*SummaryQualityPolicy) (SummaryQualityPolicy, error)
func cloneSummaryQuality(*SummaryQualityPolicy) *SummaryQualityPolicy
```

## 最终默认值与 clone 约定

按父代理审阅意见，nil、显式空策略、以及只配置 RequiredFacts 的策略都补齐 **MinSummaryRunes=16、MaxSummaryGenerations=4**。两个数值字段的零均表示使用默认值，负数一律拒绝。未增加关闭开关；宿主可用 MinSummaryRunes=1、较大的正 MaxSummaryGenerations 显式放宽。RequireSourceCoverage 默认为 false。

NormalizeSummaryQuality 返回独立值，深复制 RequiredFacts 及每个 SourceMessageIDs。cloneSummaryQuality 不做默认化、不做验证，精确保留 nil 指针、nil/non-nil 空事实切片、nil/non-nil 空来源切片。

父代理 normalizeContextPolicy 应保持原来的 nil Quality 指针不被默认对象填入，以保留 legacy JSON/fingerprint；需要有效门限时调用 normalizeSummaryQuality。对已有非 nil Quality 的规范化值/clone 不能保留事实切片或其 SourceMessageIDs 的共享存储。父代理现已接入相关 clone hooks。

## 校验行为

1. 校验 context；已取消或截止时拒绝。校验前、宿主回调前、回调后均检查取消，errors.Is 可识别取消原因。nil context 明确拒绝。
2. 重新规范化传入的值策略，防止导出入口被非法配置绕过。
3. 先调用 validateSummaryReferences，独立导出调用也验证 schema、非空 summary 与引用归属；controller 已调用一次时重复检查可接受。复合 reference 的多个字段必须属于同一来源。
4. 长度计算 summary、attempted、progress、failures、open_questions、inferences 各可见文本字段 TrimSpace 后的 Unicode rune 总数；不计 references、JSON 元数据。默认拒绝 `ok` 类引用合法但过短的摘要。无任意压缩率门限。
5. RequireSourceCoverage=true 时，每个 Input.SourceMessageIDs 必须有明确 message_id 引用，只有 operation_id/artifact_id 不算逐 ID 覆盖。
6. RequiredFacts 必须有非空/非全空白 ID、ExactText、非空来源列表，来源元素不得空白，ID 不得重复；即使该 fact 当前无关，结构非法仍拒绝。
7. fact 仅在其声明来源全部属于 Input.SourceMessageIDs 时适用；只选中部分、或完全无关的事实不强制。所有声明来源都必须实际存在于 canonical snapshot。
8. ExactText 必须在其指定 canonical 消息之一的 Text、原始 JSON 或 tool-call Arguments 单独字段中实际存在。不能借用另一个未声明来源、input.Messages 里的改写、micro preview、references/operation/artifact 元数据或前代摘要的自称；不能把多个来源/字段拼接制造 ExactText。前代摘要覆盖来源仍从 Snapshot.Messages 的原始 canonical 内容核验。
9. 候选的某个可见文本字段必须原样包含 ExactText；不能仅藏在 references，也不能把 ExactText 拆在多个字段。
10. 普通 recursive summary 按 previous generation+1 校验，旧记录有摘要但 generation=0 按第一代计，微压缩 view revision 不计摘要代数。显式输入代数与 provenance 不符、负代数、整数溢出均拒绝。
11. 父代理提供 RebuildFromCanonical 时允许代数回到 1，但逐 selected ID 验证压缩输入确实包含全部、未改写、未重复的 canonical 原消息，且未丢失 previous covered IDs；不能仅设置布尔标记就绕过代数上限。
12. 可选宿主 validator 在内建门全部通过后调用。Input/Candidate 深复制，包括 snapshot/request/view/maps/JSON/Quality 深层字段；回调修改或保留后再修改都不会影响原输入或待提交候选。Estimator/Compressor 等活宿主插件保持身份而非复制插件实现，遵循 SDK cloneContextSnapshot 契约。
13. validator 返回错误即拒绝；panic（包括 nil SummaryValidatorFunc）被捕获，不格式化任意 panic payload。

所有拒绝均可通过 errors.As 找到 Code=`compaction_quality` 的 RuntimeError；取消及宿主错误额外保留原 cause，errors.Is/As 可继续判断。父代理可按现有 compactionFailed 路径记录拒绝，并保留旧 view/canonical history。

## 明确边界

这是确定性的、受信宿主声明的逐字关键事实保留门，不是通用语义无损证明。ExactText 子串存在不保证没有附近矛盾、歧义、改写语境或其他未声明事实损失；应选择足够完整的数值/单位/否定事实文本，并以 SummaryValidator 提供领域语义校验。原始 JSON/Arguments 按原始字符串检查，不做解码后的语义等价推断。回调同步执行、协作式响应 ctx；无法抢占忽略 ctx 的阻塞宿主实现，也不是不可信代码沙箱。

## 定向测试

最终执行通过：

```sh
go test . -run '^TestContextQualityV06' -count=1 -timeout=90s -v
go test . -run '^TestContextQualityV06' -race -count=1 -timeout=90s
```

16 个顶层测试及其子用例覆盖：nil/显式零/facts-only 默认值、正值放宽、非法策略/facts、短但协议合法摘要、Unicode 长度、复合可见文本、无压缩率门、引用合法但数值/否定错写、遗漏事实、所有可见字段、references 藏事实、逐 ID 覆盖与合法/非法复合引用、无关/部分来源事实、跨来源伪造、前代摘要/微预览伪造、原始 covered source 与 JSON/Arguments 核验、代数限制/legacy 兼容、canonical rebuild 防伪、宿主拒绝/panic/输入防御 clone、调用后保留数据修改、context 取消、精确 nil/空 slice clone、活插件身份保留。

完整输出：`/home/ubuntu/sdk-v06/results/quality-agent-test.txt`。第一次和第二次尝试曾被父代理并行尚未落盘的字段/函数阻塞；待定义及 clone hooks 齐备后定向测试通过，最终安全零值语义修改后再次普通及 race 测试均通过。无剩余阻塞。
