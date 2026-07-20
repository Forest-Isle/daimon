package sleep

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Forest-Isle/daimon/internal/world"
	"github.com/google/uuid"
)

const defaultMaintenanceChangeBatch = 500

var processMaintenanceOwner = maintenanceWorkerID()

type MaintenanceChangePredicate func(world.WorldChange) bool

type IncrementalJobOptions struct {
	PartitionKey  string
	LeaseOwner    string
	ChangeLimit   int
	LeaseDuration time.Duration
	Timeout       time.Duration
	BaseBackoff   time.Duration
	Relevant      MaintenanceChangePredicate
	Now           func() time.Time
}

type IncrementalJob struct {
	world   *world.Store
	job     Job
	options IncrementalJobOptions
}

type maintenanceBatchContextKey struct{}
type maintenancePartitionContextKey struct{}

type maintenanceBacklog interface {
	HasMaintenanceBacklog(context.Context) (bool, error)
}

func NewIncrementalJob(store *world.Store, job Job, options IncrementalJobOptions) *IncrementalJob {
	if strings.TrimSpace(options.LeaseOwner) == "" {
		options.LeaseOwner = processMaintenanceOwner
	}
	if options.ChangeLimit <= 0 {
		options.ChangeLimit = defaultMaintenanceChangeBatch
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	return &IncrementalJob{world: store, job: job, options: options}
}

type OwnerIncrementalJob struct {
	base *IncrementalJob
}

func NewOwnerIncrementalJob(store *world.Store, job Job, options IncrementalJobOptions) *OwnerIncrementalJob {
	options.PartitionKey = ""
	return &OwnerIncrementalJob{base: NewIncrementalJob(store, job, options)}
}

func (j *OwnerIncrementalJob) Name() string {
	if j == nil || j.base == nil {
		return "owner_incremental"
	}
	return j.base.Name()
}

func (j *OwnerIncrementalJob) Timeout() time.Duration {
	if j == nil || j.base == nil {
		return 0
	}
	return j.base.Timeout()
}

// Run gives each exact owner an independent cursor, lease and retry state. A
// failing owner does not block healthy partitions in the same sleep cycle.
func (j *OwnerIncrementalJob) Run(ctx context.Context) (string, error) {
	if j == nil || j.base == nil || j.base.world == nil || j.base.job == nil {
		return "", fmt.Errorf("owner incremental maintenance requires world store and job")
	}
	ctx = world.WithMaintenanceAccess(ctx)
	partitions, err := j.base.world.ListMemoryPartitions(ctx)
	if err != nil {
		return "", err
	}
	if len(partitions) == 0 {
		return "no owner partitions", nil
	}
	var summaries []string
	var failures []error
	for _, partition := range partitions {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		partition := partition
		summary, runErr := j.base.runPartition(ctx, partition.Key(), &partition,
			func(runCtx context.Context, cursor int64, limit int) ([]world.WorldChange, error) {
				return j.base.world.ListWorldChangesPartition(runCtx, partition, cursor, limit)
			})
		if strings.TrimSpace(summary) != "" {
			summaries = append(summaries, partition.Key()+": "+summary)
		}
		if runErr != nil {
			failures = append(failures, fmt.Errorf("partition %q: %w", partition.Key(), runErr))
		}
	}
	return fmt.Sprintf("processed %d owner partition(s): %s", len(partitions), strings.Join(summaries, "; ")),
		errors.Join(failures...)
}

func (j *IncrementalJob) Name() string {
	if j == nil || j.job == nil {
		return "incremental"
	}
	return j.job.Name()
}

func (j *IncrementalJob) Timeout() time.Duration {
	if j == nil {
		return 0
	}
	return j.options.Timeout
}

// Run consumes a bounded world_changes batch under a persisted lease. The
// wrapped job runs only on its first successful pass, when a relevant change is
// present, or while it reports a drainable backlog. Cursor advancement and job
// effects are independently idempotent, so a crash replays the same batch.
func (j *IncrementalJob) Run(ctx context.Context) (string, error) {
	if j == nil || j.world == nil || j.job == nil {
		return "", fmt.Errorf("incremental maintenance requires world store and job")
	}
	return j.runPartition(ctx, j.options.PartitionKey, nil,
		func(runCtx context.Context, cursor int64, limit int) ([]world.WorldChange, error) {
			return j.world.ListWorldChanges(runCtx, cursor, limit)
		})
}

type maintenanceChangeFetcher func(context.Context, int64, int) ([]world.WorldChange, error)

func (j *IncrementalJob) runPartition(
	ctx context.Context,
	partitionKey string,
	partition *world.MemoryPartition,
	fetch maintenanceChangeFetcher,
) (string, error) {
	ctx = world.WithMaintenanceAccess(ctx)
	if partition != nil {
		ctx = context.WithValue(ctx, maintenancePartitionContextKey{}, *partition)
	}
	now := j.options.Now().UTC()
	leaseDuration := j.options.LeaseDuration
	if leaseDuration <= 0 && j.options.Timeout > 0 {
		leaseDuration = 2 * j.options.Timeout
	}
	lease, acquired, err := j.world.AcquireMaintenanceLease(ctx, world.MaintenanceLeaseOptions{
		JobName: j.job.Name(), PartitionKey: partitionKey,
		LeaseOwner: j.options.LeaseOwner, Now: now, LeaseDuration: leaseDuration,
	})
	if err != nil {
		return "", err
	}
	if !acquired {
		return "skipped — maintenance lease busy or retry backoff active", nil
	}

	changes, err := fetch(ctx, lease.Cursor, j.options.ChangeLimit)
	if err != nil {
		return "", j.fail(ctx, lease, err)
	}
	cursor, sourceRevision := lease.Cursor, lease.SourceRevision
	relevant := make([]world.WorldChange, 0, len(changes))
	for _, change := range changes {
		if change.Seq > cursor {
			cursor = change.Seq
		}
		if int64(change.Revision) > sourceRevision {
			sourceRevision = int64(change.Revision)
		}
		if j.options.Relevant == nil || j.options.Relevant(change) {
			relevant = append(relevant, change)
		}
	}
	shouldRun := lease.NeverSucceeded || len(relevant) > 0
	if !shouldRun {
		if backlog, ok := j.job.(maintenanceBacklog); ok {
			shouldRun, err = backlog.HasMaintenanceBacklog(ctx)
			if err != nil {
				return "", j.fail(ctx, lease, err)
			}
		}
	}
	if !shouldRun {
		if err := j.complete(ctx, lease, world.MaintenanceCompletion{
			Cursor: cursor, SourceRevision: sourceRevision,
			Stats: map[string]any{"relevant_changes": 0, "skipped": true},
		}); err != nil {
			return "", err
		}
		return "no relevant world changes", nil
	}

	jobCtx := context.WithValue(ctx, maintenanceBatchContextKey{}, relevant)
	summary, runErr := runJob(jobCtx, j.job)
	if runErr != nil {
		return summary, j.fail(ctx, lease, runErr)
	}
	completion := world.MaintenanceCompletion{
		Cursor: cursor, SourceRevision: sourceRevision, ProcessedCount: len(relevant),
		Stats: map[string]any{
			"relevant_changes": len(relevant), "scanned_changes": len(changes),
			"summary": summary,
		},
	}
	if err := j.complete(ctx, lease, completion); err != nil {
		return summary, err
	}
	return summary, nil
}

func MaintenanceChanges(ctx context.Context) []world.WorldChange {
	changes, _ := ctx.Value(maintenanceBatchContextKey{}).([]world.WorldChange)
	return append([]world.WorldChange(nil), changes...)
}

func MaintenancePartitions(ctx context.Context) []world.MemoryPartition {
	byKey := make(map[string]world.MemoryPartition)
	if partition, ok := ctx.Value(maintenancePartitionContextKey{}).(world.MemoryPartition); ok {
		byKey[partition.Key()] = partition
	}
	for _, change := range MaintenanceChanges(ctx) {
		owner, err := change.Owner.Normalize()
		if err != nil {
			continue
		}
		partition := world.MemoryPartition{
			Scope: owner.Scope, UserID: owner.UserID, SessionID: owner.SessionID,
		}
		byKey[partition.Key()] = partition
	}
	keys := make([]string, 0, len(byKey))
	for key := range byKey {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]world.MemoryPartition, 0, len(keys))
	for _, key := range keys {
		result = append(result, byKey[key])
	}
	return result
}

func (j *IncrementalJob) complete(ctx context.Context, lease world.MaintenanceLease, completion world.MaintenanceCompletion) error {
	completion.FinishedAt = j.options.Now().UTC()
	writeCtx, cancel := maintenanceWriteContext(ctx)
	defer cancel()
	return j.world.CompleteMaintenanceLease(writeCtx, lease, completion)
}

func (j *IncrementalJob) fail(ctx context.Context, lease world.MaintenanceLease, cause error) error {
	writeCtx, cancel := maintenanceWriteContext(ctx)
	defer cancel()
	_, recordErr := j.world.FailMaintenanceLease(writeCtx, lease, world.MaintenanceFailure{
		Err: cause, FinishedAt: j.options.Now().UTC(), BaseBackoff: j.options.BaseBackoff,
		Cancelled: ctx.Err() != nil,
	})
	if recordErr != nil {
		return fmt.Errorf("%w; persist maintenance failure: %v", cause, recordErr)
	}
	return cause
}

func maintenanceWriteContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return context.WithTimeout(ctx, 5*time.Second)
	}
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

func maintenanceWorkerID() string {
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	if host == "" {
		host = "localhost"
	}
	return fmt.Sprintf("%s:%d:%s", host, os.Getpid(), uuid.NewString())
}
