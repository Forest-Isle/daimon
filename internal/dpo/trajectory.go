package dpo

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/telemetry"
)

// SourceTaskOutcome labels pairs derived from whole-trajectory task outcome: a
// trajectory that passed a task's deterministic checks is preferred over one
// that failed the same task. Unlike SourceOutcome (per-step tool success), the
// preference is over the entire multi-step rollout.
const SourceTaskOutcome = "task_outcome"

// NewSyncBus returns a synchronous, order-preserving EventBus for trajectory
// capture. The production agent.NewEventBus dispatches each handler in its own
// goroutine, which would let a canary trial's RunTask return before the trial's
// events are recorded, and would let concurrent handler calls append events out
// of order. Capturing a trajectory needs the opposite: handlers run inline in
// publish order, so once the episode kernel returns, the trajectory is complete
// and correctly ordered.
func NewSyncBus() agent.EventBus {
	return &syncBus{subs: make(map[int]func(agent.Event))}
}

type syncBus struct {
	mu   sync.RWMutex
	subs map[int]func(agent.Event)
	next int
}

func (b *syncBus) Publish(event agent.Event) {
	b.mu.RLock()
	handlers := make([]func(agent.Event), 0, len(b.subs))
	for _, h := range b.subs {
		handlers = append(handlers, h)
	}
	b.mu.RUnlock()
	for _, h := range handlers {
		h(event) // inline, not `go h(event)`: ordered and complete on return
	}
}

func (b *syncBus) Subscribe(handler func(agent.Event)) agent.Subscription {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.next
	b.next++
	b.subs[id] = handler
	return &syncSub{bus: b, id: id}
}

type syncSub struct {
	bus *syncBus
	id  int
}

func (s *syncSub) Unsubscribe() {
	s.bus.mu.Lock()
	defer s.bus.mu.Unlock()
	delete(s.bus.subs, s.id)
}

// Recorder captures replay provider-exchange events off an EventBus, grouped by
// session id, preserving per-session recorded order. It is safe for concurrent
// publication: the episode kernel may emit from its own goroutines.
type Recorder struct {
	mu        sync.Mutex
	bySession map[string][]agent.ProviderExchange
	excluded  map[string]bool
}

// NewRecorder returns an empty Recorder ready to Subscribe to a bus.
func NewRecorder() *Recorder {
	return &Recorder{bySession: make(map[string][]agent.ProviderExchange), excluded: make(map[string]bool)}
}

// Subscribe attaches the recorder to bus. It keeps only ProviderExchange events;
// other event types are ignored. The returned Subscription should be cancelled
// by the caller when capture is done.
func (r *Recorder) Subscribe(bus agent.EventBus) agent.Subscription {
	if r == nil || bus == nil {
		return nil
	}
	return bus.Subscribe(func(event agent.Event) {
		ex, ok := event.(agent.ProviderExchange)
		if !ok {
			return
		}
		r.mu.Lock()
		r.bySession[ex.SessionID] = append(r.bySession[ex.SessionID], ex)
		if telemetry.ClassifyReplayEvent(ex) != telemetry.ClassificationPublic {
			r.excluded[ex.SessionID] = true
		}
		r.mu.Unlock()
	})
}

func (r *Recorder) TrainingExcluded(sessionID string) bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.excluded[sessionID]
}

// Trajectory returns the exchanges captured for sessionID in recorded order, or
// nil if none were seen.
func (r *Recorder) Trajectory(sessionID string) []agent.ProviderExchange {
	r.mu.Lock()
	defer r.mu.Unlock()
	src := r.bySession[sessionID]
	if len(src) == 0 {
		return nil
	}
	out := make([]agent.ProviderExchange, len(src))
	for i, ex := range src {
		out[i] = ex
		// Deep-copy every raw-JSON field: copying the struct only duplicates the
		// slice headers, leaving the backing bytes shared with the recorder.
		out[i].MessagesJSON = cloneRaw(ex.MessagesJSON)
		out[i].ToolCallsJSON = cloneRaw(ex.ToolCallsJSON)
		out[i].ToolsJSON = cloneRaw(ex.ToolsJSON)
	}
	return out
}

// cloneRaw returns an independent copy of a raw-JSON payload, or nil for empty.
func cloneRaw(raw []byte) []byte {
	if len(raw) == 0 {
		return nil
	}
	dup := make([]byte, len(raw))
	copy(dup, raw)
	return dup
}

// Trajectory is one recorded rollout tagged with the task it ran and whether it
// passed that task's checks. The caller builds these from canary trial results
// so this package stays free of a canary dependency.
type Trajectory struct {
	Task             string
	SessionID        string
	Exchanges        []agent.ProviderExchange
	Passed           bool
	TrainingExcluded bool
}

// RenderTrajectory renders a rollout's exchanges into one response string, one
// numbered step per exchange that produced output. Exchanges with no prose and
// no tool calls (e.g. a streaming tool_use fallback precursor) render empty and
// are skipped so they do not inflate the step numbering with blank steps.
func RenderTrajectory(exchanges []agent.ProviderExchange) string {
	steps := make([]string, 0, len(exchanges))
	for _, ex := range exchanges {
		body := RenderResponse(ex)
		if body == "" {
			continue
		}
		steps = append(steps, fmt.Sprintf("### Step %d\n%s", len(steps)+1, body))
	}
	return strings.Join(steps, "\n\n")
}

// promptOf returns the rendered DPO prompt for a trajectory: the initial context
// its first exchange started from. Used for the output Prompt field.
func promptOf(t Trajectory) string {
	if len(t.Exchanges) == 0 {
		return ""
	}
	return RenderPrompt(t.Exchanges[0])
}

// promptKeyOf returns the grouping key for a trajectory's initial context. It
// hashes the raw recorded bytes (via PromptKey), so rollouts bucket together
// only when their true input is byte-identical — the human-rendered prompt can
// collide, the key cannot.
func promptKeyOf(t Trajectory) string {
	if len(t.Exchanges) == 0 {
		return ""
	}
	return PromptKey(t.Exchanges[0])
}

// TrajectoryPairs builds task-outcome preference pairs: within each task, every
// passed rollout (chosen) is paired against every failed rollout (rejected),
// with the task's shared initial context as the prompt. Rollouts that produced
// no rendered action are dropped; identical (chosen, rejected) bodies are
// de-duplicated and equal-body pairs discarded. Output order is deterministic.
func TrajectoryPairs(trajectories []Trajectory) []Pair {
	byTask, tasks := groupByTask(trajectories)

	var pairs []Pair
	for _, task := range tasks {
		pairs = append(pairs, pairTask(task, byTask[task])...)
	}
	return pairs
}

// groupByTask buckets trajectories by task name, returning the buckets and the
// task names in sorted order for reproducibility.
func groupByTask(trajectories []Trajectory) (map[string][]Trajectory, []string) {
	byTask := make(map[string][]Trajectory)
	for _, t := range trajectories {
		if t.TrainingExcluded {
			continue
		}
		byTask[t.Task] = append(byTask[t.Task], t)
	}
	tasks := make([]string, 0, len(byTask))
	for name := range byTask {
		tasks = append(tasks, name)
	}
	sort.Strings(tasks)
	return byTask, tasks
}

// renderedRollout is a rollout reduced to its rendered body for pairing.
type renderedRollout struct {
	sessionID string
	body      string
}

// promptBucket holds one task's rollouts that share an identical initial prompt
// (keyed by PromptKey), split by outcome. prompt is the rendered form emitted on
// the pair. Pairing only ever crosses a passed with a failed rollout from the
// same bucket, so chosen and rejected always share the exact prompt.
type promptBucket struct {
	prompt string
	passed []renderedRollout
	failed []renderedRollout
}

// pairTask renders one task's rollouts, buckets them by identical initial
// prompt, and pairs passed against failed within each bucket. Bucketing by
// prompt matters because two trials of a task are only comparable when they
// started from the same context; pairing across differing prompts would attach
// the chosen rollout's prompt to a rejected rollout that never saw it.
func pairTask(task string, rollouts []Trajectory) []Pair {
	sort.SliceStable(rollouts, func(i, j int) bool {
		return rollouts[i].SessionID < rollouts[j].SessionID
	})

	buckets := make(map[string]*promptBucket)
	var keyOrder []string
	for _, t := range rollouts {
		body := RenderTrajectory(t.Exchanges)
		if body == "" {
			continue // no rendered action: nothing to learn from
		}
		key := promptKeyOf(t)
		bucket, ok := buckets[key]
		if !ok {
			bucket = &promptBucket{prompt: promptOf(t)}
			buckets[key] = bucket
			keyOrder = append(keyOrder, key)
		}
		rr := renderedRollout{sessionID: t.SessionID, body: body}
		if t.Passed {
			bucket.passed = append(bucket.passed, rr)
		} else {
			bucket.failed = append(bucket.failed, rr)
		}
	}

	sort.Strings(keyOrder)
	var pairs []Pair
	for _, key := range keyOrder {
		pairs = append(pairs, crossPairs(task, buckets[key])...)
	}
	return pairs
}

// crossPairs pairs every passed rollout against every failed rollout in a
// bucket, de-duplicating identical triples and dropping equal-body pairs.
func crossPairs(task string, b *promptBucket) []Pair {
	if len(b.passed) == 0 || len(b.failed) == 0 {
		return nil
	}
	seen := make(map[[2]string]bool)
	var pairs []Pair
	for _, c := range b.passed {
		for _, r := range b.failed {
			if c.body == r.body {
				continue
			}
			key := [2]string{c.body, r.body}
			if seen[key] {
				continue
			}
			seen[key] = true
			pairs = append(pairs, Pair{
				Prompt:   b.prompt,
				Chosen:   c.body,
				Rejected: r.body,
				Source:   SourceTaskOutcome,
				Meta: map[string]string{
					"task":             task,
					"chosen_session":   c.sessionID,
					"rejected_session": r.sessionID,
				},
			})
		}
	}
	return pairs
}
