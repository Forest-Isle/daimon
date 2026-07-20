package sleep

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Forest-Isle/daimon/internal/world"
)

type countingMaintenanceJob struct {
	name  string
	runs  int
	err   error
	batch [][]world.WorldChange
}

func (j *countingMaintenanceJob) Name() string { return j.name }
func (j *countingMaintenanceJob) Run(ctx context.Context) (string, error) {
	j.runs++
	j.batch = append(j.batch, MaintenanceChanges(ctx))
	return "ran maintenance", j.err
}

func TestIncrementalJobRunsFirstPassAndOnlyRelevantChangesAfterward(t *testing.T) {
	store := openWorldStore(t)
	now := time.Date(2032, 1, 1, 0, 0, 0, 0, time.UTC)
	job := &countingMaintenanceJob{name: "incremental-test"}
	wrapped := NewIncrementalJob(store, job, IncrementalJobOptions{
		LeaseOwner: "test-worker", Now: func() time.Time { return now },
		Relevant: func(change world.WorldChange) bool { return change.AggregateKind == "journal" },
	})
	if summary, err := wrapped.Run(context.Background()); err != nil || summary != "ran maintenance" || job.runs != 1 {
		t.Fatalf("first summary=%q runs=%d err=%v", summary, job.runs, err)
	}
	now = now.Add(time.Second)
	if summary, err := wrapped.Run(context.Background()); err != nil ||
		summary != "no relevant world changes" || job.runs != 1 {
		t.Fatalf("no-change summary=%q runs=%d err=%v", summary, job.runs, err)
	}
	if err := store.AppendJournal(context.Background(), world.JournalEntry{
		ID: "incremental_journal", Kind: "outcome", Summary: "changed",
	}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, err := wrapped.Run(context.Background()); err != nil || job.runs != 2 ||
		len(job.batch[1]) != 1 || job.batch[1][0].AggregateID != "incremental_journal" {
		t.Fatalf("journal run=%d batch=%+v err=%v", job.runs, job.batch, err)
	}
	if _, _, err := store.Remember(context.Background(), world.MemoryRecord{
		ID: "incremental_memory", Content: "unrelated memory",
	}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, err := wrapped.Run(context.Background()); err != nil || job.runs != 2 {
		t.Fatalf("unrelated change runs=%d err=%v", job.runs, err)
	}
	state, err := store.GetMaintenanceJobState(context.Background(), job.name, "")
	if err != nil {
		t.Fatal(err)
	}
	high, err := store.MaxWorldChangeSeq(context.Background())
	if err != nil || state.Cursor != high {
		t.Fatalf("state cursor=%d high=%d err=%v", state.Cursor, high, err)
	}
}

func TestIncrementalJobPersistsFailureAndHonorsBackoff(t *testing.T) {
	store := openWorldStore(t)
	now := time.Date(2032, 2, 1, 0, 0, 0, 0, time.UTC)
	job := &countingMaintenanceJob{name: "failing-test", err: errors.New("llm offline")}
	wrapped := NewIncrementalJob(store, job, IncrementalJobOptions{
		LeaseOwner: "test-worker", Now: func() time.Time { return now }, BaseBackoff: time.Minute,
	})
	if _, err := wrapped.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "llm offline") {
		t.Fatalf("first failure err=%v", err)
	}
	if summary, err := wrapped.Run(context.Background()); err != nil ||
		!strings.Contains(summary, "retry backoff") || job.runs != 1 {
		t.Fatalf("backoff summary=%q runs=%d err=%v", summary, job.runs, err)
	}
	state, err := store.GetMaintenanceJobState(context.Background(), job.name, "")
	if err != nil || state.ConsecutiveFailures != 1 || state.LastError != "maintenance job failed" {
		t.Fatalf("failure state=%+v err=%v", state, err)
	}
}

type contextDeadlineJob struct{}

func (contextDeadlineJob) Name() string           { return "deadline" }
func (contextDeadlineJob) Timeout() time.Duration { return 5 * time.Millisecond }
func (contextDeadlineJob) Run(ctx context.Context) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

func TestRunnerAppliesPerJobTimeout(t *testing.T) {
	report := NewRunner(contextDeadlineJob{}).Run(context.Background())
	if len(report.Results) != 1 || !errors.Is(report.Results[0].Err, context.DeadlineExceeded) {
		t.Fatalf("timeout report=%+v", report)
	}
}

func TestIncrementalDigestDoesNotCallLLMWithoutInputChanges(t *testing.T) {
	store := openWorldStore(t)
	if err := store.AppendJournal(context.Background(), world.JournalEntry{
		ID: "digest-change", Kind: "outcome", Summary: "completed relevant work",
	}); err != nil {
		t.Fatal(err)
	}
	summarizer := &recordingDigestSummarizer{}
	now := time.Date(2034, 1, 1, 0, 0, 0, 0, time.UTC)
	job := NewIncrementalJob(store, NewDigestJob(store, summarizer), IncrementalJobOptions{
		LeaseOwner: "digest-worker", Now: func() time.Time { return now },
		Relevant: func(change world.WorldChange) bool {
			return change.AggregateKind == "journal" ||
				(change.AggregateKind == "memory" && !strings.HasPrefix(change.AggregateID, digestMemoryID))
		},
	})
	if _, err := job.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(summarizer.inputs) != 1 {
		t.Fatalf("first digest calls=%d", len(summarizer.inputs))
	}
	now = now.Add(time.Second)
	if summary, err := job.Run(context.Background()); err != nil ||
		summary != "no relevant world changes" || len(summarizer.inputs) != 1 {
		t.Fatalf("second summary=%q calls=%d err=%v", summary, len(summarizer.inputs), err)
	}
}

func TestOwnerIncrementalJobMaintainsIndependentOwnerCursors(t *testing.T) {
	store := openWorldStore(t)
	for _, record := range []world.MemoryRecord{
		{ID: "owner-job-u1", Scope: world.MemoryScopeUser, UserID: "u1", Content: "one"},
		{ID: "owner-job-u2", Scope: world.MemoryScopeUser, UserID: "u2", Content: "two"},
	} {
		if _, _, err := store.Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2035, 1, 1, 0, 0, 0, 0, time.UTC)
	job := &countingMaintenanceJob{name: "owner-job"}
	wrapped := NewOwnerIncrementalJob(store, job, IncrementalJobOptions{
		LeaseOwner: "owner-worker", Now: func() time.Time { return now },
		Relevant: func(change world.WorldChange) bool { return change.AggregateKind == "memory" },
	})
	if _, err := wrapped.Run(context.Background()); err != nil || job.runs != 2 {
		t.Fatalf("first owner runs=%d err=%v batches=%+v", job.runs, err, job.batch)
	}
	for _, batch := range job.batch {
		owners := map[string]bool{}
		for _, change := range batch {
			owners[change.Owner.UserID] = true
		}
		if len(owners) > 1 {
			t.Fatalf("owner batch mixed principals: %+v", batch)
		}
	}
	if _, _, err := store.Remember(context.Background(), world.MemoryRecord{
		ID: "owner-job-u1-next", Scope: world.MemoryScopeUser, UserID: "u1", Content: "next",
	}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, err := wrapped.Run(context.Background()); err != nil || job.runs != 3 {
		t.Fatalf("second owner runs=%d err=%v", job.runs, err)
	}
	u1 := world.MemoryPartition{Scope: world.MemoryScopeUser, UserID: "u1"}
	u2 := world.MemoryPartition{Scope: world.MemoryScopeUser, UserID: "u2"}
	u1State, err := store.GetMaintenanceJobState(context.Background(), job.name, u1.Key())
	if err != nil {
		t.Fatal(err)
	}
	u2State, err := store.GetMaintenanceJobState(context.Background(), job.name, u2.Key())
	if err != nil {
		t.Fatal(err)
	}
	if u1State.Cursor <= u2State.Cursor {
		t.Fatalf("owner cursors u1=%d u2=%d", u1State.Cursor, u2State.Cursor)
	}
}
