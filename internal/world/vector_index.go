package world

import (
	"container/heap"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

var ErrVectorGenerationUnavailable = errors.New("vector index generation unavailable")

type VectorDocument struct {
	Source      EmbeddingTargetKind
	ID          string
	Kind        string
	Owner       Owner
	Sensitivity MemorySensitivity
	Revision    int
	OccurredAt  string
	Vector      []float32
}

type VectorGeneration struct {
	ID              string
	Model           string
	Dimension       int
	Backend         string
	Status          string
	IndexedCount    int
	BuiltThroughSeq int64
	CreatedAt       string
	ActivatedAt     string
	UpdatedAt       string
	LastError       string
}

type VectorGenerationSpec struct {
	ID              string
	Model           string
	Dimension       int
	BuiltThroughSeq int64
}

type VectorSearch struct {
	Model       string
	Dimension   int
	Vector      []float32
	Sources     []EmbeddingTargetKind
	RecordKinds []string
	Scopes      []MemoryScope
	UserID      string
	SessionID   string
	Limit       int
}

type VectorMatch struct {
	Source     EmbeddingTargetKind
	ID         string
	Similarity float64
}

type VectorIndexHealth struct {
	Backend          string
	ActiveGeneration *VectorGeneration
	Building         int
	Failed           int
	Retired          int
	EntryCount       int
}

// VectorIndex is a replaceable derived-index boundary. Canonical embeddings
// remain on World rows; an index generation may be deleted and rebuilt without
// changing truth. The exact backend is the production-safe baseline and keeps
// a future sqlite-vec backend behind the same interface.
type VectorIndex interface {
	Backend() string
	BuildGeneration(context.Context, VectorGenerationSpec, []VectorDocument) (VectorGeneration, error)
	ActiveGeneration(context.Context, string, int) (VectorGeneration, error)
	Upsert(context.Context, string, VectorDocument) error
	Delete(context.Context, string, EmbeddingTargetKind, string) error
	Advance(context.Context, string, int64) error
	Search(context.Context, string, VectorSearch) ([]VectorMatch, error)
	Health(context.Context) (VectorIndexHealth, error)
}

type ExactVectorIndex struct {
	db *sql.DB
}

func NewExactVectorIndex(db *sql.DB) *ExactVectorIndex { return &ExactVectorIndex{db: db} }

func (*ExactVectorIndex) Backend() string { return "exact" }

func (i *ExactVectorIndex) BuildGeneration(ctx context.Context, spec VectorGenerationSpec, documents []VectorDocument) (VectorGeneration, error) {
	if i == nil || i.db == nil {
		return VectorGeneration{}, fmt.Errorf("exact vector index unavailable")
	}
	spec.Model = strings.TrimSpace(spec.Model)
	if spec.Model == "" || spec.Dimension <= 0 {
		return VectorGeneration{}, fmt.Errorf("vector generation requires model and positive dimension")
	}
	if strings.TrimSpace(spec.ID) == "" {
		spec.ID = "vector_generation_" + uuid.NewString()
	}
	for _, document := range documents {
		if err := validateVectorDocument(document, spec.Dimension); err != nil {
			return VectorGeneration{}, err
		}
	}
	if _, err := i.db.ExecContext(ctx, `
		INSERT INTO vector_index_generations
			(id, model, dimension, backend, status, built_through_seq)
		VALUES (?, ?, ?, ?, 'building', ?)`, spec.ID, spec.Model, spec.Dimension,
		i.Backend(), spec.BuiltThroughSeq); err != nil {
		return VectorGeneration{}, fmt.Errorf("create vector generation: %w", err)
	}

	tx, err := i.db.BeginTx(ctx, nil)
	if err != nil {
		i.markFailed(context.WithoutCancel(ctx), spec.ID, err)
		return VectorGeneration{}, fmt.Errorf("begin vector generation: %w", err)
	}
	committed := false
	var buildErr error
	defer func() {
		if !committed {
			_ = tx.Rollback()
			if buildErr != nil {
				i.markFailed(context.WithoutCancel(ctx), spec.ID, buildErr)
			}
		}
	}()
	for _, document := range documents {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO vector_index_entries
				(generation_id, source_kind, aggregate_id, record_kind, scope,
				 user_id, session_id, sensitivity, revision, occurred_at, vector)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, spec.ID, document.Source,
			document.ID, document.Kind, document.Owner.Scope, document.Owner.UserID,
			document.Owner.SessionID, defaultSensitivity(document.Sensitivity),
			max(document.Revision, 1), nonEmptyTime(document.OccurredAt),
			serializeEmbedding(document.Vector)); err != nil {
			buildErr = fmt.Errorf("build vector entry %s/%s: %w", document.Source, document.ID, err)
			return VectorGeneration{}, buildErr
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE vector_index_generations
		SET status = 'retired', updated_at = datetime('now')
		WHERE backend = ? AND status = 'active'`, i.Backend()); err != nil {
		buildErr = fmt.Errorf("retire vector generation: %w", err)
		return VectorGeneration{}, buildErr
	}
	activateResult, err := tx.ExecContext(ctx, `
		UPDATE vector_index_generations
		SET status = 'active', indexed_count = ?, activated_at = datetime('now'),
		    updated_at = datetime('now'), last_error = ''
		WHERE id = ? AND status = 'building'`, len(documents), spec.ID)
	if err != nil {
		buildErr = fmt.Errorf("activate vector generation: %w", err)
		return VectorGeneration{}, buildErr
	}
	activated, err := activateResult.RowsAffected()
	if err != nil {
		buildErr = fmt.Errorf("read vector generation activation result: %w", err)
		return VectorGeneration{}, buildErr
	}
	if activated != 1 {
		buildErr = fmt.Errorf("activate vector generation %q affected %d rows", spec.ID, activated)
		return VectorGeneration{}, buildErr
	}
	if err := tx.Commit(); err != nil {
		buildErr = fmt.Errorf("commit vector generation: %w", err)
		return VectorGeneration{}, buildErr
	}
	committed = true
	return i.ActiveGeneration(ctx, spec.Model, spec.Dimension)
}

func (i *ExactVectorIndex) ActiveGeneration(ctx context.Context, model string, dimension int) (VectorGeneration, error) {
	if i == nil || i.db == nil {
		return VectorGeneration{}, ErrVectorGenerationUnavailable
	}
	generation, err := scanVectorGeneration(i.db.QueryRowContext(ctx, `
		SELECT id, model, dimension, backend, status, indexed_count, built_through_seq,
		       created_at, COALESCE(activated_at, ''), updated_at, last_error
		FROM vector_index_generations
		WHERE backend = ? AND model = ? AND dimension = ? AND status = 'active'
		LIMIT 1`, i.Backend(), strings.TrimSpace(model), dimension))
	if errors.Is(err, sql.ErrNoRows) {
		return VectorGeneration{}, ErrVectorGenerationUnavailable
	}
	return generation, err
}

func (i *ExactVectorIndex) Upsert(ctx context.Context, generationID string, document VectorDocument) error {
	generation, err := i.generationByID(ctx, generationID)
	if err != nil {
		return err
	}
	if generation.Status != "active" && generation.Status != "building" {
		return fmt.Errorf("vector generation %q is not writable", generationID)
	}
	if err := validateVectorDocument(document, generation.Dimension); err != nil {
		return err
	}
	result, err := i.db.ExecContext(ctx, `
		INSERT INTO vector_index_entries
			(generation_id, source_kind, aggregate_id, record_kind, scope, user_id,
			 session_id, sensitivity, revision, occurred_at, vector)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(generation_id, source_kind, aggregate_id) DO UPDATE SET
			record_kind = excluded.record_kind, scope = excluded.scope,
			user_id = excluded.user_id, session_id = excluded.session_id,
			sensitivity = excluded.sensitivity, revision = excluded.revision,
			occurred_at = excluded.occurred_at, vector = excluded.vector`,
		generationID, document.Source, document.ID, document.Kind, document.Owner.Scope,
		document.Owner.UserID, document.Owner.SessionID, defaultSensitivity(document.Sensitivity),
		max(document.Revision, 1), nonEmptyTime(document.OccurredAt),
		serializeEmbedding(document.Vector))
	if err != nil {
		return fmt.Errorf("upsert vector entry: %w", err)
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return fmt.Errorf("upsert vector entry affected no rows")
	}
	return nil
}

func (i *ExactVectorIndex) Delete(ctx context.Context, generationID string, source EmbeddingTargetKind, id string) error {
	if _, err := i.db.ExecContext(ctx, `
		DELETE FROM vector_index_entries
		WHERE generation_id = ? AND source_kind = ? AND aggregate_id = ?`,
		generationID, source, strings.TrimSpace(id)); err != nil {
		return fmt.Errorf("delete vector entry: %w", err)
	}
	return nil
}

func (i *ExactVectorIndex) Advance(ctx context.Context, generationID string, cursor int64) error {
	result, err := i.db.ExecContext(ctx, `
		UPDATE vector_index_generations
		SET built_through_seq = CASE WHEN built_through_seq > ? THEN built_through_seq ELSE ? END,
		    indexed_count = (SELECT COUNT(*) FROM vector_index_entries WHERE generation_id = ?),
		    updated_at = datetime('now')
		WHERE id = ? AND status = 'active'`, cursor, cursor, generationID, generationID)
	if err != nil {
		return fmt.Errorf("advance vector generation: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read vector generation advance result: %w", err)
	}
	if affected != 1 {
		return fmt.Errorf("advance vector generation %q affected %d rows", generationID, affected)
	}
	return nil
}

func (i *ExactVectorIndex) Search(ctx context.Context, generationID string, query VectorSearch) ([]VectorMatch, error) {
	generation, err := i.generationByID(ctx, generationID)
	if err != nil {
		return nil, err
	}
	if generation.Status != "active" || generation.Model != strings.TrimSpace(query.Model) ||
		generation.Dimension != query.Dimension || len(query.Vector) != generation.Dimension {
		return nil, ErrVectorGenerationUnavailable
	}
	where := []string{"generation_id = ?", "sensitivity != 'secret'"}
	args := []any{generationID}
	if len(query.Sources) > 0 {
		where = append(where, "source_kind IN ("+placeholders(len(query.Sources))+")")
		for _, source := range query.Sources {
			args = append(args, source)
		}
	}
	if len(query.RecordKinds) > 0 {
		where = append(where, "record_kind IN ("+placeholders(len(query.RecordKinds))+")")
		for _, kind := range query.RecordKinds {
			args = append(args, kind)
		}
	}
	visibility, visibilityArgs := worldMemoryVisibility(query.Scopes, query.SessionID, query.UserID, "")
	where = append(where, visibility)
	args = append(args, visibilityArgs...)
	if strings.TrimSpace(query.UserID) == "" {
		where = append(where, "sensitivity != 'private'")
	}
	rows, err := i.db.QueryContext(ctx, `
		SELECT source_kind, aggregate_id, vector
		FROM vector_index_entries WHERE `+strings.Join(where, " AND "), args...)
	if err != nil {
		return nil, fmt.Errorf("search exact vector index: %w", err)
	}
	defer rows.Close()
	limit := query.Limit
	if limit <= 0 {
		limit = 100
	}
	matches := make(vectorMatchHeap, 0, limit)
	heap.Init(&matches)
	for rows.Next() {
		var match VectorMatch
		var blob []byte
		if err := rows.Scan(&match.Source, &match.ID, &blob); err != nil {
			return nil, fmt.Errorf("scan exact vector entry: %w", err)
		}
		match.Similarity = cosineSimilaritySerialized(query.Vector, blob)
		if match.Similarity <= 0 {
			continue
		}
		if len(matches) < limit {
			heap.Push(&matches, match)
		} else if vectorMatchBetter(match, matches[0]) {
			heap.Pop(&matches)
			heap.Push(&matches, match)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result := []VectorMatch(matches)
	sort.SliceStable(result, func(a, b int) bool { return vectorMatchBetter(result[a], result[b]) })
	return result, nil
}

type vectorMatchHeap []VectorMatch

func (h vectorMatchHeap) Len() int { return len(h) }
func (h vectorMatchHeap) Less(a, b int) bool {
	// The heap root is the worst retained match so a better candidate can replace
	// it in O(log K) without retaining and sorting every vector in the generation.
	return vectorMatchBetter(h[b], h[a])
}
func (h vectorMatchHeap) Swap(a, b int)   { h[a], h[b] = h[b], h[a] }
func (h *vectorMatchHeap) Push(value any) { *h = append(*h, value.(VectorMatch)) }
func (h *vectorMatchHeap) Pop() any {
	old := *h
	last := old[len(old)-1]
	*h = old[:len(old)-1]
	return last
}

func vectorMatchBetter(left, right VectorMatch) bool {
	if left.Similarity != right.Similarity {
		return left.Similarity > right.Similarity
	}
	if left.Source != right.Source {
		return left.Source < right.Source
	}
	return left.ID < right.ID
}

func (i *ExactVectorIndex) Health(ctx context.Context) (VectorIndexHealth, error) {
	health := VectorIndexHealth{Backend: i.Backend()}
	rows, err := i.db.QueryContext(ctx, `
		SELECT status, COUNT(*) FROM vector_index_generations
		WHERE backend = ? GROUP BY status`, i.Backend())
	if err != nil {
		return health, fmt.Errorf("read vector generation health: %w", err)
	}
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			_ = rows.Close()
			return health, err
		}
		switch status {
		case "building":
			health.Building = count
		case "failed":
			health.Failed = count
		case "retired":
			health.Retired = count
		}
	}
	if err := rows.Close(); err != nil {
		return health, err
	}
	var generation VectorGeneration
	generation, err = i.activeAnyModel(ctx)
	if err != nil && !errors.Is(err, ErrVectorGenerationUnavailable) {
		return health, err
	}
	if err == nil {
		health.ActiveGeneration = &generation
		health.EntryCount = generation.IndexedCount
	}
	return health, nil
}

func (i *ExactVectorIndex) generationByID(ctx context.Context, id string) (VectorGeneration, error) {
	generation, err := scanVectorGeneration(i.db.QueryRowContext(ctx, `
		SELECT id, model, dimension, backend, status, indexed_count, built_through_seq,
		       created_at, COALESCE(activated_at, ''), updated_at, last_error
		FROM vector_index_generations WHERE id = ?`, strings.TrimSpace(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return VectorGeneration{}, ErrVectorGenerationUnavailable
	}
	return generation, err
}

func (i *ExactVectorIndex) activeAnyModel(ctx context.Context) (VectorGeneration, error) {
	generation, err := scanVectorGeneration(i.db.QueryRowContext(ctx, `
		SELECT id, model, dimension, backend, status, indexed_count, built_through_seq,
		       created_at, COALESCE(activated_at, ''), updated_at, last_error
		FROM vector_index_generations WHERE backend = ? AND status = 'active' LIMIT 1`, i.Backend()))
	if errors.Is(err, sql.ErrNoRows) {
		return VectorGeneration{}, ErrVectorGenerationUnavailable
	}
	return generation, err
}

func (i *ExactVectorIndex) markFailed(ctx context.Context, generationID string, cause error) {
	if i == nil || i.db == nil {
		return
	}
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _ = i.db.ExecContext(writeCtx, `
		UPDATE vector_index_generations
		SET status = 'failed', last_error = ?, updated_at = datetime('now')
		WHERE id = ? AND status = 'building'`, cause.Error(), generationID)
}

func scanVectorGeneration(row rowScanner) (VectorGeneration, error) {
	var generation VectorGeneration
	err := row.Scan(&generation.ID, &generation.Model, &generation.Dimension,
		&generation.Backend, &generation.Status, &generation.IndexedCount,
		&generation.BuiltThroughSeq, &generation.CreatedAt, &generation.ActivatedAt,
		&generation.UpdatedAt, &generation.LastError)
	return generation, err
}

func validateVectorDocument(document VectorDocument, dimension int) error {
	if strings.TrimSpace(document.ID) == "" || len(document.Vector) != dimension {
		return fmt.Errorf("vector document requires id and dimension %d", dimension)
	}
	switch document.Source {
	case EmbeddingTargetMemory, EmbeddingTargetJournal:
	default:
		return fmt.Errorf("invalid vector document source %q", document.Source)
	}
	owner, err := document.Owner.Normalize()
	if err != nil {
		return err
	}
	if owner != document.Owner {
		return fmt.Errorf("vector document owner must be normalized")
	}
	if defaultSensitivity(document.Sensitivity) == MemorySecret {
		return fmt.Errorf("secret data cannot enter vector index")
	}
	return nil
}

func nonEmptyTime(value string) string {
	if strings.TrimSpace(value) == "" {
		return time.Now().UTC().Format(time.RFC3339Nano)
	}
	return value
}
