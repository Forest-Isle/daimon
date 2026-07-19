package world

import (
	"context"
	"strings"
	"testing"
)

func TestContextAssemblerUsesTriggerQueryAndIncludesDetail(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	if err := store.AppendJournal(ctx, JournalEntry{
		ID:      "j_sqlite_wal",
		Kind:    "decision",
		Summary: "chose SQLite for local storage",
		Detail:  "WAL mode keeps local writes durable",
	}); err != nil {
		t.Fatalf("AppendJournal() error = %v", err)
	}

	pack, err := NewContextAssembler(store).AssembleContext(ctx, RecallRequest{
		QueryText:   "why did we choose SQLite WAL",
		Goal:        "Respond to the user's message",
		TokenBudget: 200,
	})
	if err != nil {
		t.Fatalf("AssembleContext() error = %v", err)
	}
	if !strings.Contains(pack.Text, "chose SQLite for local storage") {
		t.Fatalf("context missing journal summary:\n%s", pack.Text)
	}
	if !strings.Contains(pack.Text, "WAL mode keeps local writes durable") {
		t.Fatalf("context missing journal detail:\n%s", pack.Text)
	}
	if pack.Query != "why did we choose SQLite WAL" {
		t.Fatalf("query = %q, want trigger text", pack.Query)
	}
}

func TestContextAssemblerFusesAndDeduplicatesLegacyCandidates(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	if err := store.AppendJournal(ctx, JournalEntry{
		ID:      "j_storage",
		Kind:    "decision",
		Summary: "SQLite is the canonical local store",
		Detail:  "Use WAL mode for durability",
	}); err != nil {
		t.Fatalf("AppendJournal() error = %v", err)
	}

	pack, err := NewContextAssembler(store).AssembleContext(ctx, RecallRequest{
		QueryText: "SQLite local store",
		Legacy: []RecallCandidate{
			{ID: "legacy_duplicate", Source: "legacy/memory", Kind: "semantic", Text: "SQLite is the canonical local store Use WAL mode for durability"},
			{ID: "legacy_unique", Source: "legacy/procedural", Kind: "procedural", Text: "Back up the database before schema migrations"},
		},
		TokenBudget: 300,
	})
	if err != nil {
		t.Fatalf("AssembleContext() error = %v", err)
	}
	if got := strings.Count(pack.Text, "SQLite is the canonical local store"); got != 1 {
		t.Fatalf("duplicate memory rendered %d times:\n%s", got, pack.Text)
	}
	if !strings.Contains(pack.Text, "Back up the database before schema migrations") {
		t.Fatalf("unique legacy memory missing:\n%s", pack.Text)
	}
	if pack.Trace.WorldCandidates != 1 || pack.Trace.LegacyCandidates != 2 || pack.Trace.Dropped != 1 {
		t.Fatalf("unexpected trace: %+v", pack.Trace)
	}
}

func TestContextAssemblerHonorsTokenBudget(t *testing.T) {
	legacy := strings.Repeat("durable context ", 100)
	pack, err := NewContextAssembler(nil).AssembleContext(context.Background(), RecallRequest{
		QueryText:   "durable context",
		Legacy:      []RecallCandidate{{ID: "long", Source: "legacy/memory", Kind: "semantic", Text: legacy}},
		TokenBudget: 32,
	})
	if err == nil {
		t.Fatal("nil world store should return a visible retrieval error")
	}
	if pack.Text == "" {
		t.Fatal("legacy fallback should survive a world retrieval error")
	}
	if pack.EstimatedTokens > 32 {
		t.Fatalf("estimated tokens = %d, budget 32; text=%q", pack.EstimatedTokens, pack.Text)
	}
	if !strings.Contains(pack.Text, "…") {
		t.Fatalf("long memory should be truncated:\n%s", pack.Text)
	}
}

func TestContextAssemblerRanksLegacyCandidatesByScore(t *testing.T) {
	pack, err := NewContextAssembler(nil).AssembleContext(context.Background(), RecallRequest{
		QueryText: "preferred editor",
		Legacy: []RecallCandidate{
			{ID: "low", Source: "legacy/memory", Text: "uses a generic editor", Score: 0.1},
			{ID: "high", Source: "legacy/memory", Text: "prefers Neovim for Go", Score: 0.9},
		},
		Limit:       1,
		TokenBudget: 100,
	})
	if err == nil {
		t.Fatal("nil world store should return a visible retrieval error")
	}
	if len(pack.Items) != 1 || pack.Items[0].ID != "high" {
		t.Fatalf("selected items = %#v, want highest-score legacy candidate", pack.Items)
	}
}
