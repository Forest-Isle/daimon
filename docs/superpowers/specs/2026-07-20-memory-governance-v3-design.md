# Memory Governance V3 Design

## 目标

- 保持 World 是唯一长期状态真相源，以及 Episode Outcome 原子写入语义。
- 将“模型想记住”与“系统接受为长期事实”分离，引入候选、证据和可解释写入策略。
- 统一 Memory、Journal、Commitment、Proposal 的 owner 与敏感度边界。
- 让当前用户陈述优先于旧记忆，并将召回内容作为不可信引用数据而非系统指令。
- 增加 revision/CAS、关系模型、生命周期、隐私、增量维护和可重建向量索引边界。
- 所有自动决策可审计、可补偿；所有派生数据可重建。

## 方案选择与理由

采用“治理层深化”，不再增加第二个 Store 或 Retriever：

1. `world.CommandService` 统一写侧授权、策略、证据、冲突和事务内 change log。
2. `ContextAssembler` 继续作为唯一 prompt 召回门面，内部增加规划、过滤、重排和安全渲染。
3. SQLite 继续作为 canonical truth；候选、证据、关系、维护状态均落同库。
4. `world_changes` 作为 embedding、reconcile、digest、lifecycle 的统一增量输入。
5. 向量索引保持派生、可重建；先保留 exact backend，再为 SQLite backend 留稳定边界。

不采用外部向量数据库、分布式任务平台或无门槛自动记忆，因为 Daimon 是本地优先个人 Agent，额外服务会扩大一致性和运维成本。

## 架构设计

### Online Write Plane

`User/Tool/Episode -> MemoryCandidate -> MemoryWritePolicy -> Evidence/Consent -> ConflictResolver -> WorldMutationBuffer -> ApplyOutcome`

- 用户明确要求记住、可验证用户陈述、已验证工具事实可直接 canonicalize。
- 模型推断和外部不可信内容默认进入 candidate、journal-only 或 reject。
- Candidate 与 canonical Memory 分表，未经接受的数据不进入正常 FTS/embedding/recall。
- Evidence 为一对多 append-only 记录，canonical confidence 是策略产物而非来源真相。

### Canonical World

- `memories`：当前与历史长期知识，带 revision、确认、信任、冲突、保留层级。
- `memory_evidence`：为什么相信这条记忆。
- `memory_relations`：duplicate/correction/temporal/coexists/contradiction/uncertain。
- `journal`：append-only 审计事件。
- `commitments`：owner-aware 有状态承诺。
- `proposals`：owner-aware 用户确认入口，引用 candidate/relation，不承载事实正文。
- `world_changes`：事务内 append-only 变更流。

### Online Recall Plane

`RecallPlanner -> lexical/semantic candidates -> hard policy filter -> RRF -> current-turn filter -> deterministic reranker -> diversity -> token pack`

- Owner、status、sensitivity 在候选 SQL 阶段过滤。
- 当前用户明确陈述优先；冲突旧记忆被抑制或标为 stale。
- 记忆以结构化、转义、带 trust/provenance 的引用数据渲染。
- 远程模型重排不是默认路径；确定性 feature reranker 先行。

### Offline Maintenance Plane

`world_changes -> persisted cursor/lease -> embed -> reconcile -> rollup -> digest -> lifecycle -> evaluation`

- 每个 job/owner 独立 cursor、timeout、retry/backoff 和 lease。
- revision/CAS 防止基于旧快照覆盖新事实。
- 没有输入变化时不调用昂贵 LLM。

## 关键组件

### Owner 与 DataHandlingPolicy

- `Owner{Scope, UserID, SessionID}` 与 `Principal` 统一所有聚合。
- `DataUse` 区分 prompt、tool search、embedding、remote/local LLM、telemetry、export。
- 裸 `AllOwners`/`IncludeSecret` 只保留在受限维护接口，不作为普通调用捷径。

### MemoryWritePolicy

输出：`reject | journal_only | remember | commitment | request_confirmation`。

输入包含 kind、scope、sensitivity、actor、evidence、显式用户意图、未来价值、稳定性和预算。数值默认由证据类型决定，不能再把未填写 confidence 解释为 1。

### ConflictResolver

- Exact duplicate：幂等并追加 evidence。
- Correction/temporal update：同事务 supersede，保留 valid time 与原因。
- Coexist：两条共存，记录 relation/context。
- Contradiction/uncertain：不自动隐藏，进入 needs-review proposal。
- 所有更新使用 expected revision。

### Privacy

- Secret 不进入 FTS、embedding、remote LLM、普通 replay/DPO。
- 数据目录 0700、DB 0600。
- Secret payload 支持 AES-GCM envelope、key ID、nonce、AAD 和 HMAC blind index。
- Replay 带 classification/redaction/training eligibility；Soul export 必须考虑密钥可恢复性。

### Lifecycle

- status 与 storage tier 正交：hot/warm/cold；第一阶段实现 hot/warm/purge。
- 支持 TTL、grace period、owner/kind quota、永久 purge、级联索引清理和 dry-run report。
- Utility 只用于排序和候选，不单独触发永久删除。

## 数据流

### 显式记忆

用户消息 -> memory tool（证据引用）-> policy=remember -> staged mutation -> ApplyOutcome -> memory/evidence/change 同事务提交。

### 模型推断

episode world write -> policy=request_confirmation/journal_only -> candidate 与 Outcome 同事务提交 -> 用户接受 -> deterministic promotion。

### 当前轮冲突

当前消息 -> retrieve candidates -> conflict filter -> 旧事实不作为确定事实注入 -> write-time resolver -> supersede/relation/review。

### 维护

canonical write -> world_changes -> consumer cursor -> idempotent task -> CAS write -> cursor advance。

## 错误处理

- Policy、owner、candidate 或 relation 校验失败使 Outcome mutations 整批回滚。
- Outcome 失败审计仍由 Runner 的失败路径记录。
- Secret key 缺失或认证失败 fail closed，不返回密文占位作为成功。
- 单维护 target 失败进入 retry 状态，不阻塞同 partition 后续任务。
- 派生索引故障降级 lexical；索引切换失败继续使用旧 generation。
- Destructive migration 在可恢复备份和校验完成前不删除源数据。

## 测试策略

- Migration：旧库升级、事务中断、重复启动、复杂 migration 原子性。
- Write：explicit/inferred/tool/importer/system policy、预算、candidate promotion、evidence dedupe。
- Atomicity：memory/evidence/relation/change/outcome 同提交或同回滚。
- Owner：Memory/Journal/Commitment/Proposal 全矩阵及 ID 定向写负向测试。
- Conflict：duplicate/correction/temporal/coexist/uncertain、CAS stale、current-turn wins。
- Retrieval：中文、paraphrase、planner、reranker、diversity、prompt injection、token budget。
- Privacy：FTS/WAL/replay/DPO/key rotation/tamper/AAD/remote model 排除。
- Lifecycle：TTL、quota、grace、bulk forget、purge cascade、GC dry-run。
- Maintenance：cursor、resume、retry、lease、owner fairness、no-change no-op。
- 全仓：`go test -tags fts5 ./...`、race、vet、build、diff check。

## 完成标准

- 不存在绕过统一 owner/policy 的模型写入路径。
- Candidate 不进入 canonical recall；canonical write 均有 actor/evidence/decision trace。
- 当前用户纠正当前轮生效；不确定冲突不会自动 supersede。
- Commitment/Proposal 与 Memory/Journal 具有一致 owner 行为。
- Secret 在普通 DB 查询索引、replay、DPO、remote maintenance 中无明文泄漏。
- Maintenance 可增量、可续跑、可预算；向量索引可完全重建。
- 质量、性能和存储指标有稳定基线且不低于 Memory V2。
