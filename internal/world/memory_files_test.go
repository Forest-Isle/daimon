package world

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMemoryFileStorePutLoadAndManualEditCAS(t *testing.T) {
	store, err := NewMemoryFileStore(filepath.Join(t.TempDir(), "memory"))
	if err != nil {
		t.Fatal(err)
	}
	record := MemoryRecord{
		ID: "memory/preferences/unsafe", Kind: MemoryProfile, Scope: MemoryScopeUser,
		UserID: "user/../alice", Title: "Editor preference", Content: "Use dark mode.",
		Sensitivity: MemoryPrivate,
	}
	entry, err := store.Put(context.Background(), record, MemoryFileAbsentHash)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(entry.Path, store.Root()+string(filepath.Separator)) ||
		strings.Contains(entry.Path, "user/../alice") || filepath.Ext(entry.Path) != ".md" {
		t.Fatalf("unsafe or unexpected path %q", entry.Path)
	}
	loaded, err := store.Load(context.Background(), entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Record.Content != "Use dark mode." || loaded.Record.Title != "Editor preference" ||
		loaded.Hash != entry.Hash {
		t.Fatalf("loaded = %+v", loaded)
	}

	data, err := os.ReadFile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	edited := bytes.Replace(data, []byte("Use dark mode."), []byte("Use light mode."), 1)
	if err := os.WriteFile(entry.Path, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err = store.Load(context.Background(), entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Record.Content != "Use light mode." || loaded.Hash == entry.Hash {
		t.Fatalf("manual edit not observed: %+v", loaded)
	}
	record.Content = "Use system mode."
	if _, err := store.Put(context.Background(), record, entry.Hash); !errors.Is(err, ErrMemoryFileConflict) {
		t.Fatalf("stale Put error = %v", err)
	}
	replaced, err := store.Put(context.Background(), record, loaded.Hash)
	if err != nil {
		t.Fatal(err)
	}
	if replaced.Record.Content != "Use system mode." {
		t.Fatalf("replacement = %+v", replaced.Record)
	}
}

func TestMemoryFileStoreSecretEnvelopeNeverWritesPlaintext(t *testing.T) {
	store, err := NewMemoryFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	provider, err := NewStaticSecretKeyProvider("test-key", map[string][]byte{
		"test-key": bytes.Repeat([]byte{0x42}, secretKeySize),
	})
	if err != nil {
		t.Fatal(err)
	}
	codec := NewSecretCodec(provider)
	ctx := withSecretCodec(context.Background(), codec)
	record, err := NormalizeMemoryRecord(MemoryRecord{
		ID: "secret-one", Kind: MemoryProfile, Scope: MemoryScopeUser, UserID: "alice",
		Title: "Password", Content: "cobalt-otter-947", Source: "user",
		Sensitivity: MemorySecret, Metadata: map[string]string{"account": "primary"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sealed, _, err := prepareMemoryStorage(ctx, record, "memory")
	if err != nil {
		t.Fatal(err)
	}
	entry, err := store.Put(ctx, sealed, MemoryFileAbsentHash)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(entry.Path) != ".enc" {
		t.Fatalf("secret path = %q", entry.Path)
	}
	data, err := os.ReadFile(entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("cobalt-otter-947")) || bytes.Contains(data, []byte("Password")) ||
		bytes.Contains(data, []byte("primary")) {
		t.Fatalf("secret plaintext leaked to disk:\n%s", data)
	}
	info, err := os.Stat(entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secret mode = %o", info.Mode().Perm())
	}
	loaded, err := store.Load(ctx, entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Record.Content != record.Content || loaded.Record.Title != record.Title ||
		loaded.Record.Metadata["account"] != "primary" {
		t.Fatalf("decrypted record = %+v", loaded.Record)
	}
}

func TestMemoryFileStoreScanManifestDeleteAndIsolation(t *testing.T) {
	store, err := NewMemoryFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	records := []MemoryRecord{
		{ID: "global", Kind: MemorySemantic, Scope: MemoryScopeGlobal, Title: "Global rule", Content: "Always verify."},
		{ID: "alice", Kind: MemoryProfile, Scope: MemoryScopeUser, UserID: "alice", Title: "Alice preference", Content: "Concise replies."},
		{ID: "bob", Kind: MemoryProfile, Scope: MemoryScopeUser, UserID: "bob", Title: "Bob preference", Content: "Detailed replies."},
		{ID: "session", Kind: MemoryEpisodic, Scope: MemoryScopeSession, UserID: "alice", SessionID: "s1", Title: "Session fact", Content: "Current task."},
	}
	written := make(map[string]MemoryFileEntry, len(records))
	for _, record := range records {
		entry, err := store.Put(ctx, record, MemoryFileAbsentHash)
		if err != nil {
			t.Fatalf("Put(%s): %v", record.ID, err)
		}
		written[record.ID] = entry
	}
	alice, err := store.Scan(ctx, Owner{Scope: MemoryScopeUser, UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if len(alice) != 1 || alice[0].Record.ID != "alice" {
		t.Fatalf("alice scan = %+v", alice)
	}
	all, err := store.Scan(ctx)
	if err != nil || len(all) != len(records) {
		t.Fatalf("all scan len=%d err=%v", len(all), err)
	}
	manifest, err := store.RebuildManifest(ctx, Owner{Scope: MemoryScopeUser, UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	manifestData, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(manifestData, []byte("Alice preference")) || bytes.Contains(manifestData, []byte("Bob preference")) {
		t.Fatalf("manifest = %s", manifestData)
	}
	if err := store.Delete(ctx, written["alice"].Record, written["alice"].Hash); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(written["alice"].Path); !os.IsNotExist(err) {
		t.Fatalf("deleted file stat err = %v", err)
	}
	if err := store.Delete(ctx, written["alice"].Record, written["alice"].Hash); !errors.Is(err, ErrMemoryFileConflict) {
		t.Fatalf("repeat stale delete err = %v", err)
	}
}

func TestMemoryFileStoreRejectsPathsAndSymlinks(t *testing.T) {
	root := t.TempDir()
	store, err := NewMemoryFileStore(filepath.Join(root, "memory"))
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside.md")
	if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(context.Background(), outside); !errors.Is(err, ErrUnsafeMemoryPath) {
		t.Fatalf("outside Load err = %v", err)
	}
	record := MemoryRecord{ID: "linked", Scope: MemoryScopeGlobal, Content: "safe"}
	path, err := store.PathFor(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(context.Background(), record, MemoryFileAbsentHash); !errors.Is(err, ErrUnsafeMemoryPath) {
		t.Fatalf("symlink Put err = %v", err)
	}
}

func TestMemoryFileStoreRejectsSymlinkedParentDirectory(t *testing.T) {
	root := t.TempDir()
	store, err := NewMemoryFileStore(filepath.Join(root, "memory"))
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(store.Root(), "global")); err != nil {
		t.Fatal(err)
	}
	record := MemoryRecord{ID: "parent-link", Kind: MemorySemantic, Scope: MemoryScopeGlobal, Content: "must stay inside"}
	if _, err := store.Put(context.Background(), record, MemoryFileAbsentHash); !errors.Is(err, ErrUnsafeMemoryPath) {
		t.Fatalf("symlinked parent Put err = %v", err)
	}
}
