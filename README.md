# Daimon

**A durable agent with a replaceable mind.** Daimon is a local-first, single-user runtime for sovereign personal agents, written in Go.

The agent's identity, values, skills, trust, world model, and audit history live on local disk. The LLM is a replaceable cognitive provider rather than the source of identity, so models can be changed and evaluated without discarding continuity.

> **Alpha (`0.2.0`)**: intended for single-user, local-first operation. Autonomous Heart, Sleep, and SelfOps paths are disabled by default, and an interrupted Episode cannot yet resume durably from its exact midpoint.

> Module: `github.com/Forest-Isle/daimon` · Go 1.25.11 · Binary: `cmd/daimon`

[中文说明](README_zh.md)

## What it does

- **Event-driven autonomy** — messages, timers, files, mail, and calendar events enter a persistent heart and attention router.
- **Accountable cognition** — each bounded episode ends with a structured outcome recorded in the world journal.
- **Governed actions** — value checks, trust levels, reversibility classes, hold windows, undo, verification, and audit surround tool side effects.
- **Durable local state** — canonical Markdown memory files plus SQLite operational state under `~/.daimon` preserve identity, commitments, skills, receipts, and runtime history.
- **Governed long-term memory** — deterministic write policy separates verified facts from model inference; evidence, review candidates, typed proposals, conflict relations, revision CAS, and change events remain auditable in one World transaction.
- **Measurable hybrid recall** — an intent planner fuses owner-filtered lexical and semantic candidates with RRF, deterministic feature reranking, bounded feedback weights, structured current-turn claim suppression, MMR-style diversity, source/kind quotas, token packing, and privacy-safe durable score traces.
- **Private-by-policy storage** — exact owner partitions and `public`/`private`/`secret` handling gates cover prompt use, embeddings, replay, training, and export; secret payloads use AES-256-GCM envelopes outside FTS/vector indexes.
- **Atomic episode memory** — memory file intents, commitments, journal, proposals, identity writes, and the Outcome commit in one SQLite transaction; CAS outboxes apply files idempotently without overwriting manual edits.
- **Bounded lifecycle and maintenance** — TTL/quota/grace-period GC, bulk forget, permanent purge audit, expiring candidates and 30-day recall traces, persisted cursors/leases/backoff, and atomically activated vector generations keep long-running state operable.
- **Offline improvement** — sleep jobs consolidate state, distill repeated workflows, generate proposals, and maintain the runtime.
- **Model regression gates** — replay and deterministic canary suites compare provider changes before promotion.

## Architecture

```mermaid
flowchart LR
    Sources[Messages · Mail · Files · Calendar · Timers] --> Heart[heart]
    Heart --> Attention[attention]
    Attention -->|cognize| Episode[episode]
    Attention -->|wake| User((User))
    Chat[Telegram · TUI] --> Agent[agent]
    Agent --> Episode
    Episode --> Mind[mind.Provider]
    Episode --> Tools[action-governed tools]
    Episode --> World[(world + SQLite + memory files)]
    World --> Sleep[sleep · proposals · replay · economy · selfops]
```

`internal/gateway` is the composition root. Interactive channels and autonomous events converge on the episode kernel and share the same tool-governance chain. See the [as-built architecture](docs/architecture/README.md) for package boundaries and end-to-end flows.

## Quick start

Requirements: Go 1.25.11, CGO, and a C compiler for SQLite FTS5.

### Build from source

```bash
cp configs/daimon.example.yaml configs/daimon.yaml
# Configure an LLM provider/API key in configs/daimon.yaml or via environment variables.

make build
./bin/daimon version
./bin/daimon tui -c configs/daimon.yaml
# Or run the persistent runtime:
./bin/daimon start -c configs/daimon.yaml
```

### Docker

Docker Compose expects a local config file and persists user-owned state in the `daimon-data` volume at `/home/daimon/.daimon`:

```bash
cp configs/daimon.example.yaml configs/daimon.yaml
# Set telegram.allowed_user_ids in configs/daimon.yaml, then export its referenced secrets.
export ANTHROPIC_API_KEY="..."
export TELEGRAM_BOT_TOKEN="..."
docker compose up --build
```

The container runs as the non-root `daimon` user. The admin surface remains disabled unless `server.enabled` is set to `true`; when enabling it in Docker, also pass `DAIMON_ADMIN_TOKEN` into the container and choose an address reachable under the intended Docker network policy.

### Release archives

GitHub releases publish native CGO archives for Linux and macOS on amd64 and arm64:

```text
daimon_linux_amd64.tar.gz
daimon_linux_arm64.tar.gz
daimon_darwin_amd64.tar.gz
daimon_darwin_arm64.tar.gz
```

Each archive contains `daimon`, `LICENSE`, and `README.md`; `checksums.txt` is published alongside them.

Verify the published archive for the current host (requires authenticated `gh`):

```bash
scripts/smoke-release.sh v0.1.0 Forest-Isle/daimon
```

The command downloads into a temporary directory, verifies the selected checksum,
rejects unsafe or unexpected tar members, and requires `daimon version` to report
the requested tag. It never starts Daimon or reads `~/.daimon`. A failure names the
stage (`host detection`, `release download`, `checksum validation`, `archive
inspection`, `archive extraction`, or `version validation`) and leaves no archive
behind.

Run the credential-free, network-free test suite separately:

```bash
make smoke-release-test
```

`DAIMON_SMOKE_TEST_UNAME`, `DAIMON_SMOKE_TEST_PATH`, and
`DAIMON_SMOKE_TEST_TMPDIR` exist only for the hermetic suite and are not supported
operator configuration.

Core verification:

```bash
make build-bin
make vet
make test-short
make test        # full CGO + fts5 + race suite
```

## CLI

The binary provides `start`, `tui`, `skill`, `memory`, `mcp`, `replay`, `canary`, `proposals`, `costs`, `correct`, `undo`, `holds`, `world`, `attention`, `trust`, and `soul` commands.

```bash
daimon canary run --config candidate.yaml   # deterministic provider gate
daimon trust list                           # inspect autonomy levels
daimon holds list                           # inspect delayed actions
daimon undo list                            # inspect reversible receipts
daimon world history identity.md            # inspect self-edit history
daimon soul export                          # export portable identity state
daimon memory migrate-sqlite                # export existing SQLite memory into canonical files
daimon memory migrate-legacy --source <dir> # explicitly import old Markdown memory
daimon memory rebuild-index                 # rebuild SQLite search projections from files
daimon memory verify                        # verify files, projections, and outbox delivery
daimon memory bench                         # run the retrieval benchmark
daimon memory eval --details                # run offline quality/privacy gates with per-query evidence
daimon memory trace <id> --user <id>        # inspect an exact-owner, content-free ranking trace
daimon memory status                        # inspect storage, traces, vector generation, and maintenance cursors
daimon memory gc                            # dry-run retention; add --apply to mutate
daimon memory candidates --user <id>        # inspect governed writes awaiting review
daimon memory conflicts --user <id>         # inspect unresolved memory relations
daimon mcp serve --user-id <id>              # expose owner-scoped MCP memory tools
```

Run `daimon <command> --help` for exact flags. The full command map is in the [CLI reference](docs/architecture/21-cli-reference.md).

## Configuration and state

The canonical configuration map is [configs/daimon.example.yaml](configs/daimon.example.yaml). Configuration is resolved from built-in defaults, an explicit `-c` file or auto-discovered file, environment-variable expansion, and persistent feature overrides.

`memory.context_token_budget` caps the estimated tokens used by the recalled-memory section of each episode prompt; the default is `1200`. `memory.semantic_retrieval` enables the optional embedding channel. Vectors carry their model and dimension and are maintained through rebuildable generations after provider changes. The production backend currently performs exact `O(N)` cosine scan; `VectorIndex` is the upgrade seam for a future SQLite ANN backend. Rolled-up journal source rows remain available as a low-weight archive instead of disappearing from recall.

Every exact-owner online search best-effort persists a 30-day trace containing only the query SHA-256 digest/byte count, aggregate IDs, ranks, and numeric score explanations. Feedback must cite an unexpired trace; non-`missing` labels must also cite a memory present in that trace. `helpful`, `irrelevant`, `stale`, and `wrong` apply bounded deterministic weights of `1.05`, `0.80`, `0.55`, and `0.35` on the next recall. Trace failure never discards successful results, and Sleep deletes expired trace/feedback detail without emitting canonical `world_changes`.

Secret memory uses `~/.daimon/world/memory.key` by default, or the 32-byte hex key in `DAIMON_MEMORY_SECRET_KEY`. Keep the old key available during rotation, stop the runtime before `daimon soul export`, and preserve the environment key separately when it is not part of the exported state directory. `private` means owner-only and training-ineligible; its replay events may remain in local files, and it does not mean local-model-only. `secret` is additionally excluded from prompt injection, FTS, embeddings, remote LLM use, and ordinary replay/DPO payloads (only redacted operational metadata is retained).

Long-term memory defaults to `memory.storage_type: file`: owner-partitioned Markdown files under `memory.storage_dir` are canonical, while SQLite `memories`, FTS, and vectors are rebuildable search/compatibility projections. Secret records use encrypted `.enc` envelopes and never put plaintext in files or the transactional outbox. Episode writes enqueue immutable CAS intents in the same SQLite transaction; startup, episode completion, and the periodic worker drain them with atomic rename and conflict detection. Manual file edits are refreshed before recall, and manual deletion retires the projected memory.

Set `memory.storage_type: sqlite` only for rollback compatibility. Before switching an existing installation to file mode, run `daimon memory migrate-sqlite`, then `daimon memory verify`; `daimon memory rebuild-index` reconstructs the SQLite projection if needed. Legacy import is separate and explicit: configure `memory.legacy_storage_dir` or pass `daimon memory migrate-legacy --source <dir>`, and never point it at the canonical `storage_dir`.

User-owned state lives under `~/.daimon`, including identity and values documents, attention rules, skills, agent definitions, MCP configuration, feature state, and the SQLite database. Secrets should be injected through `${VAR}` references rather than committed to YAML. See the [data-layer guide](docs/architecture/19-data-layer.md) and [security model](SECURITY.md).

The optional admin HTTP surface is configured only under YAML `server`; it is not a runtime Feature Registry toggle. It is disabled by default and binds to `127.0.0.1:8080` by default. Enabling it requires `server.token: "${DAIMON_ADMIN_TOKEN}"` and the environment variable must resolve to a non-empty value; keep that token out of version control and send it as `Authorization: Bearer <token>` for `/api/*` routes. `GET /health` is intentionally unauthenticated; the current private route is read-only `GET /api/sessions`.

## Documentation

- [Architecture index](docs/architecture/README.md) — authoritative as-built documentation.
- [Architecture guide](docs/ARCHITECTURE_GUIDE.md) — guided onboarding and data-flow walkthrough.
- [Daimon blueprint](DAIMON_BLUEPRINT.md) — design intent and target-state invariants; the as-built docs take precedence for current behavior.
- [Contributing](CONTRIBUTING.md) — worktree workflow and verification matrix.
- [Soak runbook](docs/SOAK_RUNBOOK.md) — long-running operational validation.

## License

See [LICENSE](LICENSE).
