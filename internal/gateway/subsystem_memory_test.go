package gateway

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/config"
	storepkg "github.com/Forest-Isle/daimon/internal/store"
	"github.com/Forest-Isle/daimon/internal/world"
)

func TestInitMemorySystemKeepsWorldContextBudgetWhenMemoryToolDisabled(t *testing.T) {
	cfg := &config.Config{}
	cfg.Memory.ContextTokenBudget = 777
	builder := agent.NewDepsBuilder()

	InitMemorySystem(context.Background(), &FeatureSubsystem{}, cfg, builder, nil, nil)

	if builder.Memory.ContextTokenBudget != 777 {
		t.Fatalf("context token budget = %d, want 777", builder.Memory.ContextTokenBudget)
	}
}

func TestMemorySubsystemFileLifecycleFlushesPendingWrites(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	db, err := storepkg.Open(filepath.Join(t.TempDir(), "world.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	worldStore := world.NewStore(db.DB)
	memoryDir := filepath.Join(t.TempDir(), "memory")
	cfg := &config.Config{}
	cfg.Memory.StorageType = config.MemoryStorageFile
	cfg.Memory.StorageDir = memoryDir
	cfg.Memory.FileStorage.FlushInterval = 10 * time.Millisecond
	ms := InitMemorySystem(context.Background(), &FeatureSubsystem{}, cfg,
		agent.NewDepsBuilder(), worldStore, nil)
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ms.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	if _, _, err := worldStore.Remember(context.Background(), world.MemoryRecord{
		ID: "periodic-file", Scope: world.MemoryScopeGlobal, Kind: world.MemorySemantic,
		Title: "Periodic", Content: "flush me",
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		files, err := filepath.Glob(filepath.Join(memoryDir, "global", "topics", "*.md"))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("periodic outbox worker did not project pending memory")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
	defer stopCancel()
	if err := ms.Stop(stopCtx); err != nil {
		t.Fatal(err)
	}
	if err := ms.Stop(stopCtx); err != nil {
		t.Fatalf("idempotent Stop: %v", err)
	}
	if _, err := os.Stat(filepath.Join(memoryDir, "global", "MEMORY.md")); err != nil {
		t.Fatalf("manifest not rebuilt: %v", err)
	}
}

func TestMemorySubsystemSQLiteModeDoesNotRequireFileRoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db, err := storepkg.Open(filepath.Join(t.TempDir(), "world.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := &config.Config{}
	cfg.Memory.StorageType = config.MemoryStorageSQLite
	ms := InitMemorySystem(context.Background(), &FeatureSubsystem{}, cfg,
		agent.NewDepsBuilder(), world.NewStore(db.DB), nil)
	if err := ms.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := ms.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyMemoryDirNeverFallsBackToCanonicalRoot(t *testing.T) {
	cfg := &config.Config{}
	cfg.Memory.StorageDir = "/canonical"
	if got := legacyMemoryDir(cfg); got != "" {
		t.Fatalf("legacyMemoryDir = %q, want empty", got)
	}
	cfg.Memory.LegacyStorageDir = "/legacy"
	if got := legacyMemoryDir(cfg); got != "/legacy" {
		t.Fatalf("legacyMemoryDir = %q", got)
	}
}
