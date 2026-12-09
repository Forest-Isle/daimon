# Changelog

All notable changes to Daimon are tracked here.

## Unreleased

## [0.2.0] - 2026-08-01

### Added

- Added file-canonical long-term memory with owner-partitioned Markdown, encrypted secret envelopes, generated manifests, manual-edit refresh, and rebuildable SQLite search projections.
- Added transactional memory-file CAS outbox delivery with atomic replacement, crash replay, bounded retry, stale-lease recovery, external-edit conflict detection, and safe path/symlink enforcement.
- Added `daimon memory migrate-sqlite`, `rebuild-index`, and `verify`; memory status now reports file, projection, and delivery health.
- Added Memory Quality V4 with privacy-safe 30-day recall trace persistence, exact-owner/expiry/item membership validation for feedback, and deterministic bounded feedback weights recorded in score breakdowns.
- Added nDCG, per-query evidence, p50/p95 latency, stale-injection rate, owner-leak count, and secret-leak count to the deterministic retrieval evaluation corpus, including English/Chinese paraphrase, affirmative correction, owner isolation, and prompt-injection-as-data fixtures.
- Added `daimon memory eval [--details]` for self-contained quality/privacy gates and `daimon memory trace <id>` for content-free ranking inspection; memory status now reports trace storage and expiry backlog.
- Added Memory Governance V3: deterministic write decisions, candidate/evidence/decision records, typed human-review proposals, same-owner relations, revision CAS, and transactional `world_changes`.
- Added explainable recall planning with intent-aware source/kind weights, RRF score breakdowns, current-turn conflict suppression, deterministic reranking, MMR-style diversity, quotas, access stats, and privacy-preserving feedback.
- Added AES-256-GCM secret envelopes for memories, candidates, journal entries, and commitments, with AAD, keyed blind indexes, local/environment key custody, verified migration, and key rotation support.
- Added lifecycle operations for TTL/quota planning, hot/warm transitions, grace-period purge, bulk forget, purge audit, candidate expiry, storage reporting, and dry-run/apply CLI GC.
- Added rebuildable exact vector-index generations, atomic activation, incremental change synchronization, health inspection, and persisted maintenance cursors, leases, retries, timeouts, and bounded run history.
- Added `daimon memory status|vector-rebuild|gc|candidates|accept-candidate|reject-candidate|conflicts|resolve` and owner-binding flags for `daimon mcp serve`.
- Added the canonical World `memories` aggregate with typed kind/scope/status/sensitivity, owner isolation, provenance, temporal validity, exact deduplication, soft forget/supersede, and FTS5 indexing.
- Added idempotent import of legacy Markdown memory, including archived and temporally invalid records, per-file failure reporting, and retained source files.
- Added unified journal/memory embedding backfill with model and dimension versioning, oldest-first scheduling, provider-side batching, bounded query-vector caching, and automatic rebuild after provider changes.
- Added per-source recall traces with candidate counts, latency, degradation errors, cross-aggregate deduplication, CJK-safe lexical fallback, and token-budget decisions.
- Added ranked `world_read` search with query, kind filters, result limits, and an explicit `include_rolled_up` historical switch.
- Added per-episode World mutation buffering for memory and commitments plus a transactional identity-write outbox with atomic file replacement, idempotent crash recovery, external-edit conflict detection, and Git-backed identity commits.
- Added `daimon dpo export` and `daimon dpo gen` (`internal/dpo`) to emit `trl`-compatible `(prompt, chosen, rejected)` preference pairs from offline replay journals and stochastic canary-task rollouts.
- Added the `train/` Python LoRA DPO training scaffold (`train/dpo_train.py`, `train/requirements.txt`, `train/README.md`) targeting Qwen2.5-7B-Instruct with `trl` `DPOTrainer`, PEFT LoRA, and a `--smoke` CPU validation mode.

### Changed

- Long-term memory now defaults to `memory.storage_type: file`; SQLite remains canonical for Outcomes, sessions, commitments, governance, audit, tasks, and the file outbox, while `memories` is a rebuildable compatibility/search projection.
- Legacy Markdown import now requires `memory.legacy_storage_dir` or `--source`, preventing the canonical file root from being imported into itself.
- Current-turn filtering now extracts conservative Chinese/English residence, preference, and tool-usage claims so affirmative replacements suppress conflicting old memory while historical/contextual claims coexist; the prior lexical negation rule remains the fallback.
- Exact-owner online recall now persists normal, zero-result, recent-journal, and degraded traces best-effort; persistence failure is diagnostic only, and Sleep incrementally removes expired trace/feedback detail even when no `world_changes` exist.
- Migration 052 drops unverifiable pre-trace feedback detail and resets its derived ranking labels while preserving canonical memory and access counters.
- Memory, journal, commitment, proposal, candidate, change-feed, and purge-audit ownership now uses one exact `global|user|session` shape enforced in code and by SQLite triggers; ownerless legacy user/session rows are repaired to global only during migration/import.
- Prompt recall now renders memory as escaped, structured, provenance-bearing reference data behind an explicit instruction boundary; current user statements win over stale recalled facts.
- Private replay sessions are local but training-ineligible; secret replay payloads are reduced to redacted operational metadata, and DPO pair generation excludes non-public sessions.
- Sleep embedding, vector sync, digest, rollup, reconcile, and lifecycle paths now consume bounded `world_changes` batches and avoid expensive provider calls when no relevant change or backlog exists.
- Derived digest sensitivity now inherits the strictest input, and stable system memories can no longer move owner partitions or lower sensitivity during updates.
- Episode recall now uses the actual trigger as its primary query, with autonomous goals as supplemental context; chat goals remain stable system instructions rather than user-controlled prompt text.
- World remains the single runtime memory interface; file-canonical memory and SQLite-backed journal/commitment projections feed one RRF pass across lexical and semantic channels, with rolled source rows retained as a low-weight archive.
- The `memory` tool stages save/forget operations with the Outcome transaction and projects staged writes into search/list for read-your-writes behavior.
- Sleep digest, reconcile, rollup, and embedding maintenance now operate on canonical records and preserve exact owner partitions.
- `daimon memory reindex` was replaced by `daimon memory migrate-legacy`; MCP memory search now reads canonical World state under a server-configured owner.
- Memory configuration now exposes the file/SQLite storage switch, canonical and legacy roots, file-outbox flush interval, embedding provider, semantic retrieval, and context-budget settings.
- Composite memory search/list calls are classified as read-only regardless of hold configuration; MCP memory search is trimmed, owner-scoped, and limited to canonical memory kinds.

### Fixed

- Feedback now rejects forged, expired, cross-owner, and non-recalled memory references in the same transaction; zero-result Memory Tool searches expose their trace so `missing` feedback remains usable.
- Retrieval metrics deduplicate relevant IDs, persisted recent-journal traces retain selected items, prebuilt traces cannot extend the 30-day retention window or persist malformed IDs, unknown sources/drop reasons, or an unrecognized ranking version, and trace reads use one consistent transaction snapshot.
- Pending memory candidates and needs-review relations now require exactly one matching typed proposal; missing, terminal, duplicated, or ID-colliding review records fail closed and roll back the enclosing transaction.
- Vector generation activation and cursor advancement now use checked compare-and-swap semantics, preserving the previous active generation if activation fails.
- Secret codec replacement is data-race free, and failed storage rotation keeps the previously working live codec.
- Candidate/proposal expiry and maintenance failure persistence now use caller-injected time and bounded, non-sensitive error classifications.
- Journal and commitment recall candidates retain their true sensitivity across lexical, fallback, recent, semantic, and indexed-semantic paths.
- Memory, commitment, and identity tool writes made during an episode no longer survive a failed Outcome transaction or become detached from the episode that produced them.
- Session-scoped recall now checks both session and user ownership, and model-supplied owner ids are overwritten at the trusted Episode boundary.
- Synchronous sub-agents now inherit the parent memory user owner while keeping an isolated session, preventing recall gaps and writes into a synthetic `orchestrator` partition.
- Retrieval source failures no longer discard successful candidates or masquerade as an empty result.
- Exact duplicate writes can no longer declassify an existing memory, and legacy re-import no longer retires rows shared by another source or collides when a file returns to an earlier version.
- Secret memories are excluded from embedding candidate generation, and stale vector writeback is rejected if a target is secret by commit time.

### Removed

- Removed runtime compatibility for `scope=user,user_id=''`, the never-shipped cold storage tier, and the unused `journal_only` candidate terminal state.
- Removed `internal/memory`, including `FileMemoryStore`, Cortex, lifecycle extraction, legacy caches, and the second Agent-side fusion path.
- Removed dead file-store, BM25/vector-weight, VSS, cache, retention, and fact-extraction configuration keys.

## [0.1.0] - 2026-07-11

### Added

- Added a Gateway-managed, disabled-by-default admin HTTP subsystem with public `GET /health` and bearer-protected, read-only `GET /api/sessions`.
- Added native CGO packaging and release jobs for Linux and macOS on amd64 and arm64, publishing `daimon_<os>_<arch>.tar.gz` archives and `checksums.txt`.
- Added hermetic evaluation, incremental lint, native-package, Docker Compose, and non-root container runtime checks.

### Changed

- Changed the admin default bind address to `127.0.0.1:8080`; enabling it now requires `server.token`, intended to be injected as `${DAIMON_ADMIN_TOKEN}`.
- Made release archives reproducible from `SOURCE_DATE_EPOCH` (or the release commit timestamp) with normalized tar and gzip metadata.
- Moved admin startup and shutdown under the Gateway lifecycle so startup errors transactionally roll back bound listeners, channels, background resources, and the database; shutdown is graceful, bounded, retryable after failure, and idempotent after success.
- Made YAML `server.enabled` the sole admin listener switch; it is no longer a runtime Feature Registry entry.
- Corrected Docker Compose service/config names and persisted Daimon state under the non-root user's `/home/daimon/.daimon` directory.
- Replaced GoReleaser cross-compilation with native per-platform CGO builds.
- Consolidated the project overview into an English `README.md` and aligned Chinese `README_zh.md`, including the current architecture, CLI surface, configuration, and documentation map.
- Removed historical task briefs, execution reports, handover snapshots, architecture review notes, implementation trackers, and temporary Superpowers plans/specs; retained the blueprint and authoritative as-built/operational documentation.
- The agent observability emitter is now owned directly by the Gateway (`gw.emitter`) instead of the removed dashboard subsystem; it degrades to a no-op discard emitter when no consumer (e.g. the TUI status bar) is attached.
- Deleted the stale documentation set under `docs/` and rewrote the project documentation from current source.
- Replaced the root README, Chinese README, code health report, contribution guides, security guide, code of conduct, optimization roadmap, Claude handoff notes, and example README.
- Added a new numbered documentation tree covering architecture, Gateway lifecycle, CLI/config/userdir, Agent runtime, tools/security hooks, Memory/Knowledge/Graph, channels/observability, store/session/task ledger/scheduler, evolution, frontend apps, developer workflows, and package inventory.

### Fixed

- Propagated post-tool hook failures while continuing remaining handlers.
- Rejected invalid tar permission modes before creating archive entries or parent directories.
- Rejected unresolved `${...}` admin-token placeholders whenever the admin server is enabled.
- Fixed Knowledge Base embedding initialization so it honors `memory.embedding_base_url`. Memory, Codebase Index, and Knowledge Base now use the same OpenAI-compatible embedding endpoint configuration path.

### Security

- Added bearer authentication for private admin routes, constant-time token comparison, finite HTTP timeouts, loopback-by-default binding, and generic internal-error responses.
- Hardened archive extraction against invalid permission modes and kept the container runtime/state directory owned by the non-root `daimon` user.

### Known Limitations

- Daimon `0.1.0` is a single-user, local-first alpha; multi-tenant and exposed public-server deployments are not supported targets.
- Autonomous Heart, Sleep, and SelfOps behavior is disabled by default and requires explicit configuration.
- Episodes persist checkpoints and terminal outcomes, but an interrupted Episode cannot resume durably from its exact midpoint.

### Removed

- Removed the web dashboard subsystem entirely: the `internal/dashboard` package (HTTP/WebSocket server, event bus, agent state tracker, evolution bridge, embedded Preact frontend), the Preact app under `web/`, the `dashboard` Feature Registry entry, and the `dashboard:` config block (`DashboardConfig`). The standalone Vue Studio prototype (`web/studio/`), always-on health server, OpenTelemetry observability, and cognitive metrics are unaffected.
- Removed the Prometheus `/metrics` endpoint, which was served only by the dashboard server. No custom collectors were registered on it.
- Removed the Makefile `web` frontend build target; `make build` no longer builds an embedded frontend.
- Removed the TUI dashboard-URL header display (`SetDashboardURL`).
- Removed the Knowledge Base and Knowledge Graph subsystems: deleted the `internal/knowledge` package (document ingestion, chunking, BM25+vector hybrid retrieval, reranker) and the `internal/knowledge/graph` package (entity/relation extraction, graph traversal, decay, sync).
- Removed the `knowledge`, `knowledge_graph`, and `reranker` features from the Feature Registry, the `knowledge:` and `graph:` config sections, and the `ironclaw_knowledge_query` MCP tool.
- The memory unified retriever now fuses only memory-store and procedural sources; `FusionWeights` drops `KnowledgeWeight` and `GraphWeight`.
- Dropped the `kb_*` and `kg_*` tables via migration `024_drop_knowledge_tables.sql`; removed migrations `004_knowledge_base.sql`, `005_knowledge_graph.sql`, and `011_temporal_graph.sql`.
- Removed the `knowledge` eval dimension and suite (11 dimensions remain).

### Verification

- `make build-bin`
- `make vet`
- `make test` (CGO, `fts5` tag, race detector — all packages pass)
- `npm ci && npm run build` in `web/studio/`

## Historical Notes

Previous documentation contained many historical feature plans and references to removed or renamed modules. Those files were intentionally replaced with a source-derived documentation set. OpenSpec archives and agent/skill workflow assets remain in place because they are operational or specification artifacts rather than public architecture documentation.
