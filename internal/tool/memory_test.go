package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Forest-Isle/daimon/internal/world"
)

func TestMemoryToolStagesWritesAndProvidesReadYourWrites(t *testing.T) {
	_, store, _ := openToolWorldTestDB(t)
	tool := NewMemoryTool(store)
	buffer := &WorldMutationBuffer{}
	ctx := world.WithMemoryOwner(context.Background(), world.MemoryOwner{UserID: "u1", SessionID: "s1"})
	ctx = WithWorldMutationBuffer(ctx, buffer)

	result, err := tool.Execute(ctx, []byte(`{
		"operation":"save","content":"用户偏好深色模式","kind":"profile","scope":"user"
	}`))
	if err != nil || result.Error != "" || !strings.Contains(result.Output, "staged") {
		t.Fatalf("save result=%+v err=%v", result, err)
	}
	mutations := buffer.Snapshot()
	if len(mutations) != 1 || mutations[0].Op != "memory.remember" {
		t.Fatalf("mutations=%+v", mutations)
	}
	var staged world.MemoryRecord
	if err := json.Unmarshal(mutations[0].Body, &staged); err != nil {
		t.Fatal(err)
	}
	if records, err := store.ListMemories(context.Background(), world.MemoryQuery{AllOwners: true}); err != nil || len(records) != 0 {
		t.Fatalf("staged write leaked before outcome: records=%+v err=%v", records, err)
	}
	result, err = tool.Execute(ctx, []byte(`{
		"operation":"save","content":"用户偏好深色模式","kind":"profile","scope":"user"
	}`))
	if err != nil || result.Error != "" || !strings.Contains(result.Output, staged.ID) {
		t.Fatalf("duplicate save result=%+v err=%v", result, err)
	}
	if got := len(buffer.Snapshot()); got != 1 {
		t.Fatalf("duplicate save staged %d mutations, want 1", got)
	}

	result, err = tool.Execute(ctx, []byte(`{"operation":"search","content":"深色模式"}`))
	if err != nil || !strings.Contains(result.Output, staged.ID) {
		t.Fatalf("staged search result=%+v err=%v", result, err)
	}
	result, err = tool.Execute(ctx, []byte(`{"operation":"list"}`))
	if err != nil || !strings.Contains(result.Output, staged.ID) {
		t.Fatalf("staged list result=%+v err=%v", result, err)
	}

	if err := store.ApplyOutcome(context.Background(), "episode-memory-tool", buffer.Snapshot(), "saved memory",
		world.OutcomeMeta{Scope: world.MemoryScopeUser, UserID: "u1", SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	committed, err := store.GetMemory(context.Background(), staged.ID)
	if err != nil || committed.UserID != "u1" || committed.Status != world.MemoryActive {
		t.Fatalf("committed=%+v err=%v", committed, err)
	}
}

func TestMemoryToolCanForgetNewlyStagedMemory(t *testing.T) {
	_, store, _ := openToolWorldTestDB(t)
	buffer := &WorldMutationBuffer{}
	ctx := world.WithMemoryOwner(context.Background(), world.MemoryOwner{UserID: "u1", SessionID: "s1"})
	ctx = WithWorldMutationBuffer(ctx, buffer)
	memoryTool := NewMemoryTool(store)

	result, err := memoryTool.Execute(ctx, []byte(`{"operation":"save","content":"temporary","scope":"user"}`))
	if err != nil || result.Error != "" {
		t.Fatalf("save result=%+v err=%v", result, err)
	}
	mutations := buffer.Snapshot()
	var staged world.MemoryRecord
	if len(mutations) != 1 || json.Unmarshal(mutations[0].Body, &staged) != nil {
		t.Fatalf("staged mutations=%+v", mutations)
	}
	result, err = memoryTool.Execute(ctx, []byte(`{"operation":"delete","memory_id":"`+staged.ID+`"}`))
	if err != nil || result.Error != "" || !strings.Contains(result.Output, "forget staged") {
		t.Fatalf("delete result=%+v err=%v", result, err)
	}
	result, err = memoryTool.Execute(ctx, []byte(`{"operation":"list"}`))
	if err != nil || strings.Contains(result.Output, staged.ID) {
		t.Fatalf("forgotten new record remained visible: result=%+v err=%v", result, err)
	}
	if err := store.ApplyOutcome(context.Background(), "episode-save-forget", buffer.Snapshot(), "discarded temporary memory",
		world.OutcomeMeta{Scope: world.MemoryScopeUser, UserID: "u1", SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	committed, err := store.GetMemory(context.Background(), staged.ID)
	if err != nil || committed.Status != world.MemoryForgotten {
		t.Fatalf("committed=%+v err=%v", committed, err)
	}
}

func TestMemoryToolRejectsInvalidStagedWrite(t *testing.T) {
	_, store, _ := openToolWorldTestDB(t)
	buffer := &WorldMutationBuffer{}
	ctx := WithWorldMutationBuffer(context.Background(), buffer)
	result, err := NewMemoryTool(store).Execute(ctx, []byte(`{
		"operation":"save","content":"invalid","scope":"shared"
	}`))
	if err != nil || result.Error == "" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if got := len(buffer.Snapshot()); got != 0 {
		t.Fatalf("invalid write staged %d mutations", got)
	}
}

func TestMemoryToolStagedForgetHidesCommittedRecord(t *testing.T) {
	_, store, _ := openToolWorldTestDB(t)
	ctx := context.Background()
	if _, _, err := store.Remember(ctx, world.MemoryRecord{
		ID: "memory-delete", Scope: world.MemoryScopeUser, UserID: "u1", Content: "delete me",
	}); err != nil {
		t.Fatal(err)
	}
	buffer := &WorldMutationBuffer{}
	ctx = world.WithMemoryOwner(ctx, world.MemoryOwner{UserID: "u1", SessionID: "s1"})
	ctx = WithWorldMutationBuffer(ctx, buffer)
	tool := NewMemoryTool(store)
	result, err := tool.Execute(ctx, []byte(`{"operation":"delete","memory_id":"memory-delete"}`))
	if err != nil || result.Error != "" {
		t.Fatalf("delete result=%+v err=%v", result, err)
	}
	result, err = tool.Execute(ctx, []byte(`{"operation":"list"}`))
	if err != nil || strings.Contains(result.Output, "memory-delete") {
		t.Fatalf("forgotten staged record remained visible: %+v err=%v", result, err)
	}
}

func TestMemoryToolStagesDuplicatePolicyMergeAtomically(t *testing.T) {
	_, store, _ := openToolWorldTestDB(t)
	ctx := context.Background()
	if _, _, err := store.Remember(ctx, world.MemoryRecord{
		ID: "memory-policy", Scope: world.MemoryScopeUser, UserID: "u1",
		Content: "classify this", Sensitivity: world.MemoryPublic, Importance: 3, Confidence: 0.5,
	}); err != nil {
		t.Fatal(err)
	}
	buffer := &WorldMutationBuffer{}
	ctx = world.WithMemoryOwner(ctx, world.MemoryOwner{UserID: "u1", SessionID: "s1"})
	ctx = WithWorldMutationBuffer(ctx, buffer)
	memoryTool := NewMemoryTool(store)
	result, err := memoryTool.Execute(ctx, []byte(`{
		"operation":"save","content":"classify this","scope":"user",
		"sensitivity":"secret","importance":9
	}`))
	if err != nil || result.Error != "" || !strings.Contains(result.Output, "policy merge staged: memory-policy") {
		t.Fatalf("save result=%+v err=%v", result, err)
	}
	result, err = memoryTool.Execute(ctx, []byte(`{
		"operation":"save","content":"classify this","scope":"user",
		"sensitivity":"public","importance":10
	}`))
	if err != nil || result.Error != "" || !strings.Contains(result.Output, "policy merge staged: memory-policy") {
		t.Fatalf("second save result=%+v err=%v", result, err)
	}
	before, err := store.GetMemory(context.Background(), "memory-policy")
	if err != nil || before.Sensitivity != world.MemoryPublic {
		t.Fatalf("policy changed before outcome: %+v err=%v", before, err)
	}
	search, err := memoryTool.Execute(ctx, []byte(`{"operation":"search","content":"classify"}`))
	if err != nil || search.Error != "" || search.Output != "No matching memories found." {
		t.Fatalf("staged secret remained visible: %+v err=%v", search, err)
	}
	if err := store.ApplyOutcome(context.Background(), "episode-policy", buffer.Snapshot(), "tightened policy",
		world.OutcomeMeta{Scope: world.MemoryScopeUser, UserID: "u1", SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	after, err := store.GetMemory(context.Background(), "memory-policy")
	if err != nil || after.Sensitivity != world.MemorySecret || after.Importance != 10 {
		t.Fatalf("committed policy=%+v err=%v", after, err)
	}
}
