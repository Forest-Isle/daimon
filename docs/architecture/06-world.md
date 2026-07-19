# 06 · world — 世界模型

> 包路径 `internal/world` · 蓝图 §4.4 · **唯一事实源**

## 职责

代理的传记、当下与记忆的唯一权威来源。宪法第 1 条「状态在外」的物理载体——一切持久信息住在这里，上下文是从它重组出来的缓存。验收：杀掉一切运行时内存，仅凭 `~/.daimon` 重启，代理对"我是谁/在帮你做什么/上周发生了什么"三问的回答与重启前一致。

## 四个聚合

```
~/.daimon/world/
  identity/                 身份层（月级变化）—— 代理可自编辑的 markdown，git 仓库
    digest.md               人/代理维护的稳定身份摘要，Composer 直接用
  values/                   价值层（见 07-values，物理同住）
                            ─────────────────────────────
SQLite (data/daimon.db):
  memories                  长期记忆：可变、带 scope/owner/有效期/敏感度
  commitments               事项层（天级变化）：项目/承诺/截止/观察/例程
  journal                   日志层（append-only）：情节 outcome + 决策 + 纠正 + rollup
  world_identity_outbox     identity 文件替换 intent（随 Outcome 原子入队）
```

### 身份层（文件）

```go
type Identity struct { Dir string }
func (i Identity) Digest() string  // 读 <dir>/digest.md
```

身份层是 git 仓库化的 markdown（`daimon world history/revert` 可回滚）。Composer 每轮直接读 `digest.md`；Sleep `DigestJob` 不改身份文件，而是按 owner partition 生成 canonical autobiographical memory。episode 内的 `world_edit` 不直接改文件：它以最终文件内容 + SHA-256 前置/目标哈希生成 `identity.write` mutation，随 Outcome 事务写入 outbox；提交后才原子替换文件并做路径限定的 Git commit。

### 事项层（commitments 表）

```go
type Commitment struct {
    ID, Kind, Title, Body, State, Horizon, SourceEpisode, DueAt string
    CreatedAt, UpdatedAt string
}
```

- `Kind`：`project | promise | deadline | watch | routine`
- `State`：`active | waiting | done | dropped`
- 检索默认排序：有 due 的在前、due 升序、updated 降序、title 升序。

### 记忆层（memories 表）

```go
type MemoryRecord struct {
    ID, Title, Content, UserID, SessionID, Source, SourceEpisode string
    Kind        MemoryKind        // semantic|episodic|procedural|profile|autobiographical
    Scope       MemoryScope       // session|user|global
    Status      MemoryStatus      // active|superseded|forgotten
    Sensitivity MemorySensitivity // public|private|secret
    Importance  int
    Confidence  float64
    ValidFrom, ValidTo, SupersedesID, EmbeddingModel string
    EmbeddingDimension int
}
```

`Remember` 对相同 owner/scope/kind/title/content 的 active 记录幂等；`SupersedeMemory` 原子失效旧记录并写新版本；`ForgetMemory` 只做软失效。session 查询同时核对 sessionID 与 userID；user scope 只读当前 owner，并兼容迁移期 `user_id=''` 的本地旧数据；secret 默认不进入自动召回。

### 日志层（journal 表，append-only）

```go
type JournalEntry struct {
    ID, EpisodeID, Kind, Summary, Detail, OccurredAt, RollupID string
    Scope, UserID, SessionID string
}
```

`Kind` 取值与用途：

| kind | 来源 | 说明 |
|---|---|---|
| `outcome` | 情节交账 | id 为 `journal_outcome_<episodeID>`（确定性，幂等 claim）|
| `decision` | 决策记录 / distill 候选 | distill 候选 summary 前缀 `"distill candidate: "` |
| `correction` | 用户纠正 | 关联回归集（replay） |
| `rollup` | sleep rollup | 折叠旧条目的摘要 |

旧 `fact.upsert` / `fact.delete` 仅保留为内部兼容 mutation，实际落到 `memories`；`AppendJournal(kind=fact)` 也会归一到 canonical memory。journal 不再承担可变事实存储。

## 核心接口

### Mutation — Outcome.WorldWrites 的元素

```go
type Mutation struct {
    Op     string          // memory.remember|supersede|forget | commitment.* | journal.append | identity.write
    Target string          // 更新/删除的目标 id
    Body   json.RawMessage // 操作载荷
}
```

`applyMutations`（`world.go:540`）按 Op 分派。未知 Op 报错（整事务回滚）。

### Apply / ApplyOutcome — 事务性交账

```go
func (s *Store) Apply(ctx, episodeID string, muts []Mutation) error          // 纯 mutation
func (s *Store) ApplyOutcome(ctx, episodeID string, muts, summary, meta) error // 情节交账
```

`ApplyOutcome` 是情节退出契约的落点（[04-episode.md](04-episode.md)）：

1. **先 claim outcome marker**：`claimOutcomeJournal` 用 `INSERT OR IGNORE` 写确定性 id `journal_outcome_<episodeID>`。返回 `claimed=false` 意味着该情节 outcome 已记录过（崩溃重投 / 并发双发），**mutation 不再应用**——把幂等保证落到事实层，而非仅内核层。这关键，因为部分 mutation（如 `commitment.create`）非幂等。
2. claim 成功才 `applyMutations`。模型提交的 owner id 不可信：memory/journal 的 scope owner 由 Episode `OutcomeMeta` 覆盖；supersede/forget 先在事务内验证目标可见性。`identity.write` 不在事务中碰文件系统，只向 `world_identity_outbox` 写入可幂等重放的 intent；因此 memories、commitments、journal 和 identity 写入意图与 Outcome 全成或全回滚。
3. 一个事务，全成或全回滚。

事务提交后，episode runner 调 `ApplyIdentityOutbox`：当前文件哈希等于 `expected_hash` 时用临时文件 + `fsync` + rename 原子替换；已等于 `content_hash` 时视为崩溃后的幂等成功；两者都不等时保留磁盘内容并将行标成 `conflict`。普通 I/O 失败标成 `failed`，下个 episode 会重试 pending/failed 行。同一 episode 对同一路径的连续 append 会投影之前暂存的最终内容，避免相互覆盖。

`OutcomeMeta` 写入 outcome 条目的 detail（按优先级单槽：salvaged > auto_closed > tool_failures > unverified_actions）+ 专列 `parent_episode_id`（迁移 035）+ `value_created_usd`（迁移 038）：

```go
type OutcomeMeta struct {
    Salvaged          bool    // 框架兜底（模型没调 episode_close）
    AutoClosed        bool    // 无工具纯对话由框架干净收尾
    ToolFailures      int     // 工具调用出错数（干净执行信号）
    UnverifiedActions int     // 未客观验证的受治理行动数（§4.8 distill 候选）
    ParentEpisodeID   string  // 子情节的父链
    ValueCreatedUSD   float64 // 自报价值
}
```

### Retrieve — 跨层混合检索

```go
type Query struct {
    Text string; Limit int; Kinds []string; IncludeRolledUp bool
    Scopes []MemoryScope; UserID, SessionID string; IncludeSecret bool
}
type Hit struct { Source, ID, Kind, Title, Text, OccurredAt, Scope string; Score float64 }
func (s *Store) Retrieve(ctx, q Query) ([]Hit, error)
func (s *Store) RetrieveWithTrace(ctx, q Query) ([]Hit, RetrievalTrace, error)
```

`retrieve.go` 在 memory lexical、memory semantic、journal lexical、journal semantic、commitments lexical 五个主通道上做一次 **RRF 融合**（k=60），并用 kind、importance、confidence、时效和 query 覆盖率做温和重排。所有 scope/owner/status/sensitivity 过滤都在 SQL candidate generation 前完成。FTS5 出错或对 CJK 命中为空时降级 LIKE；单源错误写入 trace，成功源的候选不会被丢弃。

默认 `IncludeRolledUp=false` 时，rollup 摘要走主通道，已折叠原文仍从 `journal_archive` 低权重返回，避免摘要遗漏造成“存着但想不起来”；显式 `IncludeRolledUp=true` 才把原文恢复为普通 journal 权重。

### ContextAssembler — episode 召回门面

```go
func (a *ContextAssembler) AssembleContext(ctx, RecallRequest) (ContextPack, error)
```

Assembler 以真实 trigger 为主查询（自治 goal 只补充语义），只调用 `RetrieveWithTrace` 一次；RRF 完全归 World 所有，不在 Agent/Assembler 二次融合。随后按 title+detail 内容相似度跨聚合去重，并在 `TokenBudget`（默认 1200 个估算 token）与 `Limit`（默认 8）下截断打包。估算对 CJK 采用每 rune 一个 token 的保守策略；`RecallTrace` 在 prompt 外提供逐源候选数/耗时/错误、入选数、重复丢弃与预算丢弃。部分检索错误与仍可用的 pack 一起返回，由调用方告警后继续降级服务。

### 记忆生命周期与兼容边界

模型 schema 只暴露 `memory.remember` / `memory.supersede` / `memory.forget`。精确重复不会新增行，但会保守合并策略：只允许升级 sensitivity、importance 与 confidence，不能借去重降密。旧 `fact.*` op 仍可接收历史调用，但只映射到 `memories`，且调用方 id 若碰到 append-only journal 行会 fail-closed。reconcile 只在同一 owner partition 内比较 semantic memories，失效记录和 correction 审计都保留。

### Rollup — 非破坏性折叠

```go
func (s *Store) Rollup(ctx, summary string, foldedIDs []string) (rollupID, error)
```

sleep 的 `RollupJob` 每次只处理一个精确 owner partition，把旧 journal 条目折叠成一条同 scope 的 `rollup` 摘要，给每个被折叠条目盖 `rollup_id`（**标记而非删除，detail 可追溯**）。混合 owner 的折叠会直接拒绝；UPDATE 里重新断言资格，选择后状态变化则整体回滚。

### 窗口无关查询

`ListOutcomes` / `ListDistillCandidatesWithoutDraft` 在 SQL 里按 kind 过滤，**不受 journal 增长影响**。embedding job 用 journal + active memories 的统一 pending 查询，按最老记录优先，并把 model/dimension 不匹配视为待重建，避免新流量让历史记录永久饥饿。

## 自编辑工具

模型通过三个工具直接读写世界（Letta/MemGPT 路线，`subsystem_tool.go:67-69` 注册）：

- `world_read`：读 identity digest / commitments / journal，或通过 `section=search` 做跨 memories/journal/commitments 排名检索；`include_rolled_up=true` 把 archive 原文恢复为普通权重。
- `commitment`：create/update/list 事项（受治理，Reversible）；episode 内写入先暂存，list 投影暂存 mutation，Outcome 成功时才提交。
- `world_edit`：写 identity markdown（受治理，git 仓库化即天然 undo，`daimon world revert`）；episode 内经 identity outbox 提交，episode 外保留即时写语义。
- `memory`：save/search/delete/list canonical memories；save/delete 在 episode 内暂存，search/list 投影暂存 mutation，delete 是可恢复软失效。

## 数据

`commitments` / `journal`（迁移 027）；FTS5 `journal_fts` / `commitments_fts`（迁移 032）；identity 文件写入意图 `world_identity_outbox`（044）；canonical `memories`、`memories_fts`、owner/scope、embedding version 与 legacy import marker（045）。详见 [19-data-layer.md](19-data-layer.md)。

## 跨包接缝

- **← episode**：`ContextAssembler`/`CommitmentsDigest`/`Identity.Digest` 供 Composer 组装；`ApplyOutcome` 是交账落点；`ApplyIdentityOutbox` 在事务提交后落实文件 intent。
- **← sleep**：reconcile（记忆和解）、rollup（折叠）、digest（维护 autobiographical memory）、embed（补齐向量）、distill（扫候选）全读写 world。
- **← tool**：`world_read`/`world_edit`/`commitment` 工具。
- **→ vcs**：identity 文件改动经 `vcs.Commit` 落 git。

## 设计取舍 / 不变量映射

| 设计 | 对应 | 为什么 |
|---|---|---|
| 四聚合 + 唯一事实源 | 宪法 1「状态在外」 | 丢上下文不丢事实；连续性测试 |
| claim-first 幂等 | heart at-least-once | 崩溃重投不双应用非幂等 mutation |
| owner stamping + append-only 审计 | 不变量 1/4 | 模型给的 owner/id 不可信，越权目标与审计覆盖都 fail-closed |
| rollup 标记而非删除 | 可追溯 | 折叠后 detail 仍可恢复 |
| 事实经交账 WorldWrites 进入 | 宪法 7 | 退役 per-message LLM 抽取，由情节交账自报 + sleep 兜底 |
| identity intent 事务入队 + 哈希 CAS | 宪法 1/3/4 | SQLite 与文件系统不能同事务；outbox 关闭崩溃窗口且绝不覆盖外部修改 |

下一篇：[07-values.md](07-values.md) — 价值模型。
