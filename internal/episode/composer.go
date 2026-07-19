package episode

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/Forest-Isle/daimon/internal/agent"
	"github.com/Forest-Isle/daimon/internal/world"
)

const constitutionSummary = `You are Daimon, a local-first cognitive agent. Stay grounded in the user's durable world model, use tools when they materially improve the result, preserve commitments and decisions as world writes, and end every episode by declaring the structured outcome. Be concise, honest about uncertainty, and ask only when blocked.`

// valueDigester supplies the high-confidence values digest — the durable, sourced
// user values that permit autonomous action — for injection into the system
// prompt. The episode runner wires the values store; a nil digester omits the
// section, so the kernel is behaviorally unchanged when values are not present.
type valueDigester interface {
	Digest() string
}

// composeSystem builds the episode system prompt by freshly assembling the
// durable world context (identity, commitments, values) with the runtime-provided
// context (persona, rules, memories) and the mandatory exit instruction. The
// message list (transcript) is supplied separately by the caller.
func composeSystem(ctx context.Context, req agent.CognitiveRequest, ws *world.Store, id *world.Identity, vd valueDigester) string {
	var sections []string
	sections = append(sections, "## Personality and Daimon Constitution\n"+constitutionSummary)

	if persona := strings.TrimSpace(req.Persona); persona != "" {
		sections = append(sections, "## Persona\n"+persona)
	}
	if rules := strings.TrimSpace(req.Rules); rules != "" {
		sections = append(sections, "## Rules\n"+rules)
	}

	sections = append(sections, "## Identity Digest\n"+identityDigest(id))
	sections = append(sections, "## Active Commitments\n"+commitmentsDigest(ctx, ws))

	if vd != nil {
		if vals := strings.TrimSpace(vd.Digest()); vals != "" {
			sections = append(sections, "## Values\n"+vals)
		}
	}

	if mem := relevantMemories(ctx, ws, req); mem != "" {
		sections = append(sections, "## Relevant Memories\n"+mem)
	}

	sections = append(sections, fmt.Sprintf(
		"## Goal\n%s\n\nYou MUST call `episode_close` with a complete Outcome before finishing. Until you call it, the system treats your work as incomplete. Persist anything worth remembering via the world_writes field or the world tools.",
		goalText(req.Goal)))

	return strings.Join(sections, "\n\n")
}

func identityDigest(id *world.Identity) string {
	if id != nil {
		if digest := strings.TrimSpace(id.Digest()); digest != "" {
			return digest
		}
	}
	return "Not yet configured."
}

// relevantMemories delegates retrieval, cross-source fusion, deduplication, and
// token packing to the World ContextAssembler. Structured legacy candidates
// remain a migration input; preformatted req.Memories is retained only for
// direct callers that have not moved to RecalledMemories yet.
func relevantMemories(ctx context.Context, ws *world.Store, req agent.CognitiveRequest) string {
	legacy := make([]world.RecallCandidate, 0, len(req.RecalledMemories)+1)
	for _, candidate := range req.RecalledMemories {
		legacy = append(legacy, world.RecallCandidate{
			Source: candidate.Source,
			ID:     candidate.ID,
			Kind:   candidate.Kind,
			Title:  candidate.Title,
			Text:   candidate.Text,
			Score:  candidate.Score,
		})
	}
	if fallback := strings.TrimSpace(req.Memories); fallback != "" {
		legacy = append(legacy, world.RecallCandidate{
			Source: "legacy/formatted",
			Kind:   "memory",
			Text:   fallback,
		})
	}

	pack, err := world.NewContextAssembler(ws).AssembleContext(ctx, world.RecallRequest{
		QueryText:   req.Trigger,
		Goal:        req.Goal,
		Legacy:      legacy,
		Limit:       8,
		TokenBudget: req.MemoryTokenBudget,
	})
	if err != nil {
		slog.Warn("episode: world memory recall degraded", "query_bytes", len(pack.Query), "err", err)
	}
	slog.Debug("episode: memory context assembled",
		"query_bytes", len(pack.Query),
		"world_candidates", pack.Trace.WorldCandidates,
		"legacy_candidates", pack.Trace.LegacyCandidates,
		"selected", pack.Trace.Selected,
		"dropped", pack.Trace.Dropped,
		"estimated_tokens", pack.EstimatedTokens)
	return pack.Text
}

func commitmentsDigest(ctx context.Context, ws *world.Store) string {
	if ws != nil {
		if digest, err := ws.CommitmentsDigest(ctx, ""); err == nil && strings.TrimSpace(digest) != "" {
			return digest
		}
	}
	return "None."
}

func goalText(goal string) string {
	if strings.TrimSpace(goal) == "" {
		return "Respond to the trigger event."
	}
	return strings.TrimSpace(goal)
}
