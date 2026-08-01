package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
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
		"bench": false, "eval": false, "migrate-legacy": false, "migrate-sqlite": false,
		"rebuild-index": false, "verify": false, "status": false, "trace": false,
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
		"Memory storage", "File memory", "backend=sqlite", "status-model", "dimension=2", "Recall traces", "Maintenance",
		"vector_index", "status-worker",
	} {
		if !strings.Contains(text, fragment) {
			t.Fatalf("status output missing %q:\n%s", fragment, text)
		}
	}
}

func TestMemoryFileMigrationRebuildAndVerifyCommands(t *testing.T) {
	t.Setenv("DAIMON_MEMORY_SECRET_KEY", strings.Repeat("02", 32))
	root := t.TempDir()
	dbPath := filepath.Join(root, "world.db")
	memoryDir := filepath.Join(root, "memory")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	worldStore := world.NewStore(db.DB)
	if _, _, err := worldStore.Remember(context.Background(), world.MemoryRecord{
		ID: "cli-file-memory", Kind: world.MemoryProfile, Scope: world.MemoryScopeUser,
		UserID: "alice", Title: "CLI", Content: "file migration command",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "config.yaml")
	configText := fmt.Sprintf("llm:\n  provider: claude\n  api_key: test\nstore:\n  path: %q\nmemory:\n  storage_type: file\n  storage_dir: %q\n", dbPath, memoryDir)
	if err := os.WriteFile(configPath, []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		want string
	}{
		{"migrate-sqlite", "migration complete"},
		{"rebuild-index", "index rebuilt"},
		{"verify", "files verified"},
	} {
		command := newMemoryCmd()
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(&output)
		command.SetArgs([]string{tc.name, "--config", configPath})
		if err := command.Execute(); err != nil {
			t.Fatalf("%s: %v\n%s", tc.name, err, output.String())
		}
		if !strings.Contains(strings.ToLower(output.String()), tc.want) {
			t.Fatalf("%s output missing %q:\n%s", tc.name, tc.want, output.String())
		}
	}
}

func TestWriteMemoryTraceShowsOnlyPrivacySafeRankingMetadata(t *testing.T) {
	now := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	record := world.RecallTraceRecord{
		ID: "recall-test", Owner: world.Owner{Scope: world.MemoryScopeUser, UserID: "u1"},
		DataUse: world.UsePromptInjection, Intent: world.RecallPreference,
		QueryHash: strings.Repeat("a", 64), QueryBytes: 42, RankingVersion: world.RecallRankingVersion,
		CandidateCount: 2, SelectedCount: 1, CreatedAt: now, ExpiresAt: now.Add(world.RecallTraceTTL),
		SourceSummary: map[string]world.RecallTraceSourceSummary{
			"memory_lexical": {Candidates: 2, LatencyMS: 3},
		},
		Items: []world.RecallTraceItemRecord{
			{
				Source: "memory", ItemID: "memory-safe", OriginalRank: 1, SelectedRank: 1,
				ScoreBreakdown: world.RecallScoreBreakdown{
					Fusion: 0.8, Relevance: 0.9, Quality: 1, Feedback: 1.05,
					Planner: 1.2, DiversityPenalty: 0.1, Final: 0.7,
				},
			},
		},
	}
	var output bytes.Buffer
	if err := writeMemoryTrace(&output, record); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	for _, fragment := range []string{
		"recall-test", "owner=user/u1", strings.Repeat("a", 64),
		"memory_lexical", "memory-safe", "1.0500",
	} {
		if !strings.Contains(text, fragment) {
			t.Fatalf("trace output missing %q:\n%s", fragment, text)
		}
	}
	for _, forbidden := range []string{"query_text=", "content=", "title="} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("trace output exposed content field %q:\n%s", forbidden, text)
		}
	}
}

func TestRunMemoryEvalReportsQualityAndSafetyGates(t *testing.T) {
	var output bytes.Buffer
	if err := runMemoryEval(context.Background(), &output, true); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	for _, fragment := range []string{
		"canonical", "robustness", "semantic-en", "semantic-zh", "NDCG",
		"stale_injection=0/2", "owner_leaks=0", "secret_leaks=0",
		"prompt_boundary=true", "Per-query evidence", "GATES PASS",
	} {
		if !strings.Contains(text, fragment) {
			t.Fatalf("eval output missing %q:\n%s", fragment, text)
		}
	}
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || (fields[0] != "SUITE" &&
			fields[0] != "canonical" && fields[0] != "robustness" &&
			fields[0] != "semantic-en" && fields[0] != "semantic-zh") {
			continue
		}
		if len(fields) != 9 {
			t.Fatalf("eval quality row has %d columns, want 9: %q", len(fields), line)
		}
	}
}
