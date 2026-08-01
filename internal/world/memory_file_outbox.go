package world

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const memoryFileLease = 5 * time.Minute

type memoryFileOutboxRow struct {
	ID, EpisodeID, MemoryID, Operation string
	Owner                              Owner
	Sensitivity                        MemorySensitivity
	RelativePath, Format               string
	PreviousRelativePath, PreviousHash string
	Content                            []byte
	ExpectedHash, ContentHash          string
	Revision                           int
	Attempts                           int
	WorldChangeSeq                     int64
}

// MemoryFileStatus is the operational view of the file-canonical memory plane.
// SQLite bytes and canonical memory counts remain available through
// MemoryStorageReport; these fields cover delivery and rebuildability.
type MemoryFileStatus struct {
	StorageType string
	Root        string
	Files       int
	Bytes       int64
	Projections int
	Pending     int
	Processing  int
	Failed      int
	Conflicts   int
	Applied     int
}

// MemoryFileVerification proves that canonical files parse, occupy their
// owner-derived paths, and match their applied projection checkpoints.
type MemoryFileVerification struct {
	Files              int
	MatchedProjections int
	MissingProjections int
	HashMismatches     int
	UnresolvedOutbox   int
}

// ConfigureMemoryFileStorage attaches the file store, exports existing SQLite
// memories into an empty root, and changes the transactional write mode.
func (s *Store) ConfigureMemoryFileStorage(ctx context.Context, root, storageType string) error {
	if err := s.ensure(); err != nil {
		return err
	}
	storageType = strings.TrimSpace(storageType)
	if storageType != "sqlite" && storageType != "file" {
		return fmt.Errorf("memory storage type must be sqlite or file")
	}
	if storageType == "sqlite" {
		s.memoryFiles = nil
		_, err := s.db.ExecContext(ctx, `UPDATE memory_storage_state
			SET storage_type = 'sqlite', root_path = '', updated_at = datetime('now') WHERE singleton = 1`)
		return err
	}
	var previousType, previousRoot string
	if err := s.db.QueryRowContext(ctx, `SELECT storage_type,root_path FROM memory_storage_state WHERE singleton=1`).
		Scan(&previousType, &previousRoot); err != nil {
		return fmt.Errorf("read memory storage state: %w", err)
	}
	files, err := NewMemoryFileStore(root)
	if err != nil {
		return err
	}
	s.memoryFiles = files
	if previousType != "file" || filepath.Clean(previousRoot) != files.Root() {
		// The mode flip happens only after every SQLite-canonical row has a
		// verified file. If a prior attempt stopped halfway, matching files are
		// accepted and only absent rows are written; divergent files fail closed.
		if err := s.exportMemoryFiles(ctx); err != nil {
			s.memoryFiles = nil
			return err
		}
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE memory_storage_state
		SET storage_type = 'file', root_path = ?, updated_at = datetime('now') WHERE singleton = 1`, files.Root()); err != nil {
		s.memoryFiles = nil
		return err
	}
	if _, err := s.ApplyMemoryFileOutbox(ctx, ""); err != nil {
		return fmt.Errorf("flush memory file outbox at startup: %w", err)
	}
	return s.RefreshMemoryFileProjection(ctx)
}

func (s *Store) exportMemoryFiles(ctx context.Context) error {
	ctx = s.withSecretCodec(ctx)
	rows, err := s.db.QueryContext(ctx, memorySelect+` ORDER BY id`)
	if err != nil {
		return fmt.Errorf("list memories for file export: %w", err)
	}
	var records []MemoryRecord
	for rows.Next() {
		record, err := scanMemoryRowRaw(rows)
		if err != nil {
			_ = rows.Close()
			return err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	owners := map[string]Owner{}
	for _, record := range records {
		path, err := s.memoryFiles.PathFor(record)
		if err != nil {
			return fmt.Errorf("derive memory file %q: %w", record.ID, err)
		}
		desired, _, err := marshalMemoryFile(record)
		if err != nil {
			return fmt.Errorf("render memory %q for export: %w", record.ID, err)
		}
		entry, loadErr := s.memoryFiles.LoadRaw(path)
		if loadErr == nil {
			if entry.Hash != hashMemoryFile(desired) {
				return fmt.Errorf("export memory %q: %w", record.ID, ErrMemoryFileConflict)
			}
		} else if os.IsNotExist(loadErr) {
			entry, err = s.memoryFiles.Put(ctx, record, MemoryFileAbsentHash)
			if err != nil {
				return fmt.Errorf("export memory %q: %w", record.ID, err)
			}
		} else {
			return fmt.Errorf("inspect existing memory %q: %w", record.ID, loadErr)
		}
		rel, _ := filepath.Rel(s.memoryFiles.Root(), entry.Path)
		owner := ownerFromMemory(record)
		if _, err := s.db.ExecContext(ctx, `INSERT INTO memory_file_projection
			(relative_path,memory_id,scope,user_id,session_id,sensitivity,content_hash,memory_revision,world_change_seq)
			VALUES(?,?,?,?,?,?,?,?,0)
			ON CONFLICT(relative_path) DO UPDATE SET memory_id=excluded.memory_id, scope=excluded.scope,
			user_id=excluded.user_id, session_id=excluded.session_id, sensitivity=excluded.sensitivity,
			content_hash=excluded.content_hash, memory_revision=excluded.memory_revision,
			world_change_seq=0, updated_at=datetime('now')`, rel, record.ID, owner.Scope,
			owner.UserID, owner.SessionID, record.Sensitivity, entry.Hash, record.Revision); err != nil {
			return fmt.Errorf("checkpoint exported memory: %w", err)
		}
		owners[owner.Key()] = owner
	}
	for _, owner := range owners {
		if _, err := s.memoryFiles.RebuildManifest(ctx, owner); err != nil {
			return err
		}
	}
	return nil
}

func enqueueMemoryFileChange(ctx context.Context, exec sqlExecer, change WorldChange) error {
	var mode string
	if err := queryRowContext(ctx, exec, `SELECT storage_type FROM memory_storage_state WHERE singleton=1`).Scan(&mode); err != nil {
		return fmt.Errorf("read memory storage mode: %w", err)
	}
	if mode != "file" {
		return nil
	}
	row := memoryFileOutboxRow{ID: fmt.Sprintf("memory_file_outbox_%d", change.Seq),
		EpisodeID: change.SourceEpisode, MemoryID: change.AggregateID, Owner: change.Owner,
		Revision: change.Revision, WorldChangeSeq: change.Seq}
	if change.ChangeKind == "purged" {
		row.Operation = "delete"
		if err := loadPriorMemoryFileMetadata(ctx, exec, &row); err != nil {
			return err
		}
		row.Content = []byte{}
		row.ContentHash = MemoryFileAbsentHash
	} else {
		record, err := rawMemoryFileRecord(ctx, exec, change.AggregateID)
		if err != nil {
			return err
		}
		data, _, err := marshalMemoryFile(record)
		if err != nil {
			return fmt.Errorf("render memory file outbox: %w", err)
		}
		row.Operation, row.Content, row.ContentHash = "put", data, hashMemoryFile(data)
		row.Sensitivity = record.Sensitivity
		row.RelativePath, err = memoryFileRelativePath(record)
		if err != nil {
			return err
		}
		if record.Sensitivity == MemorySecret {
			row.Format = "encrypted"
		} else {
			row.Format = "markdown"
		}
		if err := loadMovedMemoryFileMetadata(ctx, exec, &row); err != nil {
			return err
		}
	}
	if err := queryRowContext(ctx, exec, `SELECT content_hash FROM memory_file_outbox
		WHERE relative_path=? AND state != 'applied' ORDER BY world_change_seq DESC LIMIT 1`, row.RelativePath).Scan(&row.ExpectedHash); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := queryRowContext(ctx, exec, `SELECT content_hash FROM memory_file_projection WHERE relative_path=?`, row.RelativePath).Scan(&row.ExpectedHash); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			row.ExpectedHash = MemoryFileAbsentHash
		}
	}
	if row.Operation == "put" && row.ExpectedHash == row.ContentHash {
		return nil
	}
	_, err := exec.ExecContext(ctx, `INSERT INTO memory_file_outbox
		(id,world_change_seq,episode_id,memory_id,operation,scope,user_id,session_id,sensitivity,
		relative_path,previous_relative_path,previous_hash,format,content,expected_hash,content_hash,memory_revision)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, row.ID, row.WorldChangeSeq, row.EpisodeID, row.MemoryID,
		row.Operation, row.Owner.Scope, row.Owner.UserID, row.Owner.SessionID, row.Sensitivity, row.RelativePath,
		row.PreviousRelativePath, row.PreviousHash, row.Format, row.Content, row.ExpectedHash, row.ContentHash, row.Revision)
	if err != nil {
		return fmt.Errorf("enqueue memory file change: %w", err)
	}
	return nil
}

// RefreshMemoryFileProjection imports authoritative manual file edits into the
// rebuildable SQLite search projection before a read.
func (s *Store) RefreshMemoryFileProjection(ctx context.Context) error {
	if s == nil || s.memoryFiles == nil {
		return nil
	}
	ctx = s.withSecretCodec(ctx)
	entries, err := s.memoryFiles.ScanRaw(ctx)
	if err != nil {
		return fmt.Errorf("scan canonical memory files: %w", err)
	}
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		rel, err := filepath.Rel(s.memoryFiles.Root(), entry.Path)
		if err != nil {
			return err
		}
		seen[rel] = true
		var unresolved int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_file_outbox
			WHERE (relative_path=? OR previous_relative_path=?)
			AND state IN ('pending','processing','failed','conflict')`, rel, rel).Scan(&unresolved); err != nil {
			return err
		}
		if unresolved > 0 {
			continue
		}
		var known string
		err = s.db.QueryRowContext(ctx, `SELECT content_hash FROM memory_file_projection WHERE relative_path=?`, rel).Scan(&known)
		if err == nil && known == entry.Hash {
			continue
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		err = upsertMemoryFileProjectionRow(ctx, tx, entry.Record)
		owner := ownerFromMemory(entry.Record)
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO memory_file_projection
				(relative_path,memory_id,scope,user_id,session_id,sensitivity,content_hash,memory_revision,world_change_seq)
				VALUES(?,?,?,?,?,?,?,?,0) ON CONFLICT(relative_path) DO UPDATE SET memory_id=excluded.memory_id,
				scope=excluded.scope,user_id=excluded.user_id,session_id=excluded.session_id,
				sensitivity=excluded.sensitivity,content_hash=excluded.content_hash,
				memory_revision=excluded.memory_revision,world_change_seq=0,updated_at=datetime('now')`,
				rel, entry.Record.ID, owner.Scope, owner.UserID, owner.SessionID,
				entry.Record.Sensitivity, entry.Hash, entry.Record.Revision)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO world_changes
				(aggregate_kind,aggregate_id,scope,user_id,session_id,change_kind,revision,source_episode)
				VALUES('memory',?,?,?,?, 'file_refreshed',?,?)`, entry.Record.ID, owner.Scope,
				owner.UserID, owner.SessionID, max(entry.Record.Revision, 1), entry.Record.SourceEpisode)
		}
		if err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("refresh memory file %q: %w", entry.Record.ID, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT relative_path,memory_id,scope,user_id,session_id FROM memory_file_projection`)
	if err != nil {
		return err
	}
	type missingProjection struct {
		path, memoryID, userID, sessionID string
		scope                             MemoryScope
	}
	var missing []missingProjection
	for rows.Next() {
		var item missingProjection
		if err := rows.Scan(&item.path, &item.memoryID, &item.scope, &item.userID, &item.sessionID); err != nil {
			_ = rows.Close()
			return err
		}
		if !seen[item.path] {
			missing = append(missing, item)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range missing {
		var unresolved int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_file_outbox
			WHERE (relative_path=? OR previous_relative_path=?)
			AND state IN ('pending','processing','failed','conflict')`, item.path, item.path).Scan(&unresolved); err != nil {
			return err
		}
		if unresolved > 0 {
			continue
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE memories SET status='forgotten',storage_tier='warm',
				valid_to=COALESCE(valid_to,datetime('now')),revision=revision+1,updated_at=datetime('now')
				WHERE id=? AND status='active'`, item.memoryID); err == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM vector_index_entries
					WHERE source_kind='memory' AND aggregate_id=?`, item.memoryID)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM memory_file_projection WHERE relative_path=?`, item.path)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO world_changes
					(aggregate_kind,aggregate_id,scope,user_id,session_id,change_kind,revision,source_episode)
					SELECT 'memory',?, ?,?,?, 'file_deleted',revision,'' FROM memories WHERE id=?`,
				item.memoryID, item.scope, item.userID, item.sessionID, item.memoryID)
		}
		if err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("retire manually deleted memory file %q: %w", item.memoryID, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func upsertMemoryFileProjectionRow(ctx context.Context, exec sqlExecer, record MemoryRecord) error {
	var err error
	if record.Sensitivity == MemorySecret {
		if _, _, err = marshalMemoryFile(record); err != nil {
			return err
		}
	} else if record, err = NormalizeMemoryRecord(record); err != nil {
		return err
	}
	var currentOwner Owner
	var currentSensitivity MemorySensitivity
	err = queryRowContext(ctx, exec, `SELECT scope,user_id,session_id,sensitivity FROM memories WHERE id=?`, record.ID).
		Scan(&currentOwner.Scope, &currentOwner.UserID, &currentOwner.SessionID, &currentSensitivity)
	if err == nil {
		if currentOwner != ownerFromMemory(record) {
			return fmt.Errorf("canonical memory file %q cannot move between owners", record.ID)
		}
		if stricterMemorySensitivity(currentSensitivity, record.Sensitivity) != record.Sensitivity {
			return fmt.Errorf("canonical memory file %q cannot lower sensitivity", record.ID)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	metadata, err := json.Marshal(record.Metadata)
	if err != nil {
		return fmt.Errorf("encode canonical memory metadata: %w", err)
	}
	if string(metadata) == "null" {
		metadata = []byte("{}")
	}
	_, err = exec.ExecContext(ctx, `INSERT INTO memories
		(id,kind,scope,user_id,session_id,title,content,content_hash,status,sensitivity,
		 importance,confidence,source,source_episode,valid_from,valid_to,supersedes_id,metadata_json,
		 embedding,embedding_model,embedding_dimension,created_at,updated_at,revision,confirmation_state,
		 trust_level,conflict_state,storage_tier,expires_at,actor_type,encrypted_payload,encryption_key_id,
		 encryption_nonce,encryption_version,blind_index)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET kind=excluded.kind,scope=excluded.scope,user_id=excluded.user_id,
		session_id=excluded.session_id,title=excluded.title,content=excluded.content,content_hash=excluded.content_hash,
		status=excluded.status,sensitivity=excluded.sensitivity,importance=excluded.importance,
		confidence=excluded.confidence,source=excluded.source,source_episode=excluded.source_episode,
		valid_from=excluded.valid_from,valid_to=excluded.valid_to,supersedes_id=excluded.supersedes_id,
		metadata_json=excluded.metadata_json,embedding=NULL,embedding_model='',embedding_dimension=0,
		updated_at=excluded.updated_at,revision=excluded.revision,confirmation_state=excluded.confirmation_state,
		trust_level=excluded.trust_level,conflict_state=excluded.conflict_state,storage_tier=excluded.storage_tier,
		expires_at=excluded.expires_at,actor_type=excluded.actor_type,encrypted_payload=excluded.encrypted_payload,
		encryption_key_id=excluded.encryption_key_id,encryption_nonce=excluded.encryption_nonce,
		encryption_version=excluded.encryption_version,blind_index=excluded.blind_index`,
		record.ID, record.Kind, record.Scope, record.UserID, record.SessionID, record.Title, record.Content,
		record.contentHash, record.Status, record.Sensitivity, record.Importance, record.Confidence, record.Source,
		record.SourceEpisode, record.ValidFrom, nullableMemoryTime(record.ValidTo), record.SupersedesID, string(metadata),
		nil, "", 0, record.CreatedAt, record.UpdatedAt, record.Revision, record.ConfirmationState,
		record.TrustLevel, record.ConflictState, record.StorageTier, nullableMemoryTime(record.ExpiresAt), record.ActorType,
		record.encryptedPayload, record.encryptionKeyID, record.encryptionNonce, record.encryptionVersion, record.blindIndex)
	if err != nil {
		return fmt.Errorf("refresh canonical memory projection %q: %w", record.ID, err)
	}
	if _, err := exec.ExecContext(ctx, `DELETE FROM vector_index_entries
		WHERE source_kind='memory' AND aggregate_id=?`, record.ID); err != nil {
		return fmt.Errorf("invalidate canonical memory vector %q: %w", record.ID, err)
	}
	return nil
}

func rawMemoryFileRecord(ctx context.Context, exec sqlExecer, id string) (MemoryRecord, error) {
	record, err := scanMemoryRowRaw(queryRowContext(ctx, exec, memorySelect+` WHERE id=?`, id))
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("read raw memory file snapshot %q: %w", id, err)
	}
	return record, nil
}

func loadPriorMemoryFileMetadata(ctx context.Context, exec sqlExecer, row *memoryFileOutboxRow) error {
	err := queryRowContext(ctx, exec, `SELECT relative_path,scope,user_id,session_id,sensitivity,format
		FROM memory_file_outbox WHERE memory_id=? ORDER BY world_change_seq DESC LIMIT 1`, row.MemoryID).
		Scan(&row.RelativePath, &row.Owner.Scope, &row.Owner.UserID, &row.Owner.SessionID, &row.Sensitivity, &row.Format)
	if errors.Is(err, sql.ErrNoRows) {
		err = queryRowContext(ctx, exec, `SELECT relative_path,scope,user_id,session_id,sensitivity
			FROM memory_file_projection WHERE memory_id=?`, row.MemoryID).
			Scan(&row.RelativePath, &row.Owner.Scope, &row.Owner.UserID, &row.Owner.SessionID, &row.Sensitivity)
		if err == nil {
			if row.Sensitivity == MemorySecret {
				row.Format = "encrypted"
			} else {
				row.Format = "markdown"
			}
		}
	}
	if err != nil {
		return fmt.Errorf("read purged memory file metadata: %w", err)
	}
	return nil
}

func loadMovedMemoryFileMetadata(ctx context.Context, exec sqlExecer, row *memoryFileOutboxRow) error {
	var path, hash string
	err := queryRowContext(ctx, exec, `SELECT relative_path,content_hash FROM memory_file_projection
		WHERE memory_id=?`, row.MemoryID).Scan(&path, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read prior memory file path: %w", err)
	}
	if path != row.RelativePath {
		row.PreviousRelativePath, row.PreviousHash = path, hash
	}
	return nil
}

// ApplyMemoryFileOutbox delivers due intents serially. A path conflict is
// terminal; transient failures receive bounded exponential backoff.
func (s *Store) ApplyMemoryFileOutbox(ctx context.Context, episodeID string) ([]string, error) {
	if s == nil || s.memoryFiles == nil {
		return nil, nil
	}
	var applied []string
	var errs []error
	for {
		row, ok, err := s.claimMemoryFileOutbox(ctx, episodeID)
		if err != nil {
			return applied, errors.Join(append(errs, err)...)
		}
		if !ok {
			return applied, errors.Join(errs...)
		}
		if err := s.applyMemoryFileOutboxRow(ctx, row); err != nil {
			errs = append(errs, err)
			if errors.Is(err, ErrMemoryFileConflict) {
				_ = s.markMemoryFileConflict(ctx, row.ID, err)
			} else {
				_ = s.markMemoryFileFailed(ctx, row.ID, row.Attempts+1, err)
			}
			continue
		}
		applied = append(applied, row.RelativePath)
	}
}

func (s *Store) claimMemoryFileOutbox(ctx context.Context, episodeID string) (memoryFileOutboxRow, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return memoryFileOutboxRow{}, false, err
	}
	defer tx.Rollback()
	_, _ = tx.ExecContext(ctx, `UPDATE memory_file_outbox SET state='failed',worker_id='',locked_at=NULL,last_error='stale processing lease'
		WHERE state='processing' AND locked_at < datetime('now','-5 minutes')`)
	query := `SELECT id,world_change_seq,episode_id,memory_id,operation,scope,user_id,session_id,sensitivity,
		relative_path,previous_relative_path,previous_hash,format,content,expected_hash,content_hash,memory_revision,attempts FROM memory_file_outbox
		WHERE state IN ('pending','failed') AND (next_attempt_at IS NULL OR next_attempt_at<=datetime('now'))`
	args := []any{}
	if episodeID != "" {
		query += ` AND episode_id=?`
		args = append(args, episodeID)
	}
	query += ` ORDER BY world_change_seq LIMIT 1`
	var row memoryFileOutboxRow
	err = tx.QueryRowContext(ctx, query, args...).Scan(&row.ID, &row.WorldChangeSeq, &row.EpisodeID, &row.MemoryID, &row.Operation,
		&row.Owner.Scope, &row.Owner.UserID, &row.Owner.SessionID, &row.Sensitivity, &row.RelativePath,
		&row.PreviousRelativePath, &row.PreviousHash, &row.Format, &row.Content, &row.ExpectedHash, &row.ContentHash,
		&row.Revision, &row.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, err
	}
	worker := fmt.Sprintf("%d", time.Now().UnixNano())
	res, err := tx.ExecContext(ctx, `UPDATE memory_file_outbox SET state='processing',attempts=attempts+1,locked_at=datetime('now'),worker_id=?
		WHERE id=? AND state IN ('pending','failed')`, worker, row.ID)
	if err != nil {
		return row, false, err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return row, false, nil
	}
	if err = tx.Commit(); err != nil {
		return row, false, err
	}
	return row, true, nil
}

func (s *Store) applyMemoryFileOutboxRow(ctx context.Context, row memoryFileOutboxRow) error {
	record := MemoryRecord{ID: row.MemoryID, Scope: row.Owner.Scope, UserID: row.Owner.UserID, SessionID: row.Owner.SessionID, Sensitivity: row.Sensitivity}
	rel, err := memoryFileRelativePath(record)
	if err != nil {
		return err
	}
	if rel != row.RelativePath {
		return ErrUnsafeMemoryPath
	}
	if hashMemoryFile(row.Content) != row.ContentHash {
		return fmt.Errorf("outbox payload hash mismatch")
	}
	if row.Operation == "put" {
		record, err = unmarshalMemoryFile(row.Content, filepath.Ext(row.RelativePath))
		if err != nil {
			return err
		}
		entry, putErr := s.memoryFiles.Put(ctx, record, row.ExpectedHash)
		if putErr != nil {
			return putErr
		}
		if entry.Hash != row.ContentHash {
			return fmt.Errorf("projected content hash mismatch")
		}
		if row.PreviousRelativePath != "" {
			previous := record
			previous.Sensitivity = MemoryPublic
			previousPath, pathErr := memoryFileRelativePath(previous)
			if pathErr != nil || previousPath != row.PreviousRelativePath || !validMemoryFileHash(row.PreviousHash) {
				return ErrUnsafeMemoryPath
			}
			current, hashErr := s.memoryFiles.CurrentHash(previous)
			if hashErr != nil {
				return hashErr
			}
			if current != MemoryFileAbsentHash {
				if err = s.memoryFiles.Delete(ctx, previous, row.PreviousHash); err != nil {
					return err
				}
			}
		}
	} else {
		current, hashErr := s.memoryFiles.CurrentHash(record)
		if hashErr != nil {
			return hashErr
		}
		if current != MemoryFileAbsentHash {
			if err = s.memoryFiles.Delete(ctx, record, row.ExpectedHash); err != nil {
				return err
			}
		}
	}
	if _, err = s.memoryFiles.RebuildManifest(ctx, row.Owner); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if row.Operation == "delete" {
		_, err = tx.ExecContext(ctx, `DELETE FROM memory_file_projection WHERE relative_path=?`, row.RelativePath)
	} else {
		if row.PreviousRelativePath != "" {
			_, err = tx.ExecContext(ctx, `DELETE FROM memory_file_projection WHERE relative_path=?`, row.PreviousRelativePath)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO memory_file_projection(relative_path,memory_id,scope,user_id,session_id,sensitivity,content_hash,memory_revision,world_change_seq)
		VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(relative_path) DO UPDATE SET memory_id=excluded.memory_id,scope=excluded.scope,user_id=excluded.user_id,
		session_id=excluded.session_id,sensitivity=excluded.sensitivity,content_hash=excluded.content_hash,memory_revision=excluded.memory_revision,
		world_change_seq=excluded.world_change_seq,updated_at=datetime('now')`, row.RelativePath, row.MemoryID, row.Owner.Scope, row.Owner.UserID, row.Owner.SessionID, row.Sensitivity, row.ContentHash, row.Revision, row.WorldChangeSeq)
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE memory_file_outbox SET state='applied',worker_id='',locked_at=NULL,next_attempt_at=NULL,last_error='',applied_at=datetime('now') WHERE id=? AND state='processing'`, row.ID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) markMemoryFileConflict(ctx context.Context, id string, cause error) error {
	_, err := s.db.ExecContext(ctx, `UPDATE memory_file_outbox SET state='conflict',worker_id='',locked_at=NULL,last_error=? WHERE id=?`, compactOutboxError(cause), id)
	return err
}
func (s *Store) markMemoryFileFailed(ctx context.Context, id string, attempts int, cause error) error {
	delay := 1 << min(attempts, 8)
	_, err := s.db.ExecContext(ctx, `UPDATE memory_file_outbox SET state='failed',worker_id='',locked_at=NULL,last_error=?,next_attempt_at=datetime('now',?) WHERE id=?`, compactOutboxError(cause), fmt.Sprintf("+%d seconds", delay), id)
	return err
}
func compactOutboxError(err error) string {
	value := err.Error()
	if len(value) > 1000 {
		return value[:1000]
	}
	return value
}

// GetMemoryFileStatus reports canonical file and outbox state without exposing
// memory content.
func (s *Store) GetMemoryFileStatus(ctx context.Context) (MemoryFileStatus, error) {
	if err := s.ensure(); err != nil {
		return MemoryFileStatus{}, err
	}
	var status MemoryFileStatus
	if err := s.db.QueryRowContext(ctx, `SELECT storage_type,root_path FROM memory_storage_state WHERE singleton=1`).
		Scan(&status.StorageType, &status.Root); err != nil {
		return status, err
	}
	if s.memoryFiles != nil {
		entries, err := s.memoryFiles.ScanRaw(ctx)
		if err != nil {
			return status, err
		}
		status.Files = len(entries)
		for _, entry := range entries {
			info, err := os.Stat(entry.Path)
			if err != nil {
				return status, err
			}
			status.Bytes += info.Size()
		}
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_file_projection`).Scan(&status.Projections); err != nil {
		return status, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT state,COUNT(*) FROM memory_file_outbox GROUP BY state`)
	if err != nil {
		return status, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var count int
		if err := rows.Scan(&state, &count); err != nil {
			return status, err
		}
		switch state {
		case "pending":
			status.Pending = count
		case "processing":
			status.Processing = count
		case "failed":
			status.Failed = count
		case "conflict":
			status.Conflicts = count
		case "applied":
			status.Applied = count
		}
	}
	return status, rows.Err()
}

func (s *Store) VerifyMemoryFiles(ctx context.Context) (MemoryFileVerification, error) {
	if err := s.ensure(); err != nil {
		return MemoryFileVerification{}, err
	}
	if s.memoryFiles == nil {
		return MemoryFileVerification{}, fmt.Errorf("memory file storage is not configured")
	}
	entries, err := s.memoryFiles.ScanRaw(ctx)
	if err != nil {
		return MemoryFileVerification{}, err
	}
	report := MemoryFileVerification{Files: len(entries)}
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		rel, err := filepath.Rel(s.memoryFiles.Root(), entry.Path)
		if err != nil {
			return report, err
		}
		seen[rel] = true
		var hash string
		err = s.db.QueryRowContext(ctx, `SELECT content_hash FROM memory_file_projection WHERE relative_path=?`, rel).Scan(&hash)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			report.MissingProjections++
		case err != nil:
			return report, err
		case hash != entry.Hash:
			report.HashMismatches++
		default:
			report.MatchedProjections++
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT relative_path FROM memory_file_projection`)
	if err != nil {
		return report, err
	}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			_ = rows.Close()
			return report, err
		}
		if !seen[path] {
			report.MissingProjections++
		}
	}
	if err := rows.Close(); err != nil {
		return report, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_file_outbox
		WHERE state IN ('pending','processing','failed','conflict')`).Scan(&report.UnresolvedOutbox); err != nil {
		return report, err
	}
	return report, nil
}

// RebuildMemoryFileProjection discards only the rebuildable file checkpoint and
// FTS projection. Canonical files and governance/audit rows are preserved.
func (s *Store) RebuildMemoryFileProjection(ctx context.Context) (int, error) {
	if err := s.ensure(); err != nil {
		return 0, err
	}
	if s.memoryFiles == nil {
		return 0, fmt.Errorf("memory file storage is not configured")
	}
	if _, err := s.ApplyMemoryFileOutbox(ctx, ""); err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM memory_file_projection`); err != nil {
		return 0, err
	}
	if err := s.RefreshMemoryFileProjection(ctx); err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM memories_fts`); err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO memories_fts(memory_id,title,content)
		SELECT id,title,content FROM memories WHERE sensitivity!='secret'`); err != nil {
		return 0, err
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_file_projection`).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}
