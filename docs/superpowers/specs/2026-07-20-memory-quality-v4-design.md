# Memory Quality V4 Design

## 目标

- 让召回质量可测量、可回归，而不是只依赖少量手工样例。
- 保证当前用户明确陈述在同一轮优先于冲突的旧记忆。
- 将 Recall Trace 变成隐私安全、owner 隔离、可验证的反馈依据。
- 让显式反馈以确定性、有界方式影响排序或触发审核，不直接删除事实。
- 保持 World/SQLite 为唯一真相源，不增加第二套记忆存储或远程热路径依赖。

## 方案选择与理由

采用“质量闭环深化”，先修正确性和可观测性，不立即引入 ANN：

1. 扩展现有 `internal/retrievaleval`，复用当前检索实现与测试基础。
2. 在 SQLite 保存不含正文的 Trace/Item，Feedback 必须引用真实召回事件。
3. 使用无网络的结构化 Current-Turn Claim 提取器，并保留现有词法 fallback。
4. Feedback 仅提供有上限的 rerank 信号；`stale/wrong` 进入 review，不自动 supersede。
5. Trace 写入属于可观测性副作用，失败不得丢弃成功召回结果。

不采用：

- 在每轮召回前额外调用远程 LLM 做 NLI：增加延迟、成本与可用性依赖。
- 直接把 Feedback 训练为在线权重：样本少且容易形成不稳定反馈环。
- 立即替换 Exact VectorIndex：现阶段尚未由真实维度 p95 证明是首要瓶颈。

## 架构设计

### 召回与 Trace

```text
RetrieveWithTrace
  -> lexical/semantic candidates
  -> RRF + deterministic rerank + diversity
  -> selected hits + RetrievalTrace
  -> best-effort PersistRecallTrace
       recall_traces        (owner/query hash/plan/version/counts/expiry)
       recall_trace_items   (source/id/ranks/scores/drop reason)
```

Trace 不保存 query、title、content 或 embedding。`query_hash` 用 SHA-256 计算，
用于相关性诊断而不能反推出用户内容。Item 只保存稳定 aggregate ID 与数值特征。

### 当前轮优先

```text
current user text -> CurrentTurnClaimExtractor -> current claims
recalled title/text -> same extractor          -> memory claims
same key + incompatible value -> suppress old memory
uncertain parse/context        -> keep candidate
legacy negation overlap        -> fallback suppression
```

Claim 至少包含 `domain/key/value/polarity/context`。首版覆盖高价值 profile 属性：
residence/location、preference、tool/use。无法确定 key/value 时不做强过滤。

### Feedback 闭环

```text
feedback(trace_id, memory_id, label)
  -> verify trace owner
  -> verify memory appeared in trace (except label=missing)
  -> append feedback
  -> update owner-scoped aggregate signal
  -> next recall applies bounded deterministic multiplier
  -> stale/wrong may request same-owner review
```

标签语义：

- `helpful`：小幅正向信号，不能压过明显不相关候选。
- `irrelevant`：有界降权，仅作用于相同 owner 的该记忆。
- `stale` / `wrong`：强降权并标记审核，不自动遗忘或覆盖。
- `missing`：只记录查询失败信号，不绑定 memory。

## 关键组件

### Recall Trace Store

- `recall_traces`：trace id、精确 owner、data use、intent、query hash/bytes、
  ranking version、candidate/selected count、latency summary、expiry。
- `recall_trace_items`：source/id/kind、original/selected rank、drop reason、
  fusion/relevance/quality/planner/diversity/final score。
- 普通读取按 Principal 可见性过滤；清理只允许 maintenance all-owner。
- 默认保留 30 天，删除 trace 时级联删除 items/feedback 关联。

### CurrentTurnClaimExtractor

- 接口与确定性默认实现分离，便于未来替换本地模型。
- 不写数据库，不改变 canonical memory。
- 显式 temporal/context 冲突不明确时保留两者。
- Claim 匹配只影响本轮 ContextPack。

### FeedbackSignal

- 排序权重固定、版本化、有上下界。
- 读取信号不得暴露跨 owner 聚合。
- Trace 中记录 feedback multiplier，保证排序可解释。
- 审核创建必须幂等，并复用既有 typed Proposal/Relation 机制。

### Evaluation

- 保留 Recall/Precision/F1/MRR，增加 nDCG。
- 记录 per-query latency，并汇总 p50/p95，不在单元测试写脆弱绝对阈值。
- Safety 指标：stale injection rate、owner leak count、secret leak count。
- Corpus 覆盖中文、英文、paraphrase、current-turn correction、temporal coexist、
  owner/privacy、prompt-injection-as-data、source degradation。

## 数据流

### Prompt Recall

1. Principal 与 `UsePromptInjection` 先完成硬过滤。
2. Retriever 生成候选、排序和完整 trace。
3. Current-turn claims 抑制明确冲突项。
4. ContextAssembler 在 token budget 内打包结构化引用。
5. Trace best-effort 持久化；失败只进入 trace diagnostics。

### Feedback

1. 调用者提交 trace、memory、label。
2. Store 在同一 owner 边界验证 trace 与 item。
3. 反馈 append-only 保存，detail 继续只存 hash。
4. 聚合信号供后续 rerank 使用。
5. stale/wrong 通过幂等 review 进入人工决策。

### Retention

Lifecycle/Sleep 按 expiry 分批删除 Trace；Trace 不进入 `world_changes`，因为它是
可丢弃的诊断数据，不应触发 memory digest、embedding 或 reconcile。

## 错误处理

- Trace 持久化失败：召回成功返回，并在 `RetrievalTrace` 暴露诊断错误。
- Feedback 引用不存在、过期、跨 owner 或未出现的 memory：fail closed。
- Claim 解析失败：保留候选，禁止误删。
- Review 创建冲突：幂等校验；不匹配的占位记录使操作失败。
- Feedback 信号读取失败：退回无反馈的确定性排序。
- Trace GC 失败：维护任务重试，不影响在线召回。

## 测试策略

- Migration：全新库、旧库升级、重复启动、FK cascade、owner trigger。
- Trace：无明文、owner 隔离、过期、best-effort 写入、排名 round-trip。
- Feedback：真实绑定、missing、跨 owner、伪造 trace、过期 trace、重复反馈。
- Claims：中英文肯定/否定纠正、同值保留、无关句、temporal/coexist、CJK。
- Ranking：所有 label 的有界影响、稳定 tie-break、trace score breakdown。
- Privacy：secret 不进入 prompt/trace/feedback detail，query 仅 hash。
- Eval：指标数学正确、fixtures 确定、现有 Recall/MRR 不回退。
- 全仓：test、关键 race、vet、build、migration/fault injection、diff check。

## 完成标准

- 显式 current-turn correction fixture 的 stale injection rate 为 0。
- owner/secret leak count 为 0。
- 非 `missing` Feedback 必须绑定同 owner 的真实 trace item。
- Recall/MRR 不低于 V3 基线，新增 nDCG 可稳定复现。
- Trace 失败不阻断召回，Trace/Feedback 过期可增量清理。
- 热路径不增加远程 LLM 调用，VectorIndex 架构保持不变。
