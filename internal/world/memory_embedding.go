package world

import (
	"context"
	"fmt"
	"strings"
)

type EmbeddingTargetKind string

const (
	EmbeddingTargetJournal EmbeddingTargetKind = "journal"
	EmbeddingTargetMemory  EmbeddingTargetKind = "memory"
)

type EmbeddingTarget struct {
	Kind       EmbeddingTargetKind
	ID         string
	Text       string
	OccurredAt string
}

type versionedEmbedder interface {
	Model() string
	Dimensions() int
}

func embedderVersion(embedder Embedder) (string, int) {
	if provider, ok := embedder.(versionedEmbedder); ok {
		return strings.TrimSpace(provider.Model()), provider.Dimensions()
	}
	return "", 0
}

// ListPendingEmbeddings returns the oldest journal or active-memory records
// whose vector is absent or belongs to another model/dimension. Oldest-first
// ordering prevents a busy agent from starving historical rows forever.
func (s *Store) ListPendingEmbeddings(ctx context.Context, model string, dimension, limit int) ([]EmbeddingTarget, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return nil, err
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return nil, fmt.Errorf("embedding model is required")
	}
	if dimension < 0 {
		return nil, fmt.Errorf("embedding dimension cannot be negative")
	}
	if limit <= 0 {
		limit = 64
	}
	condition := `(embedding IS NULL OR embedding_model != ?)`
	journalArgs := []any{model}
	memoryArgs := []any{model}
	if dimension > 0 {
		condition = `(embedding IS NULL OR embedding_model != ? OR embedding_dimension != ?)`
		journalArgs = append(journalArgs, dimension)
		memoryArgs = append(memoryArgs, dimension)
	}
	args := append(journalArgs, memoryArgs...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		WITH pending AS (
			SELECT 'journal' AS aggregate_kind, id,
			       trim(summary || ' ' || detail) AS text,
			       occurred_at, scope, user_id, session_id
			FROM journal WHERE sensitivity != 'secret' AND `+condition+`
			UNION ALL
			SELECT 'memory' AS aggregate_kind, id,
			       trim(title || ' ' || content) AS text,
			       created_at AS occurred_at, scope, user_id, session_id
			FROM memories
			WHERE status = 'active' AND sensitivity != 'secret' AND `+condition+`
		), ranked AS (
			SELECT *, ROW_NUMBER() OVER (
				PARTITION BY scope, user_id, session_id
				ORDER BY occurred_at ASC, aggregate_kind ASC, id ASC
			) AS owner_rank
			FROM pending
		)
		SELECT aggregate_kind, id, text, occurred_at FROM ranked
		ORDER BY owner_rank ASC, occurred_at ASC, aggregate_kind ASC, id ASC
		LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("list pending embeddings: %w", err)
	}
	defer rows.Close()
	var targets []EmbeddingTarget
	for rows.Next() {
		var target EmbeddingTarget
		if err := rows.Scan(&target.Kind, &target.ID, &target.Text, &target.OccurredAt); err != nil {
			return nil, fmt.Errorf("scan pending embedding: %w", err)
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending embeddings: %w", err)
	}
	return targets, nil
}

func (s *Store) SetEmbedding(ctx context.Context, kind EmbeddingTargetKind, id string, vector []float32, model string) error {
	if err := s.ensure(); err != nil {
		return err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return err
	}
	id, model = strings.TrimSpace(id), strings.TrimSpace(model)
	if id == "" || model == "" || len(vector) == 0 {
		return fmt.Errorf("embedding target id, model, and vector are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin set embedding: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var query string
	switch kind {
	case EmbeddingTargetJournal:
		query = `UPDATE journal SET embedding = ?, embedding_model = ?, embedding_dimension = ?
			WHERE id = ? AND sensitivity != 'secret'`
	case EmbeddingTargetMemory:
		query = `UPDATE memories SET embedding = ?, embedding_model = ?, embedding_dimension = ?
			WHERE id = ? AND status = 'active' AND sensitivity != 'secret'`
	default:
		return fmt.Errorf("invalid embedding target kind %q", kind)
	}
	result, err := tx.ExecContext(ctx, query, serializeEmbedding(vector), model, len(vector), id)
	if err != nil {
		return fmt.Errorf("set %s embedding: %w", kind, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("set %s embedding rows affected: %w", kind, err)
	}
	if affected == 0 {
		return fmt.Errorf("%s embedding target %q not found, inactive, or secret", kind, id)
	}
	var change WorldChange
	change.AggregateKind, change.AggregateID, change.ChangeKind = string(kind), id, "embedding_updated"
	switch kind {
	case EmbeddingTargetMemory:
		if err := tx.QueryRowContext(ctx, `
			SELECT scope, user_id, session_id, revision FROM memories WHERE id = ?`, id).
			Scan(&change.Owner.Scope, &change.Owner.UserID, &change.Owner.SessionID,
				&change.Revision); err != nil {
			return fmt.Errorf("read embedded memory owner: %w", err)
		}
	case EmbeddingTargetJournal:
		change.Revision = 1
		if err := tx.QueryRowContext(ctx, `
			SELECT scope, user_id, session_id FROM journal WHERE id = ?`, id).
			Scan(&change.Owner.Scope, &change.Owner.UserID, &change.Owner.SessionID); err != nil {
			return fmt.Errorf("read embedded journal owner: %w", err)
		}
	}
	if err := appendWorldChange(ctx, tx, change); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit set embedding: %w", err)
	}
	committed = true
	return nil
}
