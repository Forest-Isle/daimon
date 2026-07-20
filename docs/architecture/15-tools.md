# 15 · tool — 工具层与拦截链

> 包路径 `internal/tool` · 蓝图 §6「保留：拦截链迁出至 action」

## 职责

工具实现 + 拦截链骨架 + 权限引擎 + 沙箱后端。工具直接在宿主执行（文件工具有路径围栏，但无 OS 级隔离除非走 seatbelt 后端）。行动治理（可逆性/trust/hold/undo）作为拦截链一段从这里挂入（[08-action.md](08-action.md)）。

## 核心类型

```go
// internal/tool/tool.go
type Tool interface {
    Name() string
    Description() string
    InputSchema() map[string]any
    Execute(ctx, input []byte) (Result, error)
    RequiresApproval() bool
}

type ToolCapabilities struct {
    IsReadOnly      bool           // 只读无副作用
    IsDestructive   bool           // 可能不可逆变更
    RequiresNetwork bool
    ApprovalMode    string         // "never" | "always" | "auto"
    ParallelSafety  ParallelSafety // "never" | "safe" | "path_scoped"
}
```

可选接口（鸭子类型，按需实现）：
- `ReadOnlyTool` / `CapableTool`：声明只读 / 富能力 → 决定并发安全。
- `PathScopedTool`：`ExtractPaths` → 写文件工具（file_write/edit）按路径去重，允许并行写不同文件、阻止并发写同文件。
- `AvailableTool`：运行时可用性（外部 binary/shell 可能缺失）。

`Registry`（`sync.RWMutex` map）：`Register`/`Get`/`All`/`UnregisterByPrefix`。`Get` 排除不可用工具。

## 路径围栏

```go
func ResolveWorkPath(ctx, path string) (string, error)  // 拒绝逃出工作目录的 .. / 绝对路径
```

`resolvePathInRoot`：`filepath.Rel(root, resolved)`，若 `rel == ".."` 或前缀 `../` 或绝对 → 报错 "escapes working directory"。这是文件工具的字符串级围栏；undo executor 的 `fencedRealPath` 再加 `EvalSymlinks` 父目录重校验闭中间 symlink 逃逸（[08-action.md](08-action.md)）。

## 拦截链

```go
type ToolInterceptor interface {
    Name() string
    Intercept(ctx, call *ToolCall, next InterceptorFunc) (*ToolResult, error)
}
type InterceptorChain struct { ... }  // 反序包裹 final func
```

**确切链序**（`subsystem_tool.go:185-223`）：

```
permission → hook → user_hooks → read_before_edit → [verify] → [audit] → action → activity
```

| 段 | 拦截器 | 职责 |
|---|---|---|
| permission | `PermissionInterceptor` | 权限引擎决策 + 审批（notifier/approver/audit sink/decision reporter）|
| hook | `HookInterceptor` | 内置 hook（git/workdir 上下文注入）|
| user_hooks | `userHookInterceptor` | 用户 YAML hook（pre/post tool use）|
| read_before_edit | `ReadBeforeEditInterceptor` | 编辑前确认已读 |
| verify | `VerifyInterceptor`（条件）| 写类工具后客观判据（test/lint/build 提示）|
| audit | `AuditInterceptor`（条件）| 审计日志 |
| **action** | `action.Interceptor` | **可逆性分类 + trust + hold + undo + receipt**（[08-action.md](08-action.md)）|
| activity | `ActivityInterceptor` | 最内层，包真实执行最紧，只报通过 permission/hook 的工具 |

action 段在 permission 放行后、activity 之前——只看到被许可的调用与原始执行结果。

## 内置工具

`InitTools` 按配置注册（`subsystem_tool.go`）：

| 类别 | 工具 | 说明 |
|---|---|---|
| 世界模型 | `world_read` `world_edit` `commitment` | 读写三层世界；`world_read section=search` 支持排名检索（[06-world.md](06-world.md)）|
| 价值 | `values` | 读写用户价值条目 |
| Shell | `bash`（channel-routing backend）`test_run` | host/seatbelt 后端路由 |
| 文件 | `file_read` `file_write` `file_edit` `file_patch` `file_list` | 路径围栏 |
| 代码探索 | `grep`(GrepCode) `find_symbol` `list_imports` `semantic_search` | 语义搜索需嵌入索引 |
| 网络 | `http` | 需审批 |
| 通讯 | `email`（SMTP 配置时）| 审批经 compensable hold 窗口 |
| 记忆 | `memory` | 查/更新 World 内的 canonical 长期记忆（[06-world.md](06-world.md)）|
| 元 | `tool_search`（DeferredCatalog）| 按需加载工具目录 |
| 子代理 | `workflow`（multiAgent 就绪时）| 子代理编排 |
| 内核保留 | `episode_close` | episode 运行时注入（非 registry）|

### Episode 内 World mutation 缓冲

`episode.Runner` 在 ctx 中安装每 episode 独占的 `WorldMutationBuffer`。`commitment create/update`、`world_edit` 与 `memory save/delete` 检测到该缓冲区后，只生成 `world.Mutation`，不立即改 SQLite/文件系统；`commitment list` 与 `memory search/list` 都会投影本 episode 的暂存变更，因此具备 read-your-writes。`close` 将缓冲 mutation 合并进 Outcome，再由 `world.ApplyOutcome` 把 memories、commitments、journal 与 identity outbox 原子提交。若 provider、工具或 Outcome 事务失败，暂存写随 ctx 丢弃，不会留下与 journal 脱节的记忆。

`memory search` 无论命中与否都返回 `Recall trace: <id>`。后续 `memory feedback` 必须引用该 exact-owner、未过期 Trace；非 `missing` 还必须引用 Trace 中真实出现的 canonical memory。这样零结果能提交 `missing`，伪造/跨 owner/过期/未召回 ID 则在 World 事务内 fail closed。

`world_edit` 暂存的是同一路径的“最终完整内容”，而不是不可幂等的 append 操作；连续 append 会先读取之前的暂存投影。事务只写 identity outbox，提交后的原子文件替换、哈希冲突检测和 Git commit 由 episode runner 完成。未处于 episode ctx 时，这些工具保持即时写行为，兼容 CLI/直接调用方。

`world_read section=search` 接收 `query`、`kinds`、`limit` 与 `include_rolled_up`。默认不返回已被 rollup 表示的源 journal 行；显式历史调查才打开 `include_rolled_up`。

## 沙箱后端

```go
shellBackend := NewChannelRoutingBackend(NewHostShellBackend(), NewSeatbeltShellBackend(),
    cfg.Tools.Exec.Backend == "seatbelt")
```

- `HostShellBackend`：直接 shell。
- `SeatbeltShellBackend`：macOS `sandbox-exec` 沙箱。
- `ChannelRoutingBackend`：按 channel class 路由——远程/定时/internal/background 强制 sandbox，本地按配置默认。sandbox 不可用时非本地来源 fail-closed；只有本地 seatbelt opt-in 可降级 host + 警告。

## 权限引擎

`PermissionEngine`（`permissions.go`）：按 `PermissionRule`（tool/pattern/path）+ `ToolCapabilities` + channel class profile 决策（autonomous / 需审批）。`NewGatewayToolApprover` 用 Telegram inline 审批（替内存 always-approve）。

## 后台索引

codebase index（嵌入）在 gateway-lifetime ctx 上独立 goroutine 跑（不在 30s init 预算内）——初始全仓索引数百文件每 chunk 一次网络嵌入，不能在 init 内完成，也不阻塞启动；查询嵌入用 per-call ctx 尊重取消。

## 跨包接缝

- **→ action**：行动拦截器挂在链上。
- **→ world / values**：world、commitment 与 memory 工具都通过 World 读写；episode ctx 中的变更先经 mutation buffer 暂存。
- **← gateway**：`InitTools` 装配；notifier/approver/audit sink 由 gateway 提供。
- **→ mcp**：MCP 工具经 adapter 注入 registry。

## 设计取舍 / 不变量映射

| 设计 | 对应 | 为什么 |
|---|---|---|
| 拦截链正交 | 可扩展 | permission/hook/verify/action/audit 解耦 |
| 路径围栏 | 安全 | 文件工具不逃出工作目录 |
| 远程触发强制 seatbelt | 宪法 4 分域 | 远程 bash 是真实 RCE 风险面 |
| 能力模型（IsDestructive/ParallelSafety）| 前瞻性 | 并发安全 + 审批策略派生 |

下一篇：[16-channels-agent.md](16-channels-agent.md) — 渠道与运行时集成。
