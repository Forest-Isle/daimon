CREATE TABLE IF NOT EXISTS world_identity_outbox (
    id TEXT PRIMARY KEY,
    episode_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    path TEXT NOT NULL,
    content TEXT NOT NULL,
    expected_hash TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending',
    attempts INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    applied_at DATETIME,
    UNIQUE(episode_id, ordinal)
);

CREATE INDEX IF NOT EXISTS idx_world_identity_outbox_state
    ON world_identity_outbox(state, created_at);
