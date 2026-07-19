package memory

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Forest-Isle/daimon/internal/store"
)

func TestFileMemoryStore_SaveAndSearch(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := store.Open(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	memDir := filepath.Join(tmpDir, "memory")
	fileStore, err := NewFileMemoryStore(memDir, db.DB, &NoopEmbedding{}, MemoryConfig{})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// Save entry
	entry := Entry{
		ID:        "test_001",
		Scope:     ScopeUser,
		UserID:    "user123",
		Content:   "Test memory content",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}

	if err := fileStore.Save(ctx, entry); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	// Verify file exists
	filePath := filepath.Join(memDir, "user", "memory_"+entry.CreatedAt.Format("20060102")+"_test_001.md")
	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		t.Errorf("File not created: %s", filePath)
	}

	// Search
	results, err := fileStore.Search(ctx, SearchQuery{
		Text:   "memory",
		Limit:  10,
		UserID: "user123",
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}

	if len(results) == 0 {
		t.Error("Expected search results, got none")
	}
}

func TestFileMemoryStore_SearchScopesAreIdentityAware(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := store.Open(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	fileStore, err := NewFileMemoryStore(filepath.Join(tmpDir, "memory"), db.DB, &NoopEmbedding{}, MemoryConfig{})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	entries := []Entry{
		{ID: "session_allowed", Scope: ScopeSession, SessionID: "session-a", Content: "scopeprobe allowed session", CreatedAt: now, UpdatedAt: now},
		{ID: "session_other", Scope: ScopeSession, SessionID: "session-b", Content: "scopeprobe other session", CreatedAt: now, UpdatedAt: now},
		{ID: "session_unowned", Scope: ScopeSession, Content: "scopeprobe unowned session", CreatedAt: now, UpdatedAt: now},
		{ID: "user_allowed", Scope: ScopeUser, UserID: "user-a", Content: "scopeprobe allowed user", CreatedAt: now, UpdatedAt: now},
		{ID: "user_other", Scope: ScopeUser, UserID: "user-b", Content: "scopeprobe other user", CreatedAt: now, UpdatedAt: now},
	}
	for _, entry := range entries {
		if err := fileStore.Save(context.Background(), entry); err != nil {
			t.Fatalf("Save(%s) error = %v", entry.ID, err)
		}
	}

	results, err := fileStore.Search(context.Background(), SearchQuery{
		Text:      "scopeprobe",
		Scopes:    []MemoryScope{ScopeSession, ScopeUser},
		SessionID: "session-a",
		UserID:    "user-a",
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	got := make(map[string]bool, len(results))
	for _, result := range results {
		got[result.Entry.ID] = true
	}
	if !got["session_allowed"] || !got["user_allowed"] {
		t.Fatalf("visible memories missing: %v", got)
	}
	if got["session_other"] || got["session_unowned"] || got["user_other"] {
		t.Fatalf("scope filter leaked another identity: %v", got)
	}

	results, err = fileStore.Search(context.Background(), SearchQuery{
		Text:   "scopeprobe",
		Scopes: []MemoryScope{ScopeSession},
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("Search(empty session id) error = %v", err)
	}
	got = make(map[string]bool, len(results))
	for _, result := range results {
		got[result.Entry.ID] = true
	}
	if !got["session_unowned"] || got["session_allowed"] || got["session_other"] {
		t.Fatalf("empty session id widened visibility: %v", got)
	}
}

func TestFileMemoryStore_RRFFusionHonorsConfiguredWeights(t *testing.T) {
	idMap := map[string]idxRow{
		"lexical": {id: "lexical", filePath: "lexical.md"},
		"vector":  {id: "vector", filePath: "vector.md"},
	}
	bm25 := map[string]float64{"lexical": 2, "vector": 1}
	vectors := map[string]float64{"vector": 2, "lexical": 1}

	lexicalFirst := (&FileMemoryStore{cfg: MemoryConfig{BM25Weight: 0.9, VectorWeight: 0.1}}).rrfFusion(bm25, vectors, idMap)
	if len(lexicalFirst) != 2 || lexicalFirst[0].Entry.ID != "lexical" {
		t.Fatalf("BM25-heavy order = %#v", lexicalFirst)
	}
	vectorFirst := (&FileMemoryStore{cfg: MemoryConfig{BM25Weight: 0.1, VectorWeight: 0.9}}).rrfFusion(bm25, vectors, idMap)
	if len(vectorFirst) != 2 || vectorFirst[0].Entry.ID != "vector" {
		t.Fatalf("vector-heavy order = %#v", vectorFirst)
	}
}

func TestSortByScoreBreaksTiesDeterministically(t *testing.T) {
	got := sortByScore(map[string]float64{"zeta": 1, "alpha": 1, "middle": 2})
	want := []string{"middle", "alpha", "zeta"}
	if !slices.Equal(got, want) {
		t.Fatalf("sortByScore() = %v, want %v", got, want)
	}
}

func TestFileMemoryStore_Delete(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := store.Open(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	memDir := filepath.Join(tmpDir, "memory")
	fileStore, err := NewFileMemoryStore(memDir, db.DB, &NoopEmbedding{}, MemoryConfig{})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	entry := Entry{
		ID:        "test_002",
		Scope:     ScopeSession,
		SessionID: "sess123",
		Content:   "Temporary memory",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}

	if err := fileStore.Save(ctx, entry); err != nil {
		t.Fatal(err)
	}

	if err := fileStore.Delete(ctx, "test_002"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	// Verify file moved to archived
	archivedPath := filepath.Join(memDir, "archived", "memory_"+entry.CreatedAt.Format("20060102")+"_test_002.md")
	if _, err := os.Stat(archivedPath); os.IsNotExist(err) {
		t.Error("File not archived")
	}

	for _, table := range []string{"memory_index", "memory_fts", "memory_embeddings"} {
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE memory_id = ?", "test_002").Scan(&count); err != nil {
			t.Fatalf("query %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s rows after delete = %d, want 0", table, count)
		}
	}

	results, err := fileStore.Search(ctx, SearchQuery{Text: "Temporary memory", IncludeHistorical: true})
	if err != nil {
		t.Fatalf("Search after delete: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("expected deleted memory to be unsearchable, got %d result(s)", len(results))
	}
}

func TestFileMemoryStore_RebuildIndex(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := store.Open(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	memDir := filepath.Join(tmpDir, "memory")
	fileStore, err := NewFileMemoryStore(memDir, db.DB, &NoopEmbedding{}, MemoryConfig{})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// Save entries
	for i := 0; i < 3; i++ {
		entry := Entry{
			ID:        "test_" + string(rune('0'+i)),
			Scope:     ScopeUser,
			Content:   "Memory " + string(rune('A'+i)),
			CreatedAt: time.Now(),
			UpdatedAt: time.Now(),
		}
		if err := fileStore.Save(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}

	// Rebuild index — rebuilds SQLite index tables only.
	if err := fileStore.RebuildIndex(ctx); err != nil {
		t.Fatalf("RebuildIndex failed: %v", err)
	}

	// Verify entries are searchable after rebuild.
	results, err := fileStore.Search(ctx, SearchQuery{Text: "Memory A", Limit: 5})
	if err != nil {
		t.Fatalf("Search after rebuild failed: %v", err)
	}
	if len(results) == 0 {
		t.Error("expected results after rebuild")
	}
}

func TestSanitizeFTS5Query(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"", ""},
		{"hello world", "hello world"},
		// Apostrophe and question mark stripped; short words kept if >= 2 chars
		{"What is Kira Voss's preferred framework?", "What is Kira Voss preferred framework"},
		// FTS5 boolean operators removed (case-insensitive)
		{"foo AND bar OR NOT baz", "foo bar baz"},
		// NEAR is an FTS5 operator; slash stripped leaving NEAR removed, "3" is 1 char → dropped
		{"NEAR/3 something", "something"},
		// Two-char token kept
		{"it", "it"},
		// Punctuation replaced with spaces, tokens < 2 chars dropped
		{"hello.world!", "hello world"},
	}
	for _, tc := range cases {
		got := sanitizeFTS5Query(tc.input)
		if got != tc.want {
			t.Errorf("sanitizeFTS5Query(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}
