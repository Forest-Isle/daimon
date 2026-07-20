package world

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestMaintenanceLeasePersistsCursorExcludesPeersAndRecoversAfterBackoff(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	now := time.Date(2031, 2, 3, 4, 5, 6, 0, time.UTC)
	lease, acquired, err := store.AcquireMaintenanceLease(ctx, MaintenanceLeaseOptions{
		JobName: "digest", LeaseOwner: "worker-a", Now: now, LeaseDuration: time.Minute,
	})
	if err != nil || !acquired || !lease.NeverSucceeded || lease.Cursor != 0 {
		t.Fatalf("first lease=%+v acquired=%v err=%v", lease, acquired, err)
	}
	if _, acquired, err := store.AcquireMaintenanceLease(ctx, MaintenanceLeaseOptions{
		JobName: "digest", LeaseOwner: "worker-b", Now: now.Add(30 * time.Second),
	}); err != nil || acquired {
		t.Fatalf("contending acquired=%v err=%v", acquired, err)
	}
	if err := store.CompleteMaintenanceLease(ctx, lease, MaintenanceCompletion{
		Cursor: 42, SourceRevision: 9, ProcessedCount: 3,
		Stats: map[string]any{"summary": "ok"}, FinishedAt: now.Add(40 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	state, err := store.GetMaintenanceJobState(ctx, "digest", "")
	if err != nil || state.Cursor != 42 || state.SourceRevision != 9 ||
		state.ConsecutiveFailures != 0 || state.LeaseOwner != "" {
		t.Fatalf("completed state=%+v err=%v", state, err)
	}

	failedLease, acquired, err := store.AcquireMaintenanceLease(ctx, MaintenanceLeaseOptions{
		JobName: "digest", LeaseOwner: "worker-b", Now: now.Add(time.Minute),
	})
	if err != nil || !acquired || failedLease.NeverSucceeded || failedLease.Cursor != 42 {
		t.Fatalf("second lease=%+v acquired=%v err=%v", failedLease, acquired, err)
	}
	nextRun, err := store.FailMaintenanceLease(ctx, failedLease, MaintenanceFailure{
		Err: errors.New("provider echoed private prompt cobalt-441"), FinishedAt: now.Add(70 * time.Second),
		BaseBackoff: 10 * time.Second,
	})
	if err != nil || !nextRun.Equal(now.Add(80*time.Second)) {
		t.Fatalf("next run=%v err=%v", nextRun, err)
	}
	if _, acquired, err := store.AcquireMaintenanceLease(ctx, MaintenanceLeaseOptions{
		JobName: "digest", LeaseOwner: "worker-c", Now: now.Add(75 * time.Second),
	}); err != nil || acquired {
		t.Fatalf("backoff acquired=%v err=%v", acquired, err)
	}
	retry, acquired, err := store.AcquireMaintenanceLease(ctx, MaintenanceLeaseOptions{
		JobName: "digest", LeaseOwner: "worker-c", Now: now.Add(81 * time.Second),
	})
	if err != nil || !acquired || retry.ConsecutiveFailures != 1 {
		t.Fatalf("retry=%+v acquired=%v err=%v", retry, acquired, err)
	}
	if _, err := store.FailMaintenanceLease(ctx, retry, MaintenanceFailure{
		Err: errors.New("still unavailable"), FinishedAt: now.Add(82 * time.Second),
		BaseBackoff: 10 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	state, err = store.GetMaintenanceJobState(ctx, "digest", "")
	if err != nil || state.ConsecutiveFailures != 2 || state.Cursor != 42 ||
		state.LastError != "maintenance job failed" {
		t.Fatalf("failed state=%+v err=%v", state, err)
	}
	var persistedErrors string
	if err := store.db.QueryRow(`SELECT GROUP_CONCAT(error, ' ') FROM maintenance_runs`).Scan(&persistedErrors); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(persistedErrors, "cobalt-441") || strings.Contains(persistedErrors, "still unavailable") {
		t.Fatalf("maintenance error leaked provider text: %q", persistedErrors)
	}
	var succeeded, failed int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM maintenance_runs WHERE status='succeeded'`).Scan(&succeeded); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM maintenance_runs WHERE status='failed'`).Scan(&failed); err != nil {
		t.Fatal(err)
	}
	if succeeded != 1 || failed != 2 {
		t.Fatalf("maintenance runs succeeded=%d failed=%d", succeeded, failed)
	}
}

func TestExpiredMaintenanceLeaseCanBeReclaimedAndOldWorkerCannotFinish(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	now := time.Date(2031, 5, 1, 0, 0, 0, 0, time.UTC)
	oldLease, acquired, err := store.AcquireMaintenanceLease(ctx, MaintenanceLeaseOptions{
		JobName: "rollup", LeaseOwner: "dead-worker", Now: now, LeaseDuration: time.Second,
	})
	if err != nil || !acquired {
		t.Fatalf("old lease acquired=%v err=%v", acquired, err)
	}
	newLease, acquired, err := store.AcquireMaintenanceLease(ctx, MaintenanceLeaseOptions{
		JobName: "rollup", LeaseOwner: "replacement", Now: now.Add(2 * time.Second),
	})
	if err != nil || !acquired {
		t.Fatalf("replacement acquired=%v err=%v", acquired, err)
	}
	if err := store.CompleteMaintenanceLease(ctx, oldLease, MaintenanceCompletion{
		Cursor: 99, FinishedAt: now.Add(3 * time.Second),
	}); err == nil {
		t.Fatal("expired worker completed a reclaimed lease")
	}
	if err := store.CompleteMaintenanceLease(ctx, newLease, MaintenanceCompletion{
		Cursor: 7, FinishedAt: now.Add(3 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceCompletionRollsBackWhenRunRowIsMissing(t *testing.T) {
	for _, test := range []struct {
		name string
		act  func(*Store, context.Context, MaintenanceLease, time.Time) error
	}{
		{
			name: "complete",
			act: func(store *Store, ctx context.Context, lease MaintenanceLease, now time.Time) error {
				return store.CompleteMaintenanceLease(ctx, lease, MaintenanceCompletion{
					Cursor: 7, FinishedAt: now,
				})
			},
		},
		{
			name: "fail",
			act: func(store *Store, ctx context.Context, lease MaintenanceLease, now time.Time) error {
				_, err := store.FailMaintenanceLease(ctx, lease, MaintenanceFailure{
					Err: errors.New("private provider response"), FinishedAt: now,
				})
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := NewStore(openWorldTestDB(t).DB)
			ctx := WithMaintenanceAccess(context.Background())
			now := time.Date(2033, 1, 2, 3, 4, 5, 0, time.UTC)
			lease, acquired, err := store.AcquireMaintenanceLease(ctx, MaintenanceLeaseOptions{
				JobName: "run-row-" + test.name, LeaseOwner: "worker", Now: now,
			})
			if err != nil || !acquired {
				t.Fatalf("lease=%+v acquired=%v err=%v", lease, acquired, err)
			}
			if _, err := store.db.Exec(`DELETE FROM maintenance_runs WHERE id = ?`, lease.RunID); err != nil {
				t.Fatal(err)
			}
			if err := test.act(store, ctx, lease, now.Add(time.Second)); err == nil ||
				!strings.Contains(err.Error(), "was lost") {
				t.Fatalf("missing run row err=%v", err)
			}
			state, err := store.GetMaintenanceJobState(ctx, lease.JobName, "")
			if err != nil || state.LeaseOwner != lease.LeaseOwner || state.Cursor != 0 ||
				state.ConsecutiveFailures != 0 {
				t.Fatalf("state changed despite rollback: %+v err=%v", state, err)
			}
		})
	}
}

func TestListMaintenanceJobStatesRequiresMaintenanceAndIsDeterministic(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	now := time.Date(2032, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, options := range []MaintenanceLeaseOptions{
		{JobName: "vector_index", LeaseOwner: "worker-v", Now: now},
		{JobName: "digest", PartitionKey: "user\x00u1\x00", LeaseOwner: "worker-d", Now: now},
	} {
		if _, acquired, err := store.AcquireMaintenanceLease(context.Background(), options); err != nil || !acquired {
			t.Fatalf("acquire %+v: acquired=%v err=%v", options, acquired, err)
		}
	}
	ordinary := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	if _, err := store.ListMaintenanceJobStates(ordinary, 10); err == nil {
		t.Fatal("ordinary principal inspected all-owner maintenance state")
	}
	states, err := store.ListMaintenanceJobStates(WithMaintenanceAccess(context.Background()), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 || states[0].JobName != "digest" ||
		states[0].PartitionKey != "user\x00u1\x00" || states[1].JobName != "vector_index" {
		t.Fatalf("states=%+v", states)
	}
	limited, err := store.ListMaintenanceJobStates(WithMaintenanceAccess(context.Background()), 1)
	if err != nil || len(limited) != 1 || limited[0].JobName != "digest" {
		t.Fatalf("limited=%+v err=%v", limited, err)
	}
}

func TestOwnerPartitionAndChangeFeedAPIsRequireMaintenanceAccess(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	if _, _, err := store.Remember(context.Background(), MemoryRecord{
		ID: "partition-u2", Scope: MemoryScopeUser, UserID: "u2", Content: "private partition",
	}); err != nil {
		t.Fatal(err)
	}
	u1ctx := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	partition := MemoryPartition{Scope: MemoryScopeUser, UserID: "u2"}
	if _, err := store.ListMemoryPartitions(u1ctx); err == nil {
		t.Fatal("ordinary principal listed all owner partitions")
	}
	if _, err := store.ListWorldChanges(u1ctx, 0, 10); err == nil {
		t.Fatal("ordinary principal read the all-owner change feed")
	}
	if _, err := store.ListWorldChangesPartition(u1ctx, partition, 0, 10); err == nil {
		t.Fatal("ordinary principal read a foreign partition change feed")
	}
	if _, err := store.ListMemoriesPartition(u1ctx, partition, 10); err == nil {
		t.Fatal("ordinary principal read a foreign memory partition")
	}
	if _, err := store.ListPendingEmbeddings(u1ctx, "model", 2, 10); err == nil {
		t.Fatal("ordinary principal read the all-owner embedding backlog")
	}
	if _, acquired, err := store.AcquireMaintenanceLease(u1ctx, MaintenanceLeaseOptions{
		JobName: "embed", LeaseOwner: "forged-worker",
	}); err == nil || acquired {
		t.Fatalf("ordinary principal acquired maintenance lease: acquired=%v err=%v", acquired, err)
	}
	maintenance := WithMaintenanceAccess(context.Background())
	if records, err := store.ListMemoriesPartition(maintenance, partition, 10); err != nil || len(records) != 1 || records[0].ID != "partition-u2" {
		t.Fatalf("maintenance partition records=%+v err=%v", records, err)
	}
}
