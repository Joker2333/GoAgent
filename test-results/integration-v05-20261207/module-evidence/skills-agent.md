# Agent Skills — SDK v0.5 子任务结果

## 完成范围

仅在 `/home/ubuntu/go-agent-sdk/skills/` 新增 Go 包、测试与 README；没有修改根 `go.mod`/`go.sum`、核心引擎或其他包，没有触及 `/home/ubuntu/skills`。YAML 依赖 `gopkg.in/yaml.v3 v3.0.1` 已提前告知并由父代理添加。

定稿 API 见 [skills-api.txt](skills-api.txt)，详细兼容与安全说明见 `/home/ubuntu/go-agent-sdk/skills/README.md`。

- `LoadDir(root, opts...)`、`LoadFS(fsys, root, opts...)`、`LoadRegistry([]Source, opts...)` 返回不可变 `*Registry`。集合为根下的一级 skill 目录；不是递归自动发现。
- `Catalog() []Entry` 只有 `name` / `description`，名称稳定排序，不披露正文、metadata 或 allowed-tools。
- `Inspect(name)` 为宿主显式审阅提供低信任正文与 metadata 的防御复制，不是模型工具，不触发激活。
- 宿主审阅后显式 `Activate(names...)` 返回有界不可变字符串，或 `Apply(def,names...)` 返回防御复制的新定义。激活按宿主传入顺序，重名/不存在/预算超限返回错误，不返回部分正文、不静默截断。空名称集不激活任何正文。
- `Apply` 保留宿主原 Instructions，追加仅选中正文，并约束完整最终 Instructions。它不接收 Engine/Run，不可能在运行中修改定义；必须在新定义注册前调用，修改已注册 ID/version 会由现有引擎报冲突。

## YAML、路径和限额

使用真实 yaml.v3 AST 解析。支持 Unicode 值、literal/folded 多行标量、LF/CRLF。必需的字符串 name 与目录精确一致、ASCII lowercase alnum/hyphen 1–64、禁止首尾/连续连字符；description 1–1024 Unicode code points 且非全空白；compatibility 最多 500 Unicode code points。保留 license、string-map metadata 和 string allowed-tools。

所有未知顶层字段、重复字段/metadata 键、错误类型、别名、锚点、merge、应用自定义 tag、多 YAML 文档都 fail-closed。裸数字/布尔/null 不强制转换为字符串；如数值式名称与版本须加引号。这些兼容性限制在包 README 的表格明确列出。

默认上限：128 skills、每目录 512 entries、单文件 256 KiB、frontmatter 16 KiB、正文 128 KiB、decoded metadata 8 KiB、全部 SKILL.md 原始字节总和 1 MiB、激活/完整 Instructions 256 KiB、YAML depth 16 / nodes 2048；另有硬上限，零选项为默认值，负值/超硬上限拒绝。文件读使用 size 检查及 limit+1 reader；目录枚举使用正数批量 `ReadDir(n)`，无无限列表读取。原始总量同时覆盖 metadata 和累计正文，所有超额均报错。

Linux 的 `LoadDir` 对 root 的每个祖先与读取路径使用 directory FD + `openat(O_NOFOLLOW)`，防符号链接及 symlink-swap 越界。拒绝 traversal / 不合法目录名 / symlink 目录与 SKILL.md；非普通文档拒绝，非阻塞打开防被交换为 FIFO 时阻塞。

**明确兼容限制：** `LoadDir` 当前 Linux-only，其他系统显式报错而不是降级链接安全；可用跨平台 `LoadRegistry` 或可信稳定 `fs.FS` 的 `LoadFS`。通用 Go1.23 `fs.FS` 无 no-follow 原语，宿主 FS 实现必须如实报告 modes、不隐藏链接、加载中稳定，并实现 `fs.ReadDirFile`。这是宿主能力信任边界，README 没有声称对恶意 FS 实现提供沙箱。

## 禁止隐式能力扩张

本版**只正文与 metadata**，没有 `ReadResource`，引用链接、scripts/references/assets 全部为惰性文本。不读取资源、不执行脚本、没有第二模型 I/O、没有后台 memory、没有 autoactivation、没有任何自动授权或 MCP 解锁。`allowed-tools` 原字符串只存在于显式审阅快照，既不注入激活字符串，也不变成 Tools、schema、grant、approval 或 authorizer 决策。

Catalog/Inspect 载入内容默认低信任；只有宿主审核后的明确 Activate/Apply 才提升选中正文为 Instructions。激活不是净化器，不能将未经审阅内容伪装为可信站立指令。

## 真实 Engine + Context 证据

`skills/engine_test.go` 调用真实 `NewEngine` / `Register` / `OpenSession` / `Session.Run` / `DefaultContextManager`：

1. 历史证据触发真实语义压缩，先 `compact` 后 `main`，主请求仍含 `REVIEWED-STANDING-SKILL` 与宿主原 Instructions，未激活正文完全未披露。压缩器没有得到技能站立指令或工具。
2. 持久化 ContextView 的现有 `Configuration.InstructionsDigest` 等于包含激活正文的新定义 Instructions 的 SHA-256 JSON digest，且不同于未激活定义；现有 ConfigFingerprint 覆盖该配置。相同 ID/version 更换激活正文注册被 `ErrConflict` 拒绝。没有新增 fingerprint 路径或改核心。
3. 压缩后主请求完整估计为 **512 input + 512 output + 100 headroom <= 8000 window**；移除激活 Instructions 后估计确实下降，说明其仍计入窗口。压缩前 canonical history 保持原始数据。两请求 usage 正常计费 input 30 / output 12。
4. 激活 34526-byte Instructions 后，小窗口用例在任何 provider dispatch 前以 `ReasonContext` 暂停；大窗口但 token 总预算 100 用例以 `ReasonBudget` 暂停；冻结 Instructions 保留不变。
5. metadata 声明 `dangerous-write`，实际注册该工具并配置 permissive authorizer，模型主动尝试调用仍以 `tool_error` 失败：**host authorizer=0、tool executions=0**。Tool schemas 与 grant 均无提示工具。

## 验证与原始日志

执行环境：**Go 1.23.12 linux/arm64**。最终包验证均 exit 0：

| 命令 | 结果 / 日志 |
| --- | --- |
| `GOTOOLCHAIN=go1.23.12 go test -count=1 -v ./skills` | PASS — `skills-logs/test.log` |
| `GOTOOLCHAIN=go1.23.12 go test -race -count=1 ./skills` | PASS — `skills-logs/race.log` |
| `GOTOOLCHAIN=go1.23.12 go vet ./skills` | PASS，无诊断 — `skills-logs/vet.log` |
| `GOTOOLCHAIN=go1.23.12 go test -coverprofile=... ./skills` | PASS，**92.4% statements** — `skills-logs/coverage.log` / `coverage.out` |
| `go test ./skills -run='^$' -fuzz=FuzzLoadRegistryBounded -fuzztime=10s -parallel=2`（同 Go1.23） | PASS，14870 executions — `skills-logs/fuzz.log` |

环境与依赖哈希：`skills-logs/environment.log`；GoDoc：`skills-logs/godoc.log`。首次夹具日志也保留：初版未引号的 numeric name 被严格 YAML 类型检查正确拒绝，修正测试夹具为字符串后通过，未放宽解析器。

覆盖测试包括 YAML 多行/Unicode、description/compatibility 字符界限、unknown/type/重复头与键、alias/depth/node/各字节限额、重复 skill、invaliddirs、根/祖先/目录/文档 symlink、traversal、metadata/Catalog/源 bytes 隔离、并发防御复制、激活顺序/重名/完整文本总量与未激活正文不披露。所有 SKILL.md 都是测试内原始字节或 `t.TempDir` 夹具，没有创建真实用户 Skill 资产。

## 可交接事项

父代理可按 `skills-api.txt` 接 CLI 显式 skills-root 与重复 skill-name flags；默认不选名称即不激活。包实现已完成，无核心改动需求。非 Linux `LoadDir` 限制应继续保留在发布兼容说明中。

### 补充验证

`GOTOOLCHAIN=go1.23.12 GOOS=windows GOARCH=amd64 go build ./skills` 通过（exit 0），日志 `skills-logs/cross-windows.log`；这验证跨平台 API 可编译，不代表非 Linux LoadDir 提供目录加载（该方法如上明确 fail-closed）。最终测试列表为 **13 项顶层 Test + 1 项 Fuzz target**，verbose 输出共有 76 个 Test/子测试运行项；列表见 `skills-logs/test-list.log`。最终新增包文件校验和见 `skills-logs/manifest.sha256`。
