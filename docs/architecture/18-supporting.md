# 18 · 支撑包 — config / embedding / hook / mcp / session / vcs / 等

> 包路径 `internal/{config,embedding,feature,hook,mcp,session,appdir,userdir,vcs,store,telemetry,taskruntime,errors,netdial,util}`

本篇汇总不属于认知主路径、但被 gateway 装配依赖的叶子/支撑包。每个只给职责 + 关键签名 + 接缝。

## config — 分层配置

```go
// internal/config/config.go
type Config struct {
    LLM, Telegram, TUI, Agent, Store, Memory, Tools, Server, Health,
    Log, Telemetry, Skills, Agents, Permissions, Hooks, Economy ...
}
func ExpandEnv(data []byte) []byte  // ${VAR} → os.LookupEnv，缺失保留原样
```

- 拆分多文件（`config_agent.go`/`config_channels.go`/`config_infra.go`/`config_permissions.go`/`config_tools.go`/`config_hooks.go`）守体量红线。
- `${VAR}` 环境展开（`envVarPattern`）——凭据（DeepSeek/Telegram/OpenAI key）从环境注入，不硬编码；启用 admin 时，未解析的 `server.token` 占位符会校验失败。
- `validate.go`：加载时校验。`watcher.go`：文件变更热重载 → `OnReload` 回调路由（gateway 注册）。
- `EconomyConfig.Prices`：per-MTok 费率 map；`ThrottleConfig.Enforce` 默认 false（[12-economy.md](12-economy.md)）。
- `MemoryConfig`：`ContextTokenBudget` 是单个 episode 的 Relevant Memories 估算 token 上限（默认 1200）；`SemanticRetrieval` 与 OpenAI/本地 embedding 字段控制 World 语义通道；`StorageDir` 仅供旧 Markdown 迁移，不是运行时存储。secret key 不进 YAML：默认 `~/.daimon/world/memory.key`，或 `DAIMON_MEMORY_SECRET_KEY` 64 个 hex 字符。已删除的 Memory V1 键会在加载时告警。

## embedding — 通用向量 Provider

```go
// internal/embedding
type Provider interface {
    Embed(ctx context.Context, text string) ([]float32, error)
    Model() string
    Dimensions() int
}
```

OpenAI provider 支持自定义 base URL、重试和 batch index 完整性校验；`CachedProvider` 使用 512 项有界 LRU、按 model+content hash 键控、singleflight 合并并发 miss，并在 batch 内合并重复输入，避免常驻 daemon 随查询数无限增存或同一 query 突发重复付费。本地 Ollama provider 以 lazy warm-up 形式探测/可选拉取模型。

World 在 `memories` 和 `journal` 上持久化 model + dimension，增量 `EmbedJob` 按最旧记录优先补齐并优先走 batch API。`VectorIndexJob` 再把 canonical embedding 同步到可重建 generation；当前 `ExactVectorIndex` 是 SQLite `O(N)` cosine backend，`SetVectorIndex` 是未来 ANN 注入边界，不代表已经实现 sqlite-vec。`secret` 不进入 pending/FTS/vector，写回时也再次 fail-closed；`private` 可进入 owner-scoped embedding，因为 private 不等于 local-only。

## feature — 特性开关

```go
// internal/feature
type Registry  // 布尔开关注册表
```

核心系统默认开（memory/skills/multi-agent）；`selfops` 默认关。`InitFeatures` 装配，新增特性须更新 `subsystem_feature.go`（CLAUDE.md 维护约定）。

## hook — 钩子链

```go
// internal/hook
type Hook        // pre/post tool use
HookInterceptor  // 内置 hook（injector_git/injector_workdir 注入上下文）
userHookInterceptor  // 用户 YAML hook（user_hooks.go）
```

- `injector_git.go` / `injector_workdir.go`：工具调用前注入 git 状态 / 工作目录上下文。
- `user_hooks.go`：用户配置的 YAML hook（pre/post），`safety.go` 安全校验。
- `audit.go` / `audit_db.go`：审计 sink（DB 持久化）。
- `precompact_preserver.go`：上下文压缩前保留关键信息。
- 挂在拦截链 hook/user_hooks 段（[15-tools.md](15-tools.md)）。

## mcp — Model Context Protocol

```go
// internal/mcp
// client：连外部 MCP server 拉工具 → adapter 注入 registry
// server：daimon 自身作为 MCP server 暴露能力（daimon mcp serve）
```

`InitMCP` 装配（`subsystem_mcp.go`）。外部 MCP 工具经 adapter 包成 `tool.Tool` 注入注册表。Daimon 自身作为 server 时，`daimon mcp serve --user-id U [--session-id S]` 把 principal 注入 memory tool；`--session-id` 必须搭配 user，完全不绑定 owner 时只暴露 global public memory。**注意**：交互认证的外部 MCP server 在 headless/cron 运行可能缺失。

## session — 会话

```go
// internal/session
type Manager  // sessions/messages 持久化
```

`InitDatabase` 内构造。父链（session_chain）+ 增量摘要（previous_summary）支撑长对话压缩（[16-channels-agent.md](16-channels-agent.md)）。

## legacy memory — 仅剩迁移边界

`internal/memory`、Cortex、`FileMemoryStore`、事实抽取/lifecycle 和 Agent 侧第二条融合链已全部删除。运行时长期记忆只由 `internal/world` 管理，一次 RRF 融合 memories/journal/commitments 与低权重 archive；`memory` 工具和 MCP search 也都读写该存储。

唯一兼容面是启动时幂等扫描 `memory.storage_dir` 下的旧 Markdown，导入 `memories` 并用 `memory_legacy_imports` 记录 content hash。共享去重行按 import marker 引用计数保护，文件 A→B→A 用派生版本 ID 保留完整历史；importer 不会 supersede native memory。旧 ownerless user/session scope 只在 adapter 内显式映射 global，并留下 `legacy_scope` metadata；运行时不再接受 `scope=user,user_id=''` 通配语义。单文件损坏只告警不阻断其余文件，源文件保留；也可手动执行 `daimon memory migrate-legacy [--source DIR]`。历史 `memory_index` 仅用于迁移时恢复 kind/sensitivity/validity，不参与日常写入或召回。

## appdir / userdir — 磁盘布局

```go
// internal/appdir/appdir.go
const DirName = ".daimon"   // LegacyDirName = ".ironclaw"
const DBName  = "daimon.db" // LegacyDBName  = "ironclaw.db"
func BaseDir() string         // ~/.daimon
func SkillsDir() string        // ~/.daimon/skills（active）
func SkillsStagingDir() string // ~/.daimon/skills-staging（inert 草稿）
```

`~/.daimon` 整目录 git 化（[13-selfops.md](13-selfops.md)）。完整布局见 [19-data-layer.md](19-data-layer.md)。`userdir` 为用户级路径解析。

## vcs — git 门面

```go
// internal/vcs/vcs.go (leaf, os/exec 调 git, 全 LC_ALL=C)
func EnsureRepo(dir) error                  // 幂等初始化
func Commit(dir string, paths ...string) error  // 路径限定提交
func Log(dir, path) (...)
func RevertFileToPrevious(dir, path) error  // 按文件自身历史 git log -n 2 -- path
func hasCommits(dir) (bool, error)
```

`~/.daimon` 自我修改可逆性基底——身份/技能/规则各有 revert CLI（[20-security-governance.md](20-security-governance.md)）。全 path `--` 守卫无 argument injection。episode 外的 `world_edit` 成功后直接 best-effort `EnsureRepo`+`Commit`；episode 内则先事务入 identity outbox，文件成功落盘后再做同样的路径限定 commit（失败仅 warn，不改变已提交 Outcome）。

## store — 数据库底座

SQLite 打开 + 嵌入迁移（`internal/store/migrations/*.sql`）字母序自动应用。每个 migration 的 SQL 与 `_migrations` marker 在同一 transaction；失败不会留下部分 schema。新建 data dir 为 0700，DB/WAL/SHM 为 0600，WAL 单写。详见 [19-data-layer.md](19-data-layer.md)。

## telemetry — 录制

```go
// internal/telemetry
// 订阅 EventBus → 写 JSONL replays/（jsonl.go）
// replay.go：录制语料源（被 internal/replay 消费，[11-replay.md]）
```

`InitTelemetry`（gateway 装配序第 3 位）。写 JSONL 前分类 public/private/secret：private 本地保留但 training-ineligible；secret 清空 prompt/messages/tool payload/reply，只留 redacted metadata。读取侧按 session 传播最严格分类，DPO 再做 eligibility gate。详见 [11-replay.md](11-replay.md)。

## taskruntime — 任务账本

```go
// internal/taskruntime/ledger.go
type Ledger  // 任务运行账本（checkpoint/状态转移）
```

`gateway.NewLedger`（装配序第 6 位）。`finishInbound` 用其做 task checkpoint + scheduler 状态转移（[14-gateway.md](14-gateway.md)）。

## errors / netdial / util — 微叶子

| 包 | 职责 |
|---|---|
| `errors` | 哨兵错误 + 包装约定 |
| `netdial` | 网络拨号控制（超时/受限） |
| `util` | 通用小工具（无业务逻辑） |

## 跨包接缝

- **config → 全子系统**：装配读配置；`OnReload` 热重载路由。
- **hook → tool**：拦截链 hook 段。
- **mcp → tool**：外部工具 adapter 注入。
- **embedding → world / sleep**：查询向量与后台 memories/journal backfill。
- **vcs → world/skill/attention**：自我修改可逆性。
- **telemetry ← EventBus → replay**：录制语料。

## 设计取舍 / 不变量映射

| 设计 | 对应 | 为什么 |
|---|---|---|
| config 多文件拆分 | 体量红线 | 单文件不超 500 行 |
| 凭据走 ${VAR} 环境 | 宪法 6 本地主权 | 密钥不进代码/配置仓 |
| vcs leaf + LC_ALL=C | 确定性 | git 输出 locale 无关，path `--` 防注入 |
| legacy 只保留幂等导入 | 绞杀者收口 | 运行时单一后端，升级不丢历史数据 |

下一篇：[19-data-layer.md](19-data-layer.md) — 数据层与迁移。
