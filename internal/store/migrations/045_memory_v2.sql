-- Memory V2: canonical long-term memories owned by the World domain.
-- Journal remains the append-only episode/audit log; mutable facts and learned
-- procedures live here with explicit scope and lifecycle state.

CREATE TABLE IF NOT EXISTS memories (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('semantic', 'episodic', 'procedural', 'profile', 'autobiographical')),
    scope TEXT NOT NULL DEFAULT 'global' CHECK (scope IN ('session', 'user', 'global')),
    user_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    content TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'superseded', 'forgotten')),
    sensitivity TEXT NOT NULL DEFAULT 'public' CHECK (sensitivity IN ('public', 'private', 'secret')),
    importance INTEGER NOT NULL DEFAULT 5 CHECK (importance BETWEEN 0 AND 10),
    confidence REAL NOT NULL DEFAULT 1.0 CHECK (confidence >= 0.0 AND confidence <= 1.0),
    source TEXT NOT NULL DEFAULT '',
    source_episode TEXT NOT NULL DEFAULT '',
    valid_from DATETIME NOT NULL DEFAULT (datetime('now')),
    valid_to DATETIME,
    supersedes_id TEXT NOT NULL DEFAULT '',
    metadata_json TEXT NOT NULL DEFAULT '{}',
    embedding BLOB,
    embedding_model TEXT NOT NULL DEFAULT '',
    embedding_dimension INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX IF NOT EXISTS idx_memories_scope_owner
    ON memories(scope, user_id, session_id, status);
CREATE INDEX IF NOT EXISTS idx_memories_kind_status
    ON memories(kind, status, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_memories_source_episode
    ON memories(source_episode);
CREATE UNIQUE INDEX IF NOT EXISTS idx_memories_active_content
    ON memories(kind, scope, user_id, session_id, content_hash)
    WHERE status = 'active';

CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
    memory_id UNINDEXED,
    title,
    content,
    tokenize = 'porter unicode61'
);

CREATE TRIGGER IF NOT EXISTS memories_fts_ai AFTER INSERT ON memories BEGIN
    INSERT INTO memories_fts(memory_id, title, content)
    VALUES (new.id, new.title, new.content);
END;
CREATE TRIGGER IF NOT EXISTS memories_fts_ad AFTER DELETE ON memories BEGIN
    DELETE FROM memories_fts WHERE memory_id = old.id;
END;
CREATE TRIGGER IF NOT EXISTS memories_fts_au AFTER UPDATE ON memories BEGIN
    DELETE FROM memories_fts WHERE memory_id = old.id;
    INSERT INTO memories_fts(memory_id, title, content)
    VALUES (new.id, new.title, new.content);
END;

CREATE TABLE IF NOT EXISTS memory_legacy_imports (
    source_path TEXT PRIMARY KEY,
    content_hash TEXT NOT NULL,
    memory_id TEXT NOT NULL,
    imported_at DATETIME NOT NULL DEFAULT (datetime('now'))
);

-- Carry existing World facts into the canonical memory table before removing
-- them from the append-only journal search surface. Stable ids preserve
-- correction references and fact.upsert compatibility.
INSERT OR IGNORE INTO memories
    (id, kind, scope, title, content, content_hash, source, source_episode,
     valid_from, created_at, updated_at)
SELECT
    id,
    'semantic',
    'global',
    summary,
    CASE WHEN detail = '' THEN summary ELSE detail END,
    'migrated:' || id,
    'world_fact_migration',
    episode_id,
    occurred_at,
    occurred_at,
    occurred_at
FROM journal
WHERE kind = 'fact';

DELETE FROM journal WHERE kind = 'fact';

ALTER TABLE journal ADD COLUMN scope TEXT NOT NULL DEFAULT 'global';
ALTER TABLE journal ADD COLUMN user_id TEXT NOT NULL DEFAULT '';
ALTER TABLE journal ADD COLUMN session_id TEXT NOT NULL DEFAULT '';
ALTER TABLE journal ADD COLUMN embedding_model TEXT NOT NULL DEFAULT '';
ALTER TABLE journal ADD COLUMN embedding_dimension INTEGER NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_journal_scope_owner
    ON journal(scope, user_id, session_id, occurred_at DESC);
