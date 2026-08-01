package world

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func explicitMemoryMeta(user string) OutcomeMeta {
	return OutcomeMeta{Scope: MemoryScopeUser, UserID: user, Actor: ActorUser,
		EvidenceType: EvidenceUserExplicit, ExplicitMemoryIntent: true}
}

func memoryMutation(t *testing.T, record MemoryRecord) Mutation {
	t.Helper()
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return Mutation{Op: "memory.remember", Body: body}
}

func TestMemoryFileOutboxCommitsWithOutcomeAndProjects(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	root := filepath.Join(t.TempDir(), "memory")
	if err := store.ConfigureMemoryFileStorage(context.Background(), root, "file"); err != nil {
		t.Fatal(err)
	}
	record := MemoryRecord{ID: "file-outcome", Kind: MemoryProfile, Scope: MemoryScopeUser,
		Title: "Editor", Content: "Use small modules.", Sensitivity: MemoryPrivate}
	if err := store.ApplyOutcome(context.Background(), "ep-file", []Mutation{memoryMutation(t, record)}, "saved", explicitMemoryMeta("alice")); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := store.db.QueryRow(`SELECT state FROM memory_file_outbox WHERE episode_id='ep-file'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "applied" {
		t.Fatalf("outbox state=%q", state)
	}
	stored, err := rawMemoryFileRecord(context.Background(), store.db, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	path, err := store.memoryFiles.PathFor(stored)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("Use small modules.")) {
		t.Fatalf("file=%s", data)
	}
	var projected int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_file_projection WHERE memory_id=?`, record.ID).Scan(&projected); err != nil || projected != 1 {
		t.Fatalf("projection=%d err=%v", projected, err)
	}
	edited := bytes.Replace(data, []byte("Use small modules."), []byte("Use tiny modules."), 1)
	if err := os.WriteFile(path, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	ownerCtx := WithDataAccess(context.Background(), DataAccess{Principal: Principal{UserID: "alice"}, Use: UseToolSearch})
	manual, err := store.GetMemory(ownerCtx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if manual.Content != "Use tiny modules." {
		t.Fatalf("manual content=%q", manual.Content)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	listed, err := store.ListMemories(ownerCtx, MemoryQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 0 {
		t.Fatalf("manually deleted memory remained visible: %+v", listed)
	}
}

func TestMemoryFileOutboxRollsBackAndChainsExpectedHashes(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	root := t.TempDir()
	if err := store.ConfigureMemoryFileStorage(context.Background(), root, "file"); err != nil {
		t.Fatal(err)
	}
	files := store.memoryFiles
	store.memoryFiles = nil // leave committed intents pending for inspection
	record := MemoryRecord{ID: "chain", Kind: MemoryProfile, Scope: MemoryScopeUser, Title: "Style", Content: "first", Sensitivity: MemoryPrivate}
	err := store.ApplyOutcome(context.Background(), "ep-rollback", []Mutation{memoryMutation(t, record), {Op: "invalid.op"}}, "bad", explicitMemoryMeta("alice"))
	if err == nil {
		t.Fatal("invalid outcome succeeded")
	}
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_file_outbox`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rolled back outbox=%d err=%v", count, err)
	}
	if err := store.ApplyOutcome(context.Background(), "ep-one", []Mutation{memoryMutation(t, record)}, "one", explicitMemoryMeta("alice")); err != nil {
		t.Fatal(err)
	}
	stored, err := rawMemoryFileRecord(context.Background(), store.db, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(MemoryRecord{ID: "chain-two", Kind: MemoryProfile, Scope: MemoryScopeUser, Title: "Style 2", Content: "second", Sensitivity: MemoryPrivate})
	if err := store.ApplyOutcome(context.Background(), "ep-two", []Mutation{{Op: "memory.supersede", Target: stored.ID, ExpectedRevision: stored.Revision, Body: body}}, "two", explicitMemoryMeta("alice")); err != nil {
		t.Fatal(err)
	}
	rows, err := store.db.Query(`SELECT expected_hash,content_hash FROM memory_file_outbox ORDER BY world_change_seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var pairs [][2]string
	for rows.Next() {
		var p [2]string
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			t.Fatal(err)
		}
		pairs = append(pairs, p)
	}
	if len(pairs) < 3 {
		t.Fatalf("outbox rows=%d", len(pairs))
	}
	// The superseded old record targets the same path as the first put.
	if pairs[1][0] != pairs[0][1] {
		t.Fatalf("hash chain=%v", pairs)
	}
	store.memoryFiles = files
	if _, err := store.ApplyMemoryFileOutbox(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryFileOutboxSecretPayloadAndCASConflict(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	provider, err := NewStaticSecretKeyProvider("k", map[string][]byte{"k": bytes.Repeat([]byte{7}, secretKeySize)})
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretKeyProvider(provider)
	if err := store.ConfigureMemoryFileStorage(context.Background(), t.TempDir(), "file"); err != nil {
		t.Fatal(err)
	}
	files := store.memoryFiles
	store.memoryFiles = nil
	record := MemoryRecord{ID: "secret-outbox", Kind: MemoryProfile, Scope: MemoryScopeUser, Title: "Token", Content: "never-plaintext", Sensitivity: MemorySecret}
	if err := store.ApplyOutcome(context.Background(), "ep-secret", []Mutation{memoryMutation(t, record)}, "secret", explicitMemoryMeta("alice")); err != nil {
		t.Fatal(err)
	}
	var payload []byte
	var expected string
	if err := store.db.QueryRow(`SELECT content,expected_hash FROM memory_file_outbox WHERE memory_id=?`, record.ID).Scan(&payload, &expected); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(payload, []byte("never-plaintext")) || bytes.Contains(payload, []byte("Token")) {
		t.Fatalf("plaintext leaked: %s", payload)
	}
	stored, err := rawMemoryFileRecord(context.Background(), store.db, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	path, err := files.PathFor(stored)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("manual"), 0600); err != nil {
		t.Fatal(err)
	}
	store.memoryFiles = files
	_, err = store.ApplyMemoryFileOutbox(context.Background(), "ep-secret")
	if !errors.Is(err, ErrMemoryFileConflict) {
		t.Fatalf("conflict err=%v expected=%s", err, expected)
	}
	var state string
	if err := store.db.QueryRow(`SELECT state FROM memory_file_outbox WHERE memory_id=?`, record.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "conflict" {
		t.Fatalf("state=%q", state)
	}
}

func TestMemoryFileOutboxMovesPublicFileWhenSensitivityBecomesSecret(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	provider, err := NewStaticSecretKeyProvider("k", map[string][]byte{"k": bytes.Repeat([]byte{9}, secretKeySize)})
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretKeyProvider(provider)
	if err := store.ConfigureMemoryFileStorage(context.Background(), t.TempDir(), "file"); err != nil {
		t.Fatal(err)
	}
	record := MemoryRecord{ID: "sensitivity-move", Kind: MemorySemantic, Scope: MemoryScopeUser,
		Title: "Credential", Content: "initial private value", Sensitivity: MemoryPrivate}
	if err := store.ApplyOutcome(context.Background(), "ep-private", []Mutation{memoryMutation(t, record)}, "saved", explicitMemoryMeta("alice")); err != nil {
		t.Fatal(err)
	}
	stored, err := rawMemoryFileRecord(context.Background(), store.db, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	oldPath, err := store.memoryFiles.PathFor(stored)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(JournalEntry{ID: record.ID, Summary: "Credential", Detail: "rotated secret value", Sensitivity: MemorySecret})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyOutcome(context.Background(), "ep-secret-move", []Mutation{{
		Op: "fact.upsert", Body: body, ExpectedRevision: stored.Revision,
	}}, "protected", explicitMemoryMeta("alice")); err != nil {
		t.Fatal(err)
	}
	secret, err := rawMemoryFileRecord(context.Background(), store.db, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	newPath, err := store.memoryFiles.PathFor(secret)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(newPath) != ".enc" {
		t.Fatalf("secret path = %q", newPath)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old public file still exists: %v", err)
	}
	data, err := os.ReadFile(newPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("rotated secret value")) {
		t.Fatalf("secret plaintext leaked: %s", data)
	}
	var previousPath, state string
	if err := store.db.QueryRow(`SELECT previous_relative_path,state FROM memory_file_outbox
		WHERE memory_id=? ORDER BY world_change_seq DESC LIMIT 1`, record.ID).Scan(&previousPath, &state); err != nil {
		t.Fatal(err)
	}
	if previousPath == "" || state != "applied" {
		t.Fatalf("previous path=%q state=%q", previousPath, state)
	}
	var projections int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM memory_file_projection WHERE memory_id=?`, record.ID).Scan(&projections); err != nil {
		t.Fatal(err)
	}
	if projections != 1 {
		t.Fatalf("projections = %d", projections)
	}
}

func TestConfigureMemoryFileStorageResumesPartialExport(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	for _, record := range []MemoryRecord{
		{ID: "resume-one", Kind: MemoryProfile, Scope: MemoryScopeUser, UserID: "alice", Content: "one"},
		{ID: "resume-two", Kind: MemoryProfile, Scope: MemoryScopeUser, UserID: "alice", Content: "two"},
	} {
		if _, _, err := store.Remember(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	files, err := NewMemoryFileStore(root)
	if err != nil {
		t.Fatal(err)
	}
	first, err := rawMemoryFileRecord(ctx, store.db, "resume-one")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := files.Put(ctx, first, MemoryFileAbsentHash); err != nil {
		t.Fatal(err)
	}
	if err := store.ConfigureMemoryFileStorage(ctx, root, "file"); err != nil {
		t.Fatal(err)
	}
	status, err := store.GetMemoryFileStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.StorageType != "file" || status.Files != 2 || status.Projections != 2 {
		t.Fatalf("status = %+v", status)
	}
	report, err := store.VerifyMemoryFiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.MatchedProjections != 2 || report.MissingProjections != 0 || report.HashMismatches != 0 {
		t.Fatalf("verification = %+v", report)
	}
}

func TestConfigureMemoryFileStorageRejectsDivergentPartialExport(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	if _, _, err := store.Remember(ctx, MemoryRecord{ID: "resume-conflict", Kind: MemoryProfile,
		Scope: MemoryScopeUser, UserID: "alice", Content: "database"}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	files, err := NewMemoryFileStore(root)
	if err != nil {
		t.Fatal(err)
	}
	record, err := rawMemoryFileRecord(ctx, store.db, "resume-conflict")
	if err != nil {
		t.Fatal(err)
	}
	record.Content = "manual divergence"
	if _, err := files.Put(ctx, record, MemoryFileAbsentHash); err != nil {
		t.Fatal(err)
	}
	err = store.ConfigureMemoryFileStorage(ctx, root, "file")
	if !errors.Is(err, ErrMemoryFileConflict) {
		t.Fatalf("ConfigureMemoryFileStorage error = %v", err)
	}
	var mode string
	if err := store.db.QueryRow(`SELECT storage_type FROM memory_storage_state WHERE singleton=1`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "sqlite" || store.memoryFiles != nil {
		t.Fatalf("failed migration mode=%q files=%v", mode, store.memoryFiles)
	}
}

func TestRebuildMemoryFileProjectionFromCanonicalFiles(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	ctx := context.Background()
	if err := store.ConfigureMemoryFileStorage(ctx, t.TempDir(), "file"); err != nil {
		t.Fatal(err)
	}
	record := MemoryRecord{ID: "rebuild-file", Kind: MemorySemantic, Scope: MemoryScopeUser,
		Title: "Rebuild", Content: "canonical searchable content"}
	if err := store.ApplyOutcome(ctx, "ep-rebuild-file", []Mutation{memoryMutation(t, record)}, "saved", explicitMemoryMeta("alice")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM memory_file_projection; DELETE FROM memories_fts`); err != nil {
		t.Fatal(err)
	}
	count, err := store.RebuildMemoryFileProjection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("rebuilt projections = %d", count)
	}
	ownerCtx := WithDataAccess(ctx, DataAccess{Principal: Principal{UserID: "alice"}, Use: UseToolSearch})
	hits, err := store.Retrieve(ownerCtx, Query{Text: "canonical searchable", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].ID != record.ID {
		t.Fatalf("rebuilt hits = %+v", hits)
	}
}
