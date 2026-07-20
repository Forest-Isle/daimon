package dpo

import (
	"encoding/json"
	"sort"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/mind"
	"github.com/Forest-Isle/daimon/internal/replay"
)

// Pair is one DPO preference triple: for a shared prompt, chosen is preferred
// over rejected. Source names the strategy that produced it and Meta carries
// provenance for auditing and dataset filtering.
type Pair struct {
	Prompt   string
	Chosen   string
	Rejected string
	Source   string
	Meta     map[string]string
}

// SourceOutcome labels pairs derived from tool-execution outcome: a response
// whose tool round-trip succeeded is preferred over one that failed for the same
// input context.
const SourceOutcome = "outcome"

// labeledExchange is a recorded exchange tagged with the success of its
// same-iteration tool round-trip. Text-only iterations (no tool round-trip) have
// no outcome label and are excluded from outcome pairing.
type labeledExchange struct {
	ex        agent.ProviderExchange
	succeeded bool
}

// OutcomePairs builds outcome-based preference pairs across the given sessions.
//
// Each exchange is joined to the tool round-trip recorded at its own
// (SessionID, Iteration) to obtain a success/failure label. Labeled exchanges
// are grouped by prompt key (identical system prompt + messages), and within
// each group every succeeded response is paired as chosen against every failed
// response as rejected. Identical (chosen, rejected) content is de-duplicated
// and any pair whose sides are equal is dropped. Output order is deterministic.
func OutcomePairs(sessions []replay.Session) []Pair {
	groups, keys := groupByPrompt(sessions)

	var pairs []Pair
	for _, key := range keys {
		pairs = append(pairs, pairGroup(key, groups[key])...)
	}
	return pairs
}

// groupByPrompt labels every exchange with a tool outcome and buckets the
// labeled ones by prompt key, returning the buckets and their keys in sorted
// order for reproducibility.
func groupByPrompt(sessions []replay.Session) (map[string][]labeledExchange, []string) {
	groups := make(map[string][]labeledExchange)
	for _, s := range sessions {
		if s.TrainingExcluded {
			continue
		}
		for _, le := range labelSession(s) {
			key := PromptKey(le.ex)
			groups[key] = append(groups[key], le)
		}
	}

	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return groups, keys
}

// labelSession joins each tool-calling exchange to its own tool round-trips by
// walking the session's exchanges and tools in recorded (chronological) order in
// lockstep. Each such exchange consumes the contiguous run of tool round-trips
// at the tool cursor whose iteration matches it, folding their success with AND
// (any failed step taints the trajectory). Consuming per-exchange rather than
// mapping the whole session by iteration matters because a session may hold
// several episodes, each restarting iteration at 0; a session-wide map would
// merge same-iteration tools across episodes and mislabel them.
//
// A pure text turn (no tool calls) owns no outcome and is skipped without moving
// the cursor. The empty precursor a streaming tool_use fallback emits before the
// real tool-calling exchange at the same iteration is exactly this case, so the
// precursor is skipped and the real exchange consumes the outcome.
//
// A non-empty tool-calls payload that fails to decode is treated as owning its
// outcome run — the cursor advances past it so a later same-iteration exchange
// cannot steal it — but no pair is emitted, since its content is not
// trustworthy. This keeps an unparseable exchange from silently mislabeling its
// neighbor.
//
// Known limitation: replay.Session exposes no turn/episode boundary (every
// TurnClosed collapses into FinalReply), so two adjacent single-iteration
// episodes in one recorded session — both restarting at iteration 0 with a tool
// call and no higher iteration between them — cannot be told apart, and their
// outcomes fold onto the first exchange. This affects organic multi-turn logs;
// it does not arise when each sampled trajectory is recorded under its own
// session id. A complete fix threads an explicit episode id through the replay
// events.
func labelSession(s replay.Session) []labeledExchange {
	labeled := make([]labeledExchange, 0, len(s.Exchanges))
	cursor := 0
	for _, ex := range s.Exchanges {
		calls, ok := decodeToolCalls(ex.ToolCallsJSON)
		if ok && len(calls) == 0 {
			continue // decodable, no tool calls: text turn or fallback precursor
		}
		if cursor >= len(s.Tools) || s.Tools[cursor].Iteration != ex.Iteration {
			continue // no matching tool round-trip at the cursor
		}
		succeeded := true
		for cursor < len(s.Tools) && s.Tools[cursor].Iteration == ex.Iteration {
			succeeded = succeeded && s.Tools[cursor].Succeeded
			cursor++
		}
		if !ok {
			continue // consumed its outcome to protect the cursor, but content is
			// unparseable — do not emit an untrustworthy pair
		}
		labeled = append(labeled, labeledExchange{ex: ex, succeeded: succeeded})
	}
	return labeled
}

// decodeToolCalls decodes a recorded ToolCallsJSON payload. ok is false only
// when a non-empty payload fails to decode; an empty payload decodes to zero
// calls with ok true.
func decodeToolCalls(raw json.RawMessage) (calls []mind.ToolUseBlock, ok bool) {
	if len(raw) == 0 {
		return nil, true
	}
	if err := json.Unmarshal(raw, &calls); err != nil {
		return nil, false
	}
	return calls, true
}

// pairGroup pairs every succeeded response against every failed response within
// one prompt group, de-duplicating identical triples and dropping equal sides.
func pairGroup(key string, group []labeledExchange) []Pair {
	sortGroup(group)

	var chosen, rejected []labeledExchange
	for _, le := range group {
		if le.succeeded {
			chosen = append(chosen, le)
		} else {
			rejected = append(rejected, le)
		}
	}
	if len(chosen) == 0 || len(rejected) == 0 {
		return nil
	}

	seen := make(map[[2]string]bool)
	prompt := RenderPrompt(group[0].ex)
	var pairs []Pair
	for _, c := range chosen {
		chosenText := RenderResponse(c.ex)
		for _, r := range rejected {
			rejectedText := RenderResponse(r.ex)
			if chosenText == rejectedText {
				continue
			}
			dedup := [2]string{chosenText, rejectedText}
			if seen[dedup] {
				continue
			}
			seen[dedup] = true
			pairs = append(pairs, Pair{
				Prompt:   prompt,
				Chosen:   chosenText,
				Rejected: rejectedText,
				Source:   SourceOutcome,
				Meta: map[string]string{
					"prompt_key":       key,
					"chosen_session":   c.ex.SessionID,
					"rejected_session": r.ex.SessionID,
				},
			})
		}
	}
	return pairs
}

// sortGroup orders a prompt group by session then iteration so pairing output is
// stable across runs.
func sortGroup(group []labeledExchange) {
	sort.SliceStable(group, func(i, j int) bool {
		if group[i].ex.SessionID != group[j].ex.SessionID {
			return group[i].ex.SessionID < group[j].ex.SessionID
		}
		return group[i].ex.Iteration < group[j].ex.Iteration
	})
}
