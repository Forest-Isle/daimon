# 10 · proposals — 预期与人工决策引擎

> 包路径 `internal/proposals` · gateway 接线 `proposals_wiring.go` · 蓝图 §4.9

## 职责

Proposal 是 Daimon 统一的人签队列。它既承载“代理主动建议下一步”，也承载 Memory Governance V3 中“不确定事实/冲突需要谁来裁决”的 typed reference。Proposal 不成为第二个事实仓库：candidate/relation 的正文留在 World，proposal 只保存通用说明、owner/sensitivity 与 source reference。

## 核心类型

```go
type Proposal struct {
    ID, Title, Body, ActionPlan string
    ActionKind string // episode|promote_skill|memory_candidate|memory_relation
    ActionRef  string
    Urgency    int
    SourceCommitment string
    State      string // pending|accepted|dismissed|expired
    Scope      world.MemoryScope
    UserID, SessionID string
    Sensitivity world.MemorySensitivity
    SourceKind, SourceRef string
    Revision int
    CreatedAt, ExpiresAt, DecidedAt int64
}
```

Owner 由 caller principal 或 source commitment/candidate/relation 的 owner 决定，不能由不可信模型任意指定。secret proposal 必须引用受保护 aggregate，title/body/action plan 被替换为通用文案，避免把密文正文复制进第二张表。

## 状态机

```text
                         ┌─ episode goal
                         ├─ deterministic skill promotion
pending -- accepted ----─┼─ deterministic candidate promotion
    │                    └─ relation resolution
    ├── dismissed ---------- cooldown / reject / keep both
    └── expired ------------ delivery/GC time gate
```

- `ListPending(ctx, now)`：仅返回 owner 可见且 `expires_at=0 || >now` 的 pending 行。
- `Decide(ctx, id, state, now)`：revision/CAS 状态转移，恰好更新一行。
- `RecentlyDismissedTitles`：普通预期提案的 14 天冷却。
- candidate proposal 与 candidate 共享 30 天期限，并由 lifecycle 同事务过期。
- `(source_kind, source_ref)` 对 `memory_candidate|memory_relation` 全生命周期唯一。

## 四类 typed action

| action_kind | source | 接受行为 | 事务边界 |
|---|---|---|---|
| `episode` | sleep/selfops/普通建议 | `RunInternalEpisode(ActionRef)` | 先 Decide，后执行 |
| `promote_skill` | DistillScreen | `skill.PromoteDraft(slug)` | 文件校验/移动与 Decide 不同存储域 |
| `memory_candidate` | MemoryWritePolicy | `DecideMemoryCandidate(..., true)` | candidate/memory/evidence/proposal/change 同一 World 事务 |
| `memory_relation` | ConflictResolver | `ResolveMemoryRelation(...)` | relation/memory/proposal/change 同一 World 事务 |

unknown kind 一律 error 且保持 pending。历史空 `action_kind` 仍解释为 episode，仅用于旧数据兼容。

## Memory candidate 闭环

```text
model inference
  -> memory_candidates(pending)
  -> proposals(action_kind=memory_candidate, source_ref=candidate_id)
  -> Telegram/CLI user decision
       accept -> deterministic canonical promotion + user evidence
       dismiss -> candidate=rejected
  -> proposal terminal + decision/change audit
```

候选创建与 typed proposal 创建在同一事务。候选 deterministic ID 重试不会重复写 proposal/decision/change。接受前必须同时验证：

1. caller 对 exact owner 可写；
2. sensitivity/use policy 允许读取候选；
3. candidate 仍 pending 且未过期；
4. 恰好一个相同 source 的 proposal 仍 pending；
5. promotion 过程中所有 conflict/CAS 不变量成立。

任一失败整事务回滚。proposal 缺失时不会“直接相信候选”绕过人签。

## Memory relation 闭环

`contradicts/uncertain` 写时冲突会同时：保留两条 active memory、把两端置 `needs_review`、写 revision-pinned relation、创建 `memory_relation` proposal。

- accept + left/right：所选 canonical 清 conflict，另一条 CAS supersede。
- dismiss/keep-both：两条保留 active，清 conflict flag，relation rejected。
- relation 任一端 revision 已变化：stale，拒绝决定。
- proposal ID/source/owner/sensitivity 不匹配：原始冲突写即回滚，不能留下无法审核的 relation。

Proposal 只显示 reference；CLI `daimon memory conflicts` 在 owner 授权后读取 relation endpoint，secret 还需 `--include-secret --user`。

## 普通预期闭环

### 产生

- `ProposalsJob` 扫 72 小时内 commitments，生成 episode proposal。
- `DistillScreenJob` 审查 staging skill，生成 `promote_skill` proposal。
- SelfOps 可产生 health proposal。

### 投递

`proposalDeliverer` 使用 send-then-mark：先向 Telegram 发送 `[做 / 不做]`，再写 `delivered_at`。进程在二者之间崩溃可能重复投递，因此语义是 at-least-once；mutex 只消除同进程并发双发窗口。

### 决策协调

Gateway `proposalCoordinator` 按 action kind 分派。`memory_candidate`/`memory_relation` 将最终状态更新交给 World 的单事务方法；通用 proposal 则调用 proposals Store。

## exactly-once 的准确边界

状态决定本身是 CAS/exact-once，双击不会重复消费。但普通 `episode` action 仍是先将 proposal 标 accepted，再点燃执行；若点燃失败，没有通用 outbox 把 proposal 自动退回 pending。`promote_skill` 会先验证 action ref 与 handler，再 Decide，最后执行确定性文件移动；因此坏引用不会被消费，但文件移动失败仍可能留下 accepted proposal，文件系统与 SQLite 也不共享事务。

这不是 memory review 的问题：candidate/relation 的 proposal state 与对应 World mutation 在同一 SQLite transaction，因此没有“proposal accepted 但 memory 未改变”的窗口。

## Owner 与隐私

- Proposal 查询、Get、Decide 均使用与 World 一致的 owner visibility。
- source commitment 会强制继承其 owner 与更严格 sensitivity。
- 匿名 caller 只能看 global public proposal；private 需要 authenticated user。
- secret proposal 仅保存 generic prompt + typed source ref，不保存 secret title/body/action plan。
- proposal terminal row 保留作为审计；candidate terminal payload retention 由 World 决定，当前没有单独终态 TTL。

## 数据

- 033：基础 `proposals`。
- 036：`delivered_at`。
- 039：`action_kind/action_ref`。
- 046：owner、sensitivity、source kind/ref、revision。
- 050：candidate/relation typed backfill、source 唯一索引。
- 051：owner shape repair 与 insert/update triggers。

## 跨包接缝

- **← sleep/selfops**：普通预期与 skill proposal 入队。
- **← world**：candidate/relation proposal 与事实 mutation 同事务创建/决定。
- **→ agent**：episode accept 点燃 internal episode。
- **→ skill**：promote_skill accept 确定性移动 staging draft。
- **→ channel**：Telegram inline 投递；TUI `/proposals` 查看。
- **→ CLI**：`daimon proposals` 处理普通队列，`daimon memory ...` 处理 memory review。

## 设计取舍

| 设计 | 理由 |
|---|---|
| Proposal 只存 reference | 避免事实正文/secret 被复制成第二真相源 |
| action/source 双类型 | action 决定执行器，source 保留 provenance |
| source 唯一索引 | 一个治理对象只能有一个人工决定入口 |
| owner/sensitivity 继承 | 决策队列不能绕开 World 隔离 |
| memory 决策同事务 | 关闭 accepted-without-effect 窗口 |
| 普通提案保留已知失败窗口 | 不为单机本地 Agent 引入通用分布式 outbox；文档诚实暴露 |

下一篇：[11-replay.md](11-replay.md) — 回放评测。
