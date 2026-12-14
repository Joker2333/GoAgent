# Toolkit 子任务完成报告

完成时间：2026-12-07。目录：`/home/ubuntu/go-agent-sdk/toolkit/`。公开 API 已定稿，可供父代理 CLI 直接集成。本人仅新增/修改 `toolkit/` 的 13 个文件，另写本 results 下的 API、报告与测试日志；没有编辑 root、go.mod、go.sum 或其他包。未新增依赖，工具包使用标准库和原已有的 `golang.org/x/sys/unix`。

## 稳定 API

```go
func New(Config) (*Toolkit, error)
func (*Toolkit) Tools() []agent.Tool
func (*Toolkit) Close() error

type Config struct {
    Version string
    Root string
    AllowWrites bool
    AllowShell bool
    MaxReadBytes int64
    MaxWriteBytes int64
    MaxOutputBytes int
    MaxEntries int
    MaxDepth int
    ShellTimeout time.Duration
    ShellEnv []string
}
```

`Root` 必须显式、clean、绝对、已存在，逐段拒绝符号链接。`Config.Version` 是宿主拥有的实际 ToolRef 版本；空值默认导出常量 `toolkit.Version == "v1"`。CLI 可提供 `-toolkit-version`。

**同一 Version 必须保持实际 Root、工具开关、ShellEnv 值、所有 limits/timeout 等执行语义。改配置重开持久 Store 必须换 Toolkit Version，并相应更新 agent definition/version/ToolRefs；本包不声称自动检测宿主换配置。Definition 不写入 Root/环境秘密原文。**

默认仅 `toolkit_read`、`toolkit_list`、`toolkit_glob`、`toolkit_grep`（ReadOnly）。`AllowWrites` 独立增加 `toolkit_write`、`toolkit_edit`（NonIdempotent）。`AllowShell` 独立增加 `toolkit_shell`（NonIdempotent）。不安装 Authorizer，不自行批准，没有另造 Agent loop；全部为普通 agent.Tool，原 Engine/Gateway 验证与授权。CLI 对所有非只读返回 RequireApproval 的策略合适。

精确 names/schema 参数与 defaults：见 [API 摘要](/home/ubuntu/sdk-v05/results/toolkit-api.md) 和 [完整 toolkit 文档](/home/ubuntu/go-agent-sdk/toolkit/README.md)。此前通知文件 [toolkit-api.txt](/home/ubuntu/sdk-v05/results/toolkit-api.txt) 亦已追加 Version 更新。

## 实现要点

Linux 根目录从 `/` 开始逐段 open，后续文件操作锚定 root fd，逐段 `openat` 配合 O_NOFOLLOW、目录 O_DIRECTORY、最终文件 regular 检查与 O_NONBLOCK。不是 EvalSymlinks 再 path-open。绝对工具路径、`..`、NUL、反斜线、不 clean 的路径均拒绝。Root 路径后续被换成 symlink 时仍使用原 fd。非 Linux 平台可编译，但 New 明确 fail closed，没有安全降级。

Read 返回完整 UTF-8 文本、SHA-256、字节数与 complete:true；NUL/非法 UTF-8、读取过限、编码输出过限明确失败，不输出伪完整截断内容。List 是一层目录；Glob 有界递归但匹配语法为 Go path.Match（* 不跨 /，无 ** 扩展）；Grep 是有界递归 literal substring、1-based 行号。搜索输出明确 complete/reasons/visited/bytes_read/skipped，目录、字节、entry、output 限制或跳过二进制/异常文件都不伪装完整。搜索路径是目录，而非单个文件。

写必须有 expected_sha256 或 create_only:true；Edit 必须 SHA-256 CAS 并唯一精确匹配，包含重叠匹配检测。实例内取消友好的写门串行化，临提交二次 hash 校验。随机独占 0600 同目录临时文件 → fsync → close → 原子 rename → 父目录 fsync；create_only 用 RENAME_NOREPLACE，缺支持不回退。临提交已知失败且清理成功为 known；泛化 rename/cleanup 不确定为 Unknown；rename 成功后 directory fsync 失败附 committed:true,durable:false 并 Unknown。settled commit 不因随后取消而被抹掉。不会创建缺失父目录，不保留旧 mode/ACL/xattrs，文件结果 0600。

Shell 只在显式开启时注册，绝对 executable + 字面 argv，不隐式 shell、不从其他工具结果自动执行命令、不按宿主 PATH 查找。默认精确空环境，不继承 os.Environ；显式传入的 ShellEnv 被复制。cwd 经同样 fd 锚定，并在 Linux fork/exec 的 chdir 阶段引用实际 `/proc/self/fd/N`（不是尚未 remap 的 ExtraFiles index），无需向 exec 后命令泄露目录 fd。需要 /proc，失败不回退路径。stdout/stderr 合并有界捕获、说明替换非法 UTF-8、标记 truncated/complete；超时取消杀 process group，leader 正常退出也清理同组后台成员，没有后台服务模式。非零 exit/timeout/cancel 都保守 Unknown，不假设没有副作用。

## 验证

使用实际 **Go 1.23.12 linux/arm64**（不是只靠默认 Go 1.27 编译）。源码包含 26 个 Test 函数，其中不支持平台专用函数由 build tag 选入；Linux 全部适用用例通过。最终覆盖率 **85.2% statements**。

| 命令 | 结果 | 原始记录 |
|---|---|---|
| `GOTOOLCHAIN=go1.23.12 go test -count=1 -coverprofile=... -v ./toolkit` | PASS，85.2% | [toolkit-test.log](/home/ubuntu/sdk-v05/results/toolkit-test.log) |
| `GOTOOLCHAIN=go1.23.12 go test -race -count=1 -v ./toolkit` | PASS，无 race | [toolkit-race.log](/home/ubuntu/sdk-v05/results/toolkit-race.log) |
| `GOTOOLCHAIN=go1.23.12 go vet ./toolkit` | PASS | [toolkit-vet-platform.log](/home/ubuntu/sdk-v05/results/toolkit-vet-platform.log) |
| Darwin arm64 / Windows amd64 `go test -c` | PASS，仅交叉编译，非运行声明 | 同上 |
| `gofmt -l toolkit/*.go` | 空，PASS | 同上 |

覆盖率原始数据：[toolkit-coverage.out](/home/ubuntu/sdk-v05/results/toolkit-coverage.out)。文件清单、hash 与函数覆盖率：[toolkit-inventory.log](/home/ubuntu/sdk-v05/results/toolkit-inventory.log)。首轮 Shell cwd 调试失败日志保留为 `toolkit-test-initial.log`，原因已修复且最终日志全绿。

临时目录 tests 包括正常 read/write/edit/list/glob/grep、路径与内部/外部 symlink 拒绝、目录/叶子 symlink RENAME_EXCHANGE 真实交换竞争、根路径替换后 fd 锚定、FIFO 不阻塞、binary/读取/结果/entries/depth 限额、Grep 不完整说明、CAS 冲突和并发单赢家、overlap edit 拒绝、取消等待写锁与读取/遍历中途取消、原子替换不暴露部分内容、确定性临时同步/关闭、rename 前后、目录同步、cleanup 故障注入、提交前后 cancel 的真值分类。Shell 仅使用本地安全 `/bin/echo`、`/bin/sh`、`/bin/sleep`、`/usr/bin/env` fixture，验证 echo/exit/env/cwd/输出限额/超时/取消杀进程组与非后台服务清理。

真实原 Engine/Gateway 集成测试证明：

1. 无 Authorizer 时，即使工具为 ReadOnly，read 仍以 Failed/ReasonDenied 拒绝，Execute 次数为 0，操作是 Denied。
2. write 在 RequireApproval 边界前文件不存在、Execute 次数为 0；宿主批准后成功；重复批准信号不重复执行，最终仅一次 Execute、一个 Succeeded NonIdempotent operation、一次 Attempt，且绑定宿主 Config.Version。
3. 默认工具与 model request 不含 Shell；所有写与 Shell schemas 能由原 Gateway 编译；无 CAS 的写在 Authorizer 前被 schema 拒绝。

## 明确边界与剩余说明

本包 **不是 OS sandbox**。CAS 只在同一个 Toolkit 内串行，并不阻止外部恶意进程在最终 hash-check 和 rename 间改文件。现存硬链接可能暴露 Root 外 inode 内容；被其他进程移走的已开目录仍由 fd 引用；不防恶意 mount 操作。Shell 的 Root 只是工作目录，进程可访问宿主文件/网络，并可能 setsid 逃逸原进程组；需宿主使用真实容器/OS 沙箱。Go context 不能强制中断卡住的内核文件系统 syscall，只在有界操作之间检查。结果 JSON 受 MaxOutputBytes 限制；错误文本另行固定短上限。

共享树 module 对比日志 [toolkit-module-check.log](/home/ubuntu/sdk-v05/results/toolkit-module-check.log) 显示当前根 go.mod/go.sum 相比 v0.4 baseline 不同：并行任务增加 yaml 并将已有 x/sys 改 direct。本人没有写这两个文件，也没有运行 go mod tidy/get；不回滚父代理/其他子任务变更。toolkit 没有使用 yaml，也未新增第三方依赖。

无阻塞项。父代理可直接集成并进行全仓集成验收。
