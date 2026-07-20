package world

import (
	"context"
	"errors"
	"testing"
)

type fixedVectorEmbedder struct {
	model  string
	vector []float32
}

func (e fixedVectorEmbedder) Embed(context.Context, string) ([]float32, error) {
	return append([]float32(nil), e.vector...), nil
}
func (e fixedVectorEmbedder) Model() string   { return e.model }
func (e fixedVectorEmbedder) Dimensions() int { return len(e.vector) }

func TestExactVectorIndexBuildActivateRetireSearchAndHealth(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	index := NewExactVectorIndex(store.db)
	documents := []VectorDocument{
		{Source: EmbeddingTargetMemory, ID: "u1", Kind: "semantic",
			Owner: Owner{Scope: MemoryScopeUser, UserID: "u1"}, Vector: []float32{1, 0}, Revision: 1},
		{Source: EmbeddingTargetMemory, ID: "u2", Kind: "semantic",
			Owner: Owner{Scope: MemoryScopeUser, UserID: "u2"}, Vector: []float32{0, 1}, Revision: 1},
	}
	first, err := index.BuildGeneration(context.Background(), VectorGenerationSpec{
		ID: "generation_one", Model: "model-a", Dimension: 2, BuiltThroughSeq: 7,
	}, documents)
	if err != nil || first.Status != "active" || first.IndexedCount != 2 || first.BuiltThroughSeq != 7 {
		t.Fatalf("first generation=%+v err=%v", first, err)
	}
	matches, err := index.Search(context.Background(), first.ID, VectorSearch{
		Model: "model-a", Dimension: 2, Vector: []float32{1, 0},
		Sources: []EmbeddingTargetKind{EmbeddingTargetMemory}, UserID: "u1", Limit: 5,
	})
	if err != nil || len(matches) != 1 || matches[0].ID != "u1" || matches[0].Similarity < 0.99 {
		t.Fatalf("owner-filtered matches=%+v err=%v", matches, err)
	}
	second, err := index.BuildGeneration(context.Background(), VectorGenerationSpec{
		ID: "generation_two", Model: "model-b", Dimension: 2, BuiltThroughSeq: 9,
	}, documents[:1])
	if err != nil || second.Status != "active" || second.IndexedCount != 1 {
		t.Fatalf("second generation=%+v err=%v", second, err)
	}
	if _, err := index.ActiveGeneration(context.Background(), "model-a", 2); !errors.Is(err, ErrVectorGenerationUnavailable) {
		t.Fatalf("old generation remained active: %v", err)
	}
	health, err := index.Health(context.Background())
	if err != nil || health.ActiveGeneration == nil || health.ActiveGeneration.ID != second.ID ||
		health.EntryCount != 1 || health.Retired != 1 {
		t.Fatalf("health=%+v err=%v", health, err)
	}
	if _, err := index.BuildGeneration(context.Background(), VectorGenerationSpec{
		Model: "bad", Dimension: 2,
	}, []VectorDocument{{Source: EmbeddingTargetMemory, ID: "secret", Kind: "semantic",
		Owner: Owner{Scope: MemoryScopeGlobal}, Sensitivity: MemorySecret,
		Vector: []float32{1, 0}}}); err == nil {
		t.Fatal("secret document entered vector generation")
	}
}

func TestWorldVectorIndexRebuildAndIncrementalSync(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	for _, record := range []MemoryRecord{
		{ID: "vector_u1", Scope: MemoryScopeUser, UserID: "u1", Content: "alpha"},
		{ID: "vector_u2", Scope: MemoryScopeUser, UserID: "u2", Content: "beta"},
		{ID: "vector_secret", Scope: MemoryScopeUser, UserID: "u1", Content: "secret", Sensitivity: MemorySecret},
	} {
		if _, _, err := store.Remember(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.AppendJournal(ctx, JournalEntry{
		ID: "vector_journal", Kind: "outcome", Summary: "gamma",
	}); err != nil {
		t.Fatal(err)
	}
	for target, vector := range map[string][]float32{
		"vector_u1": {1, 0}, "vector_u2": {0, 1},
	} {
		if err := store.SetEmbedding(ctx, EmbeddingTargetMemory, target, vector, "model-a"); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetEmbedding(ctx, EmbeddingTargetJournal, "vector_journal", []float32{0.7, 0.7}, "model-a"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEmbedding(ctx, EmbeddingTargetMemory, "vector_secret", []float32{1, 1}, "model-a"); err == nil {
		t.Fatal("secret memory accepted vector")
	}
	generation, err := store.RebuildVectorIndex(ctx, "model-a", 2)
	if err != nil || generation.IndexedCount != 3 {
		t.Fatalf("rebuilt generation=%+v err=%v", generation, err)
	}
	if err := store.ForgetMemory(ctx, "vector_u1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Remember(ctx, MemoryRecord{
		ID: "vector_new", Scope: MemoryScopeUser, UserID: "u1", Content: "delta",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEmbedding(ctx, EmbeddingTargetMemory, "vector_new", []float32{0.9, 0.1}, "model-a"); err != nil {
		t.Fatal(err)
	}
	changes, err := store.ListWorldChanges(ctx, generation.BuiltThroughSeq, 100)
	if err != nil {
		t.Fatal(err)
	}
	processed, err := store.SyncVectorIndexChanges(ctx, "model-a", 2, changes)
	if err != nil || processed != 2 {
		t.Fatalf("sync processed=%d changes=%+v err=%v", processed, changes, err)
	}
	health, err := store.VectorIndexHealth(ctx)
	if err != nil || health.EntryCount != 3 || health.ActiveGeneration == nil {
		t.Fatalf("health=%+v err=%v", health, err)
	}
	matches, err := store.vectorIndex.Search(ctx, health.ActiveGeneration.ID, VectorSearch{
		Model: "model-a", Dimension: 2, Vector: []float32{1, 0}, UserID: "u1",
		Sources: []EmbeddingTargetKind{EmbeddingTargetMemory}, Limit: 10,
	})
	if err != nil || len(matches) != 1 || matches[0].ID != "vector_new" {
		t.Fatalf("incremental matches=%+v err=%v", matches, err)
	}
}

func TestRetrievalUsesActiveVectorGeneration(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	for _, record := range []MemoryRecord{
		{ID: "semantic_near", Scope: MemoryScopeGlobal, Content: "completely different lexical words"},
		{ID: "semantic_far", Scope: MemoryScopeGlobal, Content: "another unrelated document"},
	} {
		if _, _, err := store.Remember(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetEmbedding(ctx, EmbeddingTargetMemory, "semantic_near", []float32{1, 0}, "fixed"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEmbedding(ctx, EmbeddingTargetMemory, "semantic_far", []float32{0, 1}, "fixed"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RebuildVectorIndex(ctx, "fixed", 2); err != nil {
		t.Fatal(err)
	}
	store.SetEmbedder(fixedVectorEmbedder{model: "fixed", vector: []float32{1, 0}})
	hits, trace, err := store.RetrieveWithTrace(ctx, Query{
		Text: "lexically absent query", Kinds: []string{"semantic"}, Limit: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if trace.Sources["memory_semantic"].Candidates == 0 || len(hits) == 0 || hits[0].ID != "semantic_near" {
		t.Fatalf("indexed semantic hits=%+v trace=%+v", hits, trace)
	}
}

func TestVectorGenerationFailureKeepsPreviousGenerationActive(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	index := NewExactVectorIndex(store.db)
	document := VectorDocument{
		Source: EmbeddingTargetMemory, ID: "healthy", Kind: "semantic",
		Owner: Owner{Scope: MemoryScopeGlobal}, Vector: []float32{1, 0}, Revision: 1,
	}
	active, err := index.BuildGeneration(context.Background(), VectorGenerationSpec{
		ID: "healthy-generation", Model: "stable", Dimension: 2,
	}, []VectorDocument{document})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`
		CREATE TRIGGER reject_bad_vector BEFORE INSERT ON vector_index_entries
		WHEN new.aggregate_id = 'force-failure'
		BEGIN SELECT RAISE(ABORT, 'forced vector build failure'); END`); err != nil {
		t.Fatal(err)
	}
	document.ID = "force-failure"
	if _, err := index.BuildGeneration(context.Background(), VectorGenerationSpec{
		ID: "failed-generation", Model: "replacement", Dimension: 2,
	}, []VectorDocument{document}); err == nil {
		t.Fatal("forced vector build unexpectedly succeeded")
	}
	stillActive, err := index.ActiveGeneration(context.Background(), "stable", 2)
	if err != nil || stillActive.ID != active.ID {
		t.Fatalf("active generation=%+v err=%v", stillActive, err)
	}
	var status, lastError string
	if err := store.db.QueryRow(`
		SELECT status, last_error FROM vector_index_generations
		WHERE id = 'failed-generation'`).Scan(&status, &lastError); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || lastError == "" {
		t.Fatalf("failed generation status=%q error=%q", status, lastError)
	}
}
