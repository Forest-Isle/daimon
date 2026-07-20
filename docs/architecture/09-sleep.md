# 09 · sleep — 睡眠整固

> 包路径 `internal/sleep` · 蓝图 §4.8 · **复利发生的地方**

## 职责

空闲时段的离线作业群。在没人等待时（timer 触发或 `/sleep` 按需）跑维护作业，保持世界模型连贯——补齐 embedding、同步向量 generation、重算 digest、折叠 journal、在线冲突兜底、执行 lifecycle、蒸馏技能、检测价值漂移。Memory Governance V3 把高成本 World 作业改成 `world_changes` 驱动的持久化增量任务；V4 又把不产生 change event 的 Recall Trace expiry 接入显式 backlog。进程重启、单 owner 失败或 cycle 取消都不会丢 cursor。

## 调度器

```go
// internal/sleep/sleep.go
type Job interface {
    Name() string
    Run(ctx context.Context) (string, error)  // 返回人读摘要；error 隔离不传播
}

type Summarizer interface {  // gateway provider adapter 直接满足
    Complete(ctx, systemPrompt, userMessage string) (string, error)
}

type Runner struct { mu sync.Mutex; jobs []Job }
func (r *Runner) Run(ctx) Report  // 顺序跑、逐 job 错误/panic 隔离、TryLock 互斥
```

设计纪律：

- **顺序 + 逐 job 隔离**：一个 job 失败/panic 绝不中止 cycle，坏 job 不饿死其它（`runJob` 把 panic 转 error）。
- **cycle 互斥**：`TryLock` 门控——已有 cycle 在跑则立即返回 "skipped"，绝不重叠 clobber 彼此从陈旧快照的写入。
- **确定性时钟**：lifecycle/maintenance 的 `now func()` 在 gateway 边界注入；GC 的 candidate/proposal expiry 全部使用同一 `MemoryGCOptions.Now`。

## 增量维护包装器

`IncrementalJob` 与 `OwnerIncrementalJob` 包装原有 Job，不把调度状态塞进业务实现：

```text
AcquireMaintenanceLease(job, partition)
  -> fetch world_changes after persisted cursor (default batch 500)
  -> keep relevant changes, advance scanned high-watermark
  -> first run OR relevant change OR explicit backlog ? run : no-op
  -> Complete(cursor/source_revision/stats)
     or Fail(next_run_at = exponential backoff)
```

- `(job_name, partition_key)` 各有 cursor、source revision、lease、failure count 与 next-run。
- lease 默认 3 分钟；配置 timeout 时默认 lease=2×timeout。崩溃 worker 到期后由下个 cycle 接管，旧 running run 标 cancelled。
- failure backoff 默认 1 分钟指数增长，最大 1 小时；持久化 error 只使用 `failed/timed out/cancelled` 标准文案，不复制 provider 可能含用户内容的错误。
- completion/failure 同事务要求 state row 与 running run row 各恰好更新一行；丢 lease/run 时整体回滚。
- job effects 与 cursor 各自幂等：崩溃窗口会重放同 batch，而不是跳过未完成工作。
- maintenance run history 每 job/partition 保留最近 200 条。
- OwnerIncrementalJob 为每个 exact owner 单独运行；一个 owner 的失败不会阻塞其它 partition。

## 作业清单

gateway 在 `New()` 里按序注册（`gateway.go:145-180`，+ heart 启用时追加 synthesize）：

| 作业 | 做什么 | 依赖 |
|---|---|---|
| `EmbedJob`（增量） | 按最旧优先批量补齐 memories + journal 向量；secret 排除，model/dimension 变化视为 backlog | world_changes + embedding provider |
| `VectorIndexJob`（增量） | 建立/选择 exact generation，按 change upsert/delete 派生 entry，单调推进 built-through cursor | world + VectorIndex |
| `DigestJob`（owner 增量） | 按精确 owner 重算 autobiographical 自摘要（稳定 id + CAS），继承输入最严格 sensitivity | world + summarizer |
| `DriftJob` | 检测 active 价值被近期活动矛盾 → `MarkDrifting` 撤销自治（[07-values.md](07-values.md)）| values + world + summarizer |
| `RollupJob`（owner 增量） | 折叠旧 journal（保留近期窗口 raw，折叠 ≥3 更老批次）→ 非破坏性 `rollup` 条目 | world + summarizer |
| `ReconcileJob`（owner 增量） | 在线 resolver 的离线兜底：同 owner semantic memories 检测矛盾/重复，CAS supersede 并审计 | world + summarizer |
| `LifecycleJob`（增量） | TTL/quota soft-forget、grace-period purge、pending candidate/proposal expiry，以及 30 天 Recall Trace/Feedback 明细的 500 条有界清理 | world + injected clock |
| `DistillJob` | 扫 journal 重复 ≥3 次且全 verified 的情节模式 → append-only `"distill candidate: "` decision（**仅检测，不生成/转正技能**）| world + summarizer |
| `PromoteJob` | 候选 → 生成惰性 `SKILL.md` 草稿入 `skills-staging`（窗口无关 SQL）| world + summarizer + fileDraftSink |
| `ProposalsJob` | 扫 72h 内 commitments → 生成预期提案队列（[10-proposals.md](10-proposals.md)）| commitmentSource + proposalsSink + summarizer + now |
| `DistillScreenJob` | 评审 staging 草稿质量/安全/结构 → 入 typed `promote_skill` 提案（cap 3/cycle，dismiss 14 天冷却按 slug）| stagedDraftSource + proposalsSink + summarizer + now |
| `SynthesizeRulesJob`（heart 启用时）| 从路由纠正合成 attention 规则（仅一致纠正、阈值 2、绝不重复已有规则）→ 写 `rules.yaml`（git commit）| feedbackCorrectionSource + rulesFileSink + canaryCorpus |
| `throttleEvalJob` | 刷新经济节流 gate（始终注册，enforce 关时 no-op）| gateway refresh 闭包 |

## 蒸馏闭环（本模块灵魂）

蒸馏分三段，**自治转正受金丝雀阻塞**（诚实墙）：

```
DistillJob          扫重复模式 → "distill candidate" 决策（仅检测）
    ↓
PromoteJob          候选 → SKILL.md 草稿 → skills-staging（不被加载、零执行风险）
    ↓
DistillScreenJob    LLM judge 草稿质量/安全/结构 → typed promote_skill 提案
    ↓
proposals coordinator  用户 accept → skill.PromoteDraft 确定性文件移动（staging→active）
```

**为什么不自动转正**：技能经 `read_skill` 工具懒加载、非 system-prompt 注入 → replay-Canary 无法行为级验证草稿（行为 canary 需多步轨迹执行 = §706 墙）。所以自动筛只能 judge 草稿质量 + 结构/安全校验，**最终转正是 operator 人签**（`daimon skill promote`）。这保留宪法第 4 条「不可逆永人签」——一个自动转正的技能会自治执行，是蓝图最高的"带病转正"风险。详见 [17-skills-workflow.md](17-skills-workflow.md)。

## 自治调度（§4.8）

sleep 原仅 `/sleep` 按需同步。自治调度（镜像 daily-brief/selfops timer）：

- config `agent.heart.sleep_interval_minutes`（0=off 默认 / 1440=daily）+ `sleep_idle_minutes`（idle 门）。
- `internal.sleep` timer 事件 → gateway `triggerAutonomousSleep`：先 idle 检查（`now - lastEventAt >= idle`）→ `atomic.CompareAndSwap` 守卫（in-flight 则 no-op，cycle 绝不重叠）→ `go func` 脱离短命 dispatch ctx（`context.WithoutCancel` + 有界 cycle timeout）→ `runAutonomousSleepCycle`（`sleep.Run` + proposal 投递）→ 立即返回，heart loop 永不阻塞。
- 手动 `/sleep` 与自治 cycle 共享同一守卫（不可重叠双写 world/proposals）。
- 默认 off（interval 0 → 无 timer 注册，逐字节同旧行为）。

## 无变化 no-op 与 backlog

包装器不能只看 change feed：首次运行必须建立基线；Embed/Vector/Lifecycle 还实现 `HasMaintenanceBacklog`，即使 cursor 已追平，也会继续排空旧版本 embedding、缺失 vector entry、已到期 lifecycle target。Recall Trace 是诊断派生数据，写入和清理刻意不产生 `world_changes`；Lifecycle 通过 `HasExpiredRecallTraces(now)` 单独发现它，因此“没有任何 memory change”也不会让过期 Trace 永久滞留。只有“不是首次、无 relevant change、也无 backlog”时才完成 no-op，避免每次 sleep 都调用远程 embedding/summarizer。

Gateway 当前 relevant predicate 会过滤派生写回，防自激循环：embedding job 忽略 `embedding_updated`，digest 忽略自己的稳定 digest ID，rollup 忽略 `rollup_created`，reconcile 忽略 embedding/evidence-only/digest change。

## 数据

读写 world（memories/journal/commitments/world_changes/vector/maintenance/recall trace）；写 proposals；写 `rules.yaml` 与 `skills-staging`。持久化调度表来自迁移 046/049，owner 修复迁移 051 会清空这些可重建 cursor/generation，迁移 052 增加短期 Trace 表；Trace 删除不进入 canonical change feed。

## 跨包接缝

- **→ world**：所有 job 的事实/事项/摘要读写。
- **→ proposals**：ProposalsJob / DistillScreenJob 入队。
- **→ values**：DriftJob `MarkDrifting`。
- **→ attention**：SynthesizeRulesJob 写 `rules.yaml`（闭合 feedback 回流环）。
- **→ skill**：PromoteJob 写 staging 草稿。
- **← gateway**：Summarizer（provider adapter）、now、各 source/sink 在 gateway 边界注入。

## 设计取舍 / 不变量映射

| 设计 | 对应 | 为什么 |
|---|---|---|
| 离线作业群 | 复利 | 让代理跑得越久越便宜，不阻塞事件处理 |
| 逐 job 隔离 + cycle 互斥 | 鲁棒性 | 坏 job 不饿死其它；不重叠 clobber |
| world_changes + cursor/lease | 可恢复 | 从全表轮询变为有界增量，崩溃可重放 |
| owner 独立状态 | 隔离 | 坏 owner 不阻塞健康 owner，也不跨 owner summarization |
| no-change no-op | 成本 | 没有输入变化时不调用昂贵 provider |
| 蒸馏不自动转正 | 宪法 4 + §706 墙 | 自治执行技能需行为 canary，懒加载无法行为验证 → 人签 |
| 确定性（时钟外注入）| 可回放 | jobs 可测、可金丝雀回放 |

蓝图验收：和解后矛盾记忆的 active 检索只返回 canonical 条目，历史仍可审计；连续 4 周蒸馏出 ≥1 转正技能且其后该模式零认知调用；sleep 作业全程不阻塞事件处理（独立 goroutine + 低优先级）。

下一篇：[10-proposals.md](10-proposals.md) — 预期引擎。
