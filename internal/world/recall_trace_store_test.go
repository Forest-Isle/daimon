package world

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func TestRecallTracePersistenceStoresOnlyPrivacySafeProjection(t *testing.T) {
	db := openWorldTestDB(t)
	store := NewStore(db.DB)
	now := time.Date(2026, 7, 20, 10, 30, 0, 123, time.FixedZone("CST", 8*60*60))
	ctx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: "u1", SessionID: "s1"},
		Use:       UsePromptInjection,
	})
	const sensitiveQuery = "my unreleased project is named amber-lantern"
	trace := RetrievalTrace{
		TraceID: "recall-safe", Query: sensitiveQuery,
		Plan:            RecallPlan{Intent: RecallPreference},
		TotalCandidates: 4,
		Sources: map[string]RetrievalSourceTrace{
			"memory_lexical":   {Candidates: 2, LatencyMS: 7, Error: "provider echoed amber-lantern"},
			"journal_semantic": {Candidates: 2, LatencyMS: 11},
		},
		Rankings: []RecallRankTrace{
			{
				Source: "memory", ID: "memory-safe", OriginalRank: 1, SelectedRank: 1,
				ScoreBreakdown: RecallScoreBreakdown{
					Fusion: 0.8, Relevance: 0.9, Quality: 1.1, Planner: 1.2, Feedback: 0.05,
					DiversityPenalty: 0.1, Final: 0.7,
				},
			},
			{
				Source: "journal", ID: "memory-not-a-memory", OriginalRank: 2,
				DropReason: "limit_or_diversity",
				ScoreBreakdown: RecallScoreBreakdown{
					Fusion: 0.4, Relevance: 0.5, Quality: 1, Planner: 1, Final: 0.3,
				},
			},
		},
	}

	record, err := store.PersistRecallTrace(ctx, trace, Query{
		Text: sensitiveQuery,
		// These fields are caller-controlled and must not determine trace owner.
		UserID: "attacker", SessionID: "attacker-session",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := sha256.Sum256([]byte(sensitiveQuery))
	if record.Owner != (Owner{Scope: MemoryScopeSession, UserID: "u1", SessionID: "s1"}) {
		t.Fatalf("owner=%+v", record.Owner)
	}
	if record.DataUse != UsePromptInjection || record.Intent != RecallPreference ||
		record.QueryHash != hex.EncodeToString(wantDigest[:]) || record.QueryBytes != len(sensitiveQuery) {
		t.Fatalf("record metadata=%+v", record)
	}
	if record.CandidateCount != 4 || record.SelectedCount != 1 ||
		record.RankingVersion != RecallRankingVersion {
		t.Fatalf("record counts/version=%+v", record)
	}
	if want := now.UTC().Add(RecallTraceTTL); !record.ExpiresAt.Equal(want) {
		t.Fatalf("expires_at=%s want=%s", record.ExpiresAt, want)
	}
	if !record.CreatedAt.Equal(now.UTC()) {
		t.Fatalf("created_at=%s want=%s", record.CreatedAt, now.UTC())
	}
	if summary := record.SourceSummary["memory_lexical"]; summary.Candidates != 2 || summary.LatencyMS != 7 {
		t.Fatalf("source summary=%+v", summary)
	}

	stored, err := store.GetRecallTrace(ctx, trace.TraceID, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if stored.QueryHash != record.QueryHash || len(stored.Items) != 2 ||
		!stored.CreatedAt.Equal(now.UTC()) || stored.Items[0].ScoreBreakdown.Planner != 1.2 ||
		stored.Items[0].ScoreBreakdown.Feedback != 0.05 ||
		stored.Items[1].DropReason != "limit_or_diversity" {
		t.Fatalf("stored trace=%+v", stored)
	}
	var persistedText string
	if err := db.QueryRow(`
		SELECT t.source_summary_json || '|' ||
		       COALESCE(group_concat(i.source || ':' || i.item_id || ':' || i.drop_reason), '')
		FROM recall_traces t
		LEFT JOIN recall_trace_items i ON i.trace_id = t.id
		WHERE t.id = ? GROUP BY t.id`, trace.TraceID).Scan(&persistedText); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(persistedText, sensitiveQuery) || strings.Contains(persistedText, "amber-lantern") ||
		strings.Contains(persistedText, "provider echoed") {
		t.Fatalf("trace persistence leaked plaintext: %q", persistedText)
	}

	present, err := store.RecallTraceContainsMemory(ctx, trace.TraceID, "memory-safe", now)
	if err != nil || !present {
		t.Fatalf("memory candidate present=%v err=%v", present, err)
	}
	present, err = store.RecallTraceContainsMemory(ctx, trace.TraceID, "memory-not-a-memory", now)
	if err != nil || present {
		t.Fatalf("journal id accepted as memory present=%v err=%v", present, err)
	}
}

func TestRecallTraceAccessIsExactOwnerScoped(t *testing.T) {
	db := openWorldTestDB(t)
	store := NewStore(db.DB)
	now := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	u1 := WithPrincipal(context.Background(), Principal{UserID: "u1", SessionID: "s1"})
	u2 := WithPrincipal(context.Background(), Principal{UserID: "u2", SessionID: "s2"})
	trace := testRetrievalTrace("recall-u1")
	record, err := store.PersistRecallTrace(u1, trace, Query{Text: "private preference"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetRecallTrace(u2, trace.TraceID, now); !errors.Is(err, ErrRecallTraceNotFound) {
		t.Fatalf("cross-owner get err=%v", err)
	}
	if _, err := store.RecallTraceContainsMemory(u2, trace.TraceID, "memory-1", now); !errors.Is(err, ErrRecallTraceNotFound) {
		t.Fatalf("cross-owner validation err=%v", err)
	}
	// Exact partitioning also prevents the same user from dropping the session
	// boundary when reading session-owned query metadata.
	userOnly := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	if _, err := store.GetRecallTrace(userOnly, trace.TraceID, now); !errors.Is(err, ErrRecallTraceNotFound) {
		t.Fatalf("cross-session get err=%v", err)
	}

	forged := record
	forged.ID = "recall-forged-owner"
	forged.Owner = Owner{Scope: MemoryScopeUser, UserID: "u2"}
	if err := store.SaveRecallTrace(u1, forged); err == nil {
		t.Fatal("saved trace with forged owner")
	}
	var forgedRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM recall_traces WHERE id = ?`, forged.ID).Scan(&forgedRows); err != nil {
		t.Fatal(err)
	}
	if forgedRows != 0 {
		t.Fatal("forged trace was written")
	}
	if _, err := store.PersistRecallTrace(context.Background(),
		testRetrievalTrace("recall-maintenance-write"), Query{Text: "query"}, now); err == nil {
		t.Fatal("all-owner maintenance context persisted a trace")
	}
	if _, err := store.GetRecallTrace(WithMaintenanceAccess(context.Background()), trace.TraceID, now); err == nil {
		t.Fatal("all-owner maintenance context read a trace")
	}
}

func TestRecallTraceExpiryAndMaintenanceCleanup(t *testing.T) {
	db := openWorldTestDB(t)
	store := NewStore(db.DB)
	ctx := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	firstNow := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	secondNow := firstNow.Add(24 * time.Hour)
	first := testRetrievalTrace("recall-expired")
	second := testRetrievalTrace("recall-live")
	if _, err := store.PersistRecallTrace(ctx, first, Query{Text: "first"}, firstNow); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PersistRecallTrace(ctx, second, Query{Text: "second"}, secondNow); err != nil {
		t.Fatal(err)
	}
	firstExpiry := firstNow.Add(RecallTraceTTL)
	if _, err := store.GetRecallTrace(ctx, first.TraceID, firstExpiry); !errors.Is(err, ErrRecallTraceNotFound) {
		t.Fatalf("trace remained readable at expiry: %v", err)
	}
	if _, err := store.CleanupExpiredRecallTraces(ctx, firstExpiry.Add(time.Hour)); err == nil {
		t.Fatal("ordinary principal ran all-owner trace cleanup")
	}
	deleted, err := store.CleanupExpiredRecallTraces(
		WithMaintenanceAccess(context.Background()), firstExpiry.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("deleted=%d want=1", deleted)
	}
	if _, err := store.GetRecallTrace(ctx, second.TraceID, firstExpiry.Add(time.Hour)); err != nil {
		t.Fatalf("live trace removed: %v", err)
	}
	var expiredParents, expiredItems int
	if err := db.QueryRow(`SELECT COUNT(*) FROM recall_traces WHERE id = ?`, first.TraceID).
		Scan(&expiredParents); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM recall_trace_items WHERE trace_id = ?`, first.TraceID).
		Scan(&expiredItems); err != nil {
		t.Fatal(err)
	}
	if expiredParents != 0 || expiredItems != 0 {
		t.Fatalf("expired trace retained parent=%d items=%d", expiredParents, expiredItems)
	}
}

func TestBuildRecallTraceRecordRejectsContentBearingOrInvalidMetadata(t *testing.T) {
	ctx := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	now := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	trace := testRetrievalTrace("recall-invalid")
	trace.Rankings[0].DropReason = "memory says the private value"
	if _, err := BuildRecallTraceRecord(ctx, trace, Query{Text: "query"}, now); err == nil {
		t.Fatal("free-form drop reason crossed persistence boundary")
	}
	trace = testRetrievalTrace("recall-invalid-source")
	trace.Sources = map[string]RetrievalSourceTrace{
		"source contains plaintext": {Candidates: 1},
	}
	if _, err := BuildRecallTraceRecord(ctx, trace, Query{Text: "query"}, now); err == nil {
		t.Fatal("free-form source label crossed persistence boundary")
	}
	trace = testRetrievalTrace("recall-invalid-feedback-score")
	trace.Rankings[0].ScoreBreakdown.Feedback = math.NaN()
	if _, err := BuildRecallTraceRecord(ctx, trace, Query{Text: "query"}, now); err == nil {
		t.Fatal("non-finite feedback score crossed persistence boundary")
	}
}

func testRetrievalTrace(id string) RetrievalTrace {
	return RetrievalTrace{
		TraceID: id,
		Plan:    RecallPlan{Intent: RecallGeneral},
		Sources: map[string]RetrievalSourceTrace{
			"memory_lexical": {Candidates: 1, LatencyMS: 2},
		},
		TotalCandidates: 1,
		Rankings: []RecallRankTrace{
			{
				Source: "memory", ID: "memory-1", OriginalRank: 1, SelectedRank: 1,
				ScoreBreakdown: RecallScoreBreakdown{
					Fusion: 1, Relevance: 1, Quality: 1, Planner: 1, Final: 1,
				},
			},
		},
	}
}
