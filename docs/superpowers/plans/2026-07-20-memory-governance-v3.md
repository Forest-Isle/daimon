# Memory Governance V3 Implementation Plan

## 依赖图

Task 0 -> Task 1 -> Task 2 -> Task 3 -> Task 4 -> Task 5 -> Task 6 -> Task 7

## Tasks

### Task 0: 基线、Migration 与即时泄漏收口 [独立]

- 扩充 migration/atomicity/owner/secret/prompt-injection 基线。
- 将新 migration 执行与版本记录置于同一事务。
- 收紧数据目录/DB 权限。
- 修正 FTS secret trigger 并补 replay secret redaction/training eligibility 最小闭环。

### Task 1: Owner、Policy、Revision 与 Change Log [依赖: Task 0]

- 新增 Owner/Principal/DataUse/DataHandlingPolicy。
- Commitment、Proposal 增加 owner/sensitivity/revision/source。
- Memory 增加 revision/confirmation/trust/conflict/tier/expiry。
- 新增 `world_changes` 与事务内 change 记录。
- 更新所有 commitment、proposal、heart、digest、search 调用链。

### Task 2: Candidate、Evidence、CommandService 与工具收口 [依赖: Task 1]

- 新增 memory_candidates、memory_evidence、decision audit。
- 实现纯确定性 MemoryWritePolicy。
- 引入 actor/evidence/write context，并接入 ApplyOutcome。
- 拆分 memory read/write/forget/update/restore surface；保持 read-your-writes。
- 无证据模型写入进入 candidate，显式/验证写入进入 canonical memory。

### Task 3: 在线冲突、Relations、CAS 与 Prompt Trust [依赖: Task 2]

- 新增 memory_relations 与统一 relation taxonomy。
- 实现 write-time conflict resolver、revision CAS、restore。
- 不确定关系进入 owner-aware proposal。
- 实现 current-turn conflict filter。
- 将记忆渲染为结构化引用数据并增加 instruction boundary。

### Task 4: RecallPlanner、Reranker、Diversity 与反馈 [依赖: Task 3]

- 规则式 RecallPlanner 与 source/kind 权重。
- 扩展候选 feature/score breakdown 和 trace。
- deterministic reranker、MMR/source quota。
- memory access stats、feedback 与 explain/benchmark 能力。

### Task 5: Privacy、Replay/DPO、Lifecycle 与 Purge [依赖: Task 4]

- FTS/embedding/remote/replay/DPO 全链路 DataHandlingPolicy。
- Secret envelope codec、KeyProvider、blind index、迁移和恢复边界。
- Replay classification/redaction/encryption eligibility；DPO 默认排除敏感样本。
- TTL/quota/warm/purge、bulk forget、storage report、GC dry-run、索引级联清理。

### Task 6: VectorIndex 与 Incremental Maintenance [依赖: Task 5]

- VectorIndex interface、exact backend、generation health/rebuild 边界。
- 所有 embedding provider bounded cache + singleflight。
- maintenance_job_state/runs、cursor、lease、retry、per-job timeout。
- Embed/Reconcile/Rollup/Digest 改为 world_changes 驱动的增量任务。

### Task 7: 全面验证、文档同步与交付 [依赖: Task 6]

- 1k/10k/100k 检索与存储 benchmark。
- 全仓 test/race/vet/build，故障注入和升级测试。
- 更新 README、架构文档、配置、CLI、面试分析文档。
- 审查 dirty/untracked、提交全部分支产物并保留主工作区用户改动。

## 阶段门禁

- 每个 Task 必须以相关测试通过和独立 commit 结束。
- 后一 Task 不得通过兼容分支绕开前一 Task 的 canonical API。
- 行为迁移必须提供旧库升级测试；敏感数据迁移必须先验证再清理。
- 若 sqlite-vec 原型不能稳定跨平台构建，保留 exact backend，不阻塞治理闭环。
