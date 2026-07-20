package sleep

import (
	"context"
	"fmt"
	"strings"

	"github.com/Forest-Isle/daimon/internal/world"
)

type VectorIndexJob struct {
	world    *world.Store
	embedder world.Embedder
}

func NewVectorIndexJob(store *world.Store, embedder world.Embedder) *VectorIndexJob {
	return &VectorIndexJob{world: store, embedder: embedder}
}

func (*VectorIndexJob) Name() string { return "vector_index" }

func (j *VectorIndexJob) Run(ctx context.Context) (string, error) {
	if j == nil || j.world == nil {
		return "", fmt.Errorf("vector index world store is required")
	}
	model, dimension := j.version()
	if model == "" || dimension <= 0 {
		return "vector index disabled", nil
	}
	generation, rebuilt, err := j.world.EnsureVectorGeneration(ctx, model, dimension)
	if err != nil {
		return "", err
	}
	processed, err := j.world.SyncVectorIndexChanges(ctx, model, dimension, MaintenanceChanges(ctx))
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
	if j == nil || j.world == nil {
		return false, nil
	}
	model, dimension := j.version()
	if model == "" || dimension <= 0 {
		return false, nil
	}
	health, err := j.world.VectorIndexHealth(ctx)
	if err != nil {
		return false, err
	}
	return health.ActiveGeneration == nil || health.ActiveGeneration.Model != model ||
		health.ActiveGeneration.Dimension != dimension, nil
}

func (j *VectorIndexJob) version() (string, int) {
	if j == nil || j.embedder == nil {
		return "", 0
	}
	versioned, ok := j.embedder.(interface {
		Model() string
		Dimensions() int
	})
	if !ok {
		return "", 0
	}
	return strings.TrimSpace(versioned.Model()), versioned.Dimensions()
}
