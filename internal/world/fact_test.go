package world

import (
	"context"
	"testing"
)

// TestFactUpsert_AppendAndRetrieve verifies the compatibility mutation lands in
// canonical memory while retaining the external kind=fact retrieval contract.
func TestFactUpsert_AppendAndRetrieve(t *testing.T) {
	db := openWorldTestDB(t)
	s := NewStore(db.DB)
	ctx := context.Background()

	err := s.Apply(ctx, "ep1", []Mutation{{
		Op:   "fact.upsert",
		Body: mustJSON(t, JournalEntry{ID: "fact_tz", Summary: "user is in Asia/Shanghai timezone"}),
	}})
	if err != nil {
		t.Fatalf("Apply fact.upsert: %v", err)
	}

	hits, err := s.Retrieve(ctx, Query{Text: "timezone"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "fact_tz" || hits[0].Kind != "fact" {
		t.Fatalf("fact not retrievable as kind=fact: %+v", hits)
	}
}

// TestFactUpsert_ReplaceByID verifies that re-upserting the same id replaces the
// fact in place and leaves no stale FTS row (delete-then-insert, not REPLACE).
func TestFactUpsert_ReplaceByID(t *testing.T) {
	db := openWorldTestDB(t)
	s := NewStore(db.DB)
	ctx := context.Background()

	for _, summary := range []string{"user prefers tabs", "user prefers spaces"} {
		if err := s.Apply(ctx, "ep1", []Mutation{{
			Op:   "fact.upsert",
			Body: mustJSON(t, JournalEntry{ID: "fact_indent", Summary: summary}),
		}}); err != nil {
			t.Fatalf("Apply fact.upsert(%q): %v", summary, err)
		}
	}

	// Only one canonical memory row should exist for the id; journal is audit-only.
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memories WHERE id = 'fact_indent'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected 1 canonical memory after replace, got %d", count)
	}

	// The stale value must not be in FTS; the new value must be.
	stale, _ := s.Retrieve(ctx, Query{Text: "tabs"})
	if len(stale) != 0 {
		t.Fatalf("stale FTS row for replaced fact: %+v", stale)
	}
	fresh, _ := s.Retrieve(ctx, Query{Text: "spaces"})
	if len(fresh) != 1 || fresh[0].ID != "fact_indent" {
		t.Fatalf("replaced fact not retrievable: %+v", fresh)
	}
}

// TestFactUpsert_RequiresSummary rejects an empty fact.
func TestFactUpsert_RequiresSummary(t *testing.T) {
	db := openWorldTestDB(t)
	s := NewStore(db.DB)
	err := s.Apply(context.Background(), "ep1", []Mutation{{
		Op:   "fact.upsert",
		Body: mustJSON(t, JournalEntry{ID: "fact_empty"}),
	}})
	if err == nil {
		t.Fatal("fact.upsert with no summary should error")
	}
}

// TestFactUpsert_ForcesFactKind ignores a caller-supplied kind.
func TestFactUpsert_ForcesFactKind(t *testing.T) {
	db := openWorldTestDB(t)
	s := NewStore(db.DB)
	ctx := context.Background()
	if err := s.Apply(ctx, "ep1", []Mutation{{
		Op:   "fact.upsert",
		Body: mustJSON(t, JournalEntry{ID: "f1", Kind: "outcome", Summary: "the sky is blue"}),
	}}); err != nil {
		t.Fatal(err)
	}
	var kind, source string
	if err := s.db.QueryRowContext(ctx, `SELECT kind, source FROM memories WHERE id = 'f1'`).Scan(&kind, &source); err != nil {
		t.Fatal(err)
	}
	if kind != string(MemorySemantic) || source != "fact_compat" {
		t.Fatalf("fact.upsert canonical kind/source = %q/%q", kind, source)
	}
}

func TestFactUpsertPreservesSensitivityOwnerAndRevision(t *testing.T) {
	db := openWorldTestDB(t)
	s := NewStore(db.DB)
	u1 := OutcomeMeta{
		Scope: MemoryScopeUser, UserID: "u1", Actor: ActorUser,
		EvidenceType: EvidenceUserExplicit, ExplicitMemoryIntent: true,
	}
	secret := JournalEntry{
		ID: "fact_secret_profile", Summary: "vault alias is cobalt-927",
		Sensitivity: MemorySecret,
	}
	if err := s.ApplyOutcome(context.Background(), "fact-secret-create", []Mutation{{
		Op: "fact.upsert", Body: mustJSON(t, secret),
	}}, "stored secret fact", u1); err != nil {
		t.Fatal(err)
	}
	var sensitivity MemorySensitivity
	var title, content string
	var revision int
	if err := db.QueryRow(`SELECT sensitivity, title, content, revision FROM memories WHERE id = ?`, secret.ID).
		Scan(&sensitivity, &title, &content, &revision); err != nil {
		t.Fatal(err)
	}
	if sensitivity != MemorySecret || title != "" || content != "" || revision != 1 {
		t.Fatalf("stored secret fact sensitivity=%q title=%q content=%q revision=%d",
			sensitivity, title, content, revision)
	}

	// A compatibility caller that omits sensitivity cannot downgrade an existing
	// secret row while replacing its content.
	update := JournalEntry{ID: secret.ID, Summary: "vault alias is amber-318"}
	if err := s.ApplyOutcome(context.Background(), "fact-secret-update", []Mutation{{
		Op: "fact.upsert", Body: mustJSON(t, update), ExpectedRevision: revision,
	}}, "updated secret fact", u1); err != nil {
		t.Fatal(err)
	}
	secretCtx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: "u1"}, Use: UseToolSearch, IncludeSecret: true,
	})
	stored, err := s.GetMemory(secretCtx, secret.ID)
	if err != nil || stored.Sensitivity != MemorySecret || stored.Content != update.Summary || stored.Revision != 2 {
		t.Fatalf("updated secret fact=%+v err=%v", stored, err)
	}

	u2 := u1
	u2.UserID = "u2"
	foreign := JournalEntry{ID: secret.ID, Summary: "cross-owner overwrite"}
	if err := s.ApplyOutcome(context.Background(), "fact-cross-owner", []Mutation{{
		Op: "fact.upsert", Body: mustJSON(t, foreign), ExpectedRevision: 2,
	}}, "cross-owner", u2); err == nil {
		t.Fatal("cross-owner fact.upsert succeeded")
	}
	if err := s.ApplyOutcome(context.Background(), "fact-stale-cas", []Mutation{{
		Op: "fact.upsert", Body: mustJSON(t, foreign), ExpectedRevision: 1,
	}}, "stale", u1); err == nil {
		t.Fatal("stale fact.upsert CAS succeeded")
	}
	stored, err = s.GetMemory(secretCtx, secret.ID)
	if err != nil || stored.Content != update.Summary || stored.Revision != 2 {
		t.Fatalf("failed writes changed fact=%+v err=%v", stored, err)
	}
}
