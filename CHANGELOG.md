# Changelog

All notable changes to Daimon are tracked here.

## Unreleased

### Added

- Added a World `ContextAssembler` that fuses ranked World and legacy session/user memories with weighted RRF, removes cross-source duplicates, includes title plus detail, records a recall trace, and packs the prompt section under `memory.context_token_budget` (default `1200`).
- Added ranked `world_read` search with query, kind filters, result limits, and an explicit `include_rolled_up` historical switch.
- Added per-episode World mutation buffering and a transactional identity-write outbox with atomic file replacement, idempotent crash recovery, external-edit conflict detection, and Git-backed identity commits.

### Changed

- Episode recall now uses the actual trigger as its primary query, with autonomous goals as supplemental context; chat goals remain stable system instructions rather than user-controlled prompt text.
- World retrieval now excludes journal rows already represented by a rollup by default, including semantic retrieval, while commitment reads inside an episode project staged creates and updates.
- Legacy memory retrieval now enforces session/user scope visibility and applies configured BM25/vector fusion weights (`0.4`/`0.6` by default).

### Fixed

- Commitment and identity tool writes made during an episode no longer survive a failed Outcome transaction or become detached from the episode that produced them.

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
