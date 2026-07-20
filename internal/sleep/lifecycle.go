package sleep

import (
	"context"
	"fmt"
	"time"

	"github.com/Forest-Isle/daimon/internal/world"
)

type LifecycleJob struct {
	world   *world.Store
	options world.MemoryGCOptions
	now     func() time.Time
}

func NewLifecycleJob(store *world.Store, options world.MemoryGCOptions, now func() time.Time) *LifecycleJob {
	if now == nil {
		now = time.Now
	}
	return &LifecycleJob{world: store, options: options, now: now}
}

func (*LifecycleJob) Name() string { return "lifecycle" }

func (j *LifecycleJob) Run(ctx context.Context) (string, error) {
	if j == nil || j.world == nil {
		return "", fmt.Errorf("lifecycle world store is required")
	}
	options := j.options
	options.Now = j.now().UTC()
	options.DryRun = false
	report, err := j.world.RunMemoryGC(ctx, options)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("forgot %d and purged %d memory records", report.Forgotten, report.Purged), nil
}

func (j *LifecycleJob) HasMaintenanceBacklog(ctx context.Context) (bool, error) {
	if j == nil || j.world == nil {
		return false, nil
	}
	options := j.options
	options.Now = j.now().UTC()
	actions, err := j.world.PlanMemoryGC(ctx, options)
	return len(actions) > 0, err
}
