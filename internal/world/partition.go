package world

import (
	"context"
	"fmt"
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
	rows, err := s.db.QueryContext(ctx, `
		SELECT scope, user_id, session_id FROM memories WHERE status = 'active'
		UNION
		SELECT scope, user_id, session_id FROM journal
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

func (s *Store) ListJournalPartition(ctx context.Context, partition MemoryPartition, limit int) ([]JournalEntry, error) {
	if err := s.ensure(); err != nil {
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
		ORDER BY occurred_at DESC, id DESC LIMIT ?`,
		partition.Scope, partition.UserID, partition.SessionID, limit)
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
	if limit <= 0 {
		limit = 30
	}
	rows, err := s.db.QueryContext(ctx, memorySelect+`
		WHERE scope = ? AND user_id = ? AND session_id = ?
		  AND status = 'active' AND sensitivity != 'secret'
		ORDER BY updated_at DESC, id DESC LIMIT ?`,
		partition.Scope, partition.UserID, partition.SessionID, limit)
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
