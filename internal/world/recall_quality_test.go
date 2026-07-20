package world

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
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
	ctxU1 := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	hits, trace, err := store.RetrieveWithTrace(ctxU1, Query{
		Text: "preferred dark mode", Limit: 3,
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

func TestRecordMemoryFeedbackRejectsUnprovenTraceReferences(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	for _, record := range []MemoryRecord{
		{ID: "feedback_recalled", Scope: MemoryScopeUser, UserID: "u1", Content: "alpha preference marker"},
		{ID: "feedback_not_recalled", Scope: MemoryScopeUser, UserID: "u1", Content: "unrelated zulu record"},
	} {
		if _, _, err := store.Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	ctxU1 := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	hits, trace, err := store.RetrieveWithTrace(ctxU1, Query{Text: "alpha preference marker", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "feedback_recalled" {
		t.Fatalf("hits=%+v", hits)
	}

	tests := []MemoryFeedback{
		{TraceID: "forged-trace", MemoryID: "feedback_recalled", Feedback: "helpful"},
		{TraceID: "forged-trace", Feedback: "missing"},
		{TraceID: trace.TraceID, MemoryID: "feedback_not_recalled", Feedback: "wrong"},
		{TraceID: trace.TraceID, MemoryID: "feedback_recalled", Feedback: "missing"},
	}
	for _, feedback := range tests {
		if _, err := store.RecordMemoryFeedback(ctxU1, feedback); err == nil {
			t.Fatalf("unproven feedback succeeded: %+v", feedback)
		}
	}

	expired := testRetrievalTrace("feedback-expired")
	expired.Rankings[0].ID = "feedback_recalled"
	if _, err := store.PersistRecallTrace(ctxU1, expired, Query{Text: "old query"},
		time.Now().Add(-RecallTraceTTL-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordMemoryFeedback(ctxU1, MemoryFeedback{
		TraceID: expired.TraceID, MemoryID: "feedback_recalled", Feedback: "helpful",
	}); !errors.Is(err, ErrRecallTraceNotFound) {
		t.Fatalf("expired trace feedback err=%v", err)
	}

	ctxU2 := WithPrincipal(context.Background(), Principal{UserID: "u2"})
	if _, err := store.RecordMemoryFeedback(ctxU2, MemoryFeedback{
		TraceID: trace.TraceID, MemoryID: "feedback_recalled", Feedback: "helpful",
	}); !errors.Is(err, ErrRecallTraceNotFound) {
		t.Fatalf("cross-owner trace feedback err=%v", err)
	}
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_feedback`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("rejected feedback rows=%d", count)
	}
}

func TestApplyRecallFeedbackSignalsUsesBoundedDeterministicWeights(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	for _, record := range []MemoryRecord{
		{ID: "memory_feedback_helpful", Scope: MemoryScopeUser, UserID: "u1", Content: "helpful"},
		{ID: "memory_feedback_wrong", Scope: MemoryScopeUser, UserID: "u1", Content: "wrong"},
	} {
		if _, _, err := store.Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	for id, feedback := range map[string]string{
		"memory_feedback_helpful": "helpful",
		"memory_feedback_wrong":   "wrong",
	} {
		if _, err := store.db.Exec(`
			INSERT INTO memory_access_stats(memory_id, last_feedback)
			VALUES (?, ?) ON CONFLICT(memory_id) DO UPDATE SET last_feedback = excluded.last_feedback`,
			id, feedback); err != nil {
			t.Fatal(err)
		}
	}

	hits := []Hit{
		{Source: "memory", ID: "memory_feedback_helpful", Score: 1, ScoreBreakdown: RecallScoreBreakdown{Final: 1}},
		{Source: "memory", ID: "memory_feedback_wrong", Score: 1, ScoreBreakdown: RecallScoreBreakdown{Final: 1}},
		{Source: "journal", ID: "journal_untouched", Score: 1, ScoreBreakdown: RecallScoreBreakdown{Final: 1}},
	}
	if err := store.applyRecallFeedbackSignals(context.Background(), hits); err != nil {
		t.Fatal(err)
	}

	want := []float64{1.05, 0.35, 1}
	for i := range hits {
		if math.Abs(hits[i].Score-want[i]) > 1e-9 {
			t.Fatalf("hit %s score=%f want=%f", hits[i].ID, hits[i].Score, want[i])
		}
		if hits[i].ScoreBreakdown.Feedback != want[i] || hits[i].ScoreBreakdown.Final != hits[i].Score {
			t.Fatalf("hit %s breakdown=%+v", hits[i].ID, hits[i].ScoreBreakdown)
		}
	}
	for _, test := range []struct {
		feedback string
		want     float64
	}{
		{"", 1}, {"helpful", 1.05}, {"irrelevant", 0.8},
		{"stale", 0.55}, {"wrong", 0.35}, {"unexpected", 1},
	} {
		if got := recallFeedbackWeight(test.feedback); got != test.want {
			t.Fatalf("recallFeedbackWeight(%q)=%f want=%f", test.feedback, got, test.want)
		}
	}
}

func TestRecallFeedbackReordersNextRetrievalAndRoundTripsTraceScores(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	for _, record := range []MemoryRecord{
		{ID: "feedback_helpful_e2e", Scope: MemoryScopeUser, UserID: "u1", Content: "quartz editor preference helpful marker"},
		{ID: "feedback_wrong_e2e", Scope: MemoryScopeUser, UserID: "u1", Content: "quartz editor preference wrong marker"},
	} {
		if _, _, err := store.Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	ctx := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	_, firstTrace, err := store.RetrieveWithTrace(ctx, Query{Text: "quartz editor preference", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(firstTrace.Rankings) != 2 {
		t.Fatalf("initial trace rankings=%+v", firstTrace.Rankings)
	}
	for id, label := range map[string]string{
		"feedback_helpful_e2e": "helpful",
		"feedback_wrong_e2e":   "wrong",
	} {
		if _, err := store.RecordMemoryFeedback(ctx, MemoryFeedback{
			TraceID: firstTrace.TraceID, MemoryID: id, Feedback: label,
		}); err != nil {
			t.Fatalf("record %s feedback: %v", label, err)
		}
	}

	hits, trace, err := store.RetrieveWithTrace(ctx, Query{Text: "quartz editor preference", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].ID != "feedback_helpful_e2e" || hits[1].ID != "feedback_wrong_e2e" {
		t.Fatalf("feedback ordering=%v", uniqueMemoryHitIDs(hits))
	}
	wantWeight := map[string]float64{"feedback_helpful_e2e": 1.05, "feedback_wrong_e2e": 0.35}
	for _, hit := range hits {
		if hit.ScoreBreakdown.Feedback != wantWeight[hit.ID] {
			t.Fatalf("hit %s feedback score=%f", hit.ID, hit.ScoreBreakdown.Feedback)
		}
	}
	stored, err := store.GetRecallTrace(ctx, trace.TraceID, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range stored.Items {
		if want, ok := wantWeight[item.ItemID]; ok && item.ScoreBreakdown.Feedback != want {
			t.Fatalf("stored item %s feedback score=%f want=%f", item.ItemID,
				item.ScoreBreakdown.Feedback, want)
		}
	}
	var relations int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_relations`).Scan(&relations); err != nil {
		t.Fatal(err)
	}
	if relations != 0 {
		t.Fatalf("feedback created %d relation(s) without a replacement memory", relations)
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
