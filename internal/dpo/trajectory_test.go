package dpo

import (
	"strings"
	"sync"
	"testing"

	"github.com/Forest-Isle/daimon/internal/agent"
)

// stubBus is a minimal synchronous EventBus for exercising Recorder without the
// real in-process bus.
type stubBus struct {
	mu       sync.Mutex
	handlers []func(agent.Event)
}

func (b *stubBus) Publish(event agent.Event) {
	b.mu.Lock()
	handlers := append([]func(agent.Event){}, b.handlers...)
	b.mu.Unlock()
	for _, h := range handlers {
		h(event)
	}
}

func (b *stubBus) Subscribe(handler func(agent.Event)) agent.Subscription {
	b.mu.Lock()
	b.handlers = append(b.handlers, handler)
	b.mu.Unlock()
	return stubSub{}
}

type stubSub struct{}

func (stubSub) Unsubscribe() {}

func trajExchange(sessionID string, iter int, resp string) agent.ProviderExchange {
	return agent.ProviderExchange{
		SessionID:    sessionID,
		Iteration:    iter,
		SystemPrompt: "sys",
		MessagesJSON: []byte(`[{"role":"user","content":"do task"}]`),
		ResponseText: resp,
	}
}

func TestRecorderSeparatesSessions(t *testing.T) {
	bus := &stubBus{}
	rec := NewRecorder()
	rec.Subscribe(bus)

	bus.Publish(trajExchange("s1", 0, "a"))
	bus.Publish(trajExchange("s2", 0, "b"))
	bus.Publish(trajExchange("s1", 1, "c"))
	bus.Publish(agent.TurnClosed{SessionID: "s1", FinalReply: "ignored"}) // non-exchange dropped

	s1 := rec.Trajectory("s1")
	if len(s1) != 2 || s1[0].ResponseText != "a" || s1[1].ResponseText != "c" {
		t.Fatalf("s1 trajectory wrong: %+v", s1)
	}
	if got := rec.Trajectory("s2"); len(got) != 1 || got[0].ResponseText != "b" {
		t.Fatalf("s2 trajectory wrong: %+v", got)
	}
	if got := rec.Trajectory("missing"); got != nil {
		t.Errorf("unknown session should be nil, got %+v", got)
	}
}

func TestTrajectoryPairsPassedBeatsFailed(t *testing.T) {
	trajs := []Trajectory{
		{Task: "edit", SessionID: "edit:0", Passed: true, Exchanges: []agent.ProviderExchange{trajExchange("edit:0", 0, "good rollout")}},
		{Task: "edit", SessionID: "edit:1", Passed: false, Exchanges: []agent.ProviderExchange{trajExchange("edit:1", 0, "bad rollout")}},
	}

	pairs := TrajectoryPairs(trajs)
	if len(pairs) != 1 {
		t.Fatalf("want 1 pair, got %d", len(pairs))
	}
	p := pairs[0]
	if !strings.Contains(p.Chosen, "good rollout") || !strings.Contains(p.Rejected, "bad rollout") {
		t.Errorf("chosen/rejected crossed: chosen=%q rejected=%q", p.Chosen, p.Rejected)
	}
	if p.Source != SourceTaskOutcome || p.Meta["task"] != "edit" {
		t.Errorf("unexpected source/meta: %q %+v", p.Source, p.Meta)
	}
	if p.Meta["chosen_session"] != "edit:0" || p.Meta["rejected_session"] != "edit:1" {
		t.Errorf("unexpected provenance: %+v", p.Meta)
	}
}

func TestTrajectoryPairsNeedBothOutcomes(t *testing.T) {
	allPass := []Trajectory{
		{Task: "t", SessionID: "t:0", Passed: true, Exchanges: []agent.ProviderExchange{trajExchange("t:0", 0, "x")}},
		{Task: "t", SessionID: "t:1", Passed: true, Exchanges: []agent.ProviderExchange{trajExchange("t:1", 0, "y")}},
	}
	if got := TrajectoryPairs(allPass); len(got) != 0 {
		t.Errorf("all-pass task should yield 0 pairs, got %d", len(got))
	}
}

func TestTrajectoryPairsSkipsIdenticalBodies(t *testing.T) {
	// A passed and a failed trial that rendered to the identical action body
	// carry no learnable preference and must be dropped.
	trajs := []Trajectory{
		{Task: "t", SessionID: "t:0", Passed: true, Exchanges: []agent.ProviderExchange{trajExchange("t:0", 0, "same")}},
		{Task: "t", SessionID: "t:1", Passed: false, Exchanges: []agent.ProviderExchange{trajExchange("t:1", 0, "same")}},
	}
	if got := TrajectoryPairs(trajs); len(got) != 0 {
		t.Errorf("identical bodies should not pair, got %d", len(got))
	}
}

func TestTrajectoryPairsDropsEmptyRollouts(t *testing.T) {
	// A failed trial with no rendered action (no prose, no tool calls) cannot be
	// a rejected example.
	empty := agent.ProviderExchange{SessionID: "t:1", Iteration: 0, SystemPrompt: "sys", MessagesJSON: []byte(`[]`)}
	trajs := []Trajectory{
		{Task: "t", SessionID: "t:0", Passed: true, Exchanges: []agent.ProviderExchange{trajExchange("t:0", 0, "did work")}},
		{Task: "t", SessionID: "t:1", Passed: false, Exchanges: []agent.ProviderExchange{empty}},
	}
	if got := TrajectoryPairs(trajs); len(got) != 0 {
		t.Errorf("empty failed rollout should not pair, got %d", len(got))
	}
}

func TestTrajectoryPairsExcludeClassifiedRolloutsByDefault(t *testing.T) {
	trajs := []Trajectory{
		{Task: "t", SessionID: "public-win", Passed: true, Exchanges: []agent.ProviderExchange{trajExchange("public-win", 0, "good")}},
		{Task: "t", SessionID: "private-loss", Passed: false, TrainingExcluded: true, Exchanges: []agent.ProviderExchange{trajExchange("private-loss", 0, "bad")}},
	}
	if pairs := TrajectoryPairs(trajs); len(pairs) != 0 {
		t.Fatalf("training-excluded trajectory produced %d pair(s)", len(pairs))
	}
}

func TestSyncBusDeliversInOrderAndComplete(t *testing.T) {
	bus := NewSyncBus()
	rec := NewRecorder()
	sub := rec.Subscribe(bus)
	defer sub.Unsubscribe()

	// Publish returns only after handlers run (synchronous), so the trajectory
	// is complete and ordered the instant the last Publish returns.
	for i := 0; i < 5; i++ {
		bus.Publish(trajExchange("s", i, string(rune('a'+i))))
	}
	got := rec.Trajectory("s")
	if len(got) != 5 {
		t.Fatalf("want 5 exchanges captured synchronously, got %d", len(got))
	}
	for i, ex := range got {
		if ex.Iteration != i {
			t.Errorf("exchange %d out of order: iteration=%d", i, ex.Iteration)
		}
	}
}

func TestRecorderTrajectoryDeepCopiesRawJSON(t *testing.T) {
	bus := NewSyncBus()
	rec := NewRecorder()
	rec.Subscribe(bus)
	bus.Publish(trajExchange("s", 0, "x"))

	got := rec.Trajectory("s")
	if len(got[0].MessagesJSON) == 0 {
		t.Fatal("expected messages payload")
	}
	got[0].MessagesJSON[0] = 'X' // mutate the returned copy

	again := rec.Trajectory("s")
	if again[0].MessagesJSON[0] == 'X' {
		t.Error("mutating a returned trajectory corrupted the recorder's copy")
	}
}

func TestRecorderDeepCopiesToolsJSON(t *testing.T) {
	bus := NewSyncBus()
	rec := NewRecorder()
	rec.Subscribe(bus)
	ex := trajExchange("s", 0, "x")
	ex.ToolsJSON = []byte(`[{"name":"t"}]`)
	bus.Publish(ex)

	got := rec.Trajectory("s")
	got[0].ToolsJSON[0] = 'Z'
	if rec.Trajectory("s")[0].ToolsJSON[0] == 'Z' {
		t.Error("mutating returned ToolsJSON corrupted the recorder's copy")
	}
}

func TestTrajectoryPairsDoesNotCrossDifferentPrompts(t *testing.T) {
	// Same task, but the two rollouts started from different initial contexts.
	pass := Trajectory{Task: "t", SessionID: "t:0", Passed: true, Exchanges: []agent.ProviderExchange{
		{SessionID: "t:0", SystemPrompt: "context A", MessagesJSON: []byte(`[{"role":"user","content":"A"}]`), ResponseText: "good"},
	}}
	fail := Trajectory{Task: "t", SessionID: "t:1", Passed: false, Exchanges: []agent.ProviderExchange{
		{SessionID: "t:1", SystemPrompt: "context B", MessagesJSON: []byte(`[{"role":"user","content":"B"}]`), ResponseText: "bad"},
	}}
	if got := TrajectoryPairs([]Trajectory{pass, fail}); len(got) != 0 {
		t.Errorf("rollouts with different prompts must not pair, got %d", len(got))
	}
}

func TestRenderTrajectoryNumbersNonEmptySteps(t *testing.T) {
	empty := agent.ProviderExchange{SessionID: "s", Iteration: 1}
	exchanges := []agent.ProviderExchange{
		trajExchange("s", 0, "first"),
		empty, // skipped, must not create a blank Step
		trajExchange("s", 2, "second"),
	}
	got := RenderTrajectory(exchanges)
	if !strings.Contains(got, "### Step 1") || !strings.Contains(got, "### Step 2") {
		t.Errorf("expected two numbered steps, got:\n%s", got)
	}
	if strings.Contains(got, "### Step 3") {
		t.Errorf("empty exchange should not add a step:\n%s", got)
	}
}
