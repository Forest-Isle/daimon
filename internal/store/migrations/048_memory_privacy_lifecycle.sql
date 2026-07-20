-- Secret candidates use the same envelope format as canonical memories. The
-- visible title/content/metadata columns are blank for secret rows.
ALTER TABLE memory_candidates ADD COLUMN encrypted_payload BLOB;
ALTER TABLE memory_candidates ADD COLUMN encryption_key_id TEXT NOT NULL DEFAULT '';
ALTER TABLE memory_candidates ADD COLUMN encryption_nonce BLOB;
ALTER TABLE memory_candidates ADD COLUMN encryption_version INTEGER NOT NULL DEFAULT 0;
ALTER TABLE memory_candidates ADD COLUMN blind_index TEXT NOT NULL DEFAULT '';

ALTER TABLE journal ADD COLUMN encrypted_payload BLOB;
ALTER TABLE journal ADD COLUMN encryption_key_id TEXT NOT NULL DEFAULT '';
ALTER TABLE journal ADD COLUMN encryption_nonce BLOB;
ALTER TABLE journal ADD COLUMN encryption_version INTEGER NOT NULL DEFAULT 0;

-- Commitment title/body are durable user payloads too. Secret commitments keep
-- scheduling/state metadata queryable, while their free text lives only in the
-- authenticated envelope.
ALTER TABLE commitments ADD COLUMN encrypted_payload BLOB;
ALTER TABLE commitments ADD COLUMN encryption_key_id TEXT NOT NULL DEFAULT '';
ALTER TABLE commitments ADD COLUMN encryption_nonce BLOB;
ALTER TABLE commitments ADD COLUMN encryption_version INTEGER NOT NULL DEFAULT 0;

CREATE TABLE memory_purge_audit (
    id TEXT PRIMARY KEY,
    memory_id TEXT NOT NULL,
    scope TEXT NOT NULL,
    user_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    sensitivity TEXT NOT NULL,
    reason TEXT NOT NULL,
    actor_type TEXT NOT NULL,
    prior_revision INTEGER NOT NULL,
    purged_at DATETIME NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX idx_memory_purge_audit_owner
    ON memory_purge_audit(scope, user_id, session_id, purged_at);
