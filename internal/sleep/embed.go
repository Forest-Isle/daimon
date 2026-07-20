package sleep

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/Forest-Isle/daimon/internal/world"
)

const embedBatchLimit = 64

// EmbedJob backfills and reindexes semantic vectors for both canonical memories
// and journal rows during sleep cycles.
type EmbedJob struct {
	world    *world.Store
	embedder world.Embedder
}

type batchEmbedder interface {
	EmbedBatch(context.Context, []string) ([][]float32, error)
}

// NewEmbedJob builds a journal-and-memory embedding backfill job. A nil embedder is a
// supported disabled state and makes the job a no-op.
func NewEmbedJob(w *world.Store, e world.Embedder) *EmbedJob {
	return &EmbedJob{world: w, embedder: e}
}

func (j *EmbedJob) Name() string { return "embed" }

func (j *EmbedJob) Run(ctx context.Context) (string, error) {
	if j.embedder == nil {
		return "semantic embedding disabled", nil
	}
	if j.world == nil {
		return "", fmt.Errorf("semantic embedding world store is required")
	}
	versioned, ok := j.embedder.(interface {
		Model() string
		Dimensions() int
	})
	if !ok || versioned.Model() == "" {
		return "", fmt.Errorf("semantic embedder must expose a stable model id")
	}
	targets, err := j.world.ListPendingEmbeddings(ctx, versioned.Model(), versioned.Dimensions(), embedBatchLimit)
	if err != nil {
		return "", err
	}
	if len(targets) == 0 {
		return "embedding backlog is current", nil
	}
	vectors, batched := j.embedBatch(ctx, targets)
	counts := map[world.EmbeddingTargetKind]int{}
	var failures []error
	for i, target := range targets {
		var vec []float32
		if batched {
			vec = vectors[i]
		} else {
			vec, err = j.embedder.Embed(ctx, target.Text)
			if err != nil {
				slog.Warn("sleep: embedding generation failed", "kind", target.Kind, "id", target.ID, "err", err)
				failures = append(failures, fmt.Errorf("embed %s/%s: %w", target.Kind, target.ID, err))
				continue
			}
		}
		if len(vec) == 0 {
			failures = append(failures, fmt.Errorf("embed %s/%s returned an empty vector", target.Kind, target.ID))
			continue
		}
		if expected := versioned.Dimensions(); expected > 0 && len(vec) != expected {
			slog.Warn("sleep: embedding dimension mismatch", "kind", target.Kind,
				"id", target.ID, "want", expected, "got", len(vec))
			failures = append(failures, fmt.Errorf("embed %s/%s dimension=%d, want %d",
				target.Kind, target.ID, len(vec), expected))
			continue
		}
		if err := j.world.SetEmbedding(ctx, target.Kind, target.ID, vec, versioned.Model()); err != nil {
			slog.Warn("sleep: store embedding failed", "kind", target.Kind, "id", target.ID, "err", err)
			failures = append(failures, fmt.Errorf("store embedding %s/%s: %w", target.Kind, target.ID, err))
			continue
		}
		counts[target.Kind]++
	}
	return fmt.Sprintf("embedded %d journal and %d memory records",
		counts[world.EmbeddingTargetJournal], counts[world.EmbeddingTargetMemory]), errors.Join(failures...)
}

func (j *EmbedJob) HasMaintenanceBacklog(ctx context.Context) (bool, error) {
	if j == nil || j.embedder == nil {
		return false, nil
	}
	if j.world == nil {
		return false, fmt.Errorf("semantic embedding world store is required")
	}
	versioned, ok := j.embedder.(interface {
		Model() string
		Dimensions() int
	})
	if !ok || strings.TrimSpace(versioned.Model()) == "" {
		return false, fmt.Errorf("semantic embedder must expose a stable model id")
	}
	targets, err := j.world.ListPendingEmbeddings(ctx, versioned.Model(), versioned.Dimensions(), 1)
	return len(targets) > 0, err
}

func (j *EmbedJob) embedBatch(ctx context.Context, targets []world.EmbeddingTarget) ([][]float32, bool) {
	provider, ok := j.embedder.(batchEmbedder)
	if !ok || len(targets) == 0 {
		return nil, false
	}
	texts := make([]string, len(targets))
	for i, target := range targets {
		texts[i] = target.Text
	}
	vectors, err := provider.EmbedBatch(ctx, texts)
	if err != nil {
		slog.Warn("sleep: batch embedding failed; retrying records individually", "count", len(targets), "err", err)
		return nil, false
	}
	if len(vectors) != len(targets) {
		slog.Warn("sleep: batch embedding count mismatch; retrying records individually",
			"want", len(targets), "got", len(vectors))
		return nil, false
	}
	return vectors, true
}
