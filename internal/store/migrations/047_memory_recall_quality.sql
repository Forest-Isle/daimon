-- The pre-World access table was renamed from fact_access_stats in migration
-- 013 and contains orphaned V1 fact ids. Rebuild it for canonical memory recall
-- accounting before the V3 retrieval pipeline starts writing to it.
DROP TABLE IF EXISTS memory_access_stats;

CREATE TABLE memory_access_stats (
    memory_id TEXT PRIMARY KEY,
    recall_count INTEGER NOT NULL DEFAULT 0,
    selected_count INTEGER NOT NULL DEFAULT 0,
    last_recalled_at DATETIME,
    last_selected_at DATETIME,
    last_feedback TEXT NOT NULL DEFAULT '',
    FOREIGN KEY (memory_id) REFERENCES memories(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_memory_feedback_memory
    ON memory_feedback(memory_id, created_at);
