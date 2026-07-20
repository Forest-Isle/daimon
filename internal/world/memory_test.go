package world

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMemoryLifecycleAndExactDeduplication(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	base := MemoryRecord{
		ID: "memory_pref_v1", Kind: MemoryProfile, Scope: MemoryScopeUser, UserID: "u1",
		Title: "Editor preference", Content: "User prefers Neovim for Go.",
		Sensitivity: MemoryPrivate, Importance: 8, Confidence: 0.9,
	}
	id, created, err := store.Remember(ctx, base)
	if err != nil || !created || id != base.ID {
		t.Fatalf("first Remember() = %q/%v/%v", id, created, err)
	}
	duplicate := base
	duplicate.ID = "memory_duplicate_id"
	id, created, err = store.Remember(ctx, duplicate)
	if err != nil || created || id != base.ID {
		t.Fatalf("duplicate Remember() = %q/%v/%v", id, created, err)
	}

	replacementID, created, err := store.SupersedeMemory(ctx, base.ID, MemoryRecord{
		ID: "memory_pref_v2", Kind: MemoryProfile, Scope: MemoryScopeUser, UserID: "u1",
		Title: "Editor preference", Content: "User now prefers Zed for Go.",
	})
	if err != nil || !created || replacementID != "memory_pref_v2" {
		t.Fatalf("SupersedeMemory() = %q/%v/%v", replacementID, created, err)
	}
	old, err := store.GetMemory(ctx, base.ID)
	if err != nil || old.Status != MemorySuperseded || old.ValidTo == "" {
		t.Fatalf("old memory = %+v err=%v", old, err)
	}
	if err := store.ForgetMemory(ctx, replacementID); err != nil {
		t.Fatal(err)
	}
	active, err := store.ListMemories(ctx, MemoryQuery{AllOwners: true, IncludeSecret: true})
	if err != nil || len(active) != 0 {
		t.Fatalf("active memories = %+v err=%v", active, err)
	}
	history, err := store.ListMemories(ctx, MemoryQuery{
		AllOwners: true, IncludeHistorical: true, IncludeSecret: true,
	})
	if err != nil || len(history) != 2 {
		t.Fatalf("history = %+v err=%v", history, err)
	}
}

func TestExactDuplicateOnlyStrengthensMemoryPolicy(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	base := MemoryRecord{
		ID: "memory-policy", Scope: MemoryScopeGlobal, Content: "sensitive duplicate",
		Sensitivity: MemoryPublic, Importance: 3, Confidence: 0.4,
	}
	if _, _, err := store.Remember(ctx, base); err != nil {
		t.Fatal(err)
	}
	id, created, err := store.Remember(ctx, MemoryRecord{
		ID: "memory-policy-duplicate", Scope: MemoryScopeGlobal, Content: base.Content,
		Sensitivity: MemorySecret, Importance: 9, Confidence: 0.8,
	})
	if err != nil || created || id != base.ID {
		t.Fatalf("duplicate=%q/%v err=%v", id, created, err)
	}
	if _, _, err := store.Remember(ctx, MemoryRecord{
		Scope: MemoryScopeGlobal, Content: base.Content,
		Sensitivity: MemoryPublic, Importance: 2, Confidence: 0.2,
	}); err != nil {
		t.Fatal(err)
	}
	secretCtx := WithDataAccess(ctx, DataAccess{
		Principal: Principal{UserID: "admin"}, Use: UseToolSearch, IncludeSecret: true,
	})
	record, err := store.GetMemory(secretCtx, base.ID)
	if err != nil || record.Sensitivity != MemorySecret || record.Importance != 9 || record.Confidence != 0.8 {
		t.Fatalf("merged policy=%+v err=%v", record, err)
	}
}

func TestMemoryRecordCanonicalizesOwnerFieldsByScope(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	for _, record := range []MemoryRecord{
		{ID: "global-owned", Scope: MemoryScopeGlobal, UserID: "u1", SessionID: "s1", Content: "global"},
		{ID: "user-session", Scope: MemoryScopeUser, UserID: "u1", SessionID: "s1", Content: "user"},
	} {
		if _, _, err := store.Remember(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	global, err := store.GetMemory(ctx, "global-owned")
	if err != nil || global.UserID != "" || global.SessionID != "" {
		t.Fatalf("global owner=%+v err=%v", global, err)
	}
	user, err := store.GetMemory(ctx, "user-session")
	if err != nil || user.UserID != "u1" || user.SessionID != "" {
		t.Fatalf("user owner=%+v err=%v", user, err)
	}
}

func TestMemoryVisibilityMatrix(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	records := []MemoryRecord{
		{ID: "global", Scope: MemoryScopeGlobal, Content: "global public"},
		{ID: "global-secret", Scope: MemoryScopeGlobal, Content: "global secret", Sensitivity: MemorySecret},
		{ID: "user-u1", Scope: MemoryScopeUser, UserID: "u1", Content: "u1 private", Sensitivity: MemoryPrivate},
		{ID: "user-u2", Scope: MemoryScopeUser, UserID: "u2", Content: "u2 public"},
		{ID: "session-u1", Scope: MemoryScopeSession, UserID: "u1", SessionID: "shared-session", Content: "u1 session"},
		{ID: "session-u2", Scope: MemoryScopeSession, UserID: "u2", SessionID: "s2", Content: "u2 session"},
	}
	for _, record := range records {
		if _, _, err := store.Remember(ctx, record); err != nil {
			t.Fatalf("Remember(%s): %v", record.ID, err)
		}
	}

	assertMemoryIDs(t, store, MemoryQuery{UserID: "u1", SessionID: "shared-session"},
		"global", "user-u1", "session-u1")
	assertMemoryIDs(t, store, MemoryQuery{UserID: "u2", SessionID: "shared-session"},
		"global", "user-u2")
	assertMemoryIDs(t, store, MemoryQuery{SessionID: "shared-session"},
		"global")
	assertMemoryIDs(t, store, MemoryQuery{UserID: "u1", SessionID: "shared-session", IncludeSecret: true},
		"global", "global-secret", "user-u1", "session-u1")
	if _, _, err := store.Remember(ctx, MemoryRecord{
		ID: "invalid-user-owner", Scope: MemoryScopeUser, Content: "must reject",
	}); err == nil || !strings.Contains(err.Error(), "user owner requires user_id") {
		t.Fatalf("ownerless user memory err=%v", err)
	}
}

func TestMemoryReadsCannotEscalateOwnerOrSensitivityThroughQueryFlags(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	for _, record := range []MemoryRecord{
		{ID: "u1-public", Scope: MemoryScopeUser, UserID: "u1", Content: "u1 public"},
		{ID: "u1-private", Scope: MemoryScopeUser, UserID: "u1", Content: "u1 private", Sensitivity: MemoryPrivate},
		{ID: "u1-secret", Scope: MemoryScopeUser, UserID: "u1", Content: "u1 secret", Sensitivity: MemorySecret},
		{ID: "u2-public", Scope: MemoryScopeUser, UserID: "u2", Content: "u2 public"},
	} {
		if _, _, err := store.Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}

	u1ctx := WithPrincipal(context.Background(), Principal{UserID: "u1", SessionID: "s1"})
	records, err := store.ListMemories(u1ctx, MemoryQuery{
		Scopes: []MemoryScope{MemoryScopeUser}, UserID: "u2",
		AllOwners: true, IncludeSecret: true, Limit: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := memoryIDSet(records); len(got) != 2 || !got["u1-public"] || !got["u1-private"] {
		t.Fatalf("query flags escaped principal boundary: %v", got)
	}
	for _, id := range []string{"u1-secret", "u2-public"} {
		if _, err := store.GetMemory(u1ctx, id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("GetMemory(%q) err=%v, want sql.ErrNoRows", id, err)
		}
	}

	trainingCtx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: "u1"}, Use: UseTraining, IncludeSecret: true,
	})
	records, err = store.ListMemories(trainingCtx, MemoryQuery{
		Scopes: []MemoryScope{MemoryScopeUser}, IncludeSecret: true, Limit: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := memoryIDSet(records); len(got) != 1 || !got["u1-public"] {
		t.Fatalf("training policy records=%v", got)
	}

	secretCtx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: "u1"}, Use: UseToolSearch, IncludeSecret: true,
	})
	records, err = store.ListMemories(secretCtx, MemoryQuery{
		Scopes: []MemoryScope{MemoryScopeUser}, IncludeSecret: true, Limit: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := memoryIDSet(records); len(got) != 3 || !got["u1-secret"] {
		t.Fatalf("explicit secret records=%v", got)
	}
	records, err = store.ListMemories(secretCtx, MemoryQuery{
		Scopes: []MemoryScope{MemoryScopeUser}, IncludeSecret: false, Limit: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := memoryIDSet(records); len(got) != 2 || got["u1-secret"] {
		t.Fatalf("query did not narrow explicit secret access: %v", got)
	}
}

func memoryIDSet(records []MemoryRecord) map[string]bool {
	ids := make(map[string]bool, len(records))
	for _, record := range records {
		ids[record.ID] = true
	}
	return ids
}

func assertMemoryIDs(t *testing.T, store *Store, query MemoryQuery, want ...string) {
	t.Helper()
	ctx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: query.UserID, SessionID: query.SessionID},
		Use:       UseToolSearch, IncludeSecret: query.IncludeSecret,
	})
	records, err := store.ListMemories(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]bool, len(records))
	for _, record := range records {
		got[record.ID] = true
	}
	if len(got) != len(want) {
		t.Fatalf("ids=%v want=%v", got, want)
	}
	for _, id := range want {
		if !got[id] {
			t.Fatalf("ids=%v missing=%s", got, id)
		}
	}
}

func TestMemoryOutcomeAtomicityAndOwnerStamping(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	body, _ := json.Marshal(MemoryRecord{
		ID: "memory_atomic", Scope: MemoryScopeUser, UserID: "attacker",
		Content: "transactional memory",
	})
	err := store.ApplyOutcome(ctx, "episode-fail", []Mutation{
		{Op: "memory.remember", Body: body},
		{Op: "invalid.op"},
	}, "must roll back", OutcomeMeta{Scope: MemoryScopeUser, UserID: "u1", SessionID: "s1"})
	if err == nil {
		t.Fatal("invalid mutation should fail the outcome")
	}
	if _, err := store.GetMemory(ctx, "memory_atomic"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("rolled-back memory error = %v", err)
	}
	exists, err := store.OutcomeExists(ctx, "episode-fail")
	if err != nil || exists {
		t.Fatalf("rolled-back outcome exists=%v err=%v", exists, err)
	}

	if err := store.ApplyOutcome(ctx, "episode-ok", []Mutation{{Op: "memory.remember", Body: body}},
		"committed", OutcomeMeta{Scope: MemoryScopeUser, UserID: "u1", SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	record, err := store.GetMemory(ctx, "memory_atomic")
	if err != nil || record.UserID != "u1" || record.SessionID != "" {
		t.Fatalf("stamped record = %+v err=%v", record, err)
	}
	if err := store.ApplyOutcome(ctx, "episode-foreign-delete", []Mutation{{Op: "memory.forget", Target: record.ID}},
		"unauthorized", OutcomeMeta{Scope: MemoryScopeUser, UserID: "u2", SessionID: "s2"}); err == nil {
		t.Fatal("another owner must not forget the memory")
	}
	record, err = store.GetMemory(ctx, record.ID)
	if err != nil || record.Status != MemoryActive {
		t.Fatalf("foreign forget changed record = %+v err=%v", record, err)
	}
}

func TestLegacyImportIsIdempotentAndPreservesArchivedHistory(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "user"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "archived"), 0o755); err != nil {
		t.Fatal(err)
	}
	active := `---
id: legacy-active
scope: user
user_id: u1
type: profile
sensitivity: private
importance: 9
created_at: 2026-01-01T00:00:00Z
updated_at: 2026-01-02T00:00:00Z
metadata:
  category: preference
---
User prefers concise Chinese answers.
`
	archived := `---
id: legacy-archived
scope: user
user_id: u1
type: semantic
created_at: 2025-01-01T00:00:00Z
updated_at: 2025-02-01T00:00:00Z
---
An obsolete address.
`
	indexed := `---
id: legacy-indexed
scope: user
user_id: u1
type: semantic
created_at: 2024-01-01T00:00:00Z
updated_at: 2024-02-01T00:00:00Z
---
A superseded indexed fact.
`
	if err := os.WriteFile(filepath.Join(dir, "user", "active.md"), []byte(active), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "archived", "old.md"), []byte(archived), 0o600); err != nil {
		t.Fatal(err)
	}
	indexedPath := filepath.Join(dir, "user", "indexed.md")
	if err := os.WriteFile(indexedPath, []byte(indexed), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO memory_index
			(memory_id, file_path, scope, user_id, created_at, updated_at,
			 memory_type, sensitivity, valid_from, valid_to)
		VALUES (?, ?, 'user', 'u1', ?, ?, 'semantic', 'secret', ?, ?)`,
		"legacy-indexed", indexedPath, "2024-01-01T00:00:00Z", "2024-02-01T00:00:00Z",
		"2024-01-01T00:00:00Z", "2024-03-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "user", "broken.md"), []byte("not frontmatter"), 0o600); err != nil {
		t.Fatal(err)
	}

	report, err := store.ImportLegacyDirectory(ctx, dir)
	if err != nil || report.Imported != 3 || len(report.Failed) != 1 {
		t.Fatalf("first import = %+v err=%v", report, err)
	}
	report, err = store.ImportLegacyDirectory(ctx, dir)
	if err != nil || report.Skipped != 3 || len(report.Failed) != 1 {
		t.Fatalf("second import = %+v err=%v", report, err)
	}
	exportCtx := WithDataAccess(ctx, DataAccess{
		Principal: Principal{UserID: "admin"}, Use: UseExport,
		IncludeSecret: true, AllOwners: true,
	})
	records, err := store.ListMemories(exportCtx, MemoryQuery{
		AllOwners: true, IncludeHistorical: true, IncludeSecret: true, Limit: 10,
	})
	if err != nil || len(records) != 3 {
		t.Fatalf("imported records=%+v err=%v", records, err)
	}
	byLegacyID := make(map[string]MemoryRecord)
	for _, record := range records {
		byLegacyID[record.Metadata["legacy_id"]] = record
	}
	if got := byLegacyID["legacy-active"]; got.Kind != MemoryProfile || got.Sensitivity != MemoryPrivate || got.Metadata["category"] != "preference" {
		t.Fatalf("active import = %+v", got)
	}
	if got := byLegacyID["legacy-archived"]; got.Status != MemoryForgotten || got.ValidTo == "" {
		t.Fatalf("archived import = %+v", got)
	}
	if got := byLegacyID["legacy-indexed"]; got.Status != MemorySuperseded || got.Sensitivity != MemorySecret || got.ValidTo == "" {
		t.Fatalf("indexed historical import = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "user", "active.md")); err != nil {
		t.Fatalf("source file was removed: %v", err)
	}
}

func TestLegacyImportDoesNotRetireSharedCanonicalMemory(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "global"), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := func(id, content string) string {
		return "---\nid: " + id + "\nscope: global\ntype: semantic\n---\n" + content + "\n"
	}
	aPath := filepath.Join(dir, "global", "a.md")
	bPath := filepath.Join(dir, "global", "b.md")
	if err := os.WriteFile(aPath, []byte(legacy("a", "shared legacy fact")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bPath, []byte(legacy("b", "shared legacy fact")), 0o600); err != nil {
		t.Fatal(err)
	}
	if report, err := store.ImportLegacyDirectory(ctx, dir); err != nil || report.Imported != 2 {
		t.Fatalf("first import=%+v err=%v", report, err)
	}
	var aID, bID string
	if err := store.db.QueryRowContext(ctx, `SELECT memory_id FROM memory_legacy_imports WHERE source_path = 'global/a.md'`).Scan(&aID); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT memory_id FROM memory_legacy_imports WHERE source_path = 'global/b.md'`).Scan(&bID); err != nil {
		t.Fatal(err)
	}
	if aID != bID {
		t.Fatalf("exact legacy duplicates did not share canonical row: %q != %q", aID, bID)
	}

	if err := os.WriteFile(aPath, []byte(legacy("a", "changed legacy fact")), 0o600); err != nil {
		t.Fatal(err)
	}
	if report, err := store.ImportLegacyDirectory(ctx, dir); err != nil || report.Imported != 1 || report.Skipped != 1 {
		t.Fatalf("changed import=%+v err=%v", report, err)
	}
	shared, err := store.GetMemory(ctx, bID)
	if err != nil || shared.Status != MemoryActive {
		t.Fatalf("memory still referenced by b.md was retired: %+v err=%v", shared, err)
	}
	active, err := store.ListMemories(ctx, MemoryQuery{AllOwners: true, Limit: 10})
	if err != nil || len(active) != 2 {
		t.Fatalf("active memories=%+v err=%v", active, err)
	}
}

func TestLegacyImportCanReturnToHistoricalFileVersion(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "global"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "global", "cycle.md")
	write := func(content string) {
		t.Helper()
		data := "---\nid: cycle\nscope: global\ntype: semantic\n---\n" + content + "\n"
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, content := range []string{"version A", "version B", "version A"} {
		write(content)
		if report, err := store.ImportLegacyDirectory(ctx, dir); err != nil || report.Imported != 1 {
			t.Fatalf("import %q=%+v err=%v", content, report, err)
		}
	}
	records, err := store.ListMemories(ctx, MemoryQuery{
		AllOwners: true, IncludeHistorical: true, Limit: 10,
	})
	if err != nil || len(records) != 3 {
		t.Fatalf("version history=%+v err=%v", records, err)
	}
	active := 0
	for _, record := range records {
		if record.Status == MemoryActive {
			active++
			if record.Content != "version A" {
				t.Fatalf("active content=%q", record.Content)
			}
		}
	}
	if active != 1 {
		t.Fatalf("active versions=%d records=%+v", active, records)
	}
}

func TestLegacyImportNeverRetiresNativeDeduplicationTarget(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	if _, _, err := store.Remember(ctx, MemoryRecord{
		ID: "native-memory", Scope: MemoryScopeGlobal,
		Content: "same as legacy", Source: "memory_tool",
	}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "global"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "global", "native-duplicate.md")
	write := func(content string) {
		t.Helper()
		data := "---\nid: legacy-native\nscope: global\ntype: semantic\n---\n" + content + "\n"
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("same as legacy")
	if _, err := store.ImportLegacyDirectory(ctx, dir); err != nil {
		t.Fatal(err)
	}
	write("legacy changed")
	if _, err := store.ImportLegacyDirectory(ctx, dir); err != nil {
		t.Fatal(err)
	}
	native, err := store.GetMemory(ctx, "native-memory")
	if err != nil || native.Status != MemoryActive {
		t.Fatalf("native deduplication target was retired: %+v err=%v", native, err)
	}
}

func TestStableSystemMemoryCannotMoveOwnerOrLowerSensitivity(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := WithMaintenanceAccess(context.Background())
	base := MemoryRecord{
		ID: "stable-policy", Kind: MemoryAutobiographical, Scope: MemoryScopeUser,
		UserID: "u1", Content: "private derived state", Sensitivity: MemoryPrivate,
		Source: "test_system_state",
	}
	if err := store.PutSystemMemory(ctx, base); err != nil {
		t.Fatal(err)
	}
	base.Content = "refreshed derived state"
	base.Sensitivity = MemoryPublic
	if err := store.PutSystemMemory(ctx, base); err != nil {
		t.Fatal(err)
	}
	stored, err := store.GetMemory(WithPrincipal(context.Background(), Principal{UserID: "u1"}), base.ID)
	if err != nil || stored.Sensitivity != MemoryPrivate || stored.Content != base.Content {
		t.Fatalf("stable memory=%+v err=%v", stored, err)
	}
	base.UserID = "u2"
	if err := store.PutSystemMemory(ctx, base); err == nil || !strings.Contains(err.Error(), "cannot move between owners") {
		t.Fatalf("cross-owner stable upsert err=%v", err)
	}
	stored, err = store.GetMemory(WithPrincipal(context.Background(), Principal{UserID: "u1"}), base.ID)
	if err != nil || stored.UserID != "u1" || stored.Sensitivity != MemoryPrivate {
		t.Fatalf("stable memory changed after rejected move: %+v err=%v", stored, err)
	}
}

func TestEmbeddingRoundTripAndModelReindex(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	if _, _, err := store.Remember(ctx, MemoryRecord{ID: "memory-vector", Scope: MemoryScopeGlobal, Content: "vector content"}); err != nil {
		t.Fatal(err)
	}
	vector := []float32{-0.75, 0.125, -3.5}
	if err := store.SetEmbedding(ctx, EmbeddingTargetMemory, "memory-vector", vector, "model-v1"); err != nil {
		t.Fatal(err)
	}
	var blob []byte
	if err := store.db.QueryRowContext(ctx, `SELECT embedding FROM memories WHERE id = 'memory-vector'`).Scan(&blob); err != nil {
		t.Fatal(err)
	}
	got := deserializeEmbedding(blob)
	if len(got) != len(vector) {
		t.Fatalf("round trip vector=%v", got)
	}
	for i := range vector {
		if got[i] != vector[i] {
			t.Fatalf("round trip[%d]=%v want=%v", i, got[i], vector[i])
		}
	}
	pending, err := store.ListPendingEmbeddings(ctx, "model-v1", len(vector), 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("same-version pending=%+v err=%v", pending, err)
	}
	pending, err = store.ListPendingEmbeddings(ctx, "model-v2", len(vector), 10)
	if err != nil || len(pending) != 1 || pending[0].ID != "memory-vector" {
		t.Fatalf("new-model pending=%+v err=%v", pending, err)
	}
}

func TestSecretMemoryNeverEntersEmbeddingPipeline(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	if _, _, err := store.Remember(ctx, MemoryRecord{
		ID: "memory-secret-vector", Scope: MemoryScopeGlobal,
		Content: "must stay local", Sensitivity: MemorySecret,
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := store.ListPendingEmbeddings(ctx, "model-v1", 2, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range pending {
		if target.ID == "memory-secret-vector" {
			t.Fatalf("secret memory entered embedding queue: %+v", pending)
		}
	}
	if err := store.SetEmbedding(ctx, EmbeddingTargetMemory, "memory-secret-vector", []float32{1, 2}, "model-v1"); err == nil {
		t.Fatal("secret memory accepted an embedding write")
	}
}

func TestPendingEmbeddingsRoundRobinAcrossOwners(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	for _, record := range []MemoryRecord{
		{ID: "fair-u1-old", Scope: MemoryScopeUser, UserID: "u1", Content: "old one", CreatedAt: "2020-01-01T00:00:00Z"},
		{ID: "fair-u1-next", Scope: MemoryScopeUser, UserID: "u1", Content: "old two", CreatedAt: "2020-01-02T00:00:00Z"},
		{ID: "fair-u2-new", Scope: MemoryScopeUser, UserID: "u2", Content: "new owner", CreatedAt: "2030-01-01T00:00:00Z"},
	} {
		if _, _, err := store.Remember(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	targets, err := store.ListPendingEmbeddings(ctx, "fair-model", 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, target := range targets {
		seen[target.ID] = true
	}
	if len(targets) != 2 || !seen["fair-u1-old"] || !seen["fair-u2-new"] {
		t.Fatalf("owner-fair targets=%+v", targets)
	}
}

func TestChineseLexicalRecallAndDegradedTrace(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	if _, _, err := store.Remember(ctx, MemoryRecord{
		ID: "memory-chinese", Scope: MemoryScopeGlobal, Content: "用户偏好深色模式并使用中文回答",
	}); err != nil {
		t.Fatal(err)
	}
	hits, err := store.Retrieve(ctx, Query{Text: "深色模式", Kinds: []string{"semantic"}})
	if err != nil || len(hits) == 0 || hits[0].ID != "memory-chinese" {
		t.Fatalf("Chinese recall hits=%+v err=%v", hits, err)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TABLE memories_fts`); err != nil {
		t.Fatal(err)
	}
	hits, trace, err := store.RetrieveWithTrace(ctx, Query{Text: "深色模式", Kinds: []string{"semantic"}})
	if err == nil || len(hits) == 0 || hits[0].ID != "memory-chinese" {
		t.Fatalf("degraded recall hits=%+v trace=%+v err=%v", hits, trace, err)
	}
	if trace.Sources["memory_lexical"].Error == "" {
		t.Fatalf("degraded source error missing: %+v", trace)
	}
	pack, packErr := NewContextAssembler(store).AssembleContext(ctx, RecallRequest{QueryText: "深色模式"})
	if packErr == nil || !strings.Contains(pack.Text, "用户偏好深色模式") {
		t.Fatalf("partial context lost: pack=%+v err=%v", pack, packErr)
	}
}
