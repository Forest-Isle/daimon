# 19 · 数据层 — SQLite、迁移、磁盘布局

> 包路径 `internal/store` · 迁移 `internal/store/migrations/*.sql` · 蓝图 §5

## 存储原则

- **单一 SQLite 文件**：`~/.daimon/data/daimon.db`（legacy `~/.ironclaw/ironclaw.db`）。
- **WAL 模式 + 单写**：world 是唯一真相（宪法第 1 条），单写者免并发冲突。
- **嵌入迁移**：`//go:embed migrations/*.sql`，DB 打开时**字母序自动应用**（`store` 包）。
- **FTS5 优雅降级**：启动探测 FTS5，不可用回退 LIKE。
- **store 保持 clock-free**：时间戳由调用方传入（如 `costs.OccurredAt`），便于确定性测试。

## 迁移时间线（39 文件，编号至 045）

编号有跳号（002-005/007/011 缺）= 历史 squash/drop。**三个 DROP 迁移是绞杀者改造的拆除现场**——旧 IronClaw 子系统被逐表移除：

| 迁移 | 动作 | 拆除对象 |
|---|---|---|
| `013_cleanup_legacy` | DROP | `memories` `cognitive_cycles` `memory_facts*` `fact_embeddings*` `agent_traces` |
| `022_drop_rl_tables` | DROP | `rl_bandit_arms` `rl_*`（强化学习子系统）|
| `024_drop_knowledge_tables` | DROP | `kb_*`（知识库）`kg_*`（知识图谱）|

新世界模型从 `027` 起建立。下表按子系统归组现役表：

## 表清单（按子系统）

### 会话 / 任务（001/016-021/025）

| 表 | 迁移 | 职责 |
|---|---|---|
| `sessions` | 001 +016(parent)+017(summary) | 会话；父链 `idx_sessions_parent` + 增量摘要 |
| `messages` | 001 | 消息历史 |
| `scheduled_tasks` | 001 / 025 | 定时任务 |
| `tool_log` | 001 | 工具调用日志 |
| `task_checkpoints` | 018 | 任务 checkpoint |
| `task_ledger` | 019 | 任务账本（state/parent/kind 索引）|
| `execution_events` | 020 | 执行事件 |
| `agent_replays` / `agent_replay_events` | 021 | 回放录制（DB 侧）|
| `sidechain_entries` | 015 | 子代理链（agent_id/chain_id）|

### 世界模型（027/032/035/038/043-045 — [06-world.md](06-world.md)）

```sql
-- 027_world_model.sql
commitments(id, kind, title, body, state, due_at, horizon, source_episode, ...)
  -- kind: project|promise|deadline|watch|routine; state: active|waiting|done|dropped
journal(id, episode_id, kind, summary, detail, occurred_at, rollup_id)
  -- kind: outcome|decision|correction|rollup
memories(id, kind, scope, user_id, session_id, title, content, status,
         sensitivity, importance, confidence, valid_from, valid_to, ...)
  -- kind: semantic|episodic|procedural|profile|autobiographical
```

- `032_world_fts`：`journal_fts` / `commitments_fts`（FTS5 虚表）+ ai/ad/au 触发器同步。
- `035_journal_parent`：`parent_episode_id` 列 + 索引（父子情节链）。
- `038_value_created`：journal 扩 `value_created_usd` 列（[12-economy.md](12-economy.md)）。
- `043_journal_embedding`：journal 扩 `embedding` BLOB。
- `044_world_identity_outbox`：`world_identity_outbox(id, episode_id, ordinal, path, content, expected_hash, content_hash, state, attempts, last_error, created_at, applied_at)`；同一 Outcome 事务持久化 identity 文件替换 intent，`UNIQUE(episode_id, ordinal)` 保证确定性编号，state 为 `pending|failed|applied|conflict`。
- `045_memory_v2`：新建 canonical `memories` / `memories_fts` / `memory_legacy_imports`，为 journal 补 scope/owner/embedding version，并把历史 `journal.kind=fact` 一次性搬到 memories 后删除原行。

`memories` 是可变长期知识聚合：active 内容在 owner/scope/kind 下精确去重，supersede/forget 都只软失效，历史行保留。journal 从 045 起只承担 append-only 情节/审计，不再存可变 fact。

### 行动层（028 — [08-action.md](08-action.md)）

```sql
-- 028_action_ledger.sql
trust_ledger(action_class, context_key, attempts, verified_ok, corrected, level, ...)
  -- PK(action_class, context_key); level: 0..3 trust 等级
undo_journal(receipt_id PK, tool_name, undo_spec, created_at, expires_at, undone_at)
holds(id PK, receipt_id, tool_name, payload, execute_at, state, ...)
  -- state: pending|executing|executed|failed|recalled
```

- `040_undo_episode`：undo_journal 扩 `episode_id` 列（episode-linked undo）。

### 注意力 / 心脏（029/030/031）

| 表 | 迁移 | 职责 |
|---|---|---|
| `events` | 029 | 事件心脏；`idx_events_unrouted` 支撑崩溃恢复扫 unrouted（[02-heart.md](02-heart.md)）|
| `attention_feedback` | 030 | 路由反馈回流（[03-attention.md](03-attention.md)）|
| `follow_ups` | 031 | 续跑队列（due 索引）|

### 提案 / 经济（033/034/036/037/039）

| 表 | 迁移 | 职责 |
|---|---|---|
| `proposals` | 033 +036(delivered_at)+039(action_kind/action_ref) | 提案队列（[10-proposals.md](10-proposals.md)）|
| `costs` | 034 | 成本台账（occurred/class 索引，[12-economy.md](12-economy.md)）|
| `regression_corrections` | 037 | 回归纠正（按录制 session id 键控，[11-replay.md](11-replay.md)）|

### 工作流 / 迁移兼容 / 邮件（006-013/023/026/041）

| 表 | 迁移 | 职责 |
|---|---|---|
| `workflow_step_cache` | 026 | workflow replay cache（[17-skills-workflow.md](17-skills-workflow.md)）|
| `memory_index` | 006 +009 +023(temporal) | **仅迁移兼容**：导入旧 Markdown 时恢复 kind/sensitivity/validity，不参与新版召回/写入 |
| `memory_fts` / `memory_embeddings` | 006 | 旧 schema 遗留，新版无运行时读写；canonical 索引是 `memories_fts` 与 memories/journal 内联 embedding |
| `memory_access_log` / `memory_access_stats` | 008 +013(rename) | 历史表，新版无运行时读写 |
| `memory_audit_log` | 012 | 历史表，新版审计通过 append-only journal correction/outcome |
| `permission_audit_log` | 014 | 权限审计 |
| `reflection_tracker_state` | 010 | 反思追踪 |
| `mail_state` | 041 | IMAP 邮件源 UID 游标（mail 感官源）|

## ~/.daimon 磁盘布局

```
~/.daimon/                  ← 整目录 git 化（vcs，自我修改可逆）
├── data/
│   └── daimon.db           单一 SQLite（WAL）
├── world/
│   ├── identity/           身份 Markdown（world_edit 写，git 可 revert）
│   └── values/             价值条目（[07-values.md]）
├── memory/                旧 Markdown（只读导入源，可不存在）
├── attention/
│   └── rules.yaml          路由规则（synthesize 追加，git 可 revert）
├── skills/                 active 技能（被加载）
├── skills-staging/         蒸馏草稿（inert，绝不加载）
└── replays/                telemetry JSONL 录制语料
```

`appdir.go` 解析路径（`BaseDir`/`SkillsDir`/`SkillsStagingDir`）。git 化让身份/规则/技能三类自我修改各有 revert（[20-security-governance.md](20-security-governance.md)）。

## 幂等机制

- **journal outcome 幂等**：`ApplyOutcome` 用 `journal_outcome_<episodeID>` 哨兵 id，重投跳过（[06-world.md](06-world.md)）。
- **memory 精确去重**：active memory 以 kind/scope/owner/content hash 唯一，重复 remember 返回既有 id。
- **legacy import 幂等**：`memory_legacy_imports(source_path, content_hash, memory_id)` 记录导入版本，重启不反复写入，源文件不删除。
- **identity outbox 幂等**：intent id 为 `identity_outbox_<episodeID>_<ordinal>`；当前文件已等于 `content_hash` 时只补记 applied，等于 `expected_hash` 时原子替换，两者都不等则保留外部修改并转 `conflict`。pending/failed 在后续 episode 重试。
- **events 去重**：`UNIQUE(source, dedup_key)` INSERT OR IGNORE（[02-heart.md](02-heart.md)）。
- **hold CAS**：`ClaimHold` pending→executing 原子转移，绝不双发。
- **FTS5 触发器**：journal/commitments 增删改自动同步虚表。

## 设计取舍 / 不变量映射

| 设计 | 对应 | 为什么 |
|---|---|---|
| 单 SQLite + WAL 单写 | 宪法 1/6 | world 唯一真相，本地主权，无外部 DB |
| 嵌入迁移字母序自动应用 | 可复现 | 启动即 schema 最新，无手工迁移 |
| legacy schema 限定为迁移边界 | 绞杀者 | 新路径只读 canonical 表，同时不丢升级前数据 |
| store clock-free | 可测 | 时间由调用方传，确定性断言 |
| SQLite outbox 桥接 identity 文件 | 原子交账 | DB 与文件系统不能共享事务；先固化 intent，再以哈希 CAS 安全重放 |

下一篇：[20-security-governance.md](20-security-governance.md) — 安全与治理。
