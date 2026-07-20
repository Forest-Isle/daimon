package world

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestPlanRecallInfersStableIntentWeights(t *testing.T) {
	tests := []struct {
		query string
		want  RecallIntent
	}{
		{"what editor does the user prefer", RecallPreference},
		{"how should the database migration workflow run", RecallProcedure},
		{"which commitments are due tomorrow", RecallCommitment},
		{"what happened in the previous deployment", RecallHistory},
		{"I no longer use Java, what changed", RecallCorrection},
		{"SQLite storage", RecallGeneral},
	}
	for _, test := range tests {
		plan := PlanRecall(Query{Text: test.query}, 8)
		if plan.Intent != test.want {
			t.Fatalf("PlanRecall(%q) intent=%s want=%s", test.query, plan.Intent, test.want)
		}
		if plan.CandidateLimit < 8 || plan.DiversityLambda <= 0 || plan.DiversityLambda >= 1 {
			t.Fatalf("invalid plan for %q: %+v", test.query, plan)
		}
	}
}

func TestRecallRerankerAppliesDiversityQuotaAndExplainsScores(t *testing.T) {
	hits := []Hit{
		{Source: "memory", ID: "m1", Kind: "semantic", Title: "SQLite backup procedure", Text: "back up SQLite before migration", Score: 1},
		{Source: "memory", ID: "m2", Kind: "semantic", Title: "SQLite backup checklist", Text: "back up SQLite before migration", Score: 0.98},
		{Source: "memory", ID: "m3", Kind: "semantic", Title: "SQLite backup notes", Text: "back up SQLite before migration", Score: 0.96},
		{Source: "commitment", ID: "c1", Kind: "project", Title: "Complete migration review", Text: "verify the SQLite backup", Score: 0.72},
	}
	for i := range hits {
		hits[i].ScoreBreakdown = RecallScoreBreakdown{Fusion: hits[i].Score, Relevance: 1, Quality: 1, Planner: 1, Final: hits[i].Score}
	}
	plan := PlanRecall(Query{Text: "SQLite migration procedure"}, 3)
	selected, trace, _ := rerankRecallCandidates("SQLite migration procedure", hits, plan, 3)
	if len(selected) != 3 {
		t.Fatalf("selected=%+v", selected)
	}
	memoryCount, commitmentCount := 0, 0
	for _, hit := range selected {
		switch hit.Source {
		case "memory":
			memoryCount++
		case "commitment":
			commitmentCount++
		}
		if hit.ScoreBreakdown.Planner == 0 || hit.ScoreBreakdown.Final != hit.Score {
			t.Fatalf("missing score explanation: %+v", hit)
		}
	}
	if memoryCount > 2 || commitmentCount != 1 {
		t.Fatalf("source quota/diversity not applied: %+v", selected)
	}
	if len(trace) != len(hits) {
		t.Fatalf("trace candidates=%d want=%d", len(trace), len(hits))
	}
}

func TestRetrieveTracksAccessAndOwnerAwareFeedback(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	if _, _, err := store.Remember(context.Background(), MemoryRecord{
		ID: "memory_recall_stats", Kind: MemoryProfile, Scope: MemoryScopeUser,
		UserID: "u1", Title: "Theme preference", Content: "The user prefers dark mode.",
	}); err != nil {
		t.Fatal(err)
	}
	hits, trace, err := store.RetrieveWithTrace(context.Background(), Query{
		Text: "preferred dark mode", UserID: "u1", Limit: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "memory_recall_stats" {
		t.Fatalf("hits=%+v", hits)
	}
	if trace.TraceID == "" || trace.Plan.Intent != RecallPreference || len(trace.Rankings) == 0 {
		t.Fatalf("trace=%+v", trace)
	}
	ctxU1 := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	stats, err := store.GetMemoryAccessStats(ctxU1, "memory_recall_stats")
	if err != nil || stats.RecallCount != 1 || stats.SelectedCount != 1 {
		t.Fatalf("stats=%+v err=%v", stats, err)
	}
	feedbackID, err := store.RecordMemoryFeedback(ctxU1, MemoryFeedback{
		TraceID: trace.TraceID, MemoryID: "memory_recall_stats", Feedback: "helpful",
		Detail: "answered the preference question",
	})
	if err != nil || feedbackID == "" {
		t.Fatalf("feedback id=%q err=%v", feedbackID, err)
	}
	var storedDetail string
	if err := store.db.QueryRow(`SELECT detail FROM memory_feedback WHERE id = ?`, feedbackID).
		Scan(&storedDetail); err != nil {
		t.Fatal(err)
	}
	if storedDetail == "answered the preference question" || !strings.HasPrefix(storedDetail, "sha256:") {
		t.Fatalf("feedback detail retained free text: %q", storedDetail)
	}
	stats, err = store.GetMemoryAccessStats(ctxU1, "memory_recall_stats")
	if err != nil || stats.LastFeedback != "helpful" {
		t.Fatalf("feedback stats=%+v err=%v", stats, err)
	}
	ctxU2 := WithPrincipal(context.Background(), Principal{UserID: "u2"})
	if _, err := store.RecordMemoryFeedback(ctxU2, MemoryFeedback{
		TraceID: trace.TraceID, MemoryID: "memory_recall_stats", Feedback: "wrong",
	}); err == nil {
		t.Fatal("cross-owner feedback succeeded")
	}
	if _, err := store.RecordMemoryFeedback(ctxU1, MemoryFeedback{
		TraceID: trace.TraceID, Feedback: "missing", Detail: "expected a timezone memory",
	}); err != nil {
		t.Fatalf("missing-result feedback: %v", err)
	}
}

func BenchmarkRecallPlannerReranker1K(b *testing.B) {
	hits := make([]Hit, 1000)
	for i := range hits {
		hits[i] = Hit{
			Source: []string{"memory", "journal", "commitment"}[i%3],
			ID:     fmt.Sprintf("candidate_%04d", i), Kind: []string{"semantic", "decision", "project"}[i%3],
			Title: fmt.Sprintf("SQLite migration candidate %d", i), Text: "backup verification and rollout procedure",
			Score:          1 / float64(i+1),
			ScoreBreakdown: RecallScoreBreakdown{Fusion: 1 / float64(i+1), Relevance: 1, Quality: 1, Planner: 1},
		}
	}
	plan := PlanRecall(Query{Text: "how should SQLite migration backup work"}, 12)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		selected, _, _ := rerankRecallCandidates("how should SQLite migration backup work", hits, plan, 12)
		if len(selected) != 12 {
			b.Fatalf("selected=%d", len(selected))
		}
	}
}
