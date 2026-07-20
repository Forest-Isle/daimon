package world

import (
	"context"
	"errors"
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
		Err: errors.New("provider unavailable"), FinishedAt: now.Add(70 * time.Second),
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
		state.LastError != "still unavailable" {
		t.Fatalf("failed state=%+v err=%v", state, err)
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
