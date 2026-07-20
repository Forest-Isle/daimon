-- Runtime owner partitions are exact. The old `scope=user, user_id=''`
-- compatibility shape effectively meant "visible to every user" and is now
-- confined to the Markdown import adapter, which maps it to global explicitly.

UPDATE memories SET scope = CASE WHEN user_id = '' THEN 'global' ELSE 'user' END,
    session_id = '' WHERE scope = 'session' AND session_id = '';
UPDATE memories SET scope = 'global' WHERE scope = 'user' AND user_id = '';
UPDATE memories SET user_id = '', session_id = '' WHERE scope = 'global';
UPDATE memories SET session_id = '' WHERE scope = 'user';

UPDATE journal SET scope = CASE WHEN user_id = '' THEN 'global' ELSE 'user' END,
    session_id = '' WHERE scope = 'session' AND session_id = '';
UPDATE journal SET scope = 'global' WHERE scope = 'user' AND user_id = '';
UPDATE journal SET user_id = '', session_id = '' WHERE scope = 'global';
UPDATE journal SET session_id = '' WHERE scope = 'user';

UPDATE commitments SET scope = CASE WHEN user_id = '' THEN 'global' ELSE 'user' END,
    session_id = '' WHERE scope = 'session' AND session_id = '';
UPDATE commitments SET scope = 'global' WHERE scope = 'user' AND user_id = '';
UPDATE commitments SET user_id = '', session_id = '' WHERE scope = 'global';
UPDATE commitments SET session_id = '' WHERE scope = 'user';

UPDATE proposals SET scope = CASE WHEN user_id = '' THEN 'global' ELSE 'user' END,
    session_id = '' WHERE scope = 'session' AND session_id = '';
UPDATE proposals SET scope = 'global' WHERE scope = 'user' AND user_id = '';
UPDATE proposals SET user_id = '', session_id = '' WHERE scope = 'global';
UPDATE proposals SET session_id = '' WHERE scope = 'user';

UPDATE memory_candidates SET scope = CASE WHEN user_id = '' THEN 'global' ELSE 'user' END,
    session_id = '' WHERE scope = 'session' AND session_id = '';
UPDATE memory_candidates SET scope = 'global' WHERE scope = 'user' AND user_id = '';
UPDATE memory_candidates SET user_id = '', session_id = '' WHERE scope = 'global';
UPDATE memory_candidates SET session_id = '' WHERE scope = 'user';

UPDATE world_changes SET scope = CASE WHEN user_id = '' THEN 'global' ELSE 'user' END,
    session_id = '' WHERE scope = 'session' AND session_id = '';
UPDATE world_changes SET scope = 'global' WHERE scope = 'user' AND user_id = '';
UPDATE world_changes SET user_id = '', session_id = '' WHERE scope = 'global';
UPDATE world_changes SET session_id = '' WHERE scope = 'user';

UPDATE memory_purge_audit SET scope = CASE WHEN user_id = '' THEN 'global' ELSE 'user' END,
    session_id = '' WHERE scope = 'session' AND session_id = '';
UPDATE memory_purge_audit SET scope = 'global' WHERE scope = 'user' AND user_id = '';
UPDATE memory_purge_audit SET user_id = '', session_id = '' WHERE scope = 'global';
UPDATE memory_purge_audit SET session_id = '' WHERE scope = 'user';

-- These tables are derived/operational and safe to rebuild after owner repair.
DELETE FROM vector_index_generations;
DELETE FROM maintenance_runs;
DELETE FROM maintenance_job_state;

CREATE TRIGGER memories_owner_shape_insert BEFORE INSERT ON memories
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid memories owner shape'); END;
CREATE TRIGGER memories_owner_shape_update BEFORE UPDATE OF scope, user_id, session_id ON memories
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid memories owner shape'); END;

CREATE TRIGGER journal_owner_shape_insert BEFORE INSERT ON journal
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid journal owner shape'); END;
CREATE TRIGGER journal_owner_shape_update BEFORE UPDATE OF scope, user_id, session_id ON journal
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid journal owner shape'); END;

CREATE TRIGGER commitments_owner_shape_insert BEFORE INSERT ON commitments
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid commitments owner shape'); END;
CREATE TRIGGER commitments_owner_shape_update BEFORE UPDATE OF scope, user_id, session_id ON commitments
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid commitments owner shape'); END;

CREATE TRIGGER proposals_owner_shape_insert BEFORE INSERT ON proposals
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid proposals owner shape'); END;
CREATE TRIGGER proposals_owner_shape_update BEFORE UPDATE OF scope, user_id, session_id ON proposals
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid proposals owner shape'); END;

CREATE TRIGGER memory_candidates_owner_shape_insert BEFORE INSERT ON memory_candidates
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid memory_candidates owner shape'); END;
CREATE TRIGGER memory_candidates_owner_shape_update BEFORE UPDATE OF scope, user_id, session_id ON memory_candidates
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid memory_candidates owner shape'); END;

CREATE TRIGGER world_changes_owner_shape_insert BEFORE INSERT ON world_changes
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid world_changes owner shape'); END;
CREATE TRIGGER world_changes_owner_shape_update BEFORE UPDATE OF scope, user_id, session_id ON world_changes
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid world_changes owner shape'); END;

CREATE TRIGGER memory_purge_audit_owner_shape_insert BEFORE INSERT ON memory_purge_audit
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid memory_purge_audit owner shape'); END;
CREATE TRIGGER memory_purge_audit_owner_shape_update BEFORE UPDATE OF scope, user_id, session_id ON memory_purge_audit
WHEN NOT ((NEW.scope = 'global' AND NEW.user_id = '' AND NEW.session_id = '') OR
          (NEW.scope = 'user' AND NEW.user_id != '' AND NEW.session_id = '') OR
          (NEW.scope = 'session' AND NEW.session_id != ''))
BEGIN SELECT RAISE(ABORT, 'invalid memory_purge_audit owner shape'); END;
