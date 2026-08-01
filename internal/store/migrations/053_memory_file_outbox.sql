-- File-backed memory is introduced behind an explicit storage-mode switch.
-- SQLite remains authoritative until the configured file export and hash
-- verification complete; exactly one row controls the process-wide mode.
CREATE TABLE memory_storage_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    storage_type TEXT NOT NULL DEFAULT 'sqlite'
        CHECK (storage_type IN ('sqlite', 'file')),
    root_path TEXT NOT NULL DEFAULT '',
    updated_at DATETIME NOT NULL DEFAULT (datetime('now'))
);

INSERT INTO memory_storage_state (singleton, storage_type, root_path) VALUES (1, 'sqlite', '');

-- Immutable file replacement intents are committed in the same transaction as
-- their world change. expected_hash is the compare-and-swap precondition;
-- content_hash lets a retry recognize a rename that completed before the row
-- could be marked applied.
CREATE TABLE memory_file_outbox (
    id TEXT PRIMARY KEY,
    world_change_seq INTEGER NOT NULL UNIQUE,
    episode_id TEXT NOT NULL DEFAULT '',
    memory_id TEXT NOT NULL,
    operation TEXT NOT NULL CHECK (operation IN ('put', 'delete')),
    scope TEXT NOT NULL CHECK (scope IN ('session', 'user', 'global')),
    user_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    sensitivity TEXT NOT NULL CHECK (sensitivity IN ('public', 'private', 'secret')),
    relative_path TEXT NOT NULL CHECK (relative_path != ''),
    previous_relative_path TEXT NOT NULL DEFAULT '',
    previous_hash TEXT NOT NULL DEFAULT ''
        CHECK (previous_hash = '' OR length(previous_hash) = 64),
    format TEXT NOT NULL CHECK (format IN ('markdown', 'encrypted')),
    content BLOB NOT NULL DEFAULT X'',
    expected_hash TEXT NOT NULL CHECK (length(expected_hash) = 64),
    content_hash TEXT NOT NULL CHECK (length(content_hash) = 64),
    memory_revision INTEGER NOT NULL CHECK (memory_revision >= 0),
    state TEXT NOT NULL DEFAULT 'pending'
        CHECK (state IN ('pending', 'processing', 'failed', 'conflict', 'applied')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at DATETIME,
    locked_at DATETIME,
    worker_id TEXT NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT (datetime('now')),
    applied_at DATETIME,
    FOREIGN KEY (world_change_seq) REFERENCES world_changes(seq),
    CHECK ((previous_relative_path = '' AND previous_hash = '') OR
           (previous_relative_path != '' AND length(previous_hash) = 64))
);

CREATE INDEX idx_memory_file_outbox_due
    ON memory_file_outbox(state, next_attempt_at, created_at, world_change_seq);
CREATE INDEX idx_memory_file_outbox_path
    ON memory_file_outbox(relative_path, state, world_change_seq);
CREATE INDEX idx_memory_file_outbox_previous_path
    ON memory_file_outbox(previous_relative_path, state, world_change_seq);
CREATE INDEX idx_memory_file_outbox_episode
    ON memory_file_outbox(episode_id, state, world_change_seq);

-- The checkpoint records only the last file content known to have reached
-- disk. Pending intents chain from the newest prior intent, then fall back to
-- this row when no earlier intent exists.
CREATE TABLE memory_file_projection (
    relative_path TEXT PRIMARY KEY CHECK (relative_path != ''),
    memory_id TEXT NOT NULL UNIQUE,
    scope TEXT NOT NULL CHECK (scope IN ('session', 'user', 'global')),
    user_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    sensitivity TEXT NOT NULL CHECK (sensitivity IN ('public', 'private', 'secret')),
    content_hash TEXT NOT NULL CHECK (length(content_hash) = 64),
    memory_revision INTEGER NOT NULL CHECK (memory_revision >= 0),
    -- Zero identifies a projection refreshed directly from a canonical file
    -- (manual edit/import) rather than from a World change.
    world_change_seq INTEGER NOT NULL DEFAULT 0 CHECK (world_change_seq >= 0),
    updated_at DATETIME NOT NULL DEFAULT (datetime('now'))
);

CREATE INDEX idx_memory_file_projection_owner
    ON memory_file_projection(scope, user_id, session_id, memory_id);

CREATE TRIGGER memory_file_outbox_owner_shape_insert
BEFORE INSERT ON memory_file_outbox
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid memory_file_outbox owner shape'); END;

CREATE TRIGGER memory_file_outbox_owner_shape_update
BEFORE UPDATE OF scope, user_id, session_id ON memory_file_outbox
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid memory_file_outbox owner shape'); END;

CREATE TRIGGER memory_file_projection_owner_shape_insert
BEFORE INSERT ON memory_file_projection
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid memory_file_projection owner shape'); END;

CREATE TRIGGER memory_file_projection_owner_shape_update
BEFORE UPDATE OF scope, user_id, session_id ON memory_file_projection
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid memory_file_projection owner shape'); END;

-- Only delivery bookkeeping is mutable. Payload, owner, path, CAS hashes, and
-- provenance are an append-only record of the committed World transaction.
CREATE TRIGGER memory_file_outbox_payload_immutable
BEFORE UPDATE OF id, world_change_seq, episode_id, memory_id, operation,
                 scope, user_id, session_id, sensitivity, relative_path,
                 previous_relative_path, previous_hash, format, content,
                 expected_hash, content_hash, memory_revision,
                 created_at
ON memory_file_outbox
BEGIN SELECT RAISE(ABORT, 'memory_file_outbox payload is immutable'); END;
