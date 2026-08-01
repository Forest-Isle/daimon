package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Forest-Isle/daimon/internal/appdir"
)

func TestServerDefaultAddress(t *testing.T) {
	cfg := defaultConfig()
	if cfg.Server.Addr != "127.0.0.1:8080" {
		t.Fatalf("server.addr = %q, want %q", cfg.Server.Addr, "127.0.0.1:8080")
	}
}

func TestMemoryRecallDefaults(t *testing.T) {
	cfg := defaultConfig()
	if cfg.Memory.ContextTokenBudget != 1200 {
		t.Fatalf("memory.context_token_budget = %d, want 1200", cfg.Memory.ContextTokenBudget)
	}
	if cfg.Memory.StorageType != MemoryStorageFile {
		t.Fatalf("memory.storage_type = %q, want file", cfg.Memory.StorageType)
	}
	if cfg.Memory.StorageDir != filepath.Join(appdir.BaseDir(), "memory") {
		t.Fatalf("memory.storage_dir = %q", cfg.Memory.StorageDir)
	}
	if cfg.Memory.FileStorage.FlushInterval != 5*time.Second {
		t.Fatalf("memory.file_storage = %+v", cfg.Memory.FileStorage)
	}
}

func TestLoadMemoryFileStorageConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	data := []byte(`
llm:
  provider: claude
  api_key: test-key
memory:
  storage_type: SQLITE
  storage_dir: /tmp/daimon-memory
  legacy_storage_dir: /tmp/daimon-memory-legacy
  file_storage:
    flush_interval: 7s
`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Memory.StorageType != MemoryStorageSQLite || cfg.Memory.FileStorage.FlushInterval != 7*time.Second {
		t.Fatalf("memory config = %+v", cfg.Memory)
	}
}

func TestServerTokenExpandsFromEnvironment(t *testing.T) {
	t.Setenv("DAIMON_ADMIN_TOKEN", "secret-token")
	path := filepath.Join(t.TempDir(), "config.yaml")
	data := []byte(`
llm:
  provider: claude
  api_key: test-key
server:
  enabled: true
  token: ${DAIMON_ADMIN_TOKEN}
`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Server.Token != "secret-token" {
		t.Fatalf("server.token = %q, want environment value", cfg.Server.Token)
	}
}

func TestServerEnabledRequiresToken(t *testing.T) {
	cfg := validConfigForServerTest()
	cfg.Server.Enabled = true
	cfg.Server.Token = "  "
	if err := validate(&cfg); err == nil || !strings.Contains(err.Error(), "server.token") {
		t.Fatalf("validate() error = %v, want server.token error", err)
	}
}

func validConfigForServerTest() Config {
	cfg := defaultConfig()
	cfg.LLM.APIKey = "test-key"
	return cfg
}
