package world

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
)

func (s *Store) RebuildVectorIndex(ctx context.Context, model string, dimension int) (VectorGeneration, error) {
	if err := s.ensure(); err != nil {
		return VectorGeneration{}, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return VectorGeneration{}, err
	}
	if s.vectorIndex == nil {
		return VectorGeneration{}, fmt.Errorf("vector index disabled")
	}
	model = strings.TrimSpace(model)
	if model == "" || dimension <= 0 {
		return VectorGeneration{}, fmt.Errorf("vector index rebuild requires model and dimension")
	}
	highWatermark, err := s.MaxWorldChangeSeq(ctx)
	if err != nil {
		return VectorGeneration{}, err
	}
	documents, err := s.listVectorDocuments(ctx, model, dimension)
	if err != nil {
		return VectorGeneration{}, err
	}
	return s.vectorIndex.BuildGeneration(ctx, VectorGenerationSpec{
		Model: model, Dimension: dimension, BuiltThroughSeq: highWatermark,
	}, documents)
}

func (s *Store) EnsureVectorGeneration(ctx context.Context, model string, dimension int) (VectorGeneration, bool, error) {
	if err := s.ensure(); err != nil {
		return VectorGeneration{}, false, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return VectorGeneration{}, false, err
	}
	if s.vectorIndex == nil {
		return VectorGeneration{}, false, fmt.Errorf("vector index disabled")
	}
	generation, err := s.vectorIndex.ActiveGeneration(ctx, strings.TrimSpace(model), dimension)
	if err == nil {
		return generation, false, nil
	}
	if !errors.Is(err, ErrVectorGenerationUnavailable) {
		return VectorGeneration{}, false, err
	}
	generation, err = s.RebuildVectorIndex(ctx, model, dimension)
	return generation, true, err
}

func (s *Store) SyncVectorIndexChanges(ctx context.Context, model string, dimension int, changes []WorldChange) (int, error) {
	if err := s.ensure(); err != nil {
		return 0, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return 0, err
	}
	if s.vectorIndex == nil {
		return 0, fmt.Errorf("vector index disabled")
	}
	generation, _, err := s.EnsureVectorGeneration(ctx, model, dimension)
	if err != nil {
		return 0, err
	}
	type key struct {
		source EmbeddingTargetKind
		id     string
	}
	latest := make(map[key]WorldChange)
	maxSeq := generation.BuiltThroughSeq
	for _, change := range changes {
		if change.Seq > maxSeq {
			maxSeq = change.Seq
		}
		var source EmbeddingTargetKind
		switch change.AggregateKind {
		case "memory":
			source = EmbeddingTargetMemory
		case "journal":
			source = EmbeddingTargetJournal
		default:
			continue
		}
		candidate := key{source: source, id: strings.TrimSpace(change.AggregateID)}
		if candidate.id == "" {
			continue
		}
		if previous, ok := latest[candidate]; !ok || change.Seq > previous.Seq {
			latest[candidate] = change
		}
	}
	keys := make([]key, 0, len(latest))
	for candidate := range latest {
		keys = append(keys, candidate)
	}
	sort.Slice(keys, func(a, b int) bool {
		if keys[a].source != keys[b].source {
			return keys[a].source < keys[b].source
		}
		return keys[a].id < keys[b].id
	})
	processed := 0
	for _, candidate := range keys {
		document, err := s.vectorDocument(ctx, candidate.source, candidate.id, model, dimension)
		switch {
		case err == nil:
			if err := s.vectorIndex.Upsert(ctx, generation.ID, document); err != nil {
				return processed, err
			}
		case errors.Is(err, sql.ErrNoRows):
			if err := s.vectorIndex.Delete(ctx, generation.ID, candidate.source, candidate.id); err != nil {
				return processed, err
			}
		default:
			return processed, err
		}
		processed++
	}
	if err := s.vectorIndex.Advance(ctx, generation.ID, maxSeq); err != nil {
		return processed, err
	}
	return processed, nil
}

func (s *Store) VectorIndexHealth(ctx context.Context) (VectorIndexHealth, error) {
	if err := s.ensure(); err != nil {
		return VectorIndexHealth{}, err
	}
	if s.vectorIndex == nil {
		return VectorIndexHealth{}, fmt.Errorf("vector index disabled")
	}
	return s.vectorIndex.Health(ctx)
}

func (s *Store) listVectorDocuments(ctx context.Context, model string, dimension int) ([]VectorDocument, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT source_kind, id, record_kind, scope, user_id, session_id,
		       sensitivity, revision, occurred_at, embedding
		FROM (
			SELECT 'memory' AS source_kind, id, kind AS record_kind, scope, user_id,
			       session_id, sensitivity, revision, updated_at AS occurred_at, embedding
			FROM memories
			WHERE status = 'active' AND sensitivity != 'secret' AND embedding IS NOT NULL
			  AND embedding_model = ? AND embedding_dimension = ?
			UNION ALL
			SELECT 'journal' AS source_kind, id, kind AS record_kind, scope, user_id,
			       session_id, sensitivity, 1 AS revision, occurred_at, embedding
			FROM journal
			WHERE sensitivity != 'secret' AND embedding IS NOT NULL
			  AND embedding_model = ? AND embedding_dimension = ?
		)
		ORDER BY source_kind, id`, model, dimension, model, dimension)
	if err != nil {
		return nil, fmt.Errorf("list vector documents: %w", err)
	}
	defer rows.Close()
	var documents []VectorDocument
	for rows.Next() {
		document, err := scanVectorDocument(rows, dimension)
		if err != nil {
			return nil, err
		}
		documents = append(documents, document)
	}
	return documents, rows.Err()
}

func (s *Store) vectorDocument(ctx context.Context, source EmbeddingTargetKind, id, model string, dimension int) (VectorDocument, error) {
	var row rowScanner
	switch source {
	case EmbeddingTargetMemory:
		row = s.db.QueryRowContext(ctx, `
			SELECT 'memory', id, kind, scope, user_id, session_id, sensitivity,
			       revision, updated_at, embedding
			FROM memories
			WHERE id = ? AND status = 'active' AND sensitivity != 'secret'
			  AND embedding IS NOT NULL AND embedding_model = ? AND embedding_dimension = ?`,
			id, model, dimension)
	case EmbeddingTargetJournal:
		row = s.db.QueryRowContext(ctx, `
			SELECT 'journal', id, kind, scope, user_id, session_id, sensitivity,
			       1, occurred_at, embedding
			FROM journal
			WHERE id = ? AND sensitivity != 'secret' AND embedding IS NOT NULL
			  AND embedding_model = ? AND embedding_dimension = ?`, id, model, dimension)
	default:
		return VectorDocument{}, fmt.Errorf("invalid vector source %q", source)
	}
	return scanVectorDocument(row, dimension)
}

func scanVectorDocument(row rowScanner, dimension int) (VectorDocument, error) {
	var document VectorDocument
	var blob []byte
	if err := row.Scan(&document.Source, &document.ID, &document.Kind,
		&document.Owner.Scope, &document.Owner.UserID, &document.Owner.SessionID,
		&document.Sensitivity, &document.Revision, &document.OccurredAt, &blob); err != nil {
		return VectorDocument{}, err
	}
	document.Vector = deserializeEmbedding(blob)
	if len(document.Vector) != dimension {
		return VectorDocument{}, fmt.Errorf("vector %s/%s dimension=%d, want %d",
			document.Source, document.ID, len(document.Vector), dimension)
	}
	return document, nil
}
