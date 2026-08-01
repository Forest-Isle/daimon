package main

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Forest-Isle/daimon/internal/config"
	storepkg "github.com/Forest-Isle/daimon/internal/store"
	"github.com/Forest-Isle/daimon/internal/world"
)

func TestNormalizeMCPMemoryOwner(t *testing.T) {
	owner, err := normalizeMCPMemoryOwner(" u1 ", " s1 ")
	if err != nil || owner.UserID != "u1" || owner.SessionID != "s1" {
		t.Fatalf("owner=%+v err=%v", owner, err)
	}
	owner, err = normalizeMCPMemoryOwner("", "")
	if err != nil || owner.UserID != "" || owner.SessionID != "" {
		t.Fatalf("global-only owner=%+v err=%v", owner, err)
	}
	if _, err := normalizeMCPMemoryOwner("", "s1"); err == nil {
		t.Fatal("session-only MCP owner was accepted")
	}
}

func TestInitializeMCPMemoryStorageUsesCanonicalFileRootWithoutLegacySelfImport(t *testing.T) {
	db, err := storepkg.Open(filepath.Join(t.TempDir(), "world.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	worldStore := world.NewStore(db.DB)
	provider, err := world.NewStaticSecretKeyProvider("test", map[string][]byte{
		"test": bytes.Repeat([]byte{0x41}, 32),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worldStore.ConfigureSecretStorage(context.Background(), provider); err != nil {
		t.Fatal(err)
	}
	if _, _, err := worldStore.Remember(context.Background(), world.MemoryRecord{
		ID: "mcp-existing", Scope: world.MemoryScopeGlobal, Content: "existing memory",
	}); err != nil {
		t.Fatal(err)
	}
	memoryDir := filepath.Join(t.TempDir(), "canonical")
	cfg := &config.Config{}
	cfg.Memory.StorageType = config.MemoryStorageFile
	cfg.Memory.StorageDir = memoryDir
	cfg.Memory.FileStorage.FlushInterval = 10 * time.Millisecond
	stop, err := initializeMCPMemoryStorage(context.Background(), cfg, worldStore)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	files, err := world.NewMemoryFileStore(memoryDir)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := files.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Record.ID != "mcp-existing" {
		t.Fatalf("canonical entries = %+v", entries)
	}
	var imported int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_legacy_imports`).Scan(&imported); err != nil {
		t.Fatal(err)
	}
	if imported != 0 {
		t.Fatalf("canonical root was legacy-imported: %d markers", imported)
	}
}
