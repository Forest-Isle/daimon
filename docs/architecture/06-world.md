# 06 · world — 世界模型

> 包路径 `internal/world` · 蓝图 §4.4 · **唯一事实源**

## 职责

代理的传记、当下与记忆的唯一权威来源。宪法第 1 条「状态在外」的物理载体——一切持久信息住在这里，上下文是从它重组出来的缓存。验收：杀掉一切运行时内存，仅凭 `~/.daimon` 重启，代理对"我是谁/在帮你做什么/上周发生了什么"三问的回答与重启前一致。

## 三层结构

```
~/.daimon/world/
  identity/                 身份层（月级变化）—— 代理可自编辑的 markdown，git 仓库
    digest.md               sleep 维护的压缩摘要，Composer 直接用
  values/                   价值层（见 07-values，物理同住）
                            ─────────────────────────────
SQLite (data/daimon.db):
  commitments               事项层（天级变化）：项目/承诺/截止/观察/例程
  journal                   日志层（append-only）：情节 outcome + 决策 + 事实
```

### 身份层（文件）

```go
type Identity struct { Dir string }
func (i Identity) Digest() string  // 读 <dir>/digest.md
```

身份层是 git 仓库化的 markdown（`daimon world history/revert` 可回滚）。`digest.md` 由 sleep 的 `DigestJob` 重算，Composer 注入。episode 内的 `world_edit` 不直接改文件：它以最终文件内容 + SHA-256 前置/目标哈希生成 `identity.write` mutation，随 Outcome 事务写入 outbox；提交后才原子替换文件并做路径限定的 Git commit。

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

### 日志层（journal 表，append-only）

```go
type JournalEntry struct {
    ID, EpisodeID, Kind, Summary, Detail, OccurredAt, RollupID string
}
```

`Kind` 取值与用途：

| kind | 来源 | 说明 |
|---|---|---|
| `outcome` | 情节交账 | id 为 `journal_outcome_<episodeID>`（确定性，幂等 claim）|
| `decision` | 决策记录 / distill 候选 | distill 候选 summary 前缀 `"distill candidate: "` |
| `correction` | 用户纠正 | 关联回归集（replay） |
| `fact` | `fact.upsert` | 可检索事实，FTS5 索引；reconcile 处理矛盾/去重 |
| `rollup` | sleep rollup | 折叠旧条目的摘要 |

## 核心接口

### Mutation — Outcome.WorldWrites 的元素

```go
type Mutation struct {
    Op     string          // commitment.create | commitment.update | journal.append | fact.upsert | fact.delete | identity.write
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
2. claim 成功才 `applyMutations`。`identity.write` 不在事务中碰文件系统，只向 `world_identity_outbox` 写入可幂等重放的 intent；因此 commitments、facts、journal 和 identity 写入意图与 Outcome 全成或全回滚。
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
type Query struct { Text string; Limit int; Kinds []string; IncludeRolledUp bool }
type Hit struct { Source, ID, Kind, Title, Text, OccurredAt string; Score float64 }
func (s *Store) Retrieve(ctx, q Query) ([]Hit, error)
```

`retrieve.go` 实现 **FTS5（BM25）+ 向量 RRF 融合**（k=60），跨 journal + commitments 检索。FTS5 不可用时降级 LIKE，malformed query 再降级。默认 `IncludeRolledUp=false`：无论空查询、FTS/LIKE 还是语义检索，已经被 rollup 表示的源 journal 行都不再重复召回；审计/历史场景可显式设 true。

### ContextAssembler — episode 召回门面

```go
func (a *ContextAssembler) AssembleContext(ctx, RecallRequest) (ContextPack, error)
```

Assembler 以真实 trigger 为主查询（自治 goal 只补充语义），从 `Retrieve` 取得 canonical World 候选，再与 Agent 提供的 legacy Cortex/session/user 候选做加权 RRF 融合。随后按 title+detail 内容相似度跨源去重，并在 `TokenBudget`（默认 1200 个估算 token）与 `Limit`（默认 8）下截断打包。估算对 CJK 采用每 rune 一个 token 的保守策略；`RecallTrace` 在 prompt 外提供 world/legacy 候选数、入选数和丢弃数，便于定位召回质量。World 检索失败会连同仍可用的 legacy pack 一起返回错误，让调用方显式告警后降级。

### 事实安全：upsert / delete 的 kind 守卫

`upsertFact` / `deleteFact` 都带 `kind='fact'` 守卫：模型在 `episode_close` 的 `fact.upsert` WorldWrite 里能放任意 id，若指向非 fact 行（outcome/decision/correction 是 append-only 审计），delete 匹配不到、insert 主键碰撞、整事务失败——**fail-closed，审计行永不被破坏**（不变量 1/4）。

### Rollup — 非破坏性折叠

```go
func (s *Store) Rollup(ctx, summary string, foldedIDs []string) (rollupID, error)
```

sleep 的 `RollupJob` 把旧 journal 条目折叠成一条 `rollup` 摘要，给每个被折叠条目盖 `rollup_id`（**标记而非删除，detail 可追溯**）。UPDATE 里重新断言资格（只折 `rollup_id=''` 且非 fact/rollup 的行），资格在选择后变了则整体回滚——摘要绝不声称覆盖了没盖到的条目。facts（如自摘要单例）与既有 rollup 永不折叠。

### 窗口无关查询

`ListOutcomes` / `ListDistillCandidatesWithoutDraft` / `ListFacts` 在 SQL 里按 kind 过滤，**不受 journal 增长影响**——distill 检测要跨多情节看重复模式，固定的全 kind 切片会让累积的 decision/fact 把 outcome 挤出可见窗口。`ListDistillCandidatesWithoutDraft` 还 `NOT EXISTS` 排除已有 `distill_draft_<id>` 标记的候选，最老优先，消除饥饿。这些前缀（`"distill candidate: "` / `"distill_draft_"`）是与 `internal/sleep` 的磁盘契约。

## 自编辑工具

模型通过三个工具直接读写世界（Letta/MemGPT 路线，`subsystem_tool.go:67-69` 注册）：

- `world_read`：读 identity digest / commitments / journal，或通过 `section=search` 做跨 journal/commitments 排名检索；`include_rolled_up=true` 仅用于显式历史追溯。
- `commitment`：create/update/list 事项（受治理，Reversible）；episode 内写入先暂存，list 投影暂存 mutation，Outcome 成功时才提交。
- `world_edit`：写 identity markdown（受治理，git 仓库化即天然 undo，`daimon world revert`）；episode 内经 identity outbox 提交，episode 外保留即时写语义。

## 数据

`commitments` / `journal`（迁移 027）；FTS5 `journal_fts` / `commitments_fts`（迁移 032）；journal 扩列 `parent_episode_id`（035）、`value_created_usd`（038）；identity 文件写入意图 `world_identity_outbox`（044）。详见 [19-data-layer.md](19-data-layer.md)。

## 跨包接缝

- **← episode**：`ContextAssembler`/`CommitmentsDigest`/`Identity.Digest` 供 Composer 组装；`ApplyOutcome` 是交账落点；`ApplyIdentityOutbox` 在事务提交后落实文件 intent。
- **← sleep**：reconcile（事实和解）、rollup（折叠）、digest（重算 identity）、distill（扫候选）全读写 world。
- **← tool**：`world_read`/`world_edit`/`commitment` 工具。
- **→ vcs**：identity 文件改动经 `vcs.Commit` 落 git。

## 设计取舍 / 不变量映射

| 设计 | 对应 | 为什么 |
|---|---|---|
| 三层 + 唯一事实源 | 宪法 1「状态在外」 | 丢上下文不丢事实；连续性测试 |
| claim-first 幂等 | heart at-least-once | 崩溃重投不双应用非幂等 mutation |
| fact 守卫 + append-only 审计 | 不变量 1/4 | 模型给的 id 不可信，审计行 fail-closed 保护 |
| rollup 标记而非删除 | 可追溯 | 折叠后 detail 仍可恢复 |
| 事实经交账 WorldWrites 进入 | 宪法 7 | 退役 per-message LLM 抽取，由情节交账自报 + sleep 兜底 |
| identity intent 事务入队 + 哈希 CAS | 宪法 1/3/4 | SQLite 与文件系统不能同事务；outbox 关闭崩溃窗口且绝不覆盖外部修改 |

下一篇：[07-values.md](07-values.md) — 价值模型。
