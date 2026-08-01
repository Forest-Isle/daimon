# 19 · 数据层 — File-as-store、SQLite、迁移与磁盘布局

> 包路径 `internal/store` · 迁移 `internal/store/migrations/*.sql` · 蓝图 §5

## 存储原则

- 分层 canonical truth：长期记忆正文默认以 `~/.daimon/memory` 下的 Markdown/`.enc` 文件为准；SQLite 负责 Outcome、session、commitment、治理、审计、task 与事务 outbox。
- SQLite `memories`、FTS、vector 与 `memory_file_projection` 是可从 canonical 文件重建的检索/兼容 projection；`memory.storage_type=sqlite` 仅作回滚兼容。
- WAL + `MaxOpenConns(1)`：单进程顺序写，读写事务仍用 revision/CAS 防陈旧快照。
- `//go:embed migrations/*.sql`：开库时按文件名字母序执行。
- 每个 migration 的 SQL 与 `_migrations` marker 同一 transaction；失败不留下部分 schema，也不会误记已应用。
- 仅 045 及以前保留“schema 已存在”legacy 兼容；046 以后错误严格失败。
- FTS5 不可用或 query 不适配时，read path 按 source 降级 LIKE。
- 新创建数据目录 0700；DB、WAL、SHM 0600。不会擅自 chmod 已存在的共享 parent（例如 `/tmp`）。
- Canonical 与 derived 分离：FTS/vector/cursor/access stats 可重建，不能成为事实源。

## 迁移时间线（47 个文件，编号至 053）

编号跳号来自历史 squash/drop。早期三个 DROP 迁移记录了旧 IronClaw 子系统的绞杀：

| 迁移 | 动作 | 对象 |
|---|---|---|
| 013 | 清理旧 memory facts/traces/cycles | 旧认知存储 |
| 022 | 删除 RL tables | 旧强化学习 |
| 024 | 删除 KB/KG tables | 旧知识库/图谱 |
| 042 | 删除无运行时引用表 | Daimon schema 收口 |

关键 World/Memory 演进：

| migration | 主要内容 |
|---|---|
| 027 | commitments、journal 世界模型 |
| 032 | journal/commitment FTS5 |
| 035/038 | journal parent episode、value created |
| 043 | journal embedding |
| 044 | identity file outbox |
| 045 | canonical memories、memories_fts、legacy import marker |
| 046 | Memory Governance V3 fields/tables、secret-safe FTS trigger |
| 047 | 重建 canonical memory access stats |
| 048 | candidate/journal/commitment secret envelope、purge audit |
| 049 | vector entries、generation cursor、maintenance due index |
| 050 | typed review proposal backfill、candidate expiry、source uniqueness |
| 051 | exact owner repair + DB triggers；清空可重建 vector/maintenance state |
| 052 | privacy-safe recall trace/item、owner/expiry index/trigger；丢弃无法验证的旧 feedback label |
| 053 | file storage state、不可变 memory file outbox、projection checkpoint 与 owner/payload trigger |

## 核心表

### 会话、任务与 replay

| 表 | 职责 |
|---|---|
| `sessions/messages` | 对话与父链、摘要 |
| `scheduled_tasks/task_ledger/execution_events` | 定时与任务状态 |
| `agent_replays/agent_replay_events` | DB replay 侧记录 |
| `regression_corrections` | 用户纠正形成的 must-pass 集 |
| `sidechain_entries` | 子代理 sidechain |

### World operational truth 与 memory projection

```text
commitments
  id/kind/title/body/state/due/horizon/source_episode
  scope/user_id/session_id/sensitivity/revision
  encrypted_payload/key_id/nonce/version

journal
  id/episode/kind/summary/detail/occurred_at/rollup_id
  scope/user_id/session_id/sensitivity/actor_type
  embedding/model/dimension + secret envelope

memories
  id/kind/scope/owner/title/content/status/sensitivity
  importance/confidence/source/valid time/supersedes/metadata
  embedding/model/dimension
  revision/confirmation/trust/conflict/storage_tier/expires_at/actor
  encrypted_payload/key_id/nonce/version/blind_index
```

file 模式下 `memories` 是 canonical 文件的可变检索/兼容 projection；`journal` 是 append-only 事件/审计；`commitments` 是有状态事项。owner/sensitivity 在三者间一致，不能再把 commitment 当作无 owner 全局数据。

### Canonical memory files 与投递

| 对象 | 职责 |
|---|---|
| `memory_storage_state` | 记录进程级 `file|sqlite` 模式与规范化 root |
| `memory_file_outbox` | 与 `world_changes` 同事务写入的不可变 put/delete CAS intent；仅 lease/retry/result 可变 |
| `memory_file_projection` | 最近已知落盘 hash/revision/path checkpoint；可重建 |
| `users/<owner-hash>/topics/*.md` | user public/private canonical memory |
| `sessions/<owner-hash>/topics/*.md` | session public/private canonical memory |
| `global/topics/*.md` | global public/private canonical memory |
| `*.enc` | secret envelope；不含 title/content 明文 |
| `MEMORY.md` | owner manifest；生成物，不是 truth |

写入先在 Outcome transaction 内追加 `world_changes` 与 outbox intent，再用完整文件 hash 做 CAS，通过同目录临时文件、file fsync、atomic rename、directory fsync 落盘。进程 crash 后可幂等续投；外部编辑导致 hash 不符时进入 terminal conflict，绝不覆盖人工内容。public/private 升级为 secret 时同一 intent 还会 CAS 删除旧 `.md` 路径。

召回、list/get 前会扫描 canonical 文件：人工编辑更新 SQLite projection 并清除过期 vector，人工删除将对应 memory 标记为 forgotten。扫描拒绝 traversal、非 regular file、final/parent symlink；owner 与 sensitivity 不能通过文件编辑降级或跨分区移动。

### Memory governance

| 表 | canonical/derived | 职责 |
|---|---|---|
| `memory_candidates` | canonical decision state | 尚未批准的事实；与正常 recall/index 隔离 |
| `memory_evidence` | canonical audit | memory 为什么可信；append-only、去重 |
| `memory_relations` | canonical audit/state | duplicate/supersedes/contradicts/supports/coexists/uncertain + endpoint revisions |
| `memory_decisions` | canonical audit | policy/人工决定、actor、reason codes、episode |
| `world_changes` | canonical append-only event | aggregate/owner/change/revision 的增量输入 |
| `memory_purge_audit` | canonical tombstone audit | hard purge 后不含正文的 owner/reason/revision 记录 |
| `memory_feedback` | quality signal | trace/memory/owner hash/feedback；detail 仅 SHA-256 |
| `memory_access_stats` | derived quality state | recalled/selected count、last feedback |

### Recall quality diagnostics

| 表 | 保留期 | 内容 |
|---|---:|---|
| `recall_traces` | 30 天 | exact owner/data use/intent、query SHA-256 + byte count、ranking version、candidate/selected count、source count/latency、created/expires |
| `recall_trace_items` | 随父级 | source + aggregate id、original/selected rank、有限枚举 drop reason、fusion/relevance/quality/feedback/planner/diversity/final 数值 |

两表明确不含 query/title/content/embedding/provider error。父表 owner shape 由 052 trigger 断言，items 通过 FK `ON DELETE CASCADE`；读取先绑定 exact principal 并在一个事务快照中返回。Feedback 写事务必须同时验证 trace 未过期、owner 完全一致，非 missing 还要验证 `source='memory'` membership。

### Proposal

`proposals` 由 033/036/039/046/050 演进：

```text
id/title/body/action_plan/urgency/state/timestamps
action_kind/action_ref
scope/user_id/session_id/sensitivity
source_kind/source_ref/revision
```

`memory_candidate` 与 `memory_relation` source 有 partial unique index，确保每个治理对象只有一个人工决定入口。secret proposal 只保存 generic 文案与 reference。

### 派生检索与维护

| 表 | 职责 | 重建方式 |
|---|---|---|
| `memories_fts/journal_fts/commitments_fts` | lexical candidate | trigger + rebuild；secret 条件排除 |
| inline `embedding` columns | canonical row 的派生向量 | EmbedJob |
| `vector_index_generations` | building/active/retired/failed、model/dim/cursor | full rebuild |
| `vector_index_entries` | generation 内 exact scan document | full/incremental sync |
| `maintenance_job_state` | job+partition cursor/lease/backoff | 从 world_changes 重建 |
| `maintenance_runs` | 有界运行历史 | 可删除 |
| `recall_traces/recall_trace_items` | 短期可观测 projection | 30 天后由 Lifecycle 删除；不是 canonical truth |

`idx_vector_index_one_active_backend` 保证 exact backend 只存在一个 active generation。activation 与 retire 同 transaction；失败继续使用旧 generation。

## Owner shape 的数据库不变量

迁移 051 对 memories、journal、commitments、proposals、memory_candidates、world_changes、memory_purge_audit 建 BEFORE INSERT/UPDATE trigger：

```sql
global  => user_id='' AND session_id=''
user    => user_id!='' AND session_id=''
session => session_id!=''
```

升级先把 legacy malformed rows 修成可解释 partition：ownerless user -> global；缺 session_id 的 session -> user/global；global 清空 owner ids；user 清空 session。随后删除 vector generation 与 maintenance cursor/run，因为它们可重建且旧 partition key 已失真。

## Migration 原子性与 050 fail-closed

`applyMigration`：

```text
BEGIN
  execute whole migration SQL
  INSERT _migrations(name)
COMMIT
```

任一 SQL、marker insert 或 commit 失败都 rollback。050 backfill 只跳过已存在的 matching typed source；若 `proposal_<candidate-id>` 被无关 legacy row 占用，INSERT 主键冲突使 migration 整体失败，candidate expiry 等前序更新也回滚。它不会用 `INSERT OR IGNORE` 静默制造“pending candidate 无 review proposal”。

052 同样在一个 migration transaction 内创建 Trace schema，并清除 V3 时代无法证明 exact-owner trace membership 的 `memory_feedback` 明细与 `memory_access_stats.last_feedback`。访问/入选计数与 canonical memory 保留；这样升级后不会让无证据旧标签继续影响 V4 排序。

## Secret envelope 的物理形态

secret 自由文本不留在普通列：

| aggregate | 清空列 | 保留可查询 metadata |
|---|---|---|
| memory/candidate | title/content/source/metadata | id/kind/owner/status/sensitivity/revision/expiry |
| journal | summary/detail | id/episode/kind/owner/time |
| commitment | title/body/horizon | id/kind/state/due/owner/revision |

密文列保存 AES-256-GCM ciphertext、key id、nonce、version；memory/candidate 还有 HMAC blind index。AAD 绑定 aggregate purpose 与 owner metadata。`ConfigureSecretStorage` transaction 验证所有 secret 行 envelope 完整且 visible text 空，再切 live codec；之后 WAL TRUNCATE checkpoint + VACUUM 清除旧 page/frame。

## FTS trigger 安全

046 会先删除旧 trigger、清空 FTS，再只从 `sensitivity!='secret'` row 回填。每种 aggregate 的 update trigger 先删旧 index row，再以 sensitivity 条件选择性插入新 row。因此：

- public/private -> secret：旧 FTS 文本被删除；
- secret -> public/private：当前明文列存在时才入索引；
- delete：索引行级联删除；
- secret 从未因 generic update trigger 被重新插回。

Private 仍可进 owner-scoped FTS；private 是访问策略，不是静态加密级别。

## Hard purge 级联

永久 purge 在一个 transaction 内：先写 `memory_purge_audit`，再删除 FTS、evidence、relations、candidates、access stats、feedback、vector entries 与 memory row。audit 只保留 memory id、exact owner、sensitivity、reason、actor、prior revision、time，不保留正文。

Bulk forget 是 soft transition，不立即物理删除。GC 默认先 active->forgotten/warm，再等 grace period 才 hard purge。

## `~/.daimon` 布局

```text
~/.daimon/                         0700（新建时）
├── data/
│   ├── daimon.db                 0600
│   ├── daimon.db-wal             0600
│   └── daimon.db-shm             0600
├── world/
│   ├── identity/                 Git 可回滚 Markdown
│   ├── values/                   价值条目
│   └── memory.key                默认 32-byte AES key，0600
├── memory/                       canonical long-term memory（默认）
│   ├── global/topics/*.md|*.enc
│   ├── users/<owner-hash>/topics/*.md|*.enc
│   ├── sessions/<owner-hash>/topics/*.md|*.enc
│   └── */MEMORY.md               生成 manifest，非 canonical
├── memory-v1/                    可选 legacy Markdown 只读导入源
├── attention/rules.yaml
├── skills/                       active
├── skills-staging/               inert draft
└── replays/YYYY-MM-DD.jsonl      public/private 或 secret-redacted replay
```

若使用 `DAIMON_MEMORY_SECRET_KEY`，raw key 不在 state directory。Soul export manifest 会标记是否包含 `world/memory.key`；使用 env key 时必须单独备份。SQLite 与 key 没有在线跨文件 snapshot protocol，导出前需停止 runtime。

## 幂等与 CAS 机制

- Outcome：`journal_outcome_<episodeID>` claim-first。
- Candidate：owner/kind/sensitivity/content/source 派生 ID；重复请求不重复审计。
- Evidence：`UNIQUE(memory_id,evidence_type,evidence_ref,payload_hash)`。
- Typed proposal：`UNIQUE(source_kind,source_ref)` partial index。
- Memory update/forget/conflict：`WHERE id=? AND revision=?`，要求一行。
- Relation：endpoint revision 写入 relation，审核时重新比较。
- Vector generation：building->active CAS，active cursor 单调 advance。
- Maintenance：lease owner CAS；state/run row 同事务检查。
- Legacy import：source path + content hash marker，源文件不删。
- Memory file outbox：world-change seq 确定性 id、完整文件 expected/content hash、immutable payload、lease/backoff、crash replay。
- Identity outbox：episode+ordinal 确定性 id + expected/content hash。
- Event：source+dedup key unique。
- Hold：pending->executing CAS。

## 运维与恢复

- `daimon memory migrate-sqlite` 将旧 SQLite canonical memory 导出并验证后切换 file 模式。
- `daimon memory rebuild-index` 从 canonical 文件重建 SQLite/FTS projection；`verify` 校验路径、hash、checkpoint 与未决投递。
- `daimon memory status` 查看 canonical 文件/root/bytes、projection/outbox、sensitivity/tier、DB、Trace、active generation、cursor/lease/backoff。
- `daimon memory trace <id> --user U [--session S]` 只读 exact-owner 的无正文排序证据。
- `daimon memory eval --details` 在临时 DB 执行 deterministic quality/safety gates，不读取生产数据库。
- `daimon memory vector-rebuild --model M --dimension D` 重建派生 index；失败不影响 truth/旧 generation。
- `daimon memory gc` 默认 dry-run；`--apply` 后逐项 revision-CAS。
- migration 失败时先修复冲突数据再重开；不要手工插入 `_migrations` 绕过严格 migration。
- secret key 缺失时 metadata/lifecycle admin 仍可工作，但任何需要解密的读取 fail closed。

## 设计取舍

| 设计 | 原因 |
|---|---|
| file-as-store memory + SQLite operations | 记忆可直接阅读、编辑、备份和版本控制，同时保留 Outcome/governance 的事务边界 |
| transactional CAS outbox | 解决 SQLite transaction 与文件原子替换之间的 crash/冲突一致性 |
| strict post-045 migrations | 治理 schema 不能靠错误字符串“猜已应用” |
| code + DB 双 owner validation | 防未来 raw SQL/新调用方绕开领域校验 |
| secret 字段 envelope | copied DB 不能直接恢复 secret 正文 |
| FTS/vector 派生 | 索引损坏不污染 truth |
| exact vector backend | 当前规模运维简单；ANN 达阈值再替换 seam |
| world_changes 而非全表轮询 | bounded、可续跑、可观测 |
| purge tombstone 无正文 | 审计需求与真正删除折中 |

下一篇：[20-security-governance.md](20-security-governance.md) — 安全与治理。
