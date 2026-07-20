package sleep

import (
	"context"
	"fmt"
	"strings"

	"github.com/Forest-Isle/daimon/internal/world"
)

type VectorIndexJob struct {
	world     *world.Store
	model     string
	dimension int
}

func NewVectorIndexJob(store *world.Store, embedder world.Embedder) *VectorIndexJob {
	job := &VectorIndexJob{world: store}
	if versioned, ok := embedder.(interface {
		Model() string
		Dimensions() int
	}); ok {
		job.model = strings.TrimSpace(versioned.Model())
		job.dimension = versioned.Dimensions()
	}
	return job
}

func (*VectorIndexJob) Name() string { return "vector_index" }

func (j *VectorIndexJob) Run(ctx context.Context) (string, error) {
	if j == nil || j.world == nil {
		return "", fmt.Errorf("vector index world store is required")
	}
	if j.model == "" || j.dimension <= 0 {
		return "vector index disabled", nil
	}
	generation, rebuilt, err := j.world.EnsureVectorGeneration(ctx, j.model, j.dimension)
	if err != nil {
		return "", err
	}
	processed, err := j.world.SyncVectorIndexChanges(ctx, j.model, j.dimension, MaintenanceChanges(ctx))
	if err != nil {
		return "", err
	}
	health, err := j.world.VectorIndexHealth(ctx)
	if err != nil {
		return "", err
	}
	verb := "synchronized"
	if rebuilt {
		verb = "rebuilt"
	}
	return fmt.Sprintf("%s vector generation %s: entries=%d changes=%d",
		verb, generation.ID, health.EntryCount, processed), nil
}

func (j *VectorIndexJob) HasMaintenanceBacklog(ctx context.Context) (bool, error) {
	if j == nil || j.world == nil || j.model == "" || j.dimension <= 0 {
		return false, nil
	}
	health, err := j.world.VectorIndexHealth(ctx)
	if err != nil {
		return false, err
	}
	return health.ActiveGeneration == nil || health.ActiveGeneration.Model != j.model ||
		health.ActiveGeneration.Dimension != j.dimension, nil
}
