# Memory V2 Convergence Design

## 目标

- `internal/world` 成为 Daimon 唯一可写、可召回、可维护的长期记忆领域。
- 删除 `internal/memory` 的文件存储、Cortex、生命周期和缓存实现。
- 现有 `~/.daimon/memory/**/*.md` 通过幂等导入进入 World，不静默丢失数据。
- 所有模型触发的记忆写入共享 Episode Outcome 事务；失败 Episode 不残留记忆。
- 统一支持 semantic、episodic、procedural、profile、autobiographical 记忆类型及 session/user/global 作用域。
- 召回具备来源、分数、耗时、去重和 token 取舍 trace，并保持中文可用的语义降级路径。

## 方案选择与理由

采用“硬收口 + 一次性导入”：运行时只读写 World；旧 Markdown 仅由迁移器读取。

不采用长期双写，因为双写会继续扩大事务、作用域和生命周期语义差异。不采用启动即删除旧文件，因为文件是用户可审计的恢复副本；导入成功后保留原文件，由用户自行归档。

## 架构设计

World 由四个明确聚合组成：

1. `memories`：可变的长期知识，带类型、作用域、owner、有效期、敏感度、置信度和来源。
2. `journal`：append-only Episode/decision/correction/rollup 审计事件。
3. `commitments`：有状态承诺。
4. `identity`：文件真相源，通过 SQLite outbox 与 Outcome 事务衔接。

它们共享一个召回门面 `ContextAssembler`，但不合并为万能表。

## 关键组件

### Canonical Memory Record

`MemoryRecord` 包含：ID、Kind、Scope、UserID、SessionID、Title、Content、Status、Sensitivity、Importance、Confidence、Source、SourceEpisode、ValidFrom、ValidTo、SupersedesID、Metadata、EmbeddingModel、EmbeddingDimension、CreatedAt、UpdatedAt。

数据库以 CHECK 约束保护 kind/scope/status/sensitivity。活跃记录使用 content hash 做 owner 范围内精确去重；重复写只允许把 sensitivity 提升得更严格、把 importance/confidence 提高，不能通过去重路径降密或削弱证据。

### 写入命令

- `memory.remember`：新增；精确重复为幂等 NOOP。
- `memory.supersede`：原子失效旧记录并写入新记录。
- `memory.forget`：软失效，不物理删除。
- `fact.upsert` / `fact.delete` 仅作为内部兼容别名，不再出现在模型 schema。

`memory` 工具在 Episode 中只 stage mutation；无 Episode 的 CLI/MCP 管理路径显式调用 World API。

### 统一召回

候选源为：memory FTS、memory semantic、journal FTS、journal semantic、commitments FTS、低权重 rolled-up archive。所有作用域过滤在 SQL candidate generation 前执行。

各通道只做一次 RRF；随后叠加相关性、类型/时效、importance/confidence 权重，再执行跨聚合内容去重和 token packing。ContextAssembler 不再接受 legacy candidates。

### 生命周期

- 写时：规范化、哈希精确去重、可选 supersedes。
- Sleep：只对语义候选执行保守的矛盾/近重复 reconcile。
- 失效：状态和 `valid_to` 留在 canonical 表，索引可完全重建而不复活旧事实。
- Rollup：原始 journal 仍可低权重召回，避免摘要遗漏造成“存着但想不起来”。

### Embedding

通用 embedding provider 移到 `internal/embedding`。BLOB 使用 IEEE-754 float32 bits。每条向量记录 model 和 dimension；模型变化后 sleep job 自动重建旧向量。查询向量缓存使用固定上限 LRU，避免 daemon 随不同查询无限增存；Sleep 优先调用 provider batch API。`secret` memory 在候选 SQL 中排除，向量写回再次校验并 fail-closed。无 embedder 时 lexical 路径正常工作。

### Legacy 导入

启动时扫描旧 Markdown，结合 frontmatter 构造 MemoryRecord。使用确定性 ID 和 `memory_legacy_imports` 标记保证重启幂等；文件回到旧内容版本时派生新的链式 ID，历史行不覆盖。多个文件或 native memory 因精确内容去重共享一行时，importer 只有在该行来自 legacy 且没有其他文件引用时才 supersede，避免改单个文件误伤共享 canonical 数据。损坏文件记录错误并继续，其余文件照常导入；任何未成功导入的文件不会被标记。

旧文件和历史 migration 表不删除，避免不可逆数据损失；只有显式 legacy importer 会读取它们，常规写入与召回不再查询。

## 数据流

### Recall

`Agent/Episode -> ContextAssembler -> Store.Retrieve -> candidate sources -> weighted RRF -> dedupe -> scope/current filter -> token pack -> prompt + trace`

### Write

`model/tool -> WorldMutationBuffer -> episode_close -> ApplyOutcome transaction(memories/journal/commitments/outbox) -> identity outbox flush`

### Migration

`startup -> legacy importer -> parse file -> canonical normalize -> World import transaction -> import marker`

## 错误处理

- Lexical 单通道故障可回退 LIKE，但最终错误进入 source trace，不能伪装成“无结果”。
- Semantic 故障降级 lexical，并记录 source error。
- 记忆 mutation 校验失败使整批 Outcome 写回滚；Episode 仍记录失败 Outcome。
- 导入逐文件隔离，返回 imported/skipped/failed 统计；启动日志明确暴露失败文件。
- Scope 缺失不会扩大可见范围：session 需要精确 session ID，user 只匹配 owner 或历史 unowned 记录，global 对所有本地上下文可见。

## 测试策略

- Schema/领域：约束、精确去重、supersede、soft forget、历史查询。
- 事务：工具暂存随 Outcome 提交/回滚；重复 Episode 不重复写。
- 隔离：session/user/global 矩阵，零跨 owner 泄漏。
- 迁移：完整/损坏/重复 Markdown，重启幂等，metadata/sensitivity 保留。
- Retrieval：lexical/semantic/RRF、中文查询、rolled archive fallback、token budget、trace。
- Embedding：负数向量往返、model/dimension 变化重建。
- 集成：Agent、MCP、CLI、Sleep、工具注册及全仓 build/vet/race。

## 完成标准

- 非测试 Go 代码不再 import `internal/memory`。
- `internal/memory` 目录删除，通用 embedding 已迁出。
- World 是唯一运行时长期记忆写入和召回接口；长期记忆正文的 canonical truth 已由后续 file-as-store 设计迁移到本地文件。
- Legacy 文件导入幂等且有失败可见性。
- 所有相关测试、全仓 build、vet、race 通过；文档不再描述 Cortex 或文件记忆为运行时组件。
