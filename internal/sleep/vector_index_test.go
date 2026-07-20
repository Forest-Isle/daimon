package sleep

import (
	"context"
	"testing"
	"time"

	"github.com/Forest-Isle/daimon/internal/world"
)

type lateDimensionEmbedder struct{ dimension int }

func (*lateDimensionEmbedder) Model() string { return "custom-embedding-model" }
func (e *lateDimensionEmbedder) Dimensions() int {
	return e.dimension
}
func (e *lateDimensionEmbedder) Embed(context.Context, string) ([]float32, error) {
	e.dimension = 2
	return []float32{1, 0}, nil
}

func TestEmbedAndVectorJobsIncrementallyMaintainActiveGeneration(t *testing.T) {
	store := openWorldStore(t)
	embedder := &stubEmbedder{}
	now := time.Date(2033, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	embedJob := NewIncrementalJob(store, NewEmbedJob(store, embedder), IncrementalJobOptions{
		LeaseOwner: "embed-worker", Now: clock,
		Relevant: func(change world.WorldChange) bool {
			return (change.AggregateKind == "memory" || change.AggregateKind == "journal") &&
				change.ChangeKind != "embedding_updated"
		},
	})
	vectorJob := NewIncrementalJob(store, NewVectorIndexJob(store, embedder), IncrementalJobOptions{
		LeaseOwner: "vector-worker", Now: clock,
		Relevant: func(change world.WorldChange) bool {
			return change.AggregateKind == "memory" || change.AggregateKind == "journal"
		},
	})
	if _, _, err := store.Remember(context.Background(), world.MemoryRecord{
		ID: "indexed_first", Scope: world.MemoryScopeGlobal, Content: "first",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := embedJob.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := vectorJob.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	health, err := store.VectorIndexHealth(context.Background())
	if err != nil || health.ActiveGeneration == nil || health.EntryCount != 1 {
		t.Fatalf("initial vector health=%+v err=%v", health, err)
	}

	now = now.Add(time.Second)
	if _, _, err := store.Remember(context.Background(), world.MemoryRecord{
		ID: "indexed_second", Scope: world.MemoryScopeGlobal, Content: "second",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := embedJob.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := vectorJob.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	health, err = store.VectorIndexHealth(context.Background())
	if err != nil || health.EntryCount != 2 || health.ActiveGeneration == nil {
		t.Fatalf("incremental vector health=%+v err=%v", health, err)
	}
	if err := store.ForgetMemory(context.Background(), "indexed_first"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, err := vectorJob.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	health, err = store.VectorIndexHealth(context.Background())
	if err != nil || health.EntryCount != 1 {
		t.Fatalf("delete vector health=%+v err=%v", health, err)
	}
}

func TestVectorJobObservesDimensionDiscoveredAfterConstruction(t *testing.T) {
	store := openWorldStore(t)
	embedder := &lateDimensionEmbedder{}
	vectorJob := NewVectorIndexJob(store, embedder)
	if _, _, err := store.Remember(context.Background(), world.MemoryRecord{
		ID: "late-dimension", Scope: world.MemoryScopeGlobal, Content: "discover dimension",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewEmbedJob(store, embedder).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if summary, err := vectorJob.Run(context.Background()); err != nil || summary == "vector index disabled" {
		t.Fatalf("summary=%q err=%v", summary, err)
	}
	health, err := store.VectorIndexHealth(context.Background())
	if err != nil || health.ActiveGeneration == nil ||
		health.ActiveGeneration.Dimension != 2 || health.EntryCount != 1 {
		t.Fatalf("health=%+v err=%v", health, err)
	}
}
