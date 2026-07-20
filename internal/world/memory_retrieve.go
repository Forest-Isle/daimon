package world

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
)

func (s *Store) searchMemories(ctx context.Context, text string, q Query, limit int) ([]rankedHit, error) {
	memoryKinds := queryMemoryKinds(q.Kinds)
	if len(q.Kinds) > 0 && len(memoryKinds) == 0 {
		return nil, nil
	}
	where, args := memoryQueryWhere(MemoryQuery{
		Kinds:         memoryKinds,
		Scopes:        q.Scopes,
		UserID:        q.UserID,
		SessionID:     q.SessionID,
		IncludeSecret: q.IncludeSecret,
	}, "m.")
	args = append([]any{ftsOrExpr(text)}, args...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.id, m.kind, m.scope, m.user_id, m.session_id, m.title, m.content,
		       m.updated_at, m.source, m.importance, m.confidence, m.sensitivity,
		       m.trust_level, m.confirmation_state, m.conflict_state, m.revision
		FROM memories_fts f
		JOIN memories m ON m.id = f.memory_id
		WHERE memories_fts MATCH ? AND `+where+`
		ORDER BY f.rank
		LIMIT ?`, args...)
	if err != nil {
		fallback, fallbackErr := s.likeMemories(ctx, text, q, limit)
		return fallback, errors.Join(fmt.Errorf("memory FTS: %w", err), fallbackErr)
	}
	defer rows.Close()
	hits, scanErr := scanMemoryHits(rows, limit, queryTerms(text))
	if scanErr != nil {
		fallback, fallbackErr := s.likeMemories(ctx, text, q, limit)
		return fallback, errors.Join(fmt.Errorf("scan memory FTS: %w", scanErr), fallbackErr)
	}
	if len(hits) == 0 {
		return s.likeMemories(ctx, text, q, limit)
	}
	return hits, nil
}

func (s *Store) likeMemories(ctx context.Context, text string, q Query, limit int) ([]rankedHit, error) {
	memoryKinds := queryMemoryKinds(q.Kinds)
	if len(q.Kinds) > 0 && len(memoryKinds) == 0 {
		return nil, nil
	}
	where, args := memoryQueryWhere(MemoryQuery{
		Kinds:         memoryKinds,
		Scopes:        q.Scopes,
		UserID:        q.UserID,
		SessionID:     q.SessionID,
		IncludeSecret: q.IncludeSecret,
	}, "")
	like := "%" + strings.ReplaceAll(text, " ", "%") + "%"
	args = append([]any{like, like}, args...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, scope, user_id, session_id, title, content, updated_at, source,
		       importance, confidence, sensitivity, trust_level, confirmation_state,
		       conflict_state, revision
		FROM memories
		WHERE (title LIKE ? OR content LIKE ?) AND `+where+`
		ORDER BY updated_at DESC, id DESC
		LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMemoryHits(rows, limit, queryTerms(text))
}

func scanMemoryHits(rows *sql.Rows, limit int, terms []string) ([]rankedHit, error) {
	var result []rankedHit
	for rows.Next() {
		var id, kind, scope, userID, sessionID, title, content, updatedAt, source string
		var importance int
		var confidence float64
		var sensitivity MemorySensitivity
		var trust TrustLevel
		var confirmation ConfirmationState
		var conflict ConflictState
		var revision int
		if err := rows.Scan(&id, &kind, &scope, &userID, &sessionID, &title, &content,
			&updatedAt, &source, &importance, &confidence, &sensitivity, &trust,
			&confirmation, &conflict, &revision); err != nil {
			return nil, err
		}
		if source == "fact_compat" || source == "world_fact_migration" {
			kind = "fact"
		}
		result = append(result, rankedHit{
			hit: Hit{
				Source: "memory", ID: id, Kind: kind, Title: title, Text: content,
				OccurredAt: updatedAt, Scope: scope, UserID: userID, SessionID: sessionID,
				Importance: importance, Confidence: confidence, Sensitivity: sensitivity,
				TrustLevel: trust, ConfirmationState: confirmation, ConflictState: conflict,
				Revision: revision,
			},
			rank:      len(result),
			relevance: matchFraction(terms, title+" "+content),
		})
		if len(result) >= limit {
			break
		}
	}
	return result, rows.Err()
}

func (s *Store) searchSemanticMemories(ctx context.Context, queryVec []float32, q Query, limit int) ([]rankedHit, error) {
	if len(queryVec) == 0 {
		return nil, nil
	}
	memoryKinds := queryMemoryKinds(q.Kinds)
	if len(q.Kinds) > 0 && len(memoryKinds) == 0 {
		return nil, nil
	}
	where, args := memoryQueryWhere(MemoryQuery{
		Kinds:         memoryKinds,
		Scopes:        q.Scopes,
		UserID:        q.UserID,
		SessionID:     q.SessionID,
		IncludeSecret: q.IncludeSecret,
	}, "")
	model, dimension := embedderVersion(s.embedder)
	if dimension <= 0 {
		dimension = len(queryVec)
	}
	where += " AND embedding_dimension = ?"
	args = append(args, dimension)
	if model != "" {
		where += " AND embedding_model = ?"
		args = append(args, model)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, scope, user_id, session_id, title, content, updated_at,
		       embedding, source, importance, confidence, sensitivity, trust_level,
		       confirmation_state, conflict_state, revision
		FROM memories
		WHERE embedding IS NOT NULL AND `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type semanticMemory struct {
		hit        Hit
		similarity float64
	}
	var candidates []semanticMemory
	for rows.Next() {
		var id, kind, scope, userID, sessionID, title, content, updatedAt, source string
		var importance int
		var confidence float64
		var sensitivity MemorySensitivity
		var trust TrustLevel
		var confirmation ConfirmationState
		var conflict ConflictState
		var revision int
		var blob []byte
		if err := rows.Scan(&id, &kind, &scope, &userID, &sessionID, &title, &content,
			&updatedAt, &blob, &source, &importance, &confidence, &sensitivity,
			&trust, &confirmation, &conflict, &revision); err != nil {
			return nil, err
		}
		if source == "fact_compat" || source == "world_fact_migration" {
			kind = "fact"
		}
		similarity := cosineSimilarity(queryVec, deserializeEmbedding(blob))
		if similarity < 0.2 {
			continue
		}
		candidates = append(candidates, semanticMemory{
			hit: Hit{
				Source: "memory", ID: id, Kind: kind, Title: title, Text: content,
				OccurredAt: updatedAt, Scope: scope, UserID: userID, SessionID: sessionID,
				Importance: importance, Confidence: confidence, Sensitivity: sensitivity,
				TrustLevel: trust, ConfirmationState: confirmation, ConflictState: conflict,
				Revision: revision,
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
	result := make([]rankedHit, len(candidates))
	for i, candidate := range candidates {
		result[i] = rankedHit{hit: candidate.hit, rank: i, relevance: clampRelevance(candidate.similarity)}
	}
	return result, nil
}

func queryMemoryKinds(kinds []string) []MemoryKind {
	seen := make(map[MemoryKind]bool)
	var result []MemoryKind
	for _, raw := range kinds {
		kind := MemoryKind(strings.ToLower(strings.TrimSpace(raw)))
		if kind == "fact" {
			kind = MemorySemantic
		}
		if !validMemoryKind(kind) || seen[kind] {
			continue
		}
		seen[kind] = true
		result = append(result, kind)
	}
	return result
}
