# Toolkit API（最终版，Go SDK v0.5）

包：`github.com/crawford/agent-runtime/toolkit`。仅新增 `toolkit/`，没有改 root/go.mod/go.sum 或其他包。

```go
func New(Config) (*Toolkit, error)
func (*Toolkit) Tools() []agent.Tool
func (*Toolkit) Close() error

type Config struct {
    Version string // 宿主拥有的冻结 ToolRef 版本；默认 toolkit.Version == "v1"
    Root string // 必填，clean absolute existing directory，逐段拒绝 symlink
    AllowWrites bool
    AllowShell bool
    MaxReadBytes int64 // 默认 1 MiB；grep 总读取预算
    MaxWriteBytes int64 // 默认 1 MiB
    MaxOutputBytes int // 默认 64 KiB，最小 512，编码后结果 JSON
    MaxEntries int // 默认 1024
    MaxDepth int // 默认 32
    ShellTimeout time.Duration // 默认 30 秒
    ShellEnv []string // 精确环境，默认空，不继承宿主 os.Environ
}
```

**版本冻结边界：同一 Version 必须保持实际 Root、两个工具开关、ShellEnv 值、限额、timeout 等全部执行语义。重开持久 Store 改配置必须换 Toolkit Version，并相应更新 agent definition/version/ToolRef。没有宣称自动检测宿主换配置。Definition 不包含 Root 或环境秘密原文。**

所有 schema 为 2020-12 兼容 object、`additionalProperties:false`：

| 名称 | Effect | 参数 |
|---|---|---|
| `toolkit_read` | ReadOnly | 必填 `path:string` |
| `toolkit_list` | ReadOnly | 可选目录 `path:string` 默认 `.`，仅直接子项 |
| `toolkit_glob` | ReadOnly | 必填 `pattern:string`，可选目录 `path:string` 默认 `.`；有界递归，Go path.Match 匹配完整 Root 相对路径，无 ** 扩展 |
| `toolkit_grep` | ReadOnly | 必填 `query:string` 非空文字（非 regex），可选目录 `path:string` 默认 `.`；有界递归，返回行号 |
| `toolkit_write` | NonIdempotent | 必填 `path,content`；恰好选 `expected_sha256` 64 位 lowercase hex，或 `create_only:true` |
| `toolkit_edit` | NonIdempotent | 必填 `path,old,new,expected_sha256`；old 非空，精确唯一匹配，包括重叠计数 |
| `toolkit_shell` | NonIdempotent | 必填 `command:string` 绝对可执行路径，可选 `args:[]string` <=256、目录 `cwd:string` 默认 `.` |

默认只有四个读取工具。写仅 AllowWrites，Shell 仅 AllowShell。不安装 Authorizer，不自行批准，直接注册原 Engine/Gateway。CLI 针对所有 NonIdempotent 返回 RequireApproval 是合适策略。

Linux 逐段 fd/openat/O_NOFOLLOW，其他平台 New fail closed。普通路径只允许 clean relative slash path，拒绝 ..、绝对路径、NUL、backslash、重复斜线。Root 自身要求显式绝对路径。

写使用 0600 临时文件 fsync、close、rename（create_only 使用 RENAME_NOREPLACE）、父目录 fsync。CAS 仅实例内串行与二次校验，不能阻止恶意其他进程/硬链接/目录被移出根。Shell 是 cwd 而非沙箱，可访问宿主/网络，不隐式执行其他工具返回内容；默认精确空环境，取消杀进程组，不提供后台服务模式。

读取完整 UTF-8 并返回 sha256；二进制、读取/输出过限返回明确错误，不伪装完整。搜索返回 complete/reasons/visited/bytes_read/skipped。写后目录 fsync 失败 Unknown，附 committed:true,durable:false；泛化 rename/cleanup 错误保守 Unknown。Shell 非零退出、取消/timeout 均 Unknown，不能当作无副作用自动重试。

完整文档：`/home/ubuntu/go-agent-sdk/toolkit/README.md`。
最终报告：`/home/ubuntu/sdk-v05/results/toolkit-agent.md`。
