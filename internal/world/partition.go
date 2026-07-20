package world

import (
	"context"
	"fmt"
	"strings"
)

// MemoryPartition is one exact scope/owner boundary used by maintenance jobs.
// Unlike recall visibility, partition reads never union global or unowned rows.
type MemoryPartition struct {
	Scope     MemoryScope
	UserID    string
	SessionID string
}

func (p MemoryPartition) Key() string {
	return string(p.Scope) + "\x00" + p.UserID + "\x00" + p.SessionID
}

func (s *Store) ListMemoryPartitions(ctx context.Context) ([]MemoryPartition, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT scope, user_id, session_id FROM memories WHERE status = 'active'
		UNION
		SELECT scope, user_id, session_id FROM journal
		UNION
		SELECT scope, user_id, session_id FROM commitments WHERE state = 'active'
		UNION
		SELECT scope, user_id, session_id FROM world_changes
		ORDER BY scope, user_id, session_id`)
	if err != nil {
		return nil, fmt.Errorf("list memory partitions: %w", err)
	}
	defer rows.Close()
	var result []MemoryPartition
	for rows.Next() {
		var partition MemoryPartition
		if err := rows.Scan(&partition.Scope, &partition.UserID, &partition.SessionID); err != nil {
			return nil, fmt.Errorf("scan memory partition: %w", err)
		}
		result = append(result, partition)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate memory partitions: %w", err)
	}
	return result, nil
}

func (s *Store) ListWorldChangesPartition(ctx context.Context, partition MemoryPartition, after int64, limit int) ([]WorldChange, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT seq, aggregate_kind, aggregate_id, scope, user_id, session_id,
		       change_kind, revision, source_episode, occurred_at
		FROM world_changes
		WHERE scope = ? AND user_id = ? AND session_id = ? AND seq > ?
		ORDER BY seq ASC LIMIT ?`, partition.Scope, partition.UserID,
		partition.SessionID, after, limit)
	if err != nil {
		return nil, fmt.Errorf("list world changes partition: %w", err)
	}
	defer rows.Close()
	var changes []WorldChange
	for rows.Next() {
		var change WorldChange
		if err := rows.Scan(&change.Seq, &change.AggregateKind, &change.AggregateID,
			&change.Owner.Scope, &change.Owner.UserID, &change.Owner.SessionID,
			&change.ChangeKind, &change.Revision, &change.SourceEpisode,
			&change.OccurredAt); err != nil {
			return nil, fmt.Errorf("scan world change partition: %w", err)
		}
		changes = append(changes, change)
	}
	return changes, rows.Err()
}

func (s *Store) CommitmentsDigestPartition(
	ctx context.Context,
	partition MemoryPartition,
	dueWithin string,
) (string, MemorySensitivity, error) {
	if err := s.ensure(); err != nil {
		return "", MemoryPublic, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return "", MemoryPublic, err
	}
	query := `
		SELECT kind, title, state, COALESCE(due_at, ''), sensitivity
		FROM commitments
		WHERE scope = ? AND user_id = ? AND session_id = ?
		  AND state = 'active' AND sensitivity != 'secret'
		  AND (sensitivity = 'public' OR ? != '')`
	args := []any{partition.Scope, partition.UserID, partition.SessionID, partition.UserID}
	if dueWithin != "" {
		query += ` AND due_at IS NOT NULL AND due_at <= ?`
		args = append(args, dueWithin)
	}
	query += ` ORDER BY due_at IS NULL, due_at ASC, updated_at DESC, id ASC LIMIT 20`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return "", MemoryPublic, fmt.Errorf("list commitment partition: %w", err)
	}
	defer rows.Close()
	var lines []string
	sensitivity := MemoryPublic
	for rows.Next() {
		var kind, title, state, due string
		var rowSensitivity MemorySensitivity
		if err := rows.Scan(&kind, &title, &state, &due, &rowSensitivity); err != nil {
			return "", MemoryPublic, fmt.Errorf("scan commitment partition: %w", err)
		}
		sensitivity = stricterMemorySensitivity(sensitivity, rowSensitivity)
		if due == "" {
			due = "no due"
		}
		lines = append(lines, fmt.Sprintf("%s/%s/%s/%s", compactLine(kind),
			compactLine(title), compactLine(state), compactLine(due)))
	}
	if err := rows.Err(); err != nil {
		return "", MemoryPublic, err
	}
	return strings.Join(lines, "\n"), sensitivity, nil
}

func (s *Store) ListJournalPartition(ctx context.Context, partition MemoryPartition, limit int) ([]JournalEntry, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 30
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, episode_id, kind, summary, detail, occurred_at, rollup_id,
		       scope, user_id, session_id, sensitivity, actor_type,
		       encrypted_payload, encryption_key_id, encryption_nonce, encryption_version
		FROM journal
		WHERE scope = ? AND user_id = ? AND session_id = ?
		  AND sensitivity != 'secret'
		  AND (sensitivity = 'public' OR ? != '')
		ORDER BY occurred_at DESC, id DESC LIMIT ?`,
		partition.Scope, partition.UserID, partition.SessionID, partition.UserID, limit)
	if err != nil {
		return nil, fmt.Errorf("list journal partition: %w", err)
	}
	defer rows.Close()
	var result []JournalEntry
	for rows.Next() {
		entry, err := scanJournalEntry(ctx, rows)
		if err != nil {
			return nil, fmt.Errorf("scan journal partition: %w", err)
		}
		result = append(result, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate journal partition: %w", err)
	}
	return result, nil
}

func (s *Store) ListMemoriesPartition(ctx context.Context, partition MemoryPartition, limit int) ([]MemoryRecord, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 30
	}
	rows, err := s.db.QueryContext(ctx, memorySelect+`
		WHERE scope = ? AND user_id = ? AND session_id = ?
		  AND status = 'active' AND sensitivity != 'secret'
		  AND (sensitivity = 'public' OR ? != '')
		ORDER BY updated_at DESC, id DESC LIMIT ?`,
		partition.Scope, partition.UserID, partition.SessionID, partition.UserID, limit)
	if err != nil {
		return nil, fmt.Errorf("list memory partition: %w", err)
	}
	defer rows.Close()
	var result []MemoryRecord
	for rows.Next() {
		record, err := scanMemoryRow(ctx, rows)
		if err != nil {
			return nil, fmt.Errorf("scan memory partition: %w", err)
		}
		result = append(result, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate memory partition: %w", err)
	}
	return result, nil
}

func (s *Store) UnrolledBeyondPartition(ctx context.Context, partition MemoryPartition, keepRecent, limit int) ([]JournalEntry, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return nil, err
	}
	if keepRecent < 0 {
		keepRecent = 0
	}
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `
		WITH ranked AS (
			SELECT id, episode_id, kind, summary, detail, occurred_at, rollup_id,
			       scope, user_id, session_id, sensitivity, actor_type,
			       encrypted_payload, encryption_key_id, encryption_nonce, encryption_version,
			       ROW_NUMBER() OVER (ORDER BY occurred_at DESC, id DESC) AS owner_rank
			FROM journal
			WHERE scope = ? AND user_id = ? AND session_id = ?
			  AND rollup_id = '' AND kind NOT IN ('fact', 'rollup')
			  AND sensitivity != 'secret'
			  AND (sensitivity = 'public' OR ? != '')
		)
		SELECT id, episode_id, kind, summary, detail, occurred_at, rollup_id,
		       scope, user_id, session_id, sensitivity, actor_type,
		       encrypted_payload, encryption_key_id, encryption_nonce, encryption_version
		FROM ranked WHERE owner_rank > ?
		ORDER BY occurred_at ASC, id ASC LIMIT ?`, partition.Scope, partition.UserID,
		partition.SessionID, partition.UserID, keepRecent, limit)
	if err != nil {
		return nil, fmt.Errorf("list unrolled journal partition: %w", err)
	}
	defer rows.Close()
	var entries []JournalEntry
	for rows.Next() {
		entry, err := scanJournalEntry(ctx, rows)
		if err != nil {
			return nil, fmt.Errorf("scan unrolled journal partition: %w", err)
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func requirePartitionMaintenance(ctx context.Context) error {
	access := DataAccessFromContext(ctx, UseMaintenance)
	if access.Use != UseMaintenance || !access.AllOwners {
		return fmt.Errorf("owner-partition access requires all-owner maintenance access")
	}
	return nil
}
