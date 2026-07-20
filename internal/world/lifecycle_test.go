package world

import (
	"context"
	"errors"
	"testing"
	"time"

	"database/sql"
)

func TestMemoryLifecyclePlansDryRunsAndExecutesTTLQuotaAndGrace(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	now := time.Date(2030, 1, 31, 12, 0, 0, 0, time.UTC)
	records := []MemoryRecord{
		{ID: "expired", Kind: MemorySemantic, Scope: MemoryScopeUser, UserID: "u1", Content: "expired", Importance: 10, ExpiresAt: now.Add(-time.Hour).Format(time.RFC3339)},
		{ID: "quota_low", Kind: MemorySemantic, Scope: MemoryScopeUser, UserID: "u1", Content: "low", Importance: 1, UpdatedAt: now.Add(-72 * time.Hour).Format(time.RFC3339)},
		{ID: "quota_mid", Kind: MemorySemantic, Scope: MemoryScopeUser, UserID: "u1", Content: "mid", Importance: 5, UpdatedAt: now.Add(-48 * time.Hour).Format(time.RFC3339)},
		{ID: "quota_high", Kind: MemorySemantic, Scope: MemoryScopeUser, UserID: "u1", Content: "high", Importance: 9, UpdatedAt: now.Add(-24 * time.Hour).Format(time.RFC3339)},
		{ID: "grace_elapsed", Kind: MemoryProfile, Scope: MemoryScopeUser, UserID: "u1", Content: "retired", Status: MemoryForgotten, ValidTo: now.Add(-40 * 24 * time.Hour).Format(time.RFC3339)},
	}
	for _, record := range records {
		if _, _, err := store.Remember(context.Background(), record); err != nil {
			t.Fatalf("remember %s: %v", record.ID, err)
		}
	}
	options := MemoryGCOptions{
		Now: now, GracePeriod: 30 * 24 * time.Hour,
		MaxActivePerOwnerKind: 2, Limit: 100, DryRun: true,
	}
	report, err := store.RunMemoryGC(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Actions) != 3 || !hasLifecycleAction(report.Actions, "expired", "forget") ||
		!hasLifecycleAction(report.Actions, "quota_low", "forget") ||
		!hasLifecycleAction(report.Actions, "grace_elapsed", "purge") {
		t.Fatalf("dry-run actions=%+v", report.Actions)
	}
	if record, err := store.GetMemory(context.Background(), "expired"); err != nil || record.Status != MemoryActive {
		t.Fatalf("dry run mutated expired memory: %+v err=%v", record, err)
	}
	options.DryRun = false
	report, err = store.RunMemoryGC(context.Background(), options)
	if err != nil || report.Forgotten != 2 || report.Purged != 1 {
		t.Fatalf("GC report=%+v err=%v", report, err)
	}
	for _, id := range []string{"expired", "quota_low"} {
		record, err := store.GetMemory(context.Background(), id)
		if err != nil || record.Status != MemoryForgotten || record.StorageTier != StorageWarm {
			t.Fatalf("%s=%+v err=%v", id, record, err)
		}
	}
	if _, err := store.GetMemory(context.Background(), "grace_elapsed"); !isNoRows(err) {
		t.Fatalf("purged memory still exists: %v", err)
	}
	var audits int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_purge_audit WHERE memory_id='grace_elapsed'`).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("purge audits=%d err=%v", audits, err)
	}
}

func TestMemoryPurgeCascadesAndBulkForgetRespectsOwner(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	for _, record := range []MemoryRecord{
		{ID: "u1_a", Scope: MemoryScopeUser, UserID: "u1", Content: "alpha"},
		{ID: "u1_b", Scope: MemoryScopeUser, UserID: "u1", Content: "beta"},
		{ID: "u2_a", Scope: MemoryScopeUser, UserID: "u2", Content: "other owner"},
	} {
		if _, _, err := store.Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetEmbedding(context.Background(), EmbeddingTargetMemory,
		"u1_a", []float32{1, 0}, "purge-model"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RebuildVectorIndex(context.Background(), "purge-model", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RelateMemories(context.Background(), MemoryRelation{
		LeftMemoryID: "u1_a", RightMemoryID: "u1_b", RelationType: RelationSupports,
		DecisionState: "accepted", Confidence: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO memory_access_stats(memory_id, recall_count) VALUES ('u1_a', 2)`); err != nil {
		t.Fatal(err)
	}
	ctxU1 := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	_, trace, err := store.RetrieveWithTrace(ctxU1, Query{Text: "alpha", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordMemoryFeedback(ctxU1, MemoryFeedback{
		TraceID: trace.TraceID, MemoryID: "u1_a", Feedback: "stale",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ForgetMemory(context.Background(), "u1_a"); err != nil {
		t.Fatal(err)
	}
	forgotten, err := store.GetMemory(context.Background(), "u1_a")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PurgeMemory(context.Background(), "u1_a", forgotten.Revision, "user requested permanent deletion"); err != nil {
		t.Fatal(err)
	}
	for table, column := range map[string]string{
		"memory_evidence": "memory_id", "memory_access_stats": "memory_id",
		"memory_feedback": "memory_id", "vector_index_entries": "aggregate_id",
	} {
		var count int
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE ` + column + `='u1_a'`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s rows=%d err=%v", table, count, err)
		}
	}
	var relations int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_relations WHERE left_memory_id='u1_a' OR right_memory_id='u1_a'`).Scan(&relations); err != nil || relations != 0 {
		t.Fatalf("relations=%d err=%v", relations, err)
	}

	request := BulkForgetRequest{
		Owner: Owner{Scope: MemoryScopeUser, UserID: "u1"}, Reason: "reset profile", DryRun: true,
	}
	ids, err := store.BulkForgetMemories(context.Background(), request)
	if err != nil || len(ids) != 1 || ids[0] != "u1_b" {
		t.Fatalf("dry-run ids=%v err=%v", ids, err)
	}
	request.DryRun = false
	if _, err := store.BulkForgetMemories(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	u1, _ := store.GetMemory(context.Background(), "u1_b")
	u2, _ := store.GetMemory(context.Background(), "u2_a")
	if u1.Status != MemoryForgotten || u2.Status != MemoryActive {
		t.Fatalf("owner isolation u1=%+v u2=%+v", u1, u2)
	}
	storage, err := store.MemoryStorageReport(context.Background())
	if err != nil || storage.Total != 2 || storage.Forgotten != 1 || storage.Active != 1 {
		t.Fatalf("storage=%+v err=%v", storage, err)
	}
}

func TestBulkForgetErasesExactOwnerIncludingSecretWithoutContentKey(t *testing.T) {
	db := openWorldTestDB(t)
	writer := NewStore(db.DB)
	for _, record := range []MemoryRecord{
		{ID: "erase-public", Scope: MemoryScopeUser, UserID: "u1", Content: "public"},
		{ID: "erase-private", Scope: MemoryScopeUser, UserID: "u1", Content: "private", Sensitivity: MemoryPrivate},
		{ID: "erase-secret", Scope: MemoryScopeUser, UserID: "u1", Content: "secret", Sensitivity: MemorySecret},
		{ID: "keep-other", Scope: MemoryScopeUser, UserID: "u2", Content: "other"},
		{ID: "keep-global", Scope: MemoryScopeGlobal, Content: "global"},
	} {
		if _, _, err := writer.Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("DAIMON_MEMORY_SECRET_KEY", "")
	eraser := NewStore(db.DB)
	u1ctx := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	ids, err := eraser.BulkForgetMemories(u1ctx, BulkForgetRequest{
		Owner: Owner{Scope: MemoryScopeUser, UserID: "u1"}, Reason: "account reset",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"erase-private", "erase-public", "erase-secret"}
	if len(ids) != len(want) {
		t.Fatalf("ids=%v want=%v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids=%v want=%v", ids, want)
		}
	}
	for id, wantStatus := range map[string]MemoryStatus{
		"erase-public": MemoryForgotten, "erase-private": MemoryForgotten,
		"erase-secret": MemoryForgotten, "keep-other": MemoryActive,
		"keep-global": MemoryActive,
	} {
		var status MemoryStatus
		if err := db.QueryRow(`SELECT status FROM memories WHERE id = ?`, id).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != wantStatus {
			t.Fatalf("%s status=%s want=%s", id, status, wantStatus)
		}
	}
}

func TestLifecycleGCHandlesSecretMetadataWithoutDecryptingContent(t *testing.T) {
	db := openWorldTestDB(t)
	writer := NewStore(db.DB)
	now := time.Date(2035, 6, 1, 0, 0, 0, 0, time.UTC)
	for _, record := range []MemoryRecord{
		{ID: "secret-expired", Scope: MemoryScopeUser, UserID: "u1", Content: "expired secret",
			Sensitivity: MemorySecret, ExpiresAt: now.Add(-time.Hour).Format(time.RFC3339)},
		{ID: "secret-grace-elapsed", Scope: MemoryScopeUser, UserID: "u1", Content: "old secret",
			Sensitivity: MemorySecret, Status: MemoryForgotten,
			ValidTo: now.Add(-40 * 24 * time.Hour).Format(time.RFC3339)},
	} {
		if _, _, err := writer.Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DAIMON_MEMORY_SECRET_KEY", "")
	keyless := NewStore(db.DB)
	report, err := keyless.RunMemoryGC(WithMaintenanceAccess(context.Background()), MemoryGCOptions{
		Now: now, GracePeriod: 30 * 24 * time.Hour, Limit: 10,
	})
	if err != nil || report.Forgotten != 1 || report.Purged != 1 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	var status MemoryStatus
	if err := db.QueryRow(`SELECT status FROM memories WHERE id = 'secret-expired'`).Scan(&status); err != nil || status != MemoryForgotten {
		t.Fatalf("expired status=%s err=%v", status, err)
	}
	var remaining int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memories WHERE id = 'secret-grace-elapsed'`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("purged remaining=%d err=%v", remaining, err)
	}
}

func TestMemoryLifecycleExpiresCandidateAndReviewProposalTogether(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := WithMemoryWriteContext(context.Background(), MemoryWriteContext{
		Actor: ActorModel, EvidenceType: EvidenceModelInference,
	})
	result, err := store.SubmitMemory(ctx, MemoryRecord{
		ID: "candidate-expiry-memory", Content: "inferred candidate awaiting review",
	})
	if err != nil || result.CandidateID == "" {
		t.Fatalf("candidate=%+v err=%v", result, err)
	}
	now := time.Date(2036, 1, 2, 12, 0, 0, 0, time.UTC)
	if _, err := store.db.Exec(`UPDATE memory_candidates SET expires_at = ? WHERE id = ?`,
		now.Add(-time.Hour).Format(time.RFC3339), result.CandidateID); err != nil {
		t.Fatal(err)
	}
	maintenance := WithMaintenanceAccess(context.Background())
	report, err := store.RunMemoryGC(maintenance, MemoryGCOptions{Now: now, DryRun: true})
	if err != nil || report.ExpiredCandidates != 1 {
		t.Fatalf("dry-run report=%+v err=%v", report, err)
	}
	var candidateState, proposalState string
	if err := store.db.QueryRow(`SELECT decision_state FROM memory_candidates WHERE id = ?`,
		result.CandidateID).Scan(&candidateState); err != nil || candidateState != "pending" {
		t.Fatalf("dry-run candidate state=%q err=%v", candidateState, err)
	}
	report, err = store.RunMemoryGC(maintenance, MemoryGCOptions{Now: now})
	if err != nil || report.ExpiredCandidates != 1 {
		t.Fatalf("apply report=%+v err=%v", report, err)
	}
	var candidateDecidedAt string
	if err := store.db.QueryRow(`
		SELECT decision_state, COALESCE(decided_at, '')
		FROM memory_candidates WHERE id = ?`, result.CandidateID).
		Scan(&candidateState, &candidateDecidedAt); err != nil {
		t.Fatal(err)
	}
	var proposalDecidedAt int64
	if err := store.db.QueryRow(`SELECT state, decided_at FROM proposals WHERE source_ref = ?`,
		result.CandidateID).Scan(&proposalState, &proposalDecidedAt); err != nil {
		t.Fatal(err)
	}
	if candidateState != "expired" || proposalState != "expired" {
		t.Fatalf("candidate=%q proposal=%q", candidateState, proposalState)
	}
	if candidateDecidedAt != maintenanceTime(now) || proposalDecidedAt != now.Unix() {
		t.Fatalf("candidate decided_at=%q proposal decided_at=%d", candidateDecidedAt, proposalDecidedAt)
	}
	if _, err := store.DecideMemoryCandidate(context.Background(), result.CandidateID, true); err == nil {
		t.Fatal("expired candidate was accepted")
	}
	if _, err := store.GetMemory(context.Background(), "candidate-expiry-memory"); !isNoRows(err) {
		t.Fatalf("expired candidate produced canonical memory: %v", err)
	}
}

func TestBulkForgetRollsBackEveryMemoryWhenOneCASUpdateFails(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	for _, id := range []string{"rollback-a", "rollback-b"} {
		if _, _, err := store.Remember(context.Background(), MemoryRecord{
			ID: id, Scope: MemoryScopeUser, UserID: "u1", Content: id,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`
		CREATE TRIGGER fail_second_bulk_forget
		BEFORE UPDATE OF status ON memories
		WHEN OLD.id = 'rollback-b' AND NEW.status = 'forgotten'
		BEGIN
			SELECT RAISE(ABORT, 'forced bulk failure');
		END`); err != nil {
		t.Fatal(err)
	}

	u1ctx := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	if _, err := store.BulkForgetMemories(u1ctx, BulkForgetRequest{
		Owner: Owner{Scope: MemoryScopeUser, UserID: "u1"}, Reason: "rollback test",
	}); err == nil {
		t.Fatal("bulk forget unexpectedly succeeded")
	}
	var active, changes int
	if err := store.db.QueryRow(`
		SELECT COUNT(*) FROM memories
		WHERE id IN ('rollback-a', 'rollback-b') AND status = 'active'`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`
		SELECT COUNT(*) FROM world_changes
		WHERE aggregate_id IN ('rollback-a', 'rollback-b') AND change_kind = 'bulk_forgotten'`).Scan(&changes); err != nil {
		t.Fatal(err)
	}
	if active != 2 || changes != 0 {
		t.Fatalf("partial bulk transaction persisted: active=%d changes=%d", active, changes)
	}
}

func TestMemoryLifecycleAdminAndOwnerBoundaries(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	for _, record := range []MemoryRecord{
		{ID: "owner_u1_public", Scope: MemoryScopeUser, UserID: "u1", Content: "u1 public"},
		{ID: "owner_u1_private", Scope: MemoryScopeUser, UserID: "u1", Content: "u1 private", Sensitivity: MemoryPrivate},
		{ID: "owner_u1_secret", Scope: MemoryScopeUser, UserID: "u1", Content: "u1 secret", Sensitivity: MemorySecret},
		{ID: "owner_u2_public", Scope: MemoryScopeUser, UserID: "u2", Content: "u2 public"},
		{ID: "owner_global", Scope: MemoryScopeGlobal, Content: "global public"},
	} {
		if _, _, err := store.Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	u1ctx := WithPrincipal(context.Background(), Principal{UserID: "u1", SessionID: "s1"})
	report, err := store.MemoryStorageReport(u1ctx)
	if err != nil || report.Total != 3 || report.Public != 2 || report.Private != 1 ||
		report.Secret != 0 || report.DatabaseBytes != 0 {
		t.Fatalf("u1 storage report=%+v err=%v", report, err)
	}
	secretCtx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: "u1", SessionID: "s1"},
		Use:       UseToolSearch, IncludeSecret: true,
	})
	report, err = store.MemoryStorageReport(secretCtx)
	if err != nil || report.Total != 4 || report.Secret != 1 || report.DatabaseBytes != 0 {
		t.Fatalf("u1 secret storage report=%+v err=%v", report, err)
	}
	if _, err := store.BulkForgetMemories(u1ctx, BulkForgetRequest{
		IDs: []string{"owner_global"}, Reason: "must not mutate shared global state",
	}); err == nil {
		t.Fatal("ordinary principal bulk-forgot a global memory")
	}
	if _, err := store.BulkForgetMemories(u1ctx, BulkForgetRequest{
		IDs: []string{"owner_u2_public"}, Reason: "must not mutate another user",
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("foreign bulk forget err=%v", err)
	}
	if _, err := store.PlanMemoryGC(u1ctx, MemoryGCOptions{}); err == nil {
		t.Fatal("ordinary principal acquired all-owner GC")
	}
}

func hasLifecycleAction(actions []MemoryLifecycleAction, id, action string) bool {
	for _, candidate := range actions {
		if candidate.MemoryID == id && candidate.Action == action {
			return true
		}
	}
	return false
}
