-- Memory Governance V3 foundations. Canonical World remains the truth store;
-- candidates, evidence, relations, change events, and maintenance state make
-- write decisions and derived processing explicit and resumable.

ALTER TABLE memories ADD COLUMN revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1);
ALTER TABLE memories ADD COLUMN confirmation_state TEXT NOT NULL DEFAULT 'confirmed'
    CHECK (confirmation_state IN ('confirmed', 'inferred', 'imported', 'system'));
ALTER TABLE memories ADD COLUMN trust_level TEXT NOT NULL DEFAULT 'unknown'
    CHECK (trust_level IN ('unknown', 'untrusted', 'inferred', 'observed', 'verified', 'user_confirmed', 'system'));
ALTER TABLE memories ADD COLUMN conflict_state TEXT NOT NULL DEFAULT 'none'
    CHECK (conflict_state IN ('none', 'contested', 'needs_review'));
ALTER TABLE memories ADD COLUMN storage_tier TEXT NOT NULL DEFAULT 'hot'
    CHECK (storage_tier IN ('hot', 'warm', 'cold'));
ALTER TABLE memories ADD COLUMN expires_at DATETIME;
ALTER TABLE memories ADD COLUMN actor_type TEXT NOT NULL DEFAULT '';
ALTER TABLE memories ADD COLUMN encrypted_payload BLOB;
ALTER TABLE memories ADD COLUMN encryption_key_id TEXT NOT NULL DEFAULT '';
ALTER TABLE memories ADD COLUMN encryption_nonce BLOB;
ALTER TABLE memories ADD COLUMN encryption_version INTEGER NOT NULL DEFAULT 0;
ALTER TABLE memories ADD COLUMN blind_index TEXT NOT NULL DEFAULT '';

ALTER TABLE journal ADD COLUMN sensitivity TEXT NOT NULL DEFAULT 'public'
    CHECK (sensitivity IN ('public', 'private', 'secret'));
ALTER TABLE journal ADD COLUMN actor_type TEXT NOT NULL DEFAULT '';

ALTER TABLE commitments ADD COLUMN scope TEXT NOT NULL DEFAULT 'global'
    CHECK (scope IN ('session', 'user', 'global'));
ALTER TABLE commitments ADD COLUMN user_id TEXT NOT NULL DEFAULT '';
ALTER TABLE commitments ADD COLUMN session_id TEXT NOT NULL DEFAULT '';
ALTER TABLE commitments ADD COLUMN sensitivity TEXT NOT NULL DEFAULT 'public'
    CHECK (sensitivity IN ('public', 'private', 'secret'));
ALTER TABLE commitments ADD COLUMN revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1);

ALTER TABLE proposals ADD COLUMN scope TEXT NOT NULL DEFAULT 'global'
    CHECK (scope IN ('session', 'user', 'global'));
ALTER TABLE proposals ADD COLUMN user_id TEXT NOT NULL DEFAULT '';
ALTER TABLE proposals ADD COLUMN session_id TEXT NOT NULL DEFAULT '';
ALTER TABLE proposals ADD COLUMN sensitivity TEXT NOT NULL DEFAULT 'public'
    CHECK (sensitivity IN ('public', 'private', 'secret'));
ALTER TABLE proposals ADD COLUMN source_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE proposals ADD COLUMN source_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE proposals ADD COLUMN revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1);

CREATE INDEX IF NOT EXISTS idx_commitments_scope_owner
    ON commitments(scope, user_id, session_id, state, due_at);
CREATE INDEX IF NOT EXISTS idx_proposals_scope_owner
    ON proposals(scope, user_id, session_id, state, expires_at);
CREATE INDEX IF NOT EXISTS idx_memories_expiry
    ON memories(status, storage_tier, expires_at);

CREATE TABLE IF NOT EXISTS memory_candidates (
    id TEXT PRIMARY KEY,
    memory_id TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL CHECK (kind IN ('semantic', 'episodic', 'procedural', 'profile', 'autobiographical')),
    scope TEXT NOT NULL CHECK (scope IN ('session', 'user', 'global')),
    user_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    content TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    sensitivity TEXT NOT NULL DEFAULT 'public' CHECK (sensitivity IN ('public', 'private', 'secret')),
    importance INTEGER NOT NULL DEFAULT 5 CHECK (importance BETWEEN 0 AND 10),
    confidence REAL NOT NULL DEFAULT 0.0 CHECK (confidence BETWEEN 0.0 AND 1.0),
    evidence_type TEXT NOT NULL DEFAULT 'model_inference',
    evidence_ref TEXT NOT NULL DEFAULT '',
    actor_type TEXT NOT NULL DEFAULT 'model',
    source_episode TEXT NOT NULL DEFAULT '',
    decision_state TEXT NOT NULL DEFAULT 'pending'
        CHECK (decision_state IN ('pending', 'accepted', 'rejected', 'journal_only', 'expired')),
    reason_codes_json TEXT NOT NULL DEFAULT '[]',
    metadata_json TEXT NOT NULL DEFAULT '{}',
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    expires_at DATETIME,
    decided_at DATETIME
);

CREATE INDEX IF NOT EXISTS idx_memory_candidates_owner_state
    ON memory_candidates(scope, user_id, session_id, decision_state, created_at);
CREATE INDEX IF NOT EXISTS idx_memory_candidates_episode
    ON memory_candidates(source_episode);

CREATE TABLE IF NOT EXISTS memory_evidence (
    id TEXT PRIMARY KEY,
    memory_id TEXT NOT NULL,
    evidence_type TEXT NOT NULL,
    evidence_ref TEXT NOT NULL DEFAULT '',
    actor_type TEXT NOT NULL,
    source_episode TEXT NOT NULL DEFAULT '',
    confidence REAL NOT NULL DEFAULT 0.0 CHECK (confidence BETWEEN 0.0 AND 1.0),
    payload_hash TEXT NOT NULL DEFAULT '',
    metadata_json TEXT NOT NULL DEFAULT '{}',
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    FOREIGN KEY (memory_id) REFERENCES memories(id) ON DELETE CASCADE,
    UNIQUE (memory_id, evidence_type, evidence_ref, payload_hash)
);

CREATE INDEX IF NOT EXISTS idx_memory_evidence_memory
    ON memory_evidence(memory_id, created_at);

CREATE TABLE IF NOT EXISTS memory_relations (
    id TEXT PRIMARY KEY,
    left_memory_id TEXT NOT NULL,
    right_memory_id TEXT NOT NULL,
    relation_type TEXT NOT NULL
        CHECK (relation_type IN ('duplicate', 'supersedes', 'contradicts', 'supports', 'coexists', 'uncertain')),
    decision_state TEXT NOT NULL DEFAULT 'proposed'
        CHECK (decision_state IN ('proposed', 'accepted', 'rejected', 'needs_review')),
    confidence REAL NOT NULL DEFAULT 0.0 CHECK (confidence BETWEEN 0.0 AND 1.0),
    reason TEXT NOT NULL DEFAULT '',
    evidence_json TEXT NOT NULL DEFAULT '{}',
    model TEXT NOT NULL DEFAULT '',
    prompt_version TEXT NOT NULL DEFAULT '',
    left_revision INTEGER NOT NULL,
    right_revision INTEGER NOT NULL,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    resolved_at DATETIME,
    FOREIGN KEY (left_memory_id) REFERENCES memories(id) ON DELETE CASCADE,
    FOREIGN KEY (right_memory_id) REFERENCES memories(id) ON DELETE CASCADE,
    UNIQUE (left_memory_id, right_memory_id, relation_type, left_revision, right_revision)
);

CREATE INDEX IF NOT EXISTS idx_memory_relations_state
    ON memory_relations(decision_state, created_at);

CREATE TABLE IF NOT EXISTS memory_decisions (
    id TEXT PRIMARY KEY,
    memory_id TEXT NOT NULL DEFAULT '',
    candidate_id TEXT NOT NULL DEFAULT '',
    decision TEXT NOT NULL,
    reason_codes_json TEXT NOT NULL DEFAULT '[]',
    actor_type TEXT NOT NULL,
    source_episode TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_memory_decisions_episode
    ON memory_decisions(source_episode, created_at);

CREATE TABLE IF NOT EXISTS world_changes (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    aggregate_kind TEXT NOT NULL,
    aggregate_id TEXT NOT NULL,
    scope TEXT NOT NULL DEFAULT 'global',
    user_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    change_kind TEXT NOT NULL,
    revision INTEGER NOT NULL DEFAULT 1,
    source_episode TEXT NOT NULL DEFAULT '',
    occurred_at DATETIME NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_world_changes_owner_seq
    ON world_changes(scope, user_id, session_id, seq);
CREATE INDEX IF NOT EXISTS idx_world_changes_aggregate
    ON world_changes(aggregate_kind, aggregate_id, seq);

CREATE TABLE IF NOT EXISTS memory_access_stats (
    memory_id TEXT PRIMARY KEY,
    recall_count INTEGER NOT NULL DEFAULT 0,
    selected_count INTEGER NOT NULL DEFAULT 0,
    last_recalled_at DATETIME,
    last_selected_at DATETIME,
    last_feedback TEXT NOT NULL DEFAULT '',
    FOREIGN KEY (memory_id) REFERENCES memories(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS memory_feedback (
    id TEXT PRIMARY KEY,
    trace_id TEXT NOT NULL DEFAULT '',
    memory_id TEXT NOT NULL DEFAULT '',
    owner_hash TEXT NOT NULL DEFAULT '',
    feedback TEXT NOT NULL CHECK (feedback IN ('helpful', 'irrelevant', 'stale', 'wrong', 'missing')),
    detail TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_memory_feedback_trace
    ON memory_feedback(trace_id, created_at);

CREATE TABLE IF NOT EXISTS maintenance_job_state (
    job_name TEXT NOT NULL,
    partition_key TEXT NOT NULL DEFAULT '',
    cursor INTEGER NOT NULL DEFAULT 0,
    source_revision INTEGER NOT NULL DEFAULT 0,
    last_success_at DATETIME,
    last_attempt_at DATETIME,
    next_run_at DATETIME,
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    lease_owner TEXT NOT NULL DEFAULT '',
    lease_until DATETIME,
    last_error TEXT NOT NULL DEFAULT '',
    stats_json TEXT NOT NULL DEFAULT '{}',
    PRIMARY KEY (job_name, partition_key)
);

CREATE TABLE IF NOT EXISTS maintenance_runs (
    id TEXT PRIMARY KEY,
    job_name TEXT NOT NULL,
    partition_key TEXT NOT NULL DEFAULT '',
    started_at DATETIME NOT NULL,
    finished_at DATETIME,
    status TEXT NOT NULL CHECK (status IN ('running', 'succeeded', 'failed', 'cancelled')),
    processed_count INTEGER NOT NULL DEFAULT 0,
    token_cost INTEGER NOT NULL DEFAULT 0,
    error TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_maintenance_runs_job
    ON maintenance_runs(job_name, started_at DESC);

CREATE TABLE IF NOT EXISTS vector_index_generations (
    id TEXT PRIMARY KEY,
    model TEXT NOT NULL,
    dimension INTEGER NOT NULL,
    backend TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('building', 'active', 'retired', 'failed')),
    indexed_count INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    activated_at DATETIME
);

-- Secret content is never copied into an FTS index. Rebuild existing indexes to
-- remove plaintext that older triggers may have inserted.
DROP TRIGGER IF EXISTS memories_fts_ai;
DROP TRIGGER IF EXISTS memories_fts_ad;
DROP TRIGGER IF EXISTS memories_fts_au;
DELETE FROM memories_fts;
INSERT INTO memories_fts(memory_id, title, content)
    SELECT id, title, content FROM memories WHERE sensitivity != 'secret';
CREATE TRIGGER memories_fts_ai AFTER INSERT ON memories
WHEN new.sensitivity != 'secret' BEGIN
    INSERT INTO memories_fts(memory_id, title, content) VALUES (new.id, new.title, new.content);
END;
CREATE TRIGGER memories_fts_ad AFTER DELETE ON memories BEGIN
    DELETE FROM memories_fts WHERE memory_id = old.id;
END;
CREATE TRIGGER memories_fts_au AFTER UPDATE ON memories BEGIN
    DELETE FROM memories_fts WHERE memory_id = old.id;
    INSERT INTO memories_fts(memory_id, title, content)
        SELECT new.id, new.title, new.content WHERE new.sensitivity != 'secret';
END;

DROP TRIGGER IF EXISTS journal_fts_ai;
DROP TRIGGER IF EXISTS journal_fts_ad;
DROP TRIGGER IF EXISTS journal_fts_au;
DELETE FROM journal_fts;
INSERT INTO journal_fts(journal_id, summary, detail)
    SELECT id, summary, detail FROM journal WHERE sensitivity != 'secret';
CREATE TRIGGER journal_fts_ai AFTER INSERT ON journal
WHEN new.sensitivity != 'secret' BEGIN
    INSERT INTO journal_fts(journal_id, summary, detail) VALUES (new.id, new.summary, new.detail);
END;
CREATE TRIGGER journal_fts_ad AFTER DELETE ON journal BEGIN
    DELETE FROM journal_fts WHERE journal_id = old.id;
END;
CREATE TRIGGER journal_fts_au AFTER UPDATE ON journal BEGIN
    DELETE FROM journal_fts WHERE journal_id = old.id;
    INSERT INTO journal_fts(journal_id, summary, detail)
        SELECT new.id, new.summary, new.detail WHERE new.sensitivity != 'secret';
END;

DROP TRIGGER IF EXISTS commitments_fts_ai;
DROP TRIGGER IF EXISTS commitments_fts_ad;
DROP TRIGGER IF EXISTS commitments_fts_au;
DELETE FROM commitments_fts;
INSERT INTO commitments_fts(commitment_id, title, body)
    SELECT id, title, body FROM commitments WHERE sensitivity != 'secret';
CREATE TRIGGER commitments_fts_ai AFTER INSERT ON commitments
WHEN new.sensitivity != 'secret' BEGIN
    INSERT INTO commitments_fts(commitment_id, title, body) VALUES (new.id, new.title, new.body);
END;
CREATE TRIGGER commitments_fts_ad AFTER DELETE ON commitments BEGIN
    DELETE FROM commitments_fts WHERE commitment_id = old.id;
END;
CREATE TRIGGER commitments_fts_au AFTER UPDATE ON commitments BEGIN
    DELETE FROM commitments_fts WHERE commitment_id = old.id;
    INSERT INTO commitments_fts(commitment_id, title, body)
        SELECT new.id, new.title, new.body WHERE new.sensitivity != 'secret';
END;
