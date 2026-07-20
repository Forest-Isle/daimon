package world

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
)

func TestMemoryWritePolicySeparatesInferenceFromCanonicalTruth(t *testing.T) {
	tests := []struct {
		name       string
		record     MemoryRecord
		write      MemoryWriteContext
		decision   MemoryWriteDecision
		trust      TrustLevel
		confidence float64
	}{
		{
			name: "model inference requires confirmation", record: MemoryRecord{Content: "user may prefer dark mode"},
			write:    MemoryWriteContext{Actor: ActorModel, EvidenceType: EvidenceModelInference},
			decision: WriteRequestConfirmation, trust: TrustInferred, confidence: 0.35,
		},
		{
			name: "ephemeral inference stays journal only", record: MemoryRecord{Kind: MemoryEpisodic, Content: "one transient event"},
			write:    MemoryWriteContext{Actor: ActorModel, EvidenceType: EvidenceModelInference},
			decision: WriteJournalOnly, trust: TrustInferred, confidence: 0.35,
		},
		{
			name: "explicit user statement is canonical", record: MemoryRecord{Content: "user prefers dark mode"},
			write:    MemoryWriteContext{Actor: ActorModel, EvidenceType: EvidenceUserExplicit, ExplicitUserIntent: true},
			decision: WriteRemember, trust: TrustUserConfirmed, confidence: 0.95,
		},
		{
			name: "verified tool evidence is canonical", record: MemoryRecord{Content: "repository uses Go"},
			write:    MemoryWriteContext{Actor: ActorVerifiedTool, EvidenceType: EvidenceToolVerified},
			decision: WriteRemember, trust: TrustVerified, confidence: 0.95,
		},
		{
			name: "implicit budget degrades to journal", record: MemoryRecord{Content: "fourth inferred fact"},
			write:    MemoryWriteContext{Actor: ActorModel, EvidenceType: EvidenceModelInference, ImplicitWrites: 3, ImplicitWriteLimit: 3},
			decision: WriteJournalOnly, trust: TrustInferred, confidence: 0.25,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := EvaluateMemoryWrite(test.record, test.write)
			if got.Decision != test.decision || got.Record.TrustLevel != test.trust || got.Record.Confidence != test.confidence {
				t.Fatalf("policy=%+v, want decision=%s trust=%s confidence=%v", got, test.decision, test.trust, test.confidence)
			}
		})
	}
}

func TestModelInferenceCandidatePromotionIsOwnerBoundAndAudited(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	body, err := json.Marshal(MemoryRecord{
		ID: "memory_inferred", Kind: MemoryProfile, Scope: MemoryScopeGlobal,
		Content: "user probably prefers deterministic tools",
	})
	if err != nil {
		t.Fatal(err)
	}
	meta := OutcomeMeta{
		Scope: MemoryScopeUser, UserID: "u1", SessionID: "s1",
		Actor: ActorModel, EvidenceType: EvidenceModelInference,
	}
	if err := store.ApplyOutcome(context.Background(), "episode_inferred", []Mutation{{Op: "memory.remember", Body: body}}, "inferred", meta); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetMemory(context.Background(), "memory_inferred"); !isNoRows(err) {
		t.Fatalf("model inference became canonical: %v", err)
	}

	u1ctx := WithPrincipal(context.Background(), Principal{UserID: "u1", SessionID: "s1"})
	candidates, err := store.ListMemoryCandidates(u1ctx, CandidatePending, MemoryOwner{}, 10)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("candidates=%+v err=%v", candidates, err)
	}
	candidate := candidates[0]
	if candidate.Record.Scope != MemoryScopeUser || candidate.Record.UserID != "u1" || candidate.Record.Confidence != 0.35 {
		t.Fatalf("candidate owner/policy=%+v", candidate)
	}
	var proposalState, actionKind, actionRef, sourceKind, sourceRef string
	if err := store.db.QueryRow(`
		SELECT state, action_kind, action_ref, source_kind, source_ref
		FROM proposals WHERE id = ?`, "proposal_"+candidate.ID).Scan(
		&proposalState, &actionKind, &actionRef, &sourceKind, &sourceRef); err != nil {
		t.Fatal(err)
	}
	if proposalState != "pending" || actionKind != "memory_candidate" || actionRef != candidate.ID ||
		sourceKind != "memory_candidate" || sourceRef != candidate.ID {
		t.Fatalf("candidate proposal state=%q action=%s/%s source=%s/%s",
			proposalState, actionKind, actionRef, sourceKind, sourceRef)
	}
	u2ctx := WithPrincipal(context.Background(), Principal{UserID: "u2", SessionID: "s2"})
	if foreign, err := store.ListMemoryCandidates(u2ctx, CandidatePending,
		MemoryOwner{UserID: "u1", SessionID: "s1"}, 10); err != nil || len(foreign) != 0 {
		t.Fatalf("foreign candidate query=%+v err=%v", foreign, err)
	}
	if _, err := store.DecideMemoryCandidate(u2ctx, candidate.ID, true); err == nil {
		t.Fatal("foreign owner accepted candidate")
	}
	memoryID, err := store.DecideMemoryCandidate(u1ctx, candidate.ID, true)
	if err != nil || memoryID != "memory_inferred" {
		t.Fatalf("promote=%q err=%v", memoryID, err)
	}
	var proposalRevision int
	if err := store.db.QueryRow(`SELECT state, revision FROM proposals WHERE id = ?`,
		"proposal_"+candidate.ID).Scan(&proposalState, &proposalRevision); err != nil {
		t.Fatal(err)
	}
	if proposalState != "accepted" || proposalRevision != 2 {
		t.Fatalf("accepted candidate proposal state=%q revision=%d", proposalState, proposalRevision)
	}
	stored, err := store.GetMemory(u1ctx, memoryID)
	if err != nil || stored.TrustLevel != TrustUserConfirmed || stored.ConfirmationState != ConfirmationConfirmed {
		t.Fatalf("promoted=%+v err=%v", stored, err)
	}
	var evidence, decisions, changes int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_evidence WHERE memory_id = ?`, memoryID).Scan(&evidence); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_decisions WHERE candidate_id = ?`, candidate.ID).Scan(&decisions); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM world_changes WHERE aggregate_id IN (?, ?)`, memoryID, candidate.ID).Scan(&changes); err != nil {
		t.Fatal(err)
	}
	if evidence == 0 || decisions < 2 || changes < 3 {
		t.Fatalf("audit evidence=%d decisions=%d changes=%d", evidence, decisions, changes)
	}
}

func TestMemoryCandidateRequiresProposalAndIsPartitionIdempotent(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	modelContext := func(userID string) context.Context {
		ctx := WithPrincipal(context.Background(), Principal{UserID: userID})
		return WithMemoryWriteContext(ctx, MemoryWriteContext{
			Actor: ActorModel, EvidenceType: EvidenceModelInference,
			SourceEpisode: "candidate-partition-episode",
		})
	}
	record := MemoryRecord{ID: "shared-candidate-id", Content: "same inferred preference"}
	u1, err := store.SubmitMemory(modelContext("u1"), record)
	if err != nil || !u1.Created || u1.CandidateID == "" {
		t.Fatalf("u1 result=%+v err=%v", u1, err)
	}
	u1Retry, err := store.SubmitMemory(modelContext("u1"), record)
	if err != nil || u1Retry.Created || u1Retry.CandidateID != u1.CandidateID {
		t.Fatalf("u1 retry=%+v err=%v", u1Retry, err)
	}
	u2, err := store.SubmitMemory(modelContext("u2"), record)
	if err != nil || !u2.Created || u2.CandidateID == "" || u2.CandidateID == u1.CandidateID {
		t.Fatalf("u2 result=%+v err=%v", u2, err)
	}
	var candidates, proposals, proposedChanges int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_candidates`).Scan(&candidates); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM proposals WHERE source_kind='memory_candidate'`).Scan(&proposals); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`
		SELECT COUNT(*) FROM world_changes
		WHERE aggregate_kind='memory_candidate' AND change_kind='proposed'`).Scan(&proposedChanges); err != nil {
		t.Fatal(err)
	}
	if candidates != 2 || proposals != 2 || proposedChanges != 2 {
		t.Fatalf("candidates=%d proposals=%d changes=%d", candidates, proposals, proposedChanges)
	}

	if _, err := store.db.Exec(`DELETE FROM proposals WHERE source_ref = ?`, u1.CandidateID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DecideMemoryCandidate(modelContext("u1"), u1.CandidateID, true); err == nil ||
		!strings.Contains(err.Error(), "no pending review proposal") {
		t.Fatalf("candidate without proposal err=%v", err)
	}
	var state string
	if err := store.db.QueryRow(`SELECT decision_state FROM memory_candidates WHERE id = ?`,
		u1.CandidateID).Scan(&state); err != nil || state != "pending" {
		t.Fatalf("candidate state=%q err=%v", state, err)
	}
	if _, err := store.GetMemory(WithPrincipal(context.Background(), Principal{UserID: "u1"}),
		record.ID); !isNoRows(err) {
		t.Fatalf("proposal-less decision leaked canonical memory: %v", err)
	}
}

func TestExplicitMemoryOutcomeCommitsEvidenceAtomically(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	body, _ := json.Marshal(MemoryRecord{ID: "memory_explicit", Content: "user prefers concise Chinese"})
	meta := OutcomeMeta{
		Scope: MemoryScopeUser, UserID: "u1", Actor: ActorModel,
		EvidenceType: EvidenceUserExplicit, EvidenceRef: "current_user_turn", ExplicitMemoryIntent: true,
	}
	if err := store.ApplyOutcome(context.Background(), "episode_explicit", []Mutation{{Op: "memory.remember", Body: body}}, "saved", meta); err != nil {
		t.Fatal(err)
	}
	record, err := store.GetMemory(context.Background(), "memory_explicit")
	if err != nil || record.UserID != "u1" || record.Scope != MemoryScopeUser || record.Confidence < 0.95 {
		t.Fatalf("record=%+v err=%v", record, err)
	}
	var evidence int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_evidence WHERE memory_id='memory_explicit' AND evidence_type='user_explicit'`).Scan(&evidence); err != nil {
		t.Fatal(err)
	}
	if evidence != 1 {
		t.Fatalf("explicit evidence rows=%d", evidence)
	}

	badBody, _ := json.Marshal(MemoryRecord{ID: "memory_rolled_back", Content: "must roll back"})
	err = store.ApplyOutcome(context.Background(), "episode_rollback", []Mutation{
		{Op: "memory.remember", Body: badBody}, {Op: "unknown.operation"},
	}, "bad", meta)
	if err == nil {
		t.Fatal("invalid outcome succeeded")
	}
	for _, query := range []string{
		`SELECT COUNT(*) FROM memories WHERE id='memory_rolled_back'`,
		`SELECT COUNT(*) FROM memory_evidence WHERE memory_id='memory_rolled_back'`,
		`SELECT COUNT(*) FROM world_changes WHERE aggregate_id='memory_rolled_back'`,
	} {
		var count int
		if err := store.db.QueryRow(query).Scan(&count); err != nil || count != 0 {
			t.Fatalf("rollback query=%q count=%d err=%v", query, count, err)
		}
	}
}

func TestCommitmentAndJournalOwnerPolicy(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	commitmentBody, _ := json.Marshal(Commitment{
		ID: "commitment_private", Scope: MemoryScopeGlobal, Title: "private plan", State: "active",
		Sensitivity: MemoryPrivate,
	})
	meta := OutcomeMeta{Scope: MemoryScopeUser, UserID: "u1", SessionID: "s1", Actor: ActorModel}
	if err := store.ApplyOutcome(context.Background(), "episode_commitment", []Mutation{{Op: "commitment.create", Body: commitmentBody}}, "created", meta); err != nil {
		t.Fatal(err)
	}
	u1ctx := WithPrincipal(context.Background(), Principal{UserID: "u1", SessionID: "s1"})
	u2ctx := WithPrincipal(context.Background(), Principal{UserID: "u2", SessionID: "s2"})
	u1, err := store.ListCommitments(u1ctx, nil, "")
	if err != nil || len(u1) != 1 || u1[0].Scope != MemoryScopeUser || u1[0].UserID != "u1" {
		t.Fatalf("u1 commitments=%+v err=%v", u1, err)
	}
	if u2, err := store.ListCommitments(u2ctx, nil, ""); err != nil || len(u2) != 0 {
		t.Fatalf("u2 commitments=%+v err=%v", u2, err)
	}
	if err := store.UpdateCommitment(u2ctx, "commitment_private", map[string]any{"state": "done"}); err == nil {
		t.Fatal("foreign commitment update succeeded")
	}
	if err := store.UpdateCommitmentCAS(u1ctx, "commitment_private", 1, map[string]any{"state": "done"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateCommitmentCAS(u1ctx, "commitment_private", 1, map[string]any{"state": "dropped"}); err == nil || !strings.Contains(err.Error(), "revision 1") {
		t.Fatalf("stale commitment CAS err=%v", err)
	}

	for _, entry := range []JournalEntry{
		{ID: "journal_private", Kind: "decision", Summary: "private", Scope: "user", UserID: "u1", Sensitivity: MemoryPrivate},
		{ID: "journal_secret", Kind: "decision", Summary: "secret", Scope: "user", UserID: "u1", Sensitivity: MemorySecret},
	} {
		if err := store.AppendJournal(context.Background(), entry); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := store.ListJournal(u1ctx, "", 20)
	if err != nil || !containsJournal(entries, "journal_private") || containsJournal(entries, "journal_secret") {
		t.Fatalf("ordinary u1 journal=%+v err=%v", entries, err)
	}
	secretCtx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: "u1", SessionID: "s1"}, Use: UseToolSearch, IncludeSecret: true,
	})
	entries, err = store.ListJournal(secretCtx, "", 20)
	if err != nil || !containsJournal(entries, "journal_secret") {
		t.Fatalf("explicit secret journal=%+v err=%v", entries, err)
	}
	if entries, err := store.ListJournal(u2ctx, "", 20); err != nil || containsJournal(entries, "journal_private") || containsJournal(entries, "journal_secret") {
		t.Fatalf("foreign journal=%+v err=%v", entries, err)
	}
}

func TestOutcomeMetadataQueriesAreOwnerBoundWithoutDecryptingSecret(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	meta := OutcomeMeta{
		Scope: MemoryScopeUser, UserID: "u1", ParentEpisodeID: "parent-secret",
		Actor: ActorModel, Sensitivity: MemorySecret,
	}
	if err := store.ApplyOutcome(context.Background(), "owner-secret-outcome", nil,
		"secret outcome summary", meta); err != nil {
		t.Fatal(err)
	}
	u1 := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	u2 := WithPrincipal(context.Background(), Principal{UserID: "u2"})
	if exists, err := store.OutcomeExists(u1, "owner-secret-outcome"); err != nil || !exists {
		t.Fatalf("owner outcome exists=%v err=%v", exists, err)
	}
	if exists, err := store.JournalExists(u1, "journal_outcome_owner-secret-outcome"); err != nil || !exists {
		t.Fatalf("owner journal exists=%v err=%v", exists, err)
	}
	if parent, err := store.OutcomeParentEpisodeID(u1, "owner-secret-outcome"); err != nil || parent != "parent-secret" {
		t.Fatalf("owner parent=%q err=%v", parent, err)
	}
	if exists, err := store.OutcomeExists(u2, "owner-secret-outcome"); err != nil || exists {
		t.Fatalf("foreign outcome exists=%v err=%v", exists, err)
	}
	if exists, err := store.JournalExists(u2, "journal_outcome_owner-secret-outcome"); err != nil || exists {
		t.Fatalf("foreign journal exists=%v err=%v", exists, err)
	}
	if parent, err := store.OutcomeParentEpisodeID(u2, "owner-secret-outcome"); err != nil || parent != "" {
		t.Fatalf("foreign parent=%q err=%v", parent, err)
	}
}

func TestDirectMemoryCommandsEmitChangesAndEnforceCAS(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	id, created, err := store.Remember(context.Background(), MemoryRecord{ID: "memory_direct", Content: "direct fact"})
	if err != nil || !created || id != "memory_direct" {
		t.Fatalf("remember=%q/%v err=%v", id, created, err)
	}
	var evidence, changes int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_evidence WHERE memory_id=?`, id).Scan(&evidence); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM world_changes WHERE aggregate_kind='memory' AND aggregate_id=?`, id).Scan(&changes); err != nil {
		t.Fatal(err)
	}
	if evidence != 1 || changes != 1 {
		t.Fatalf("evidence=%d changes=%d", evidence, changes)
	}
	if err := store.ForgetMemoryCAS(context.Background(), id, 99); err == nil {
		t.Fatal("stale forget CAS succeeded")
	}
	record, err := store.GetMemory(context.Background(), id)
	if err != nil || record.Status != MemoryActive {
		t.Fatalf("stale CAS changed record=%+v err=%v", record, err)
	}
	if err := store.ForgetMemoryCAS(context.Background(), id, record.Revision); err != nil {
		t.Fatal(err)
	}
	forgotten, err := store.GetMemory(context.Background(), id)
	if err != nil || forgotten.Status != MemoryForgotten || forgotten.Revision != record.Revision+1 {
		t.Fatalf("forgotten=%+v err=%v", forgotten, err)
	}
}

func TestOrdinaryPrincipalCannotMutateVisibleGlobalAggregates(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	for _, record := range []MemoryRecord{
		{ID: "global-active", Scope: MemoryScopeGlobal, Content: "shared global"},
		{ID: "global-forgotten", Scope: MemoryScopeGlobal, Content: "retired global", Status: MemoryForgotten},
		{ID: "u1-owned", Scope: MemoryScopeUser, UserID: "u1", Content: "owned"},
	} {
		if _, _, err := store.Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateCommitment(context.Background(), Commitment{
		ID: "global-commitment", Scope: MemoryScopeGlobal, Kind: "project",
		Title: "shared", State: "active",
	}); err != nil {
		t.Fatal(err)
	}
	u1ctx := WithPrincipal(context.Background(), Principal{UserID: "u1", SessionID: "s1"})
	if err := store.ForgetMemory(u1ctx, "global-active"); err == nil {
		t.Fatal("ordinary principal forgot a global memory")
	}
	if _, _, err := store.SupersedeMemoryCAS(u1ctx, "global-active", 1,
		MemoryRecord{Content: "forged replacement"}); err == nil {
		t.Fatal("ordinary principal superseded a global memory")
	}
	if err := store.RestoreMemory(u1ctx, "global-forgotten", 1); err == nil {
		t.Fatal("ordinary principal restored a global memory")
	}
	if err := store.PurgeMemory(u1ctx, "global-forgotten", 1, "forged deletion"); err == nil {
		t.Fatal("ordinary principal purged a global memory")
	}
	if err := store.UpdateCommitmentCAS(u1ctx, "global-commitment", 1,
		map[string]any{"state": "done"}); err == nil {
		t.Fatal("ordinary principal updated a global commitment")
	}
	if _, err := store.RelateMemories(u1ctx, MemoryRelation{
		LeftMemoryID: "u1-owned", RightMemoryID: "global-active",
		RelationType: RelationSupports,
	}); err == nil {
		t.Fatal("ordinary principal related an owned memory to global state")
	}

	if err := store.ApplyOutcome(context.Background(), "episode-global-forgery", []Mutation{{
		Op: "memory.forget", Target: "global-active", ExpectedRevision: 1,
	}}, "forged mutation", OutcomeMeta{
		Scope: MemoryScopeUser, UserID: "u1", SessionID: "s1",
		Actor: ActorModel, EvidenceType: EvidenceUserExplicit, ExplicitMemoryIntent: true,
	}); err == nil {
		t.Fatal("user outcome mutated global memory")
	}
	var status MemoryStatus
	if err := store.db.QueryRow(`SELECT status FROM memories WHERE id='global-active'`).Scan(&status); err != nil || status != MemoryActive {
		t.Fatalf("global status=%s err=%v", status, err)
	}
	if exists, err := store.OutcomeExists(context.Background(), "episode-global-forgery"); err != nil || exists {
		t.Fatalf("failed forged outcome persisted: exists=%v err=%v", exists, err)
	}
}

func TestSecretMemoryNeverEntersFTS(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	if _, _, err := store.Remember(context.Background(), MemoryRecord{
		ID: "memory_secret_fts", Content: "correct horse battery staple", Sensitivity: MemorySecret,
	}); err != nil {
		t.Fatal(err)
	}
	var indexed int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memories_fts WHERE memory_id='memory_secret_fts'`).Scan(&indexed); err != nil {
		t.Fatal(err)
	}
	if indexed != 0 {
		t.Fatalf("secret FTS rows=%d", indexed)
	}
}

func TestWriteTimeConflictResolverHandlesCorrectionCoexistenceAndUncertainty(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	base := MemoryRecord{
		ID: "memory_editor_old", Kind: MemoryProfile, Scope: MemoryScopeGlobal,
		Title: "Primary editor", Content: "The user primarily uses Neovim.",
		Metadata: map[string]string{"entity": "user", "attribute": "primary_editor"},
	}
	if _, _, err := store.Remember(context.Background(), base); err != nil {
		t.Fatal(err)
	}
	explicitCtx := WithMemoryWriteContext(context.Background(), MemoryWriteContext{
		Actor: ActorUser, EvidenceType: EvidenceUserExplicit, ExplicitUserIntent: true,
		Reason: "user corrected the current editor",
	})
	corrected, err := store.SubmitMemory(explicitCtx, MemoryRecord{
		ID: "memory_editor_new", Kind: MemoryProfile, Scope: MemoryScopeGlobal,
		Title: "Primary editor", Content: "The user now primarily uses Zed.",
		Metadata: map[string]string{"entity": "user", "attribute": "primary_editor"},
	})
	if err != nil || corrected.MemoryID != "memory_editor_new" || len(corrected.Relations) != 1 {
		t.Fatalf("corrected=%+v err=%v", corrected, err)
	}
	old, err := store.GetMemory(context.Background(), base.ID)
	if err != nil || old.Status != MemorySuperseded {
		t.Fatalf("old=%+v err=%v", old, err)
	}

	for _, record := range []MemoryRecord{
		{
			ID: "memory_music_work", Kind: MemoryProfile, Scope: MemoryScopeGlobal,
			Title: "Music preference", Content: "The user prefers silence while working.",
			Metadata: map[string]string{"entity": "user", "attribute": "music_preference", "context": "work"},
		},
		{
			ID: "memory_music_sport", Kind: MemoryProfile, Scope: MemoryScopeGlobal,
			Title: "Music preference", Content: "The user prefers music while exercising.",
			Metadata: map[string]string{"entity": "user", "attribute": "music_preference", "context": "exercise"},
		},
	} {
		result, err := store.SubmitMemory(explicitCtx, record)
		if err != nil || result.MemoryID != record.ID {
			t.Fatalf("coexist submit=%+v err=%v", result, err)
		}
	}
	var coexist int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_relations WHERE relation_type='coexists' AND decision_state='accepted'`).Scan(&coexist); err != nil {
		t.Fatal(err)
	}
	if coexist != 1 {
		t.Fatalf("coexist relations=%d", coexist)
	}

	verifiedCtx := WithMemoryWriteContext(context.Background(), MemoryWriteContext{
		Actor: ActorVerifiedTool, EvidenceType: EvidenceToolVerified,
	})
	if _, err := store.SubmitMemory(verifiedCtx, MemoryRecord{
		ID: "memory_region_a", Kind: MemorySemantic, Scope: MemoryScopeGlobal,
		Title: "Deployment region", Content: "Deployment is in Shanghai.",
		Metadata: map[string]string{"entity": "deployment", "attribute": "region"},
	}); err != nil {
		t.Fatal(err)
	}
	uncertain, err := store.SubmitMemory(verifiedCtx, MemoryRecord{
		ID: "memory_region_b", Kind: MemorySemantic, Scope: MemoryScopeGlobal,
		Title: "Deployment region", Content: "Deployment is in Beijing.",
		Metadata: map[string]string{"entity": "deployment", "attribute": "region"},
	})
	if err != nil || len(uncertain.Relations) != 1 {
		t.Fatalf("uncertain=%+v err=%v", uncertain, err)
	}
	for _, id := range []string{"memory_region_a", "memory_region_b"} {
		record, err := store.GetMemory(context.Background(), id)
		if err != nil || record.Status != MemoryActive || record.ConflictState != ConflictNeedsReview {
			t.Fatalf("conflicted %s=%+v err=%v", id, record, err)
		}
	}
	var reviewRelations, reviewProposals int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_relations WHERE decision_state='needs_review'`).Scan(&reviewRelations); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM proposals WHERE source_kind='memory_relation' AND state='pending'`).Scan(&reviewProposals); err != nil {
		t.Fatal(err)
	}
	if reviewRelations != 1 || reviewProposals != 1 {
		t.Fatalf("review relations=%d proposals=%d", reviewRelations, reviewProposals)
	}
	if err := store.ResolveMemoryRelation(context.Background(), uncertain.Relations[0], true, "memory_region_b", "verified current region"); err != nil {
		t.Fatal(err)
	}
	regionA, err := store.GetMemory(context.Background(), "memory_region_a")
	if err != nil || regionA.Status != MemorySuperseded {
		t.Fatalf("resolved stale region=%+v err=%v", regionA, err)
	}
	regionB, err := store.GetMemory(context.Background(), "memory_region_b")
	if err != nil || regionB.Status != MemoryActive || regionB.ConflictState != ConflictNone {
		t.Fatalf("resolved canonical region=%+v err=%v", regionB, err)
	}
	var acceptedProposal int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM proposals WHERE source_ref=? AND state='accepted'`, uncertain.Relations[0]).Scan(&acceptedProposal); err != nil {
		t.Fatal(err)
	}
	if acceptedProposal != 1 {
		t.Fatalf("accepted conflict proposals=%d", acceptedProposal)
	}
}

func TestNeedsReviewRelationFailsClosedWithoutProposal(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	verifiedCtx := WithMemoryWriteContext(context.Background(), MemoryWriteContext{
		Actor: ActorVerifiedTool, EvidenceType: EvidenceToolVerified,
	})
	base := MemoryRecord{
		ID: "review-base", Kind: MemorySemantic, Scope: MemoryScopeGlobal,
		Content: "service region is east", Metadata: map[string]string{
			"entity": "service", "attribute": "region",
		},
	}
	if _, err := store.SubmitMemory(verifiedCtx, base); err != nil {
		t.Fatal(err)
	}
	conflict, err := store.SubmitMemory(verifiedCtx, MemoryRecord{
		ID: "review-conflict", Kind: MemorySemantic, Scope: MemoryScopeGlobal,
		Content: "service region is west", Metadata: map[string]string{
			"entity": "service", "attribute": "region",
		},
	})
	if err != nil || len(conflict.Relations) != 1 {
		t.Fatalf("conflict=%+v err=%v", conflict, err)
	}
	relationID := conflict.Relations[0]
	if _, err := store.db.Exec(`DELETE FROM proposals WHERE source_ref = ?`, relationID); err != nil {
		t.Fatal(err)
	}
	if err := store.ResolveMemoryRelation(context.Background(), relationID, true,
		"review-conflict", "operator review"); err == nil ||
		!strings.Contains(err.Error(), "no pending review proposal") {
		t.Fatalf("proposal-less relation resolution err=%v", err)
	}
	relation, err := store.GetMemoryRelation(context.Background(), relationID)
	if err != nil || relation.DecisionState != "needs_review" {
		t.Fatalf("relation=%+v err=%v", relation, err)
	}
	for _, id := range []string{"review-base", "review-conflict"} {
		record, err := store.GetMemory(context.Background(), id)
		if err != nil || record.Status != MemoryActive || record.ConflictState != ConflictNeedsReview {
			t.Fatalf("memory %s=%+v err=%v", id, record, err)
		}
	}
}

func TestConflictProposalIDCollisionRollsBackMemoryWrite(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	verifiedCtx := WithMemoryWriteContext(context.Background(), MemoryWriteContext{
		Actor: ActorVerifiedTool, EvidenceType: EvidenceToolVerified,
	})
	base := MemoryRecord{
		ID: "collision-base", Kind: MemorySemantic, Scope: MemoryScopeGlobal,
		Content: "service region is east", Metadata: map[string]string{
			"entity": "service", "attribute": "region",
		},
	}
	if _, err := store.SubmitMemory(verifiedCtx, base); err != nil {
		t.Fatal(err)
	}
	reviewRelationID := relationID("collision-new", base.ID, RelationUncertain, 2, 2)
	if _, err := store.db.Exec(`
		INSERT INTO proposals (id, title, created_at, action_kind)
		VALUES (?, 'unrelated legacy proposal', 1, 'episode')`, "proposal_"+reviewRelationID); err != nil {
		t.Fatal(err)
	}
	_, err := store.SubmitMemory(verifiedCtx, MemoryRecord{
		ID: "collision-new", Kind: MemorySemantic, Scope: MemoryScopeGlobal,
		Content: "service region is west", Metadata: map[string]string{
			"entity": "service", "attribute": "region",
		},
	})
	if err == nil || !strings.Contains(err.Error(), "is not the pending review") {
		t.Fatalf("conflicting write error=%v", err)
	}
	if _, err := store.GetMemory(context.Background(), "collision-new"); !isNoRows(err) {
		t.Fatalf("failed conflict write left new memory behind: %v", err)
	}
	stored, err := store.GetMemory(context.Background(), base.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Revision != 1 || stored.ConflictState != ConflictNone {
		t.Fatalf("failed conflict write mutated base memory: %+v", stored)
	}
}

func TestRelatedMemoryWriteRejectsStaleRevision(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	if _, _, err := store.Remember(context.Background(), MemoryRecord{ID: "memory_cas_old", Content: "old"}); err != nil {
		t.Fatal(err)
	}
	ctx := WithMemoryWriteContext(context.Background(), MemoryWriteContext{
		Actor: ActorUser, EvidenceType: EvidenceUserExplicit, ExplicitUserIntent: true,
		RelatedMemoryID: "memory_cas_old", RelationHint: RelationSupersedes, ExpectedRevision: 99,
	})
	if _, err := store.SubmitMemory(ctx, MemoryRecord{ID: "memory_cas_new", Content: "new"}); err == nil {
		t.Fatal("stale related-memory write succeeded")
	}
	if _, err := store.GetMemory(context.Background(), "memory_cas_new"); !isNoRows(err) {
		t.Fatalf("stale write leaked new record: %v", err)
	}
}

func containsJournal(entries []JournalEntry, id string) bool {
	for _, entry := range entries {
		if entry.ID == id {
			return true
		}
	}
	return false
}

func isNoRows(err error) bool { return err == sql.ErrNoRows }
