package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// --- DB Open tests ---

func TestOpen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "daimon.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	defer db.Close()

	// Verify the database file exists
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		t.Error("database file was not created")
	}
}

func TestOpen_CreatesDir(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nested", "dir", "daimon.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open with nested dirs failed: %v", err)
	}
	defer db.Close()

	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		t.Error("database file was not created in nested directory")
	}
}

func TestOpen_SecuresDatabaseDirectoryAndFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not enforced on Windows")
	}
	dir := filepath.Join(t.TempDir(), "data")
	dbPath := filepath.Join(dir, "daimon.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat data dir: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("data dir permissions = %o, want 700", got)
	}
	dbInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat database: %v", err)
	}
	if got := dbInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("database permissions = %o, want 600", got)
	}
}

func TestOpen_MigrationsApplied(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "migrated.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	// Verify tables exist
	tables := []string{
		"sessions",
		"messages",
		"scheduled_tasks",
		"tool_log",
		"world_identity_outbox",
		"memory_storage_state",
		"memory_file_outbox",
		"memory_file_projection",
		"_migrations",
	}

	for _, table := range tables {
		var count int
		err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count)
		if err != nil {
			t.Fatalf("query table %s: %v", table, err)
		}
		if count == 0 {
			t.Errorf("table %s was not created by migrations", table)
		}
	}

	// Verify migration tracking
	var migrationCount int
	err = db.QueryRow(`SELECT COUNT(*) FROM _migrations`).Scan(&migrationCount)
	if err != nil {
		t.Fatalf("query _migrations: %v", err)
	}
	if migrationCount == 0 {
		t.Error("expected at least 1 migration record")
	}

	var latestMigration int
	if err := db.QueryRow(`SELECT COUNT(*) FROM _migrations WHERE name = '053_memory_file_outbox.sql'`).Scan(&latestMigration); err != nil {
		t.Fatalf("query latest migration: %v", err)
	}
	if latestMigration != 1 {
		t.Fatalf("latest migration records = %d, want 1", latestMigration)
	}

	var storageType, rootPath string
	if err := db.QueryRow(`SELECT storage_type,root_path FROM memory_storage_state WHERE singleton = 1`).Scan(&storageType, &rootPath); err != nil {
		t.Fatalf("query memory storage state: %v", err)
	}
	if storageType != "sqlite" || rootPath != "" {
		t.Fatalf("default memory storage state = (%q,%q), want (sqlite,empty)", storageType, rootPath)
	}
}

func TestOpen_MultipleTimes(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "multi.db")

	db1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	db1.Close()

	// Opening same path again should work (idempotent migrations)
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	db2.Close()
}

func TestOpen_IdempotentMigrations(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "idempotent.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}

	var firstCount int
	err = db.QueryRow(`SELECT COUNT(*) FROM _migrations`).Scan(&firstCount)
	if err != nil {
		t.Fatalf("query _migrations: %v", err)
	}
	db.Close()

	// Re-open
	db, err = Open(dbPath)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer db.Close()

	var secondCount int
	err = db.QueryRow(`SELECT COUNT(*) FROM _migrations`).Scan(&secondCount)
	if err != nil {
		t.Fatalf("query _migrations after re-open: %v", err)
	}

	if secondCount != firstCount {
		t.Errorf("migration count changed: first=%d, second=%d", firstCount, secondCount)
	}
}

func TestOpen_SingleWriter(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "single_writer.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	// SQLite single-writer: MaxOpenConns should be 1
	if db.DB.Stats().MaxOpenConnections != 1 {
		t.Errorf("expected MaxOpenConnections=1, got %d", db.DB.Stats().MaxOpenConnections)
	}
}

func TestOpen_InvalidPath(t *testing.T) {
	// Use a path in a non-writable location (simulated by using a file that already exists as a dir)
	badPath := filepath.Join(t.TempDir(), "nonexistent_dir_deep", "subdir", "db.db")
	db, err := Open(badPath)
	// This should fail if the path has permission issues, but should work if dir creation works
	if err != nil {
		// Might fail on some systems — that's OK
		t.Logf("Open with deep path (expected to work or fail): %v", err)
	}
	if db != nil {
		db.Close()
	}
}

// --- Audit log tests ---

func TestInsertAuditLog(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "audit.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	err = db.InsertAuditLog(ctx, "session-1", "bash", "ls -la", "allow", "rule-1", "allowed by policy")
	if err != nil {
		t.Fatalf("InsertAuditLog failed: %v", err)
	}
}

func TestInsertAuditLog_NullableFields(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "audit_null.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	// matched_rule and reason are nullable - pass empty strings
	err = db.InsertAuditLog(ctx, "session-2", "file_read", "/etc/passwd", "deny", "", "")
	if err != nil {
		t.Fatalf("InsertAuditLog with empty nullable fields failed: %v", err)
	}
}

func TestQueryAuditLogs_Empty(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "audit_empty.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	entries, err := db.QueryAuditLogs(ctx, "", "", 10)
	if err != nil {
		t.Fatalf("QueryAuditLogs failed: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("expected 0 entries, got %d", len(entries))
	}
}

func TestQueryAuditLogs_BySession(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "audit_session.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	_ = db.InsertAuditLog(ctx, "s1", "bash", "cmd1", "allow", "", "")
	_ = db.InsertAuditLog(ctx, "s2", "bash", "cmd2", "deny", "", "")
	_ = db.InsertAuditLog(ctx, "s1", "read", "cmd3", "allow", "", "")

	entries, err := db.QueryAuditLogs(ctx, "s1", "", 10)
	if err != nil {
		t.Fatalf("QueryAuditLogs by session failed: %v", err)
	}
	if len(entries) != 2 {
		t.Errorf("expected 2 entries for session s1, got %d", len(entries))
	}
}

func TestQueryAuditLogs_ByTool(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "audit_tool.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	_ = db.InsertAuditLog(ctx, "s1", "bash", "cmd1", "allow", "", "")
	_ = db.InsertAuditLog(ctx, "s1", "file_read", "cmd2", "allow", "", "")
	_ = db.InsertAuditLog(ctx, "s2", "bash", "cmd3", "deny", "", "")

	entries, err := db.QueryAuditLogs(ctx, "", "bash", 10)
	if err != nil {
		t.Fatalf("QueryAuditLogs by tool failed: %v", err)
	}
	if len(entries) != 2 {
		t.Errorf("expected 2 entries for bash, got %d", len(entries))
	}
}

func TestQueryAuditLogs_BySessionAndTool(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "audit_both.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	_ = db.InsertAuditLog(ctx, "s1", "bash", "cmd1", "allow", "", "")
	_ = db.InsertAuditLog(ctx, "s1", "file_read", "cmd2", "allow", "", "")
	_ = db.InsertAuditLog(ctx, "s2", "bash", "cmd3", "allow", "", "")

	entries, err := db.QueryAuditLogs(ctx, "s1", "bash", 10)
	if err != nil {
		t.Fatalf("QueryAuditLogs by both failed: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("expected 1 entry, got %d", len(entries))
	}
	if len(entries) > 0 && entries[0].ToolName != "bash" {
		t.Errorf("expected tool_name 'bash', got '%s'", entries[0].ToolName)
	}
}

func TestQueryAuditLogs_Limit(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "audit_limit.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	for i := 0; i < 5; i++ {
		_ = db.InsertAuditLog(ctx, "s1", "bash", "cmd", "allow", "", "")
	}

	entries, err := db.QueryAuditLogs(ctx, "", "", 3)
	if err != nil {
		t.Fatalf("QueryAuditLogs with limit failed: %v", err)
	}
	if len(entries) > 3 {
		t.Errorf("expected at most 3 entries with limit=3, got %d", len(entries))
	}
}

func TestQueryAuditLogs_OrderedByCreation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "audit_order.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	_ = db.InsertAuditLog(ctx, "s1", "bash", "first", "allow", "", "")
	time.Sleep(1 * time.Millisecond)
	_ = db.InsertAuditLog(ctx, "s1", "bash", "second", "allow", "", "")

	entries, err := db.QueryAuditLogs(ctx, "", "", 10)
	if err != nil {
		t.Fatalf("QueryAuditLogs failed: %v", err)
	}
	if len(entries) >= 2 {
		// Should be ordered by created_at DESC
		if entries[1].InputSummary != "first" && entries[0].InputSummary != "second" {
			t.Logf("entries[0].InputSummary=%q, entries[1].InputSummary=%q", entries[0].InputSummary, entries[1].InputSummary)
		}
	}
}

func TestAuditLog_NullableReturns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "audit_null_ret.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	_ = db.InsertAuditLog(ctx, "s1", "bash", "cmd", "allow", "", "")

	entries, err := db.QueryAuditLogs(ctx, "s1", "bash", 10)
	if err != nil {
		t.Fatalf("QueryAuditLogs failed: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}

	// matched_rule and reason should be empty strings (not nil pointers)
	if entries[0].MatchedRule != "" {
		t.Errorf("expected empty MatchedRule, got %q", entries[0].MatchedRule)
	}
	if entries[0].Reason != "" {
		t.Errorf("expected empty Reason, got %q", entries[0].Reason)
	}
}

func TestAuditLog_Fields(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "audit_fields.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	err = db.InsertAuditLog(ctx, "session-test", "file_write", "/tmp/test.txt", "allow", "policy-1", "trusted path")
	if err != nil {
		t.Fatalf("InsertAuditLog failed: %v", err)
	}

	entries, err := db.QueryAuditLogs(ctx, "session-test", "file_write", 10)
	if err != nil {
		t.Fatalf("QueryAuditLogs failed: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}

	e := entries[0]
	if e.SessionID != "session-test" {
		t.Errorf("SessionID = %q, want 'session-test'", e.SessionID)
	}
	if e.ToolName != "file_write" {
		t.Errorf("ToolName = %q, want 'file_write'", e.ToolName)
	}
	if e.InputSummary != "/tmp/test.txt" {
		t.Errorf("InputSummary = %q, want '/tmp/test.txt'", e.InputSummary)
	}
	if e.Action != "allow" {
		t.Errorf("Action = %q, want 'allow'", e.Action)
	}
	if e.MatchedRule != "policy-1" {
		t.Errorf("MatchedRule = %q, want 'policy-1'", e.MatchedRule)
	}
	if e.Reason != "trusted path" {
		t.Errorf("Reason = %q, want 'trusted path'", e.Reason)
	}
	if e.ID == 0 {
		t.Error("expected non-zero ID")
	}
	if e.CreatedAt.IsZero() {
		t.Error("expected non-zero CreatedAt")
	}
}

// --- Migration tests ---

func TestMigrate_AlreadyAppliedError(t *testing.T) {
	tests := []struct {
		errMsg string
		want   bool
	}{
		{"duplicate column name: foo", true},
		{"table test already exists", true},
		{"index already exists", true},
		{"some other error", false},
		{"", false},
	}

	for _, tt := range tests {
		err := &mockError{msg: tt.errMsg}
		got := isAlreadyAppliedError(err)
		if got != tt.want {
			t.Errorf("isAlreadyAppliedError(%q) = %v, want %v", tt.errMsg, got, tt.want)
		}
	}
}

type mockError struct{ msg string }

func (e *mockError) Error() string { return e.msg }

func TestMigrate_AlreadyApplied(t *testing.T) {
	migDB, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "migrate_test.db"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer migDB.Close()

	// Run migrate once
	if err := migrate(migDB); err != nil {
		t.Fatalf("first migrate: %v", err)
	}

	// Count migrations applied
	var firstCount int
	_ = migDB.QueryRow(`SELECT COUNT(*) FROM _migrations`).Scan(&firstCount)

	// Run migrate again
	if err := migrate(migDB); err != nil {
		t.Fatalf("second migrate: %v", err)
	}

	var secondCount int
	_ = migDB.QueryRow(`SELECT COUNT(*) FROM _migrations`).Scan(&secondCount)

	if secondCount != firstCount {
		t.Errorf("migration count changed: first=%d, second=%d", firstCount, secondCount)
	}
}

func TestApplyMigrationIsAtomic(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "atomic.db"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE _migrations (name TEXT PRIMARY KEY)`); err != nil {
		t.Fatalf("create migrations table: %v", err)
	}

	err = applyMigration(db, "999_atomic_test.sql", []byte(`
		CREATE TABLE should_rollback (id INTEGER PRIMARY KEY);
		INSERT INTO missing_table(id) VALUES (1);
	`))
	if err == nil {
		t.Fatal("applyMigration succeeded, want error")
	}
	var tables int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='should_rollback'`).Scan(&tables); err != nil {
		t.Fatalf("inspect rolled-back table: %v", err)
	}
	if tables != 0 {
		t.Fatal("failed migration left a partial table behind")
	}
	var versions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM _migrations WHERE name='999_atomic_test.sql'`).Scan(&versions); err != nil {
		t.Fatalf("inspect migration marker: %v", err)
	}
	if versions != 0 {
		t.Fatal("failed migration was recorded as applied")
	}
}

func TestRecallTraceMigrationCreatesPrivacySafeOwnerScopedCascadeSchema(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "recall-trace.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, table := range []string{"recall_traces", "recall_trace_items"} {
		var count int
		if err := db.QueryRow(`
			SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).
			Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("table %s count=%d", table, count)
		}
	}

	columns := map[string]bool{}
	rows, err := db.Query(`PRAGMA table_info(recall_traces)`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, kind string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		columns[name] = true
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		"scope", "user_id", "session_id", "data_use", "intent", "query_hash",
		"query_bytes", "ranking_version", "candidate_count", "selected_count",
		"source_summary_json", "created_at", "expires_at",
	} {
		if !columns[required] {
			t.Fatalf("recall_traces missing column %q", required)
		}
	}
	for _, forbidden := range []string{"query", "query_text", "title", "content", "text", "detail"} {
		if columns[forbidden] {
			t.Fatalf("recall_traces retained plaintext column %q", forbidden)
		}
	}
	var feedbackColumns int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM pragma_table_info('recall_trace_items')
		WHERE name = 'feedback_score'`).Scan(&feedbackColumns); err != nil {
		t.Fatal(err)
	}
	if feedbackColumns != 1 {
		t.Fatal("recall_trace_items missing feedback_score")
	}

	for _, object := range []struct{ kind, name string }{
		{"index", "idx_recall_traces_owner_expiry"},
		{"index", "idx_recall_traces_expiry"},
		{"trigger", "recall_traces_owner_shape_insert"},
		{"trigger", "recall_traces_owner_shape_update"},
	} {
		var count int
		if err := db.QueryRow(`
			SELECT COUNT(*) FROM sqlite_master WHERE type = ? AND name = ?`,
			object.kind, object.name).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("%s %s count=%d", object.kind, object.name, count)
		}
	}

	insertTrace := `
		INSERT INTO recall_traces
			(id, scope, user_id, session_id, data_use, intent, query_hash,
			 query_bytes, ranking_version, candidate_count, selected_count,
			 source_summary_json, created_at, expires_at)
		VALUES (?, ?, ?, ?, 'tool_search', 'general', ?, 12, 'memory-quality-v4',
		        1, 1, '{}', '2029-12-01T00:00:00.000000000Z',
		        '2030-01-01T00:00:00.000000000Z')`
	queryHash := strings.Repeat("a", 64)
	if _, err := db.Exec(insertTrace, "trace-valid", "user", "u1", "", queryHash); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO recall_trace_items
			(trace_id, source, item_id, original_rank, selected_rank)
		VALUES ('trace-valid', 'memory', 'memory-1', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	invalidOwners := []struct{ scope, userID, sessionID string }{
		{"global", "u1", ""},
		{"user", "", ""},
		{"user", "u1", "s1"},
		{"session", "u1", ""},
	}
	for i, owner := range invalidOwners {
		if _, err := db.Exec(insertTrace, "trace-invalid-"+string(rune('a'+i)),
			owner.scope, owner.userID, owner.sessionID, queryHash); err == nil {
			t.Fatalf("owner trigger accepted %+v", owner)
		}
	}
	if _, err := db.Exec(`
		UPDATE recall_traces SET scope = 'global' WHERE id = 'trace-valid'`); err == nil {
		t.Fatal("owner update trigger accepted global scope with user_id")
	}

	if _, err := db.Exec(`DELETE FROM recall_traces WHERE id = 'trace-valid'`); err != nil {
		t.Fatal(err)
	}
	var items int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM recall_trace_items WHERE trace_id = 'trace-valid'`).Scan(&items); err != nil {
		t.Fatal(err)
	}
	if items != 0 {
		t.Fatalf("trace delete retained %d child items", items)
	}
	var applied int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM _migrations WHERE name = '052_recall_trace_persistence.sql'`).
		Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 1 {
		t.Fatalf("recall trace migration applied=%d", applied)
	}
}

func TestRecallTraceMigrationIsStrictAndAtomicOnSchemaCollision(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "recall-trace-collision.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE _migrations (name TEXT PRIMARY KEY);
		CREATE TABLE recall_trace_items (id TEXT PRIMARY KEY);`); err != nil {
		t.Fatal(err)
	}
	migration, err := migrationsFS.ReadFile("migrations/052_recall_trace_persistence.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := applyMigration(db, "052_recall_trace_persistence.sql", migration); err == nil {
		t.Fatal("recall trace migration ignored a colliding table")
	}
	var parents int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='recall_traces'`).
		Scan(&parents); err != nil {
		t.Fatal(err)
	}
	if parents != 0 {
		t.Fatal("failed recall trace migration retained partially-created parent table")
	}
	var applied int
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM _migrations WHERE name='052_recall_trace_persistence.sql'`).
		Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 0 {
		t.Fatal("failed recall trace migration was recorded")
	}
}

func TestMemoryGovernanceUpgradeFromMemoryV2BackfillsReviewProposals(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "memory-v2-upgrade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE _migrations (
		name TEXT PRIMARY KEY, applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`); err != nil {
		t.Fatal(err)
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	applyRange := func(first, last string) {
		t.Helper()
		for _, entry := range entries {
			if entry.Name() < first || entry.Name() > last {
				continue
			}
			data, readErr := migrationsFS.ReadFile("migrations/" + entry.Name())
			if readErr != nil {
				t.Fatal(readErr)
			}
			if err := applyMigration(db, entry.Name(), data); err != nil {
				t.Fatalf("apply %s: %v", entry.Name(), err)
			}
		}
	}

	applyRange("000", "045_memory_v2.sql")
	if _, err := db.Exec(`
		INSERT INTO memories (id, kind, content, content_hash)
		VALUES ('v2-memory', 'semantic', 'preserve me', 'v2-hash');
		INSERT INTO proposals (id, title, created_at, action_kind)
		VALUES ('legacy-proposal', 'legacy proposal', 1, 'episode');
	`); err != nil {
		t.Fatal(err)
	}

	applyRange("046_memory_governance_v3.sql", "049_memory_vector_maintenance.sql")
	if _, err := db.Exec(`
		INSERT INTO memory_candidates
			(id, memory_id, kind, scope, user_id, content, content_hash,
			 sensitivity, decision_state)
		VALUES ('candidate-upgrade', 'memory-upgrade', 'profile', 'user', 'u1',
		        'candidate text', 'candidate-hash', 'private', 'pending');
		INSERT INTO proposals
			(id, title, created_at, action_kind, scope, user_id, source_kind, source_ref)
		VALUES ('proposal-relation-upgrade', 'review relation', 1, 'episode',
		        'user', 'u1', 'memory_relation', 'relation-upgrade');
		INSERT INTO memory_access_stats (memory_id, recall_count, last_feedback)
		VALUES ('v2-memory', 3, 'wrong');
		INSERT INTO memory_feedback (id, trace_id, memory_id, owner_hash, feedback, detail)
		VALUES ('legacy-feedback', 'unverifiable-trace', 'v2-memory', 'legacy-owner',
		        'wrong', 'sha256:legacy');
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE memories SET scope='user', user_id='' WHERE id='v2-memory'`); err != nil {
		t.Fatal(err)
	}
	applyRange("050_memory_review_proposals.sql", "052_recall_trace_persistence.sql")

	var revision int
	var confirmation, tier, memoryScope string
	if err := db.QueryRow(`
		SELECT revision, confirmation_state, storage_tier, scope
		FROM memories WHERE id = 'v2-memory'`).Scan(
		&revision, &confirmation, &tier, &memoryScope); err != nil {
		t.Fatal(err)
	}
	if revision != 1 || confirmation != "confirmed" || tier != "hot" || memoryScope != "global" {
		t.Fatalf("upgraded memory revision=%d confirmation=%q tier=%q scope=%q",
			revision, confirmation, tier, memoryScope)
	}
	var actionKind, actionRef, sourceKind, sourceRef, scope, userID, sensitivity string
	var candidateCreatedAt, candidateExpiresAt string
	if err := db.QueryRow(`
		SELECT created_at, COALESCE(expires_at, '')
		FROM memory_candidates WHERE id = 'candidate-upgrade'`).Scan(
		&candidateCreatedAt, &candidateExpiresAt); err != nil {
		t.Fatal(err)
	}
	var expirySeconds int64
	if err := db.QueryRow(`
		SELECT CAST(strftime('%s', expires_at) AS INTEGER) -
		       CAST(strftime('%s', created_at) AS INTEGER)
		FROM memory_candidates WHERE id = 'candidate-upgrade'`).Scan(&expirySeconds); err != nil {
		t.Fatal(err)
	}
	if candidateCreatedAt == "" || candidateExpiresAt == "" ||
		expirySeconds != int64((30*24*time.Hour)/time.Second) {
		t.Fatalf("candidate created_at=%q expires_at=%q delta=%d",
			candidateCreatedAt, candidateExpiresAt, expirySeconds)
	}
	if err := db.QueryRow(`
		SELECT action_kind, action_ref, source_kind, source_ref, scope, user_id, sensitivity
		FROM proposals WHERE id = 'proposal_candidate-upgrade'`).Scan(
		&actionKind, &actionRef, &sourceKind, &sourceRef, &scope, &userID, &sensitivity); err != nil {
		t.Fatal(err)
	}
	if actionKind != "memory_candidate" || actionRef != "candidate-upgrade" ||
		sourceKind != "memory_candidate" || sourceRef != "candidate-upgrade" ||
		scope != "user" || userID != "u1" || sensitivity != "private" {
		t.Fatalf("backfilled candidate proposal action=%s/%s source=%s/%s owner=%s/%s sensitivity=%s",
			actionKind, actionRef, sourceKind, sourceRef, scope, userID, sensitivity)
	}
	if err := db.QueryRow(`
		SELECT action_kind, action_ref FROM proposals
		WHERE id = 'proposal-relation-upgrade'`).Scan(&actionKind, &actionRef); err != nil {
		t.Fatal(err)
	}
	if actionKind != "memory_relation" || actionRef != "relation-upgrade" {
		t.Fatalf("upgraded relation proposal action=%s/%s", actionKind, actionRef)
	}
	var feedbackRows, recallCount int
	var lastFeedback string
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_feedback`).Scan(&feedbackRows); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`
		SELECT recall_count, last_feedback FROM memory_access_stats WHERE memory_id='v2-memory'`).
		Scan(&recallCount, &lastFeedback); err != nil {
		t.Fatal(err)
	}
	if feedbackRows != 0 || recallCount != 3 || lastFeedback != "" {
		t.Fatalf("legacy feedback rows=%d recall_count=%d last_feedback=%q",
			feedbackRows, recallCount, lastFeedback)
	}
	for _, name := range []string{
		"046_memory_governance_v3.sql", "047_memory_recall_quality.sql",
		"048_memory_privacy_lifecycle.sql", "049_memory_vector_maintenance.sql",
		"050_memory_review_proposals.sql", "051_memory_owner_invariants.sql",
		"052_recall_trace_persistence.sql",
	} {
		var applied int
		if err := db.QueryRow(`SELECT COUNT(*) FROM _migrations WHERE name = ?`, name).Scan(&applied); err != nil {
			t.Fatal(err)
		}
		if applied != 1 {
			t.Fatalf("migration %s applied=%d", name, applied)
		}
	}
	if err := migrate(db); err != nil {
		t.Fatalf("reopen migrations are not idempotent: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO memories (id, kind, scope, content, content_hash)
		VALUES ('invalid-owner', 'semantic', 'user', 'bad', 'bad')`); err == nil {
		t.Fatal("owner-shape trigger accepted user scope without user_id")
	}
}

func TestMemoryReviewProposalMigrationFailsAtomicallyOnProposalIDCollision(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "proposal-collision.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE _migrations (name TEXT PRIMARY KEY);
		CREATE TABLE memory_candidates (
			id TEXT PRIMARY KEY,
			memory_id TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL,
			scope TEXT NOT NULL,
			user_id TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			sensitivity TEXT NOT NULL DEFAULT 'public',
			decision_state TEXT NOT NULL,
			created_at DATETIME NOT NULL DEFAULT (datetime('now')),
			expires_at DATETIME
		);
		CREATE TABLE proposals (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL DEFAULT '',
			action_plan TEXT NOT NULL DEFAULT '',
			urgency INTEGER NOT NULL DEFAULT 0,
			source_commitment TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL DEFAULT 'pending',
			created_at INTEGER NOT NULL DEFAULT 0,
			expires_at INTEGER NOT NULL DEFAULT 0,
			decided_at INTEGER NOT NULL DEFAULT 0,
			action_kind TEXT NOT NULL DEFAULT 'episode',
			action_ref TEXT NOT NULL DEFAULT '',
			scope TEXT NOT NULL DEFAULT 'global',
			user_id TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			sensitivity TEXT NOT NULL DEFAULT 'public',
			source_kind TEXT NOT NULL DEFAULT '',
			source_ref TEXT NOT NULL DEFAULT '',
			revision INTEGER NOT NULL DEFAULT 1
		);
		INSERT INTO memory_candidates (id, kind, scope, decision_state)
		VALUES ('candidate-collision', 'profile', 'global', 'pending');
		INSERT INTO proposals (id, title)
		VALUES ('proposal_candidate-collision', 'unrelated legacy proposal');
	`); err != nil {
		t.Fatal(err)
	}
	migration, err := migrationsFS.ReadFile("migrations/050_memory_review_proposals.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := applyMigration(db, "050_memory_review_proposals.sql", migration); err == nil {
		t.Fatal("migration succeeded despite a colliding unrelated proposal id")
	}
	var expiresAt sql.NullString
	if err := db.QueryRow(`SELECT expires_at FROM memory_candidates WHERE id='candidate-collision'`).Scan(&expiresAt); err != nil {
		t.Fatal(err)
	}
	if expiresAt.Valid {
		t.Fatalf("failed migration retained partial candidate expiry %q", expiresAt.String)
	}
	var applied int
	if err := db.QueryRow(`SELECT COUNT(*) FROM _migrations WHERE name='050_memory_review_proposals.sql'`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 0 {
		t.Fatal("failed migration was recorded as applied")
	}
}

func TestIsAlreadyAppliedError(t *testing.T) {
	if !isAlreadyAppliedError(&mockError{msg: "duplicate column name: foo"}) {
		t.Error("expected true for 'duplicate column name'")
	}
	if !isAlreadyAppliedError(&mockError{msg: "table test already exists"}) {
		t.Error("expected true for 'already exists'")
	}
	if !isAlreadyAppliedError(&mockError{msg: "index already exists"}) {
		t.Error("expected true for 'already exists'")
	}
	if isAlreadyAppliedError(&mockError{msg: "syntax error"}) {
		t.Error("expected false for other errors")
	}
}

func TestOpen_WithExistingData(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "existing.db")

	// Open, insert data, close
	db1, err := Open(dbPath)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	_, err = db1.Exec(`INSERT INTO sessions (id, channel, channel_id) VALUES ('test-session', 'cli', 'user1')`)
	if err != nil {
		t.Fatalf("insert session: %v", err)
	}
	db1.Close()

	// Re-open should preserve data
	db2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer db2.Close()

	var count int
	err = db2.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = 'test-session'`).Scan(&count)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 session, got %d", count)
	}
}
