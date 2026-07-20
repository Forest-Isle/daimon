# Memory Quality V4 Implementation Plan

## 依赖图

```text
Task 0 ─┬─> Task 3 ─> Task 4 ─┐
Task 1 ─┘                     ├─> Task 6 ─> Task 7
Task 2 ─────────────> Task 5 ─┘
```

## Tasks

### Task 0：规格、基线与不变量 [独立]

- 冻结 V3 Recall/Precision/F1/MRR 与 benchmark 基线。
- 写入 V4 design/plan，明确隐私、失败与非目标。
- 确认主工作区用户改动与 V4 worktree 隔离。

### Task 1：Recall Trace 存储基础 [独立]

- 新增 trace/item migration、owner trigger、expiry/FK indexes。
- 实现 privacy-safe save/get/validate/prune API。
- 增加 migration、授权、无明文、过期与 cascade 测试。

### Task 2：评测框架与 Corpus [独立]

- 增加 nDCG、per-query result、p50/p95。
- 增加 stale/owner/secret safety 指标。
- 扩充 CN/EN、paraphrase、current-turn、privacy 与 injection fixtures。

### Task 3：Trace 在线接入与 Feedback 强校验 [依赖: Task 1]

- `RetrieveWithTrace` best-effort 保存 trace。
- Feedback 验证 trace owner、expiry 与 trace item membership。
- 保证成功候选不因 trace 写入失败而丢失。

### Task 4：Current-Turn Claim 过滤 [依赖: Task 0, Task 2]

- 实现确定性 extractor 与 conservative comparator。
- 接入 ContextAssembler，并保留 lexical fallback。
- 增加中英文、同值、无关、temporal/coexist 回归测试。

### Task 5：有界 Feedback 排序与审核 [依赖: Task 1]

- 实现 owner-scoped feedback aggregate。
- 将 multiplier 纳入 score breakdown，固定上下界与 ranking version。
- stale/wrong 更新 owner-scoped `last_feedback` 作为 review-worthy 标记；没有替代 memory 时不创建伪 relation，也不自动删除 canonical memory。

### Task 6：生命周期与运维入口 [依赖: Task 3, Task 5]

- 增加 trace expiry maintenance。
- 增加 `daimon memory trace` 与 `daimon memory eval`。
- 扩充 status 输出与配置/帮助文本。

### Task 7：验证、文档与交付 [依赖: Task 4, Task 6]

- 运行 retrieval quality/safety gates 与容量 benchmark。
- 运行相关 race、全仓 test/vet/build、migration/fault injection。
- 使用实现完整性检查和 doc-updater 同步所有文档。
- 审查 dirty/untracked，提交全部 V4 产物，不合并主工作区。

## 阶段门禁

- Trace 表不得保存 query/title/content/embedding 明文。
- Claim 无法确定时必须保留候选。
- Feedback 未通过 trace membership 校验不得写入。
- Feedback 不能自动 forget/supersede/purge。
- 新增排序不得降低冻结的 Recall/MRR 基线。
- 每个阶段相关测试通过后再进入依赖阶段。
