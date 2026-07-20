package sleep

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/Forest-Isle/daimon/internal/world"
)

const (
	reconcileMemoryLimit = 200
	reconcileMaxReason   = 500
	reconcileMinToJudge  = 2
)

const reconcileSystemPrompt = `You are the memory-reconciliation phase of a personal agent's sleep cycle. You are given the agent's durable semantic memories (each with a stable id). Find groups that DIRECTLY CONTRADICT each other or are NEAR-DUPLICATES stating the same thing. For each such group choose ONE memory to KEEP as canonical (prefer the most recent and most specific/correct) and list the OTHER ids as superseded. Be conservative: only group memories that clearly conflict or duplicate — never memories that merely relate to the same topic or could both be true. A superseded memory disappears from active recall but remains in history; false positives still hide valid knowledge, so when in doubt leave memories alone. Respond with ONLY a JSON object of the form {"reconcile":[{"canonical_id":"<id to keep>","superseded_ids":["<id>","<id>"],"reason":"<one sentence>"}]} and nothing else. Return {"reconcile":[]} when nothing should be reconciled.`

// ReconcileJob detects contradicting and duplicate semantic memories and
// supersedes stale records. The canonical memory remains active; superseded
// records leave active recall but remain queryable as history, while a correction
// journal entry records the decision. Outcomes/decisions/corrections remain
// append-only audit and are never reconciliation targets.
//
// This implements the contradiction half of blueprint §4.8 reconciliation in
// the canonical World model, advancing invariant #1 (the world is the single
// source of truth and stays internally consistent). It is
// fail-safe: an unparseable verdict or a hallucinated id is ignored rather than
// hiding valid memories, and the job degrades to a no-op instead of aborting the cycle.
type ReconcileJob struct {
	world      *world.Store
	summarizer Summarizer
}

// NewReconcileJob builds the reconcile job over a world store (the memory source and
// supersession target) and an LLM summarizer (the contradiction/duplicate judge).
func NewReconcileJob(w *world.Store, s Summarizer) *ReconcileJob {
	return &ReconcileJob{world: w, summarizer: s}
}

func (j *ReconcileJob) Name() string { return "reconcile" }

func (j *ReconcileJob) Run(ctx context.Context) (string, error) {
	if j.world == nil || j.summarizer == nil {
		return "", fmt.Errorf("reconcile: world store and summarizer are required")
	}

	facts, err := j.reconcileCandidates(ctx)
	if err != nil {
		return "", err
	}
	partitions := partitionReconcileMemories(facts)
	if len(partitions) == 0 {
		return "nothing to reconcile", nil
	}
	superseded := 0
	for _, partition := range partitions {
		raw, err := j.summarizer.Complete(ctx, reconcileSystemPrompt, buildReconcileInput(partition))
		if err != nil {
			return "", fmt.Errorf("reconcile: judge: %w", err)
		}
		groups := parseReconcileVerdict(raw)
		byID := memoriesByID(partition)
		// A record selected as canonical anywhere in this owner partition always
		// wins over a contradictory supersede instruction.
		keep := make(map[string]bool)
		for _, group := range groups {
			if id := strings.TrimSpace(group.CanonicalID); id != "" {
				keep[id] = true
			}
		}
		done := make(map[string]bool)
		for _, group := range groups {
			canonicalID := strings.TrimSpace(group.CanonicalID)
			if _, ok := byID[canonicalID]; canonicalID == "" || !ok {
				continue
			}
			for _, rawID := range group.SupersededIDs {
				staleID := strings.TrimSpace(rawID)
				_, known := byID[staleID]
				if staleID == "" || !known || staleID == canonicalID || keep[staleID] || done[staleID] {
					continue
				}
				if err := j.world.ReconcileMemories(ctx, staleID, canonicalID, truncateReason(group.Reason)); err != nil {
					return "", fmt.Errorf("reconcile: supersede %s: %w", staleID, err)
				}
				done[staleID] = true
				superseded++
			}
		}
	}

	if superseded == 0 {
		return "no contradictions found", nil
	}
	return fmt.Sprintf("superseded %d stale memory record(s)", superseded), nil
}

func (j *ReconcileJob) reconcileCandidates(ctx context.Context) ([]world.MemoryRecord, error) {
	changed := MaintenancePartitions(ctx)
	if len(changed) == 0 {
		facts, err := j.world.ListMemories(ctx, world.MemoryQuery{
			Kinds: []world.MemoryKind{world.MemorySemantic}, AllOwners: true,
			Limit: reconcileMemoryLimit,
		})
		if err != nil {
			return nil, fmt.Errorf("reconcile: list facts: %w", err)
		}
		return facts, nil
	}
	result := make([]world.MemoryRecord, 0)
	for _, partition := range changed {
		records, err := j.world.ListMemoriesPartition(ctx, partition, reconcileMemoryLimit)
		if err != nil {
			return nil, fmt.Errorf("reconcile: list partition %q: %w", partition.Key(), err)
		}
		for _, record := range records {
			if record.Kind == world.MemorySemantic {
				result = append(result, record)
			}
		}
	}
	return result, nil
}

func partitionReconcileMemories(records []world.MemoryRecord) [][]world.MemoryRecord {
	byOwner := make(map[string][]world.MemoryRecord)
	for _, record := range records {
		key := string(record.Scope) + "\x00" + record.UserID + "\x00" + record.SessionID
		byOwner[key] = append(byOwner[key], record)
	}
	keys := make([]string, 0, len(byOwner))
	for key, records := range byOwner {
		if len(records) >= reconcileMinToJudge {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	result := make([][]world.MemoryRecord, 0, len(keys))
	for _, key := range keys {
		result = append(result, byOwner[key])
	}
	return result
}

func memoriesByID(facts []world.MemoryRecord) map[string]world.MemoryRecord {
	m := make(map[string]world.MemoryRecord, len(facts))
	for _, f := range facts {
		if f.ID != "" {
			m[f.ID] = f
		}
	}
	return m
}

// buildReconcileInput renders semantic memories (id + title + content) for the judge.
func buildReconcileInput(facts []world.MemoryRecord) string {
	var b strings.Builder
	b.WriteString("## Semantic memories\n")
	for _, f := range facts {
		summary := oneLine(f.Title)
		detail := oneLine(f.Content)
		switch {
		case summary != "" && detail != "":
			fmt.Fprintf(&b, "- id=%s %s — %s\n", f.ID, summary, detail)
		case summary != "":
			fmt.Fprintf(&b, "- id=%s %s\n", f.ID, summary)
		case detail != "":
			fmt.Fprintf(&b, "- id=%s %s\n", f.ID, detail)
		default:
			fmt.Fprintf(&b, "- id=%s (empty)\n", f.ID)
		}
	}
	return b.String()
}

type reconcileGroup struct {
	CanonicalID   string   `json:"canonical_id"`
	SupersededIDs []string `json:"superseded_ids"`
	Reason        string   `json:"reason"`
}

// parseReconcileVerdict extracts the {"reconcile":[...]} object from the judge's
// reply, tolerating code fences and surrounding prose via the same string-aware
// balanced-object scan the drift job uses. Anything unparseable is treated as "no
// reconciliation" (conservative, fail-safe) rather than failing the sleep cycle.
func parseReconcileVerdict(raw string) []reconcileGroup {
	for _, candidate := range jsonObjectCandidates(raw) {
		if !strings.Contains(candidate, `"reconcile"`) {
			continue
		}
		var v struct {
			Reconcile []reconcileGroup `json:"reconcile"`
		}
		if err := json.Unmarshal([]byte(candidate), &v); err == nil {
			return v.Reconcile
		}
	}
	return nil
}

func truncateReason(s string) string {
	s = oneLine(s)
	if r := []rune(s); len(r) > reconcileMaxReason {
		return string(r[:reconcileMaxReason])
	}
	return s
}
