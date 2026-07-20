package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/appdir"
	"github.com/Forest-Isle/daimon/internal/channel"
	"github.com/Forest-Isle/daimon/internal/session"
	"github.com/Forest-Isle/daimon/internal/taskruntime"
	"github.com/Forest-Isle/daimon/internal/world"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommandSubsystemRegistersUserVisibleCommands(t *testing.T) {
	cfg := testConfig(t)
	gw, err := New(cfg)
	require.NoError(t, err)
	defer func() { _ = gw.db.Close() }()

	for _, cmd := range []string{"/feature", "/memory", "/skills", "/skill", "/sleep", "/tasks", "/resume", "/team", "/reset", "/throttle"} {
		if _, ok := gw.commands.Table[cmd]; !ok {
			t.Fatalf("command %s is not registered", cmd)
		}
	}
}

func TestFeatureCommandPersistsRuntimeOverride(t *testing.T) {
	cfg := testConfig(t)
	cfg.Memory.Enabled = true
	gw, err := New(cfg)
	require.NoError(t, err)
	defer func() { _ = gw.db.Close() }()

	msg := channel.InboundMessage{Channel: "tui", ChannelID: "test", Text: "/feature disable memory"}
	resp, handled := gw.commands.Dispatch(context.Background(), &nullChannel{}, msg)
	require.True(t, handled)
	assert.Contains(t, resp, "Feature memory disabled")
	assert.False(t, gw.features.IsEnabled("memory"))

	statePath := filepath.Join(appdir.BaseDir(), "feature_state.json")
	data, err := os.ReadFile(statePath)
	require.NoError(t, err)
	assert.True(t, strings.Contains(string(data), `"memory": false`), string(data))
}

func TestMemoryClearAtomicallyForgetsOnlyCurrentUserAcrossSensitivities(t *testing.T) {
	cfg := testConfig(t)
	cfg.Memory.Enabled = true
	gw, err := New(cfg)
	require.NoError(t, err)
	defer func() { _ = gw.db.Close() }()

	for _, record := range []world.MemoryRecord{
		{ID: "clear-u1-public", Scope: world.MemoryScopeUser, UserID: "u1", Content: "public"},
		{ID: "clear-u1-private", Scope: world.MemoryScopeUser, UserID: "u1", Content: "private", Sensitivity: world.MemoryPrivate},
		{ID: "clear-u1-secret", Scope: world.MemoryScopeUser, UserID: "u1", Content: "secret", Sensitivity: world.MemorySecret},
		{ID: "clear-u2", Scope: world.MemoryScopeUser, UserID: "u2", Content: "other"},
		{ID: "clear-global", Scope: world.MemoryScopeGlobal, Content: "global"},
	} {
		if _, _, err := gw.memory.Store().Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}

	resp, err := gw.handleMemory(context.Background(), &nullChannel{}, channel.InboundMessage{
		Channel: "tui", ChannelID: "memory-clear", UserID: "u1", Text: "/memory clear",
	})
	require.NoError(t, err)
	assert.Equal(t, "Cleared 3 user memories.", resp)
	for id, want := range map[string]world.MemoryStatus{
		"clear-u1-public":  world.MemoryForgotten,
		"clear-u1-private": world.MemoryForgotten,
		"clear-u1-secret":  world.MemoryForgotten,
		"clear-u2":         world.MemoryActive, "clear-global": world.MemoryActive,
	} {
		var got world.MemoryStatus
		require.NoError(t, gw.db.QueryRow(`SELECT status FROM memories WHERE id = ?`, id).Scan(&got))
		assert.Equal(t, want, got, id)
	}
}

func TestMemoryCandidateCommandsListAndAcceptPendingInference(t *testing.T) {
	cfg := testConfig(t)
	cfg.Memory.Enabled = true
	gw, err := New(cfg)
	require.NoError(t, err)
	defer func() { _ = gw.db.Close() }()

	writeCtx := world.WithPrincipal(context.Background(), world.Principal{UserID: "u1"})
	writeCtx = world.WithMemoryWriteContext(writeCtx, world.MemoryWriteContext{
		Actor: world.ActorModel, EvidenceType: world.EvidenceModelInference,
	})
	result, err := gw.memory.Store().SubmitMemory(writeCtx, world.MemoryRecord{
		ID: "command_candidate_memory", Kind: world.MemoryProfile,
		Content: "the user may prefer compact output",
	})
	require.NoError(t, err)
	require.NotEmpty(t, result.CandidateID)

	message := channel.InboundMessage{
		Channel: "tui", ChannelID: "memory-candidates", UserID: "u1",
		Text: "/memory candidates",
	}
	resp, err := gw.handleMemory(context.Background(), &nullChannel{}, message)
	require.NoError(t, err)
	assert.Contains(t, resp, result.CandidateID)
	assert.Contains(t, resp, "compact output")

	message.Text = "/memory accept-candidate " + result.CandidateID
	resp, err = gw.handleMemory(context.Background(), &nullChannel{}, message)
	require.NoError(t, err)
	assert.Contains(t, resp, "command_candidate_memory")
	stored, err := gw.memory.Store().GetMemory(writeCtx, "command_candidate_memory")
	require.NoError(t, err)
	assert.Equal(t, world.TrustUserConfirmed, stored.TrustLevel)
}

func TestTaskCheckpointFeedsResumeCommand(t *testing.T) {
	cfg := testConfig(t)
	gw, err := New(cfg)
	require.NoError(t, err)
	defer func() { _ = gw.db.Close() }()

	ctx := context.Background()
	msg := channel.InboundMessage{Channel: "tui", ChannelID: "task-checkpoint", Text: "continue"}
	sess, err := gw.sessions.Get(ctx, msg.Channel, msg.ChannelID)
	require.NoError(t, err)
	sess.SetMetadata("plan", `{"goal":"resume checkpoint"}`)
	sess.AddMessage(session.Message{ID: "m1", Role: "tool_result", Content: "tests passed", CreatedAt: time.Now()})
	sess.AddMessage(session.Message{ID: "m2", Role: "assistant", Content: "final answer", CreatedAt: time.Now()})

	result := gw.saveTaskCheckpoint(ctx, msg)
	require.Equal(t, "final answer", result)

	resp, err := gw.handleResume(ctx, &nullChannel{}, channel.InboundMessage{
		Channel:   "tui",
		ChannelID: "task-checkpoint",
		Text:      "/resume " + sess.ID,
	})
	require.NoError(t, err)
	assert.Contains(t, resp, "resume checkpoint")
	assert.Contains(t, resp, "tests passed")
	assert.Contains(t, resp, "final answer")
}

func TestTasksCommandShowsLedgerInspectionFields(t *testing.T) {
	cfg := testConfig(t)
	gw, err := New(cfg)
	require.NoError(t, err)
	defer func() { _ = gw.db.Close() }()

	_, err = gw.taskLedger.Create(context.Background(), taskruntime.CreateInput{
		Kind:        "user_request",
		Title:       "Inspect long task",
		Description: "Long-running task",
		Assignee:    "orchestrator",
		Metadata: taskruntime.Metadata{
			Goal:       "inspect long task",
			NextAction: "resume from checkpoint",
			Evidence:   []string{"checkpoint saved"},
		},
	})
	require.NoError(t, err)

	resp, handled := gw.commands.Dispatch(context.Background(), &nullChannel{}, channel.InboundMessage{Text: "/tasks"})
	require.True(t, handled)
	assert.Contains(t, resp, "inspect long task")
	assert.Contains(t, resp, "resume from checkpoint")
	assert.Contains(t, resp, "evidence: 1 item")
}

func TestTeamBackgroundCommands(t *testing.T) {
	cfg := testConfig(t)
	gw, err := New(cfg)
	require.NoError(t, err)
	defer func() { _ = gw.db.Close() }()

	gw.multiAgent.BgManager = agent.NewBackgroundManager()
	agentID := gw.multiAgent.BgManager.Spawn(context.Background(),
		&agent.AgentSpec{Name: "worker", Description: "does work"},
		func(ctx context.Context) (*agent.AgentResult, error) {
			return &agent.AgentResult{AgentName: "worker", Output: "background done"}, nil
		})
	_, err = gw.multiAgent.BgManager.Wait(context.Background(), agentID)
	require.NoError(t, err)

	status, handled := gw.commands.Dispatch(context.Background(), &nullChannel{}, channel.InboundMessage{Text: "/team status"})
	require.True(t, handled)
	assert.Contains(t, status, "agent_worker")

	result, handled := gw.commands.Dispatch(context.Background(), &nullChannel{}, channel.InboundMessage{Text: "/team attach " + agentID})
	require.True(t, handled)
	assert.Contains(t, result, "background done")

	cancelResp, handled := gw.commands.Dispatch(context.Background(), &nullChannel{}, channel.InboundMessage{Text: "/team cancel missing"})
	require.True(t, handled)
	assert.Contains(t, cancelResp, "unknown background agent")
}
