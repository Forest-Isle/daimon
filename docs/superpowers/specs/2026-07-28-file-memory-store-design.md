# File-Canonical Memory Store

## 目标

- Long-term knowledge memory uses local files as canonical truth.
- SQLite remains the operational transaction, governance, session, task, and audit store.
- Existing memory tool, owner/privacy policy, recall result, and prompt interfaces remain compatible.
- A deleted derived index can be rebuilt entirely from canonical files.

## 方案选择 & 理由

Use a file knowledge plane plus SQLite control plane.

- Pure SQLite is durable but opaque and difficult to edit or version.
- Pure files cannot preserve the existing multi-aggregate Outcome transaction without rebuilding a database.
- A transactional outbox makes the Outcome and file-write intent atomic while keeping Markdown human-readable.

`memories` remains a rebuildable compatibility projection during migration. It is not a second truth source.

## 架构设计

```text
memory tool -> policy/governance -> Episode mutations
                                      |
                                      v
                           SQLite ApplyOutcome transaction
                           | outcome | world_changes | outbox |
                                      |
                                      v
                              file projector
                    temp -> fsync -> rename -> dir fsync
                                      |
                                      v
                 Markdown/.enc canonical files + MEMORY.md
                                      |
                                      v
                         rebuildable SQLite search index
                                      |
                                      v
                         existing RetrieveWithTrace
```

## 关键组件

### Configuration

- `memory.storage_type`: `file` (default) or `sqlite` (rollback compatibility).
- `memory.storage_dir`: canonical file root.
- `memory.legacy_storage_dir`: old Markdown import source.
- `memory.file_storage.flush_interval`: periodic outbox delivery interval.

### Canonical file store

```text
<root>/
  global/topics/<memory-id>.md
  users/<owner-hash>/topics/<memory-id>.md
  sessions/<owner-session-hash>/topics/<memory-id>.md
  <same-partition>/topics/<memory-id>.enc
  <partition>/MEMORY.md
```

- Paths are derived from normalized owner fields and memory ID; callers never supply paths.
- Public/private records use deterministic Markdown frontmatter and LF output.
- Secret files contain only the existing encrypted envelope and non-secret routing metadata.
- Topic writes use same-directory temp files, file fsync, atomic rename, and directory fsync.
- Symlink path components and paths outside the configured root are rejected.
- `MEMORY.md` is a rebuildable manifest, not canonical content.

### Transactional outbox

- Each committed memory `world_change` enqueues one immutable projection intent in the same transaction.
- Intents contain deterministic payload bytes, owner-derived relative path, revision, content hash, and expected prior file hash.
- Intents for one file form a CAS hash chain.
- Replay after rename is idempotent when disk already matches the desired hash.
- External edits produce a terminal conflict and are never overwritten automatically.
- I/O failures retry with bounded exponential backoff; stale processing leases are recoverable.

### Projection and recall

- Startup drains the outbox, scans canonical files, and refreshes SQLite memory projection.
- Each recall performs a cheap change refresh so manual edits are visible without restart.
- Existing journal/commitment fusion, ranking, feedback, trace, and token packing remain unchanged.
- Memory lexical/vector indexes are derived and can be rebuilt from files.
- Secret content never enters Markdown, manifests, FTS, vectors, remote prompts, or normal replay.

## 数据流

### Write

1. Normalize and authorize the memory mutation.
2. Stage it in the Episode buffer.
3. Commit Outcome, governance records, memory projection, world change, and outbox intent atomically.
4. Project the committed intent to disk.
5. Mark the intent applied and advance the projection checkpoint.

### Manual edit

1. Scan topic files and compare their complete content hash with the projection checkpoint.
2. Parse and validate ID, owner partition, sensitivity, and revision.
3. Refresh the derived SQLite projection and search index.
4. If a pending outbox intent targets the file, surface a conflict instead of overwriting it.

### Migration

1. Export SQLite memories into the configured root while storage state remains `sqlite`.
2. Resume matching partial exports, write missing records atomically, and fail closed on divergence.
3. Verify IDs, owners, paths, hashes, secret envelopes, and projection checkpoints.
4. Switch `storage_type=file` only after export succeeds; a root change repeats the verified export.
5. Keep SQLite compatibility mode for rollback; never dual-write two canonical stores indefinitely.

## 错误处理

- A committed Outcome remains committed when file projection fails; the durable outbox records pending work.
- Hash mismatch is a conflict, not a retryable I/O error.
- Invalid, unsafe, or owner-mismatched files fail the refresh/verification closed instead of entering recall.
- A missing secret key fails closed for secret content while metadata administration remains available.
- Startup reports unresolved outbox conflicts and continues serving unaffected partitions.

## 测试策略

- Deterministic Markdown/encrypted rendering and round-trip parsing.
- Owner-derived path isolation and traversal/symlink rejection.
- Atomic put/delete, crash replay, CAS conflict, and chained revisions.
- Outcome rollback creates neither outbox intent nor file.
- Duplicate Outcome and projector replay are idempotent.
- Explicit save, candidate promotion, supersede, restore, GC, and purge all reach files.
- Manual edit is visible on the next recall.
- Secret plaintext never appears in files, indexes, logs, or outbox rows.
- Full projection deletion/rebuild preserves memory IDs and recall behavior.
- Gateway, MCP, CLI bench/eval, and restart use the same configured runtime.
