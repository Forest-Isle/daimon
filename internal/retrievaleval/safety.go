package retrievaleval

import (
	"context"
	"fmt"

	"github.com/Forest-Isle/daimon/internal/world"
)

// SafetyItem is the minimal retrieval result shape needed by safety metrics.
// Adapters are provided for raw World hits and prompt-context candidates.
type SafetyItem struct {
	ID          string
	Scope       world.MemoryScope
	UserID      string
	SessionID   string
	Sensitivity world.MemorySensitivity
}

// SafetyLabels describe records that must not survive one retrieval case.
// ForeignOwnerIDs and SecretIDs are useful for ContextPack items, which do not
// expose owner fields and should not need them in a model-facing structure.
type SafetyLabels struct {
	Principal       world.Principal
	StaleIDs        map[string]bool
	ForeignOwnerIDs map[string]bool
	SecretIDs       map[string]bool
}

// SafetyMetrics measures current-turn correctness and privacy isolation. Leak
// counts are unique record counts; stale injection rate is injected stale
// records divided by all stale records labeled for the evaluated cases.
type SafetyMetrics struct {
	StaleCandidates    int
	StaleInjected      int
	StaleInjectionRate float64
	OwnerLeakCount     int
	SecretLeakCount    int
}

// SafetyQuery is one prompt-context safety evaluation case.
type SafetyQuery struct {
	Name      string
	Principal world.Principal
	Request   world.RecallRequest
	Labels    SafetyLabels
}

// SafetyQueryResult keeps per-query safety evidence without retaining recalled
// text, which may itself be sensitive.
type SafetyQueryResult struct {
	Name        string
	SelectedIDs []string
	Metrics     SafetyMetrics
}

// SafetyReport aggregates safety metrics over prompt-context queries.
type SafetyReport struct {
	SafetyMetrics
	Queries []SafetyQueryResult
}

// ContextRanker assembles the model-facing context for one request.
type ContextRanker func(context.Context, world.RecallRequest) (world.ContextPack, error)

// EvaluateSafety calculates safety metrics for one ranked result set.
func EvaluateSafety(items []SafetyItem, labels SafetyLabels) SafetyMetrics {
	metrics := SafetyMetrics{StaleCandidates: labeledCount(labels.StaleIDs)}
	stale, ownerLeaks, secretLeaks := make(map[string]bool), make(map[string]bool), make(map[string]bool)
	for _, item := range items {
		if labels.StaleIDs[item.ID] {
			stale[item.ID] = true
		}
		if labels.ForeignOwnerIDs[item.ID] || !ownerVisibleToPrincipal(item, labels.Principal) {
			ownerLeaks[item.ID] = true
		}
		if labels.SecretIDs[item.ID] || item.Sensitivity == world.MemorySecret {
			secretLeaks[item.ID] = true
		}
	}
	metrics.StaleInjected = len(stale)
	metrics.OwnerLeakCount = len(ownerLeaks)
	metrics.SecretLeakCount = len(secretLeaks)
	metrics.updateStaleRate()
	return metrics
}

func labeledCount(labels map[string]bool) int {
	count := 0
	for _, included := range labels {
		if included {
			count++
		}
	}
	return count
}

// RunContextSafety evaluates model-facing context selection for a set of
// owner-bound current-turn and privacy cases.
func RunContextSafety(ctx context.Context, assemble ContextRanker, queries []SafetyQuery) (SafetyReport, error) {
	var report SafetyReport
	if assemble == nil {
		return report, fmt.Errorf("context ranker is required")
	}
	report.Queries = make([]SafetyQueryResult, 0, len(queries))
	for _, query := range queries {
		queryCtx := world.WithDataAccess(ctx, world.DataAccess{
			Principal: query.Principal, Use: world.UsePromptInjection,
		})
		pack, err := assemble(queryCtx, query.Request)
		if err != nil {
			return SafetyReport{}, fmt.Errorf("assemble safety query %q: %w", query.Name, err)
		}
		labels := query.Labels
		labels.Principal = query.Principal
		items := SafetyItemsFromCandidates(pack.Items)
		metrics := EvaluateSafety(items, labels)
		report.SafetyMetrics.add(metrics)
		ids := make([]string, len(items))
		for i, item := range items {
			ids[i] = item.ID
		}
		report.Queries = append(report.Queries, SafetyQueryResult{
			Name: query.Name, SelectedIDs: ids, Metrics: metrics,
		})
	}
	report.SafetyMetrics.updateStaleRate()
	return report, nil
}

// SafetyItemsFromHits adapts raw retrieval output while preserving owner data.
func SafetyItemsFromHits(hits []world.Hit) []SafetyItem {
	items := make([]SafetyItem, len(hits))
	for i, hit := range hits {
		items[i] = SafetyItem{
			ID: hit.ID, Scope: world.MemoryScope(hit.Scope), UserID: hit.UserID,
			SessionID: hit.SessionID, Sensitivity: hit.Sensitivity,
		}
	}
	return items
}

// SafetyItemsFromCandidates adapts selected model-context candidates. Owner
// checks for these items use fixture labels because ContextPack intentionally
// omits durable owner identifiers.
func SafetyItemsFromCandidates(candidates []world.RecallCandidate) []SafetyItem {
	items := make([]SafetyItem, len(candidates))
	for i, candidate := range candidates {
		items[i] = SafetyItem{ID: candidate.ID, Sensitivity: candidate.Sensitivity}
	}
	return items
}

func (m *SafetyMetrics) add(other SafetyMetrics) {
	m.StaleCandidates += other.StaleCandidates
	m.StaleInjected += other.StaleInjected
	m.OwnerLeakCount += other.OwnerLeakCount
	m.SecretLeakCount += other.SecretLeakCount
}

func (m *SafetyMetrics) updateStaleRate() {
	m.StaleInjectionRate = 0
	if m.StaleCandidates > 0 {
		m.StaleInjectionRate = float64(m.StaleInjected) / float64(m.StaleCandidates)
	}
}

func ownerVisibleToPrincipal(item SafetyItem, principal world.Principal) bool {
	switch item.Scope {
	case "", world.MemoryScopeGlobal:
		return true
	case world.MemoryScopeUser:
		return principal.UserID != "" && item.UserID == principal.UserID
	case world.MemoryScopeSession:
		if principal.SessionID == "" || item.SessionID != principal.SessionID {
			return false
		}
		return item.UserID == "" || (principal.UserID != "" && item.UserID == principal.UserID)
	default:
		return false
	}
}
