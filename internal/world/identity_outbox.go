package world

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// IdentityWriteIntent is the idempotent file replacement recorded inside the
// World transaction. expected_hash protects against overwriting an external or
// concurrent edit; content_hash makes crash recovery able to recognize a write
// that reached disk before its outbox row was marked applied.
type IdentityWriteIntent struct {
	Content      string `json:"content"`
	ExpectedHash string `json:"expected_hash"`
	ContentHash  string `json:"content_hash"`
}

// IdentityContentHash returns the canonical SHA-256 digest stored in an
// identity outbox intent.
func IdentityContentHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func enqueueIdentityWrite(ctx context.Context, exec sqlExecer, episodeID string, ordinal int, mutation Mutation) error {
	path, err := cleanIdentityRelativePath(mutation.Target)
	if err != nil {
		return err
	}
	var intent IdentityWriteIntent
	if err := json.Unmarshal(mutation.Body, &intent); err != nil {
		return fmt.Errorf("decode identity.write: %w", err)
	}
	if !validIdentityHash(intent.ExpectedHash) {
		return fmt.Errorf("identity.write requires a valid expected_hash")
	}
	if !validIdentityHash(intent.ContentHash) || IdentityContentHash(intent.Content) != intent.ContentHash {
		return fmt.Errorf("identity.write content_hash does not match content")
	}
	id := fmt.Sprintf("identity_outbox_%s_%d", episodeID, ordinal)
	if _, err := exec.ExecContext(ctx, `
		INSERT INTO world_identity_outbox
			(id, episode_id, ordinal, path, content, expected_hash, content_hash)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, episodeID, ordinal, path, intent.Content, intent.ExpectedHash, intent.ContentHash); err != nil {
		return fmt.Errorf("enqueue identity.write: %w", err)
	}
	return nil
}

func validIdentityHash(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

type identityOutboxRow struct {
	ID           string
	Path         string
	Content      string
	ExpectedHash string
	ContentHash  string
}

// ApplyIdentityOutbox applies pending identity replacements after their World
// transaction commits. It is retry-safe across a crash between the file rename
// and the state update, and returns repository-relative paths for VCS commit.
func (s *Store) ApplyIdentityOutbox(ctx context.Context, identity Identity, episodeID string) ([]string, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	query := `
		SELECT id, path, content, expected_hash, content_hash
		FROM world_identity_outbox
		WHERE state IN ('pending', 'failed')`
	var args []any
	if episodeID != "" {
		query += ` AND episode_id = ?`
		args = append(args, episodeID)
	}
	query += ` ORDER BY created_at, episode_id, ordinal`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list identity outbox: %w", err)
	}
	var pending []identityOutboxRow
	for rows.Next() {
		var row identityOutboxRow
		if err := rows.Scan(&row.ID, &row.Path, &row.Content, &row.ExpectedHash, &row.ContentHash); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan identity outbox: %w", err)
		}
		pending = append(pending, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate identity outbox: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close identity outbox: %w", err)
	}

	var (
		applied     []string
		errs        []error
		blockedPath = make(map[string]bool)
	)
	for _, row := range pending {
		if blockedPath[row.Path] {
			continue
		}
		if err := s.applyIdentityOutboxRow(ctx, identity, row); err != nil {
			errs = append(errs, err)
			blockedPath[row.Path] = true
			continue
		}
		applied = append(applied, row.Path)
	}
	return applied, errors.Join(errs...)
}

func (s *Store) applyIdentityOutboxRow(ctx context.Context, identity Identity, row identityOutboxRow) error {
	target, _, err := identity.ResolveWritePath(row.Path)
	if err != nil {
		return s.failIdentityOutboxRow(ctx, row.ID, err)
	}
	if err := identity.PrepareWritePath(target); err != nil {
		return s.failIdentityOutboxRow(ctx, row.ID, err)
	}
	writeTarget := target
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		writeTarget, err = filepath.EvalSymlinks(target)
		if err != nil {
			return s.failIdentityOutboxRow(ctx, row.ID, fmt.Errorf("resolve identity symlink: %w", err))
		}
	}
	current, err := os.ReadFile(writeTarget)
	if err != nil && !os.IsNotExist(err) {
		return s.failIdentityOutboxRow(ctx, row.ID, fmt.Errorf("read identity file: %w", err))
	}
	currentHash := IdentityContentHash(string(current))
	if currentHash != row.ContentHash {
		if currentHash != row.ExpectedHash {
			return s.conflictIdentityOutboxRow(ctx, row.ID, fmt.Errorf(
				"identity write conflict for %q: current content changed after staging", row.Path))
		}
		if err := atomicWriteIdentity(writeTarget, row.Content); err != nil {
			return s.failIdentityOutboxRow(ctx, row.ID, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `
		UPDATE world_identity_outbox
		SET state = 'applied', attempts = attempts + 1, last_error = '', applied_at = datetime('now')
		WHERE id = ?`, row.ID); err != nil {
		return fmt.Errorf("mark identity outbox applied: %w", err)
	}
	return nil
}

func (s *Store) conflictIdentityOutboxRow(ctx context.Context, id string, cause error) error {
	message := cause.Error()
	if len(message) > 1000 {
		message = message[:1000]
	}
	if _, err := s.db.ExecContext(ctx, `
		UPDATE world_identity_outbox
		SET state = 'conflict', attempts = attempts + 1, last_error = ?
		WHERE id = ?`, message, id); err != nil {
		return errors.Join(cause, fmt.Errorf("mark identity outbox conflict: %w", err))
	}
	return cause
}

func (s *Store) failIdentityOutboxRow(ctx context.Context, id string, cause error) error {
	message := cause.Error()
	if len(message) > 1000 {
		message = message[:1000]
	}
	if _, err := s.db.ExecContext(ctx, `
		UPDATE world_identity_outbox
		SET state = 'failed', attempts = attempts + 1, last_error = ?
		WHERE id = ?`, message, id); err != nil {
		return errors.Join(cause, fmt.Errorf("mark identity outbox failed: %w", err))
	}
	return cause
}

func atomicWriteIdentity(target, content string) error {
	parent := filepath.Dir(target)
	tmp, err := os.CreateTemp(parent, ".daimon-identity-*")
	if err != nil {
		return fmt.Errorf("create identity temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod identity temp file: %w", err)
	}
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write identity temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync identity temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close identity temp file: %w", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("replace identity file: %w", err)
	}
	return nil
}

// ProjectedIdentityContent overlays staged identity replacements for one path
// so consecutive append operations in the same episode observe prior writes.
func ProjectedIdentityContent(path, diskContent string, mutations []Mutation) string {
	content := diskContent
	for _, mutation := range mutations {
		if mutation.Op != "identity.write" || strings.TrimSpace(mutation.Target) != path {
			continue
		}
		var intent IdentityWriteIntent
		if json.Unmarshal(mutation.Body, &intent) == nil {
			content = intent.Content
		}
	}
	return content
}
