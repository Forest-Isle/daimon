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

func TestContextAssemblerFusesAndDeduplicatesWorldAggregates(t *testing.T) {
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
	for _, record := range []MemoryRecord{
		{ID: "memory_duplicate", Kind: MemorySemantic, Scope: MemoryScopeGlobal,
			Title: "SQLite is the canonical local store", Content: "Use WAL mode for durability"},
		{ID: "memory_unique", Kind: MemoryProcedural, Scope: MemoryScopeGlobal,
			Content: "Back up the database before schema migrations"},
	} {
		if _, _, err := store.Remember(ctx, record); err != nil {
			t.Fatalf("Remember(%s): %v", record.ID, err)
		}
	}

	pack, err := NewContextAssembler(store).AssembleContext(ctx, RecallRequest{
		QueryText:   "SQLite local store WAL database schema migrations",
		TokenBudget: 300,
	})
	if err != nil {
		t.Fatalf("AssembleContext() error = %v", err)
	}
	if got := strings.Count(pack.Text, "SQLite is the canonical local store"); got != 1 {
		t.Fatalf("duplicate memory rendered %d times:\n%s", got, pack.Text)
	}
	if !strings.Contains(pack.Text, "Back up the database before schema migrations") {
		t.Fatalf("unique canonical memory missing:\n%s", pack.Text)
	}
	if pack.Trace.WorldCandidates < 3 || pack.Trace.DroppedDuplicate < 1 {
		t.Fatalf("unexpected trace: %+v", pack.Trace)
	}
}

func TestContextAssemblerHonorsTokenBudget(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	if _, _, err := store.Remember(ctx, MemoryRecord{
		ID: "memory_long", Scope: MemoryScopeGlobal,
		Content: strings.Repeat("durable context ", 100),
	}); err != nil {
		t.Fatal(err)
	}
	pack, err := NewContextAssembler(store).AssembleContext(ctx, RecallRequest{
		QueryText:   "durable context",
		TokenBudget: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	if pack.Text == "" {
		t.Fatal("canonical memory should be recalled")
	}
	if pack.EstimatedTokens > 32 {
		t.Fatalf("estimated tokens = %d, budget 32; text=%q", pack.EstimatedTokens, pack.Text)
	}
	if !strings.Contains(pack.Text, "…") {
		t.Fatalf("long memory should be truncated:\n%s", pack.Text)
	}
}

func TestContextAssemblerRanksCanonicalCandidatesByScore(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	for _, record := range []MemoryRecord{
		{ID: "low", Scope: MemoryScopeGlobal, Content: "uses a generic editor"},
		{ID: "high", Scope: MemoryScopeGlobal, Content: "prefers Neovim as the preferred editor for Go"},
	} {
		if _, _, err := store.Remember(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	pack, err := NewContextAssembler(store).AssembleContext(ctx, RecallRequest{
		QueryText:   "preferred editor",
		Limit:       1,
		TokenBudget: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pack.Items) != 1 || pack.Items[0].ID != "high" {
		t.Fatalf("selected items = %#v, want highest-score canonical candidate", pack.Items)
	}
}
