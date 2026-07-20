package world

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Forest-Isle/daimon/internal/store"
)

func openWorldTestDB(t *testing.T) *store.DB {
	t.Helper()
	t.Setenv("DAIMON_MEMORY_SECRET_KEY", strings.Repeat("01", 32))
	db, err := store.Open(filepath.Join(t.TempDir(), "world.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestApplyBatchAndRollback(t *testing.T) {
	db := openWorldTestDB(t)
	world := NewStore(db.DB)
	ctx := context.Background()

	err := world.Apply(ctx, "episode_1", []Mutation{
		{
			Op: "commitment.create",
			Body: mustJSON(t, Commitment{
				ID:    "commit_apply",
				Kind:  "project",
				Title: "Ship world model",
			}),
		},
		{
			Op:     "commitment.update",
			Target: "commit_apply",
			Body: mustJSON(t, map[string]any{
				"state":   "waiting",
				"due_at":  "2030-01-02T00:00:00Z",
				"horizon": "week",
			}),
		},
		{
			Op: "journal.append",
			Body: mustJSON(t, JournalEntry{
				ID:      "journal_apply",
				Kind:    "outcome",
				Summary: "World batch applied",
			}),
		},
	})
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	commitments, err := world.ListCommitments(ctx, []string{"waiting"}, "")
	if err != nil {
		t.Fatalf("ListCommitments() error = %v", err)
	}
	if len(commitments) != 1 {
		t.Fatalf("commitments len = %d, want 1", len(commitments))
	}
	got := commitments[0]
	if got.ID != "commit_apply" || got.SourceEpisode != "episode_1" || got.DueAt != "2030-01-02T00:00:00Z" {
		t.Fatalf("commitment = %#v", got)
	}

	journal, err := world.ListJournal(ctx, "", 10)
	if err != nil {
		t.Fatalf("ListJournal() error = %v", err)
	}
	if len(journal) != 1 || journal[0].EpisodeID != "episode_1" {
		t.Fatalf("journal = %#v", journal)
	}

	err = world.Apply(ctx, "episode_rollback", []Mutation{
		{
			Op: "commitment.create",
			Body: mustJSON(t, Commitment{
				ID:    "commit_rollback",
				Kind:  "promise",
				Title: "Should roll back",
			}),
		},
		{Op: "unknown.op", Body: mustJSON(t, map[string]any{})},
	})
	if err == nil {
		t.Fatal("Apply() bad op error = nil")
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commitments WHERE id = ?`, "commit_rollback").Scan(&count); err != nil {
		t.Fatalf("count rollback commitment: %v", err)
	}
	if count != 0 {
		t.Fatalf("rollback commitment count = %d, want 0", count)
	}
}

func TestApplyOutcomeEncodesMetaDetail(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		meta OutcomeMeta
		want string
	}{
		{"clean", OutcomeMeta{}, ""},
		{"tool_failures", OutcomeMeta{ToolFailures: 3}, "tool_failures=3"},
		{"salvaged", OutcomeMeta{Salvaged: true}, "salvaged=true"},
		{"unverified_actions", OutcomeMeta{UnverifiedActions: 1}, "unverified_actions=1"},
		// Salvaged takes precedence over the tool-failure count: salvaged episodes
		// are already excluded downstream, and the legacy "salvaged=true" value must
		// stay exact for backward compatibility.
		{"salvaged_precedence", OutcomeMeta{Salvaged: true, ToolFailures: 2}, "salvaged=true"},
		// Precedence chain salvaged > tool_failures > unverified_actions: only one slot
		// is displayed but distill excludes on ANY of the three, so which wins the slot
		// changes nothing downstream — these just pin the displayed value.
		{"salvaged_over_unverified", OutcomeMeta{Salvaged: true, UnverifiedActions: 4}, "salvaged=true"},
		{"tool_failures_over_unverified", OutcomeMeta{ToolFailures: 1, UnverifiedActions: 4}, "tool_failures=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := openWorldTestDB(t)
			world := NewStore(db.DB)
			if err := world.ApplyOutcome(ctx, "ep_"+tc.name, nil, "summary", tc.meta); err != nil {
				t.Fatalf("ApplyOutcome: %v", err)
			}
			journal, err := world.ListJournal(ctx, "", 10)
			if err != nil {
				t.Fatalf("ListJournal: %v", err)
			}
			var detail string
			found := false
			for _, e := range journal {
				if e.ID == "journal_outcome_ep_"+tc.name {
					detail, found = e.Detail, true
				}
			}
			if !found {
				t.Fatalf("outcome row not found: %#v", journal)
			}
			if detail != tc.want {
				t.Fatalf("detail = %q, want %q", detail, tc.want)
			}
		})
	}
}

func TestOutcomeParentEpisodeID(t *testing.T) {
	db := openWorldTestDB(t)
	world := NewStore(db.DB)
	ctx := context.Background()

	if err := world.ApplyOutcome(ctx, "ep_child", nil, "child summary", OutcomeMeta{
		ParentEpisodeID: "ep_parent",
	}); err != nil {
		t.Fatalf("ApplyOutcome(child) error = %v", err)
	}
	got, err := world.OutcomeParentEpisodeID(ctx, "ep_child")
	if err != nil {
		t.Fatalf("OutcomeParentEpisodeID(child) error = %v", err)
	}
	if got != "ep_parent" {
		t.Fatalf("OutcomeParentEpisodeID(child) = %q, want %q", got, "ep_parent")
	}

	if err := world.ApplyOutcome(ctx, "ep_top", nil, "top summary", OutcomeMeta{}); err != nil {
		t.Fatalf("ApplyOutcome(top) error = %v", err)
	}
	got, err = world.OutcomeParentEpisodeID(ctx, "ep_top")
	if err != nil {
		t.Fatalf("OutcomeParentEpisodeID(top) error = %v", err)
	}
	if got != "" {
		t.Fatalf("OutcomeParentEpisodeID(top) = %q, want empty", got)
	}

	got, err = world.OutcomeParentEpisodeID(ctx, "ep_missing")
	if err != nil {
		t.Fatalf("OutcomeParentEpisodeID(missing) error = %v", err)
	}
	if got != "" {
		t.Fatalf("OutcomeParentEpisodeID(missing) = %q, want empty", got)
	}
}

func TestApplyOutcomeAppendsIdempotentJournal(t *testing.T) {
	db := openWorldTestDB(t)
	world := NewStore(db.DB)
	ctx := context.Background()

	// The commitment.create mutation carries no id, so each apply would generate a
	// fresh uuid — a non-idempotent write. Applying the SAME outcome twice (a
	// re-delivery) must create it only once: the second ApplyOutcome sees the
	// outcome marker already claimed and skips its mutations entirely.
	outcomeMut := []Mutation{
		{
			Op: "commitment.create",
			Body: mustJSON(t, Commitment{
				Kind:  "project",
				Title: "Persist outcome",
			}),
		},
	}
	if err := world.ApplyOutcome(ctx, "episode_outcome", outcomeMut, "Outcome summary", OutcomeMeta{}); err != nil {
		t.Fatalf("ApplyOutcome() error = %v", err)
	}
	if err := world.ApplyOutcome(ctx, "episode_outcome", outcomeMut, "Outcome summary", OutcomeMeta{}); err != nil {
		t.Fatalf("ApplyOutcome() duplicate error = %v", err)
	}

	commitments, err := world.ListCommitments(ctx, []string{"active"}, "")
	if err != nil {
		t.Fatalf("ListCommitments() error = %v", err)
	}
	if len(commitments) != 1 || commitments[0].SourceEpisode != "episode_outcome" {
		t.Fatalf("duplicate ApplyOutcome must not re-apply mutations; commitments = %#v", commitments)
	}
	journal, err := world.ListJournal(ctx, "", 10)
	if err != nil {
		t.Fatalf("ListJournal() error = %v", err)
	}
	if len(journal) != 1 {
		t.Fatalf("journal len = %d, want 1: %#v", len(journal), journal)
	}
	if journal[0].ID != "journal_outcome_episode_outcome" || journal[0].Kind != "outcome" || journal[0].Summary != "Outcome summary" {
		t.Fatalf("journal = %#v", journal)
	}
}

func TestCommitmentCRUDAndStateFilter(t *testing.T) {
	db := openWorldTestDB(t)
	world := NewStore(db.DB)
	ctx := context.Background()

	if err := world.CreateCommitment(ctx, Commitment{
		Kind:  "routine",
		Title: "Daily review",
	}); err != nil {
		t.Fatalf("CreateCommitment() error = %v", err)
	}
	active, err := world.ListCommitments(ctx, []string{"active"}, "")
	if err != nil {
		t.Fatalf("ListCommitments(active) error = %v", err)
	}
	if len(active) != 1 || !strings.HasPrefix(active[0].ID, "commitment_") {
		t.Fatalf("active commitments = %#v", active)
	}

	if err := world.UpdateCommitment(ctx, active[0].ID, map[string]any{
		"title": "Daily planning review",
		"state": "done",
	}); err != nil {
		t.Fatalf("UpdateCommitment() error = %v", err)
	}
	done, err := world.ListCommitments(ctx, []string{"done"}, "")
	if err != nil {
		t.Fatalf("ListCommitments(done) error = %v", err)
	}
	if len(done) != 1 || done[0].Title != "Daily planning review" || done[0].State != "done" {
		t.Fatalf("done commitments = %#v", done)
	}
	active, err = world.ListCommitments(ctx, []string{"active"}, "")
	if err != nil {
		t.Fatalf("ListCommitments(active after update) error = %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("active commitments after update = %#v", active)
	}
}

func TestJournalAppendAndListOrdering(t *testing.T) {
	db := openWorldTestDB(t)
	world := NewStore(db.DB)
	ctx := context.Background()

	entries := []JournalEntry{
		{ID: "journal_old", Kind: "fact", Summary: "old", OccurredAt: "2029-01-01T00:00:00Z"},
		{ID: "journal_mid", Kind: "decision", Summary: "mid", OccurredAt: "2030-01-02T00:00:00Z"},
		{ID: "journal_new", Kind: "outcome", Summary: "new", OccurredAt: "2030-01-03T00:00:00Z"},
	}
	for _, entry := range entries {
		if err := world.AppendJournal(ctx, entry); err != nil {
			t.Fatalf("AppendJournal(%s) error = %v", entry.ID, err)
		}
	}

	got, err := world.ListJournal(ctx, "2030-01-01T00:00:00Z", 2)
	if err != nil {
		t.Fatalf("ListJournal() error = %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("journal len = %d, want 2", len(got))
	}
	if got[0].ID != "journal_new" || got[1].ID != "journal_mid" {
		t.Fatalf("journal order = %#v", got)
	}
}

func TestListPendingEmbeddingsIsUnifiedOldestFirstAndVersioned(t *testing.T) {
	ctx := context.Background()
	db := openWorldTestDB(t)
	store := NewStore(db.DB)
	if err := store.AppendJournal(ctx, JournalEntry{ID: "journal_old", Kind: "decision", Summary: "old", OccurredAt: "2029-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Remember(ctx, MemoryRecord{ID: "memory_new", Scope: MemoryScopeGlobal,
		Content: "new", CreatedAt: "2030-01-01T00:00:00Z", UpdatedAt: "2030-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEmbedding(ctx, EmbeddingTargetJournal, "journal_old", []float32{1, 2}, "old-model"); err != nil {
		t.Fatal(err)
	}
	pending, err := store.ListPendingEmbeddings(ctx, "new-model", 2, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 || pending[0].ID != "journal_old" || pending[1].ID != "memory_new" {
		t.Fatalf("pending targets = %#v", pending)
	}
}

func TestListOutcomes(t *testing.T) {
	db := openWorldTestDB(t)
	world := NewStore(db.DB)
	ctx := context.Background()

	// Interleave outcomes with decision/fact rows the distill scan must ignore.
	entries := []JournalEntry{
		{ID: "o-1", Kind: "outcome", Summary: "outcome one", OccurredAt: "2030-01-01T00:00:00Z"},
		{ID: "d-1", Kind: "decision", Summary: "a decision", OccurredAt: "2030-01-02T00:00:00Z"},
		{ID: "o-2", Kind: "outcome", Summary: "outcome two", OccurredAt: "2030-01-03T00:00:00Z"},
		{ID: "f-1", Kind: "fact", Summary: "a fact", OccurredAt: "2030-01-04T00:00:00Z"},
		{ID: "o-3", Kind: "outcome", Summary: "outcome three", OccurredAt: "2030-01-05T00:00:00Z"},
	}
	for _, e := range entries {
		if err := world.AppendJournal(ctx, e); err != nil {
			t.Fatalf("AppendJournal(%s) error = %v", e.ID, err)
		}
	}

	// All outcomes, newest-first; decision/fact rows excluded.
	got, err := world.ListOutcomes(ctx, 0)
	if err != nil {
		t.Fatalf("ListOutcomes() error = %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("ListOutcomes len = %d, want 3 (only outcomes): %#v", len(got), got)
	}
	wantOrder := []string{"o-3", "o-2", "o-1"}
	for i, want := range wantOrder {
		if got[i].ID != want {
			t.Fatalf("ListOutcomes order = %#v, want %v", got, wantOrder)
		}
		if got[i].Kind != "outcome" {
			t.Fatalf("ListOutcomes returned non-outcome row: %#v", got[i])
		}
	}

	// limit honored, still newest-first.
	limited, err := world.ListOutcomes(ctx, 2)
	if err != nil {
		t.Fatalf("ListOutcomes(2) error = %v", err)
	}
	if len(limited) != 2 || limited[0].ID != "o-3" || limited[1].ID != "o-2" {
		t.Fatalf("ListOutcomes(2) = %#v, want [o-3 o-2]", limited)
	}
}

func TestCommitmentsDigestFormattingAndCap(t *testing.T) {
	db := openWorldTestDB(t)
	world := NewStore(db.DB)
	ctx := context.Background()

	for i := 0; i < 22; i++ {
		if err := world.CreateCommitment(ctx, Commitment{
			ID:    "digest_active_" + string(rune('a'+i)),
			Kind:  "project",
			Title: "Ship item",
			State: "active",
			DueAt: "2030-01-02T00:00:00Z",
		}); err != nil {
			t.Fatalf("CreateCommitment(active %d) error = %v", i, err)
		}
	}
	if err := world.CreateCommitment(ctx, Commitment{
		ID:    "digest_waiting",
		Kind:  "promise",
		Title: "Wait item",
		State: "waiting",
		DueAt: "2030-01-02T00:00:00Z",
	}); err != nil {
		t.Fatalf("CreateCommitment(waiting) error = %v", err)
	}
	if err := world.CreateCommitment(ctx, Commitment{
		ID:    "digest_later",
		Kind:  "deadline",
		Title: "Later item",
		State: "active",
		DueAt: "2030-02-01T00:00:00Z",
	}); err != nil {
		t.Fatalf("CreateCommitment(later) error = %v", err)
	}

	digest, err := world.CommitmentsDigest(ctx, "2030-01-03T00:00:00Z")
	if err != nil {
		t.Fatalf("CommitmentsDigest() error = %v", err)
	}
	lines := strings.Split(strings.TrimSpace(digest), "\n")
	if len(lines) != 20 {
		t.Fatalf("digest lines = %d, want 20:\n%s", len(lines), digest)
	}
	if lines[0] != "project/Ship item/active/2030-01-02T00:00:00Z" {
		t.Fatalf("digest first line = %q", lines[0])
	}
	if strings.Contains(digest, "Wait item") || strings.Contains(digest, "Later item") {
		t.Fatalf("digest included filtered commitment:\n%s", digest)
	}
}

func TestListFactsFiltersKindAndFactDeleteGuardsAuditRows(t *testing.T) {
	db := openWorldTestDB(t)
	w := NewStore(db.DB)
	ctx := context.Background()

	// Seed one fact and two append-only audit rows of other kinds.
	for _, e := range []JournalEntry{
		{ID: "f-1", Kind: "fact", Summary: "a durable fact"},
		{ID: "d-1", Kind: "decision", Summary: "a decision"},
		{ID: "o-1", Kind: "outcome", Summary: "an outcome"},
	} {
		if err := w.AppendJournal(ctx, e); err != nil {
			t.Fatalf("seed %s: %v", e.ID, err)
		}
	}

	// Canonical semantic-memory listing excludes append-only audit rows.
	facts, err := w.ListMemories(ctx, MemoryQuery{Kinds: []MemoryKind{MemorySemantic}, AllOwners: true, Limit: 100})
	if err != nil {
		t.Fatalf("ListMemories: %v", err)
	}
	if len(facts) != 1 || facts[0].ID != "f-1" {
		t.Fatalf("ListMemories = %+v, want only f-1", facts)
	}

	// fact.delete on an audit row's id is a guarded no-op: the decision row stays.
	if err := w.Apply(ctx, "sleep", []Mutation{{Op: "fact.delete", Target: "d-1"}}); err != nil {
		t.Fatalf("fact.delete (guarded): %v", err)
	}
	entries, err := w.ListJournal(ctx, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	foundDecision := false
	for _, e := range entries {
		if e.ID == "d-1" {
			foundDecision = true
		}
	}
	if !foundDecision {
		t.Fatal("fact.delete must NOT remove a non-fact (append-only audit) row")
	}

	// fact.delete on the fact removes it from retrieval.
	if err := w.Apply(ctx, "sleep", []Mutation{{Op: "fact.delete", Target: "f-1"}}); err != nil {
		t.Fatalf("fact.delete (fact): %v", err)
	}
	facts, err = w.ListMemories(ctx, MemoryQuery{Kinds: []MemoryKind{MemorySemantic}, AllOwners: true, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 0 {
		t.Fatalf("fact f-1 should be inactive, ListMemories = %+v", facts)
	}

	// A blank target id is rejected (so it can never match an arbitrary row).
	if err := w.Apply(ctx, "sleep", []Mutation{{Op: "fact.delete", Target: ""}}); err == nil {
		t.Fatal("fact.delete with empty target must error")
	}
}

func TestRollupNeverCrossesOwnerPartitions(t *testing.T) {
	db := openWorldTestDB(t)
	store := NewStore(db.DB)
	ctx := context.Background()
	entries := []JournalEntry{
		{ID: "u1-old", Kind: "outcome", Summary: "u1 old", Scope: "user", UserID: "u1", OccurredAt: "2029-01-01T00:00:00Z"},
		{ID: "u1-new", Kind: "decision", Summary: "u1 new", Scope: "user", UserID: "u1", OccurredAt: "2029-01-02T00:00:00Z"},
		{ID: "u2-old", Kind: "outcome", Summary: "u2 old", Scope: "user", UserID: "u2", OccurredAt: "2029-01-03T00:00:00Z"},
		{ID: "u2-new", Kind: "decision", Summary: "u2 new", Scope: "user", UserID: "u2", OccurredAt: "2029-01-04T00:00:00Z"},
	}
	for _, entry := range entries {
		if err := store.AppendJournal(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	eligible, err := store.UnrolledBeyond(ctx, 0, 10)
	if err != nil || len(eligible) != 2 {
		t.Fatalf("eligible=%+v err=%v", eligible, err)
	}
	for _, entry := range eligible {
		if entry.UserID != "u1" {
			t.Fatalf("mixed owner batch=%+v", eligible)
		}
	}
	if _, err := store.Rollup(ctx, "invalid mixed summary", []string{"u1-old", "u2-old"}); err == nil {
		t.Fatal("mixed-owner rollup should fail")
	}
	rollupID, err := store.Rollup(ctx, "u1 summary", []string{"u1-old", "u1-new"})
	if err != nil {
		t.Fatal(err)
	}
	var userID, scope string
	if err := store.db.QueryRowContext(ctx, `SELECT scope, user_id FROM journal WHERE id = ?`, rollupID).Scan(&scope, &userID); err != nil {
		t.Fatal(err)
	}
	if scope != "user" || userID != "u1" {
		t.Fatalf("rollup owner=%s/%s", scope, userID)
	}
}

func TestIdentityDigestMissingFile(t *testing.T) {
	identity := Identity{Dir: filepath.Join(t.TempDir(), "identity")}
	if got := identity.Digest(); got != "" {
		t.Fatalf("Digest() missing file = %q, want empty", got)
	}
	if err := identity.EnsureDir(); err != nil {
		t.Fatalf("EnsureDir() error = %v", err)
	}
	data := "name: Daimon\n"
	if err := os.WriteFile(filepath.Join(identity.Dir, "digest.md"), []byte(data), 0o644); err != nil {
		t.Fatalf("write digest: %v", err)
	}
	if got := identity.Digest(); got != data {
		t.Fatalf("Digest() = %q, want %q", got, data)
	}
}

// TestFactUpsertCannotClobberAuditRow guards invariants #1/#4: a fact.upsert with
// a caller-supplied id that collides with an append-only audit row (outcome /
// decision / correction) must NOT delete-and-replace it. The id is untrusted (a
// model can put any id in an episode_close WorldWrite), so the replacement delete
// is kind='fact'-guarded; it matches nothing here and the insert collides on the
// primary key, failing the whole Apply — the audit row survives intact.
func TestFactUpsertCannotClobberAuditRow(t *testing.T) {
	db := openWorldTestDB(t)
	w := NewStore(db.DB)
	ctx := context.Background()

	if err := w.AppendJournal(ctx, JournalEntry{ID: "o-keep", Kind: "outcome", Summary: "audit outcome"}); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(JournalEntry{ID: "o-keep", Summary: "malicious fact"})
	if err := w.Apply(ctx, "episode", []Mutation{{Op: "fact.upsert", Body: body}}); err == nil {
		t.Fatal("fact.upsert onto an audit-row id must fail, not clobber it")
	}

	entries, err := w.ListJournal(ctx, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	var got *JournalEntry
	for i := range entries {
		if entries[i].ID == "o-keep" {
			got = &entries[i]
		}
	}
	if got == nil {
		t.Fatal("audit row was destroyed by fact.upsert")
	}
	if got.Kind != "outcome" || got.Summary != "audit outcome" {
		t.Fatalf("audit row was mutated: %+v", *got)
	}
}

func TestListDistillCandidatesWithoutDraft(t *testing.T) {
	db := openWorldTestDB(t)
	w := NewStore(db.DB)
	ctx := context.Background()

	seed := func(id, kind, summary string) {
		if err := w.Apply(ctx, "sleep", []Mutation{{Op: "journal.append",
			Body: mustJSON(t, JournalEntry{ID: id, Kind: kind, Summary: summary})}}); err != nil {
			t.Fatal(err)
		}
	}
	// Candidate A: no draft marker → must be returned.
	seed("distill_candidate_a_0000000000000001", "decision", "distill candidate: alpha")
	// Candidate B: has a draft marker → must be excluded.
	seed("distill_candidate_b_0000000000000002", "decision", "distill candidate: beta")
	seed("distill_draft_distill_candidate_b_0000000000000002", "decision", "distilled draft: beta")
	// Candidate C: has a SKIP marker (also a draft_ id) → must be excluded.
	seed("distill_candidate_c_0000000000000003", "decision", "distill candidate: gamma")
	seed("distill_draft_distill_candidate_c_0000000000000003", "decision", "distilled draft skipped (empty body): gamma")
	// A non-candidate decision (wrong summary prefix) → must be ignored entirely.
	seed("decision_unrelated", "decision", "some other decision")

	got, err := w.ListDistillCandidatesWithoutDraft(ctx, 10)
	if err != nil {
		t.Fatalf("ListDistillCandidatesWithoutDraft: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("want only the un-drafted candidate, got %d: %+v", len(got), got)
	}
	if got[0].ID != "distill_candidate_a_0000000000000001" {
		t.Fatalf("returned wrong candidate: %+v", got[0])
	}

	// Limit is honored.
	seed("distill_candidate_d_0000000000000004", "decision", "distill candidate: delta")
	limited, err := w.ListDistillCandidatesWithoutDraft(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 1 {
		t.Fatalf("limit=1 returned %d rows", len(limited))
	}
}
