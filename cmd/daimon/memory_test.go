package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Forest-Isle/daimon/internal/store"
	"github.com/Forest-Isle/daimon/internal/world"
	"github.com/spf13/cobra"
)

func TestMemoryCommandRegistersGovernanceOperations(t *testing.T) {
	command := newMemoryCmd()
	want := map[string]bool{
		"bench": false, "migrate-legacy": false, "status": false,
		"vector-rebuild": false, "gc": false, "candidates": false,
		"accept-candidate": false, "reject-candidate": false,
		"conflicts": false, "resolve": false,
	}
	for _, child := range command.Commands() {
		if _, ok := want[child.Name()]; ok {
			want[child.Name()] = true
		}
	}
	for name, registered := range want {
		if !registered {
			t.Fatalf("daimon memory %s is not registered", name)
		}
	}
}

func TestWriteMemoryStatusReportsStorageVectorAndMaintenance(t *testing.T) {
	t.Setenv("DAIMON_MEMORY_SECRET_KEY", strings.Repeat("01", 32))
	db, err := store.Open(filepath.Join(t.TempDir(), "world.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	worldStore := world.NewStore(db.DB)
	ctx := context.Background()
	if _, _, err := worldStore.Remember(ctx, world.MemoryRecord{
		ID: "status-memory", Scope: world.MemoryScopeUser, UserID: "u1", Content: "status",
	}); err != nil {
		t.Fatal(err)
	}
	if err := worldStore.SetEmbedding(ctx, world.EmbeddingTargetMemory,
		"status-memory", []float32{1, 0}, "status-model"); err != nil {
		t.Fatal(err)
	}
	if _, err := worldStore.RebuildVectorIndex(ctx, "status-model", 2); err != nil {
		t.Fatal(err)
	}
	lease, acquired, err := worldStore.AcquireMaintenanceLease(ctx, world.MaintenanceLeaseOptions{
		JobName: "vector_index", LeaseOwner: "status-worker", Now: time.Now(),
	})
	if err != nil || !acquired {
		t.Fatalf("lease=%+v acquired=%v err=%v", lease, acquired, err)
	}

	var output bytes.Buffer
	command := &cobra.Command{}
	command.SetOut(&output)
	if err := writeMemoryStatus(world.WithMaintenanceAccess(ctx), command, worldStore, 10); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	for _, fragment := range []string{
		"Memory storage", "status-model", "dimension=2", "Maintenance",
		"vector_index", "status-worker",
	} {
		if !strings.Contains(text, fragment) {
			t.Fatalf("status output missing %q:\n%s", fragment, text)
		}
	}
}
