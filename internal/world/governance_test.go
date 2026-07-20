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
	u2ctx := WithPrincipal(context.Background(), Principal{UserID: "u2", SessionID: "s2"})
	if _, err := store.DecideMemoryCandidate(u2ctx, candidate.ID, true); err == nil {
		t.Fatal("foreign owner accepted candidate")
	}
	memoryID, err := store.DecideMemoryCandidate(u1ctx, candidate.ID, true)
	if err != nil || memoryID != "memory_inferred" {
		t.Fatalf("promote=%q err=%v", memoryID, err)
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

func containsJournal(entries []JournalEntry, id string) bool {
	for _, entry := range entries {
		if entry.ID == id {
			return true
		}
	}
	return false
}

func isNoRows(err error) bool { return err == sql.ErrNoRows }
