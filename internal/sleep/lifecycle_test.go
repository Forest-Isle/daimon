package sleep

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Forest-Isle/daimon/internal/world"
)

func TestLifecycleIncrementalJobDrainsExpiredTraceWithoutWorldChange(t *testing.T) {
	store := openWorldStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	job := NewIncrementalJob(store, NewLifecycleJob(store, world.MemoryGCOptions{
		GracePeriod: 30 * 24 * time.Hour, MaxActivePerOwnerKind: 10_000, Limit: 100,
	}, func() time.Time { return now }), IncrementalJobOptions{
		LeaseOwner: "trace-lifecycle-test", Now: func() time.Time { return now },
		Relevant: func(change world.WorldChange) bool { return change.AggregateKind == "memory" },
	})
	if _, err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}

	maintenance := world.WithMaintenanceAccess(context.Background())
	before, err := store.MaxWorldChangeSeq(maintenance)
	if err != nil {
		t.Fatal(err)
	}
	principal := world.WithPrincipal(context.Background(), world.Principal{UserID: "u1"})
	trace := world.RetrievalTrace{
		TraceID: "sleep-expired-trace", Plan: world.RecallPlan{Intent: world.RecallGeneral},
		Sources: map[string]world.RetrievalSourceTrace{},
	}
	if _, err := store.PersistRecallTrace(principal, trace, world.Query{Text: "expired"},
		now.Add(-world.RecallTraceTTL-time.Hour)); err != nil {
		t.Fatal(err)
	}
	afterPersist, err := store.MaxWorldChangeSeq(maintenance)
	if err != nil || afterPersist != before {
		t.Fatalf("trace persistence changed world feed %d->%d err=%v", before, afterPersist, err)
	}
	report, err := store.RecallTraceStorageReport(maintenance, now)
	if err != nil || report.Total != 1 || report.Expired != 1 {
		t.Fatalf("trace report=%+v err=%v", report, err)
	}

	now = now.Add(time.Second)
	summary, err := job.Run(context.Background())
	if err != nil || !strings.Contains(summary, "deleted 1 recall traces") {
		t.Fatalf("trace-only lifecycle summary=%q err=%v", summary, err)
	}
	report, err = store.RecallTraceStorageReport(maintenance, now)
	if err != nil || report.Total != 0 {
		t.Fatalf("post-cleanup trace report=%+v err=%v", report, err)
	}
	afterCleanup, err := store.MaxWorldChangeSeq(maintenance)
	if err != nil || afterCleanup != before {
		t.Fatalf("trace cleanup changed world feed %d->%d err=%v", before, afterCleanup, err)
	}

	now = now.Add(time.Second)
	if summary, err := job.Run(context.Background()); err != nil || summary != "no relevant world changes" {
		t.Fatalf("drained lifecycle summary=%q err=%v", summary, err)
	}
}
