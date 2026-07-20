-- Exact vector-index generations are derived from canonical journal/memory
-- embeddings. Generations can be rebuilt and atomically activated without
-- changing truth rows; deleting a generation cascades only derived entries.
ALTER TABLE vector_index_generations ADD COLUMN built_through_seq INTEGER NOT NULL DEFAULT 0;
ALTER TABLE vector_index_generations ADD COLUMN updated_at DATETIME NOT NULL DEFAULT (datetime('now'));
ALTER TABLE vector_index_generations ADD COLUMN last_error TEXT NOT NULL DEFAULT '';

CREATE TABLE vector_index_entries (
    generation_id TEXT NOT NULL,
    source_kind TEXT NOT NULL CHECK (source_kind IN ('memory', 'journal')),
    aggregate_id TEXT NOT NULL,
    record_kind TEXT NOT NULL DEFAULT '',
    scope TEXT NOT NULL DEFAULT 'global' CHECK (scope IN ('session', 'user', 'global')),
    user_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    sensitivity TEXT NOT NULL DEFAULT 'public' CHECK (sensitivity IN ('public', 'private', 'secret')),
    revision INTEGER NOT NULL DEFAULT 1,
    occurred_at DATETIME NOT NULL DEFAULT (datetime('now')),
    vector BLOB NOT NULL,
    PRIMARY KEY (generation_id, source_kind, aggregate_id),
    FOREIGN KEY (generation_id) REFERENCES vector_index_generations(id) ON DELETE CASCADE
);

CREATE INDEX idx_vector_index_entries_filter
    ON vector_index_entries(generation_id, source_kind, scope, user_id, session_id, record_kind);

CREATE UNIQUE INDEX idx_vector_index_one_active_backend
    ON vector_index_generations(backend) WHERE status = 'active';

CREATE INDEX idx_maintenance_state_due
    ON maintenance_job_state(next_run_at, lease_until);
