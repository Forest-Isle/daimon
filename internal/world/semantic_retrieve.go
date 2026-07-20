package world

import (
	"context"
	"database/sql"
	"errors"
	"sort"
)

func (s *Store) searchSemanticJournal(ctx context.Context, queryVec []float32, q Query, limit int) ([]rankedHit, error) {
	if len(queryVec) == 0 {
		return nil, nil
	}

	journalKinds := queryJournalKinds(q.Kinds)
	if len(q.Kinds) > 0 && len(journalKinds) == 0 {
		return nil, nil
	}
	kindSQL, kindArgs := kindClause(journalKinds, "kind")
	visibilitySQL, visibilityArgs := journalVisibilityClause(q, "")
	model, dimension := embedderVersion(s.embedder)
	if dimension <= 0 {
		dimension = len(queryVec)
	}
	if s.vectorIndex != nil {
		generation, generationErr := s.vectorIndex.ActiveGeneration(ctx, model, dimension)
		switch {
		case generationErr == nil:
			return s.searchIndexedJournal(ctx, generation, queryVec, q, journalKinds, limit)
		case !errors.Is(generationErr, ErrVectorGenerationUnavailable):
			return nil, generationErr
		}
	}
	versionSQL := " AND embedding_dimension = ?"
	versionArgs := []any{dimension}
	if model != "" {
		versionSQL += " AND embedding_model = ?"
		versionArgs = append(versionArgs, model)
	}
	args := append(kindArgs, visibilityArgs...)
	args = append(args, versionArgs...)
	rows, err := s.db.QueryContext(ctx, `
				SELECT id, kind, summary, detail, occurred_at, scope, user_id, session_id,
				       sensitivity, embedding
				FROM journal
				WHERE embedding IS NOT NULL`+rolledUpClause(q.IncludeRolledUp, "rollup_id")+kindSQL+` AND `+visibilitySQL+versionSQL, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	type semanticHit struct {
		hit        Hit
		similarity float64
	}
	var candidates []semanticHit
	for rows.Next() {
		var id, kind, summary, detail, occurred, scope, userID, sessionID string
		var sensitivity MemorySensitivity
		var blob []byte
		if err := rows.Scan(&id, &kind, &summary, &detail, &occurred, &scope, &userID,
			&sessionID, &sensitivity, &blob); err != nil {
			return nil, err
		}
		similarity := cosineSimilarity(queryVec, deserializeEmbedding(blob))
		if similarity <= 0 {
			continue
		}
		candidates = append(candidates, semanticHit{
			hit: Hit{
				Source: "journal", ID: id, Kind: kind,
				Title: summary, Text: detail, OccurredAt: occurred,
				Scope: scope, UserID: userID, SessionID: sessionID,
				Sensitivity: sensitivity,
			},
			similarity: similarity,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].similarity != candidates[j].similarity {
			return candidates[i].similarity > candidates[j].similarity
		}
		return candidates[i].hit.ID < candidates[j].hit.ID
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	out := make([]rankedHit, len(candidates))
	for i, candidate := range candidates {
		out[i] = rankedHit{hit: candidate.hit, rank: i, relevance: clampRelevance(candidate.similarity)}
	}
	return out, nil
}

func (s *Store) searchIndexedJournal(
	ctx context.Context,
	generation VectorGeneration,
	queryVec []float32,
	q Query,
	kinds []string,
	limit int,
) ([]rankedHit, error) {
	matches, err := s.vectorIndex.Search(ctx, generation.ID, VectorSearch{
		Model: generation.Model, Dimension: generation.Dimension, Vector: queryVec,
		Sources: []EmbeddingTargetKind{EmbeddingTargetJournal}, RecordKinds: kinds,
		Scopes: q.Scopes, UserID: q.UserID, SessionID: q.SessionID, Limit: limit * 4,
	})
	if err != nil {
		return nil, err
	}
	kindSQL, kindArgs := kindClause(kinds, "kind")
	visibilitySQL, visibilityArgs := journalVisibilityClause(q, "")
	result := make([]rankedHit, 0, min(len(matches), limit))
	for _, match := range matches {
		args := []any{match.ID}
		args = append(args, kindArgs...)
		args = append(args, visibilityArgs...)
		args = append(args, generation.Model, generation.Dimension)
		row := s.db.QueryRowContext(ctx, `
			SELECT id, kind, summary, detail, occurred_at, scope, user_id, session_id,
			       sensitivity
			FROM journal
			WHERE id = ?`+rolledUpClause(q.IncludeRolledUp, "rollup_id")+kindSQL+`
			  AND `+visibilitySQL+`
			  AND embedding_model = ? AND embedding_dimension = ?`, args...)
		var hit Hit
		if err := row.Scan(&hit.ID, &hit.Kind, &hit.Title, &hit.Text, &hit.OccurredAt,
			&hit.Scope, &hit.UserID, &hit.SessionID, &hit.Sensitivity); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, err
		}
		hit.Source = "journal"
		result = append(result, rankedHit{
			hit: hit, rank: len(result), relevance: clampRelevance(match.Similarity),
		})
		if len(result) >= limit {
			break
		}
	}
	return result, nil
}

func clampRelevance(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
