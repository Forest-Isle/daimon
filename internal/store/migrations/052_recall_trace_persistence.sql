-- Recall traces are short-lived, privacy-safe ranking metadata. Query and
-- candidate content never enter these tables: the query is represented only
-- by its digest and byte length, while items retain stable aggregate ids and
-- numeric ranking explanations for feedback validation and offline metrics.

CREATE TABLE recall_traces (
    id TEXT PRIMARY KEY,
    scope TEXT NOT NULL CHECK (scope IN ('session', 'user', 'global')),
    user_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    data_use TEXT NOT NULL CHECK (data_use IN (
        'prompt_injection', 'tool_search', 'embedding', 'remote_llm',
        'local_llm', 'telemetry', 'training', 'export'
    )),
    intent TEXT NOT NULL CHECK (intent IN (
        'general', 'preference', 'procedure', 'commitment', 'history', 'correction'
    )),
    query_hash TEXT NOT NULL CHECK (length(query_hash) = 64),
    query_bytes INTEGER NOT NULL CHECK (query_bytes >= 0),
    ranking_version TEXT NOT NULL,
    candidate_count INTEGER NOT NULL CHECK (candidate_count >= 0),
    selected_count INTEGER NOT NULL CHECK (
        selected_count >= 0 AND selected_count <= candidate_count
    ),
    source_summary_json TEXT NOT NULL DEFAULT '{}',
    created_at DATETIME NOT NULL,
    expires_at DATETIME NOT NULL
);

CREATE TABLE recall_trace_items (
    trace_id TEXT NOT NULL,
    source TEXT NOT NULL,
    item_id TEXT NOT NULL,
    original_rank INTEGER NOT NULL CHECK (original_rank >= 1),
    selected_rank INTEGER NOT NULL DEFAULT 0 CHECK (selected_rank >= 0),
    drop_reason TEXT NOT NULL DEFAULT '',
    fusion_score REAL NOT NULL DEFAULT 0,
    relevance_score REAL NOT NULL DEFAULT 0,
    quality_score REAL NOT NULL DEFAULT 0,
    planner_score REAL NOT NULL DEFAULT 0,
    feedback_score REAL NOT NULL DEFAULT 0,
    diversity_penalty REAL NOT NULL DEFAULT 0,
    final_score REAL NOT NULL DEFAULT 0,
    PRIMARY KEY (trace_id, source, item_id),
    FOREIGN KEY (trace_id) REFERENCES recall_traces(id) ON DELETE CASCADE
);

CREATE INDEX idx_recall_traces_owner_expiry
    ON recall_traces(scope, user_id, session_id, expires_at, id);
CREATE INDEX idx_recall_traces_expiry
    ON recall_traces(expires_at, id);

CREATE TRIGGER recall_traces_owner_shape_insert BEFORE INSERT ON recall_traces
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid recall_traces owner shape'); END;

CREATE TRIGGER recall_traces_owner_shape_update
BEFORE UPDATE OF scope, user_id, session_id ON recall_traces
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid recall_traces owner shape'); END;

-- Feedback written before this migration cannot prove exact-owner trace
-- membership. Keep access counters, but remove unverifiable detail rows and
-- ranking labels so only V4-validated feedback can affect future retrieval.
DELETE FROM memory_feedback;
UPDATE memory_access_stats SET last_feedback = '' WHERE last_feedback != '';
