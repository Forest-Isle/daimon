# File-Canonical Memory Store Implementation Plan

Task 1: Add validated storage configuration and compatibility defaults. [independent]

Task 2: Implement deterministic canonical file codec, atomic CAS writer, scanner, and manifest builder. [independent]

Task 3: Add memory file outbox/projection schema and transactional enqueue from `world_changes`. [depends: Task 2]

Task 4: Implement projector claiming, hash chaining, retry, conflict, and recovery. [depends: Task 2, Task 3]

Task 5: Add startup/runtime composition for Gateway, MCP, CLI, and Episode flush. [depends: Task 1, Task 4]

Task 6: Refresh SQLite search projection from canonical files and preserve existing recall contracts. [depends: Task 2, Task 5]

Task 7: Implement SQLite-to-file migration, rebuild-index, verify, and enhanced status. [depends: Task 2, Task 4, Task 6]

Task 8: Add end-to-end tests for writes, recall, privacy, conflicts, migration, restart, and rebuild. [depends: Task 3, Task 4, Task 5, Task 6, Task 7]

Task 9: Synchronize README, architecture docs, configuration examples, and changelog. [depends: Task 8]

Task 10: Run format, vet, full tests, completeness audit, and commit. [depends: Task 9]
