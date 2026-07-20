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

func TestMemoryToolCannotMutateVisibleGlobalMemory(t *testing.T) {
	_, store, _ := openToolWorldTestDB(t)
	if _, _, err := store.Remember(context.Background(), world.MemoryRecord{
		ID: "memory-global-read-only", Scope: world.MemoryScopeGlobal, Content: "shared",
	}); err != nil {
		t.Fatal(err)
	}
	buffer := &WorldMutationBuffer{}
	ctx := world.WithMemoryOwner(context.Background(), world.MemoryOwner{UserID: "u1", SessionID: "s1"})
	ctx = WithWorldMutationBuffer(ctx, buffer)
	result, err := NewMemoryTool(store).Execute(ctx, []byte(`{
		"operation":"delete","memory_id":"memory-global-read-only","expected_revision":1
	}`))
	if err != nil || result.Error == "" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(buffer.Snapshot()) != 0 {
		t.Fatalf("global mutation staged: %+v", buffer.Snapshot())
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
	if err != nil || search.Error != "" || !strings.Contains(search.Output, "No matching memories found.") ||
		!strings.HasPrefix(search.Output, "Recall trace: ") {
		t.Fatalf("staged secret remained visible: %+v err=%v", search, err)
	}
	if err := store.ApplyOutcome(context.Background(), "episode-policy", buffer.Snapshot(), "tightened policy",
		world.OutcomeMeta{Scope: world.MemoryScopeUser, UserID: "u1", SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	secretCtx := world.WithDataAccess(context.Background(), world.DataAccess{
		Principal: world.Principal{UserID: "u1"}, Use: world.UseToolSearch, IncludeSecret: true,
	})
	after, err := store.GetMemory(secretCtx, "memory-policy")
	if err != nil || after.Sensitivity != world.MemorySecret || after.Importance != 10 {
		t.Fatalf("committed policy=%+v err=%v", after, err)
	}
}

func TestMemoryToolStagesCASGovernedSupersedeForgetAndRestore(t *testing.T) {
	_, store, _ := openToolWorldTestDB(t)
	if _, _, err := store.Remember(context.Background(), world.MemoryRecord{
		ID: "memory_editor_v1", Kind: world.MemoryProfile, Scope: world.MemoryScopeUser,
		UserID: "u1", Content: "The user primarily uses Neovim.",
	}); err != nil {
		t.Fatal(err)
	}
	ownerCtx := world.WithMemoryOwner(context.Background(), world.MemoryOwner{UserID: "u1", SessionID: "s1"})
	tool := NewMemoryTool(store)

	supersedeBuffer := &WorldMutationBuffer{}
	supersedeCtx := WithWorldMutationBuffer(ownerCtx, supersedeBuffer)
	result, err := tool.Execute(supersedeCtx, []byte(`{
		"operation":"supersede","memory_id":"memory_editor_v1",
		"content":"The user primarily uses Zed.","expected_revision":1,
		"reason":"user corrected editor"
	}`))
	if err != nil || result.Error != "" || !strings.Contains(result.Output, "supersede staged") {
		t.Fatalf("supersede result=%+v err=%v", result, err)
	}
	mutations := supersedeBuffer.Snapshot()
	if len(mutations) != 1 || mutations[0].Op != "memory.supersede" ||
		mutations[0].ExpectedRevision != 1 || mutations[0].RelationHint != world.RelationSupersedes {
		t.Fatalf("supersede mutations=%+v", mutations)
	}
	var replacement world.MemoryRecord
	if err := json.Unmarshal(mutations[0].Body, &replacement); err != nil {
		t.Fatal(err)
	}
	meta := world.OutcomeMeta{
		Scope: world.MemoryScopeUser, UserID: "u1", SessionID: "s1",
		Actor: world.ActorModel, EvidenceType: world.EvidenceUserExplicit, ExplicitMemoryIntent: true,
	}
	if err := store.ApplyOutcome(context.Background(), "episode_supersede", mutations, "corrected editor", meta); err != nil {
		t.Fatal(err)
	}
	old, err := store.GetMemory(context.Background(), "memory_editor_v1")
	if err != nil || old.Status != world.MemorySuperseded {
		t.Fatalf("old=%+v err=%v", old, err)
	}
	current, err := store.GetMemory(context.Background(), replacement.ID)
	if err != nil || current.Status != world.MemoryActive || current.TrustLevel != world.TrustUserConfirmed {
		t.Fatalf("current=%+v err=%v", current, err)
	}

	staleBuffer := &WorldMutationBuffer{}
	staleResult, err := tool.Execute(WithWorldMutationBuffer(ownerCtx, staleBuffer), []byte(`{
		"operation":"delete","memory_id":"`+replacement.ID+`","expected_revision":99
	}`))
	if err != nil || staleResult.Error == "" || len(staleBuffer.Snapshot()) != 0 {
		t.Fatalf("stale delete result=%+v mutations=%+v err=%v", staleResult, staleBuffer.Snapshot(), err)
	}

	forgetBuffer := &WorldMutationBuffer{}
	forgetCtx := WithWorldMutationBuffer(ownerCtx, forgetBuffer)
	result, err = tool.Execute(forgetCtx, []byte(`{
		"operation":"delete","memory_id":"`+replacement.ID+`","expected_revision":1,
		"reason":"temporary removal"
	}`))
	if err != nil || result.Error != "" {
		t.Fatalf("forget result=%+v err=%v", result, err)
	}
	if err := store.ApplyOutcome(context.Background(), "episode_forget", forgetBuffer.Snapshot(), "forgot memory", meta); err != nil {
		t.Fatal(err)
	}
	forgotten, err := store.GetMemory(context.Background(), replacement.ID)
	if err != nil || forgotten.Status != world.MemoryForgotten || forgotten.Revision != 2 {
		t.Fatalf("forgotten=%+v err=%v", forgotten, err)
	}

	restoreBuffer := &WorldMutationBuffer{}
	restoreCtx := WithWorldMutationBuffer(ownerCtx, restoreBuffer)
	result, err = tool.Execute(restoreCtx, []byte(`{
		"operation":"restore","memory_id":"`+replacement.ID+`","expected_revision":2,
		"reason":"user undid removal"
	}`))
	if err != nil || result.Error != "" || !strings.Contains(result.Output, "restore staged") {
		t.Fatalf("restore result=%+v err=%v", result, err)
	}
	listed, err := tool.Execute(restoreCtx, []byte(`{"operation":"list"}`))
	if err != nil || listed.Error != "" || !strings.Contains(listed.Output, replacement.ID) {
		t.Fatalf("restored memory missing from staged list: %+v err=%v", listed, err)
	}
	if err := store.ApplyOutcome(context.Background(), "episode_restore", restoreBuffer.Snapshot(), "restored memory", meta); err != nil {
		t.Fatal(err)
	}
	restored, err := store.GetMemory(context.Background(), replacement.ID)
	if err != nil || restored.Status != world.MemoryActive || restored.Revision != 3 {
		t.Fatalf("restored=%+v err=%v", restored, err)
	}
}

func TestMemoryToolSearchReturnsTraceAndRecordsFeedback(t *testing.T) {
	_, store, _ := openToolWorldTestDB(t)
	if _, _, err := store.Remember(context.Background(), world.MemoryRecord{
		ID: "memory_feedback_tool", Kind: world.MemoryProfile, Scope: world.MemoryScopeUser,
		UserID: "u1", Content: "The user prefers a dark terminal theme.",
	}); err != nil {
		t.Fatal(err)
	}
	ctx := world.WithMemoryOwner(context.Background(), world.MemoryOwner{UserID: "u1"})
	tool := NewMemoryTool(store)
	result, err := tool.Execute(ctx, []byte(`{"operation":"search","content":"dark terminal theme"}`))
	if err != nil || result.Error != "" || !strings.Contains(result.Output, "memory_feedback_tool") {
		t.Fatalf("search result=%+v err=%v", result, err)
	}
	firstLine := strings.SplitN(result.Output, "\n", 2)[0]
	traceID := strings.TrimSpace(strings.TrimPrefix(firstLine, "Recall trace:"))
	if traceID == "" || traceID == firstLine {
		t.Fatalf("missing recall trace: %q", result.Output)
	}
	result, err = tool.Execute(ctx, []byte(`{
		"operation":"feedback","trace_id":"`+traceID+`",
		"memory_id":"memory_feedback_tool","feedback":"helpful",
		"reason":"correct preference"
	}`))
	if err != nil || result.Error != "" || !strings.Contains(result.Output, "feedback recorded") {
		t.Fatalf("feedback result=%+v err=%v", result, err)
	}
	stats, err := store.GetMemoryAccessStats(ctx, "memory_feedback_tool")
	if err != nil || stats.LastFeedback != "helpful" {
		t.Fatalf("stats=%+v err=%v", stats, err)
	}
	result, err = tool.Execute(ctx, []byte(`{"operation":"search","content":"no_such_memory_marker_7f2a"}`))
	if err != nil || result.Error != "" || !strings.Contains(result.Output, "No matching memories found.") {
		t.Fatalf("missing search result=%+v err=%v", result, err)
	}
	missingTrace := strings.TrimSpace(strings.TrimPrefix(strings.SplitN(result.Output, "\n", 2)[0], "Recall trace:"))
	if missingTrace == "" {
		t.Fatalf("missing search omitted recall trace: %q", result.Output)
	}
	result, err = tool.Execute(ctx, []byte(`{
		"operation":"feedback","trace_id":"`+missingTrace+`","feedback":"missing",
		"reason":"expected a remembered value"
	}`))
	if err != nil || result.Error != "" || !strings.Contains(result.Output, "feedback recorded") {
		t.Fatalf("missing feedback result=%+v err=%v", result, err)
	}
}
