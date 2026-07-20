package world

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

type RecallIntent string

const (
	RecallGeneral    RecallIntent = "general"
	RecallPreference RecallIntent = "preference"
	RecallProcedure  RecallIntent = "procedure"
	RecallCommitment RecallIntent = "commitment"
	RecallHistory    RecallIntent = "history"
	RecallCorrection RecallIntent = "correction"
)

// RecallPlan is a deterministic query plan. It contains no model-generated
// weights, making ranking changes reproducible and benchmarkable.
type RecallPlan struct {
	Intent          RecallIntent       `json:"intent"`
	CandidateLimit  int                `json:"candidate_limit"`
	SourceWeights   map[string]float64 `json:"source_weights"`
	KindWeights     map[string]float64 `json:"kind_weights"`
	DiversityLambda float64            `json:"diversity_lambda"`
	SourceMaxShare  float64            `json:"source_max_share"`
	KindMaxShare    float64            `json:"kind_max_share"`
}

type RecallRankTrace struct {
	Source         string               `json:"source"`
	ID             string               `json:"id"`
	Kind           string               `json:"kind,omitempty"`
	OriginalRank   int                  `json:"original_rank"`
	SelectedRank   int                  `json:"selected_rank,omitempty"`
	DropReason     string               `json:"drop_reason,omitempty"`
	ScoreBreakdown RecallScoreBreakdown `json:"score_breakdown"`
}

func PlanRecall(q Query, limit int) RecallPlan {
	if limit <= 0 {
		limit = defaultRetrieveLimit
	}
	intent := inferRecallIntent(q.Text, q.Kinds)
	plan := RecallPlan{
		Intent: intent, CandidateLimit: max(limit*4, 24), DiversityLambda: 0.82,
		SourceMaxShare: 0.66, KindMaxShare: 0.66,
		SourceWeights: map[string]float64{
			"journal": 1, "journal_archive": 0.78, "memory": 1.05, "commitment": 1.05,
		},
		KindWeights: map[string]float64{},
	}
	switch intent {
	case RecallPreference:
		plan.SourceWeights["memory"], plan.SourceWeights["commitment"] = 1.28, 0.82
		plan.KindWeights[string(MemoryProfile)] = 1.30
		plan.KindWeights["fact"] = 1.08
	case RecallProcedure:
		plan.SourceWeights["memory"] = 1.20
		plan.KindWeights[string(MemoryProcedural)] = 1.30
		plan.KindWeights["decision"] = 1.30
	case RecallCommitment:
		plan.SourceWeights["commitment"], plan.SourceWeights["memory"] = 1.42, 0.92
		plan.KindWeights["promise"], plan.KindWeights["project"], plan.KindWeights["routine"] = 1.20, 1.15, 1.12
	case RecallHistory:
		plan.SourceWeights["journal"], plan.SourceWeights["journal_archive"] = 1.20, 0.92
		plan.SourceWeights["memory"] = 0.96
		plan.KindWeights["outcome"] = 1.12
	case RecallCorrection:
		plan.SourceWeights["journal"], plan.SourceWeights["memory"] = 1.15, 1.12
		plan.KindWeights["correction"] = 1.30
		plan.KindWeights[string(MemoryProfile)] = 1.15
	}
	return plan
}

func inferRecallIntent(text string, kinds []string) RecallIntent {
	for _, kind := range kinds {
		switch strings.ToLower(strings.TrimSpace(kind)) {
		case "commitment", "promise", "project", "routine":
			return RecallCommitment
		case string(MemoryProfile):
			return RecallPreference
		case string(MemoryProcedural):
			return RecallProcedure
		case "correction":
			return RecallCorrection
		}
	}
	lower := strings.ToLower(compactLine(text))
	keywordGroups := []struct {
		intent   RecallIntent
		keywords []string
	}{
		{RecallCorrection, []string{"correct", "correction", "no longer", "changed", "updated", "now ", "纠正", "不再", "改为", "现在"}},
		{RecallCommitment, []string{"commitment", "promise", "deadline", "due ", "todo", "承诺", "待办", "截止", "计划"}},
		{RecallProcedure, []string{"how ", "steps", "procedure", "workflow", "process", "planning", "如何", "怎么", "步骤", "流程"}},
		{RecallPreference, []string{"prefer", "favorite", "like ", "profile", "偏好", "喜欢", "习惯"}},
		{RecallHistory, []string{"when ", "what happened", "history", "previous", "did we", "何时", "之前", "历史", "发生"}},
	}
	for _, group := range keywordGroups {
		for _, keyword := range group.keywords {
			if strings.Contains(lower, keyword) {
				return group.intent
			}
		}
	}
	return RecallGeneral
}

func rerankRecallCandidates(query string, hits []Hit, plan RecallPlan, limit int) ([]Hit, []RecallRankTrace, int) {
	if limit <= 0 || len(hits) == 0 {
		return nil, nil, 0
	}
	working := append([]Hit(nil), hits...)
	originalRank := make(map[string]int, len(working))
	weighted := make(map[string]float64, len(working))
	maxWeighted := 0.0
	for i := range working {
		key := recallHitKey(working[i])
		originalRank[key] = i + 1
		if working[i].ScoreBreakdown.Feedback == 0 {
			working[i].ScoreBreakdown.Feedback = 1
		}
		plannerWeight := recallPlannerWeight(working[i], plan)
		working[i].ScoreBreakdown.Planner = plannerWeight
		working[i].Score *= plannerWeight
		working[i].ScoreBreakdown.Final = working[i].Score
		weighted[key] = working[i].Score
		maxWeighted = math.Max(maxWeighted, working[i].Score)
	}
	sort.SliceStable(working, func(i, j int) bool {
		if working[i].Score != working[j].Score {
			return working[i].Score > working[j].Score
		}
		if working[i].Source != working[j].Source {
			return working[i].Source < working[j].Source
		}
		return working[i].ID < working[j].ID
	})
	units := make(map[string]map[string]struct{}, len(working))
	for _, hit := range working {
		units[recallHitKey(hit)] = lexicalUnits(hit.Title + " " + hit.Text)
	}

	sourceCap, kindCap := recallQuotaCaps(working, limit, plan)
	sourceCounts, kindCounts := map[string]int{}, map[string]int{}
	selected := make([]Hit, 0, min(limit, len(working)))
	remaining := append([]Hit(nil), working...)
	quotaRelaxations := 0
	for len(selected) < limit && len(remaining) > 0 {
		best := chooseRecallCandidate(remaining, selected, sourceCounts, kindCounts, sourceCap, kindCap, maxWeighted, plan, units, true)
		if best < 0 {
			best = chooseRecallCandidate(remaining, selected, sourceCounts, kindCounts, sourceCap, kindCap, maxWeighted, plan, units, false)
			if best < 0 {
				break
			}
			quotaRelaxations++
		}
		candidate := remaining[best]
		maxSimilarity := maxRecallSimilarityFromUnits(recallHitKey(candidate), selected, units)
		normalized := 0.0
		if maxWeighted > 0 {
			normalized = weighted[recallHitKey(candidate)] / maxWeighted
		}
		penalty := (1 - plan.DiversityLambda) * maxSimilarity
		candidate.ScoreBreakdown.DiversityPenalty = penalty
		candidate.Score = math.Max(0, plan.DiversityLambda*normalized-penalty)
		candidate.ScoreBreakdown.Final = candidate.Score
		selected = append(selected, candidate)
		sourceCounts[recallSourceFamily(candidate.Source)]++
		kindCounts[recallKindFamily(candidate.Kind)]++
		remaining = append(remaining[:best], remaining[best+1:]...)
	}

	selectedRank := make(map[string]int, len(selected))
	selectedByKey := make(map[string]Hit, len(selected))
	for i, hit := range selected {
		key := recallHitKey(hit)
		selectedRank[key] = i + 1
		selectedByKey[key] = hit
	}
	traces := make([]RecallRankTrace, 0, len(working))
	for _, hit := range working {
		key := recallHitKey(hit)
		trace := RecallRankTrace{
			Source: hit.Source, ID: hit.ID, Kind: hit.Kind, OriginalRank: originalRank[key],
			SelectedRank: selectedRank[key], ScoreBreakdown: hit.ScoreBreakdown,
		}
		if selectedHit, ok := selectedByKey[key]; ok {
			trace.ScoreBreakdown = selectedHit.ScoreBreakdown
		}
		if trace.SelectedRank == 0 {
			switch {
			case sourceCounts[recallSourceFamily(hit.Source)] >= sourceCap:
				trace.DropReason = "source_quota"
			case kindCounts[recallKindFamily(hit.Kind)] >= kindCap:
				trace.DropReason = "kind_quota"
			default:
				trace.DropReason = "limit_or_diversity"
			}
		}
		traces = append(traces, trace)
	}
	return selected, traces, quotaRelaxations
}

func chooseRecallCandidate(
	remaining, selected []Hit,
	sourceCounts, kindCounts map[string]int,
	sourceCap, kindCap int,
	maxWeighted float64,
	plan RecallPlan,
	units map[string]map[string]struct{},
	enforceQuota bool,
) int {
	best, bestScore := -1, -math.MaxFloat64
	for i, candidate := range remaining {
		if enforceQuota && (sourceCounts[recallSourceFamily(candidate.Source)] >= sourceCap ||
			kindCounts[recallKindFamily(candidate.Kind)] >= kindCap) {
			continue
		}
		normalized := 0.0
		if maxWeighted > 0 {
			normalized = candidate.Score / maxWeighted
		}
		score := plan.DiversityLambda*normalized -
			(1-plan.DiversityLambda)*maxRecallSimilarityFromUnits(recallHitKey(candidate), selected, units)
		if score > bestScore || (score == bestScore && recallHitLess(candidate, remaining[best])) {
			best, bestScore = i, score
		}
	}
	return best
}

func recallQuotaCaps(hits []Hit, limit int, plan RecallPlan) (int, int) {
	sources, kinds := map[string]bool{}, map[string]bool{}
	for _, hit := range hits {
		sources[recallSourceFamily(hit.Source)] = true
		kinds[recallKindFamily(hit.Kind)] = true
	}
	sourceCap, kindCap := limit, limit
	if len(sources) > 1 {
		sourceCap = max(1, int(math.Ceil(float64(limit)*plan.SourceMaxShare)))
	}
	if len(kinds) > 1 {
		kindCap = max(1, int(math.Ceil(float64(limit)*plan.KindMaxShare)))
	}
	return sourceCap, kindCap
}

func recallPlannerWeight(hit Hit, plan RecallPlan) float64 {
	weight := plan.SourceWeights[hit.Source]
	if weight == 0 {
		weight = plan.SourceWeights[recallSourceFamily(hit.Source)]
	}
	if weight == 0 {
		weight = 1
	}
	if kindWeight := plan.KindWeights[strings.ToLower(hit.Kind)]; kindWeight > 0 {
		weight *= kindWeight
	}
	return weight
}

func recallSourceFamily(source string) string {
	if source == "journal_archive" {
		return "journal"
	}
	return strings.ToLower(strings.TrimSpace(source))
}

func recallKindFamily(kind string) string {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		return "unknown"
	}
	return kind
}

func recallHitKey(hit Hit) string { return hit.Source + "\x00" + hit.ID }

func recallHitLess(a, b Hit) bool {
	if b.ID == "" {
		return true
	}
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	if a.Source != b.Source {
		return a.Source < b.Source
	}
	return a.ID < b.ID
}

func maxRecallSimilarityFromUnits(candidateKey string, selected []Hit, units map[string]map[string]struct{}) float64 {
	maximum := 0.0
	for _, existing := range selected {
		maximum = math.Max(maximum, recallUnitSimilarity(units[candidateKey], units[recallHitKey(existing)]))
	}
	return maximum
}

func recallUnitSimilarity(aUnits, bUnits map[string]struct{}) float64 {
	if len(aUnits) == 0 || len(bUnits) == 0 {
		return 0
	}
	intersection := 0
	for unit := range aUnits {
		if _, ok := bUnits[unit]; ok {
			intersection++
		}
	}
	union := len(aUnits) + len(bUnits) - intersection
	if union == 0 {
		return 0
	}
	return float64(intersection) / float64(union)
}

// applyRecallFeedbackSignals applies only the latest explicit label already
// authorized for each canonical memory. Candidates have passed owner and
// sensitivity filtering before this point, so the lookup cannot broaden the
// caller's visibility. Failure is returned to the retrieval trace and callers
// continue with the neutral weight.
func (s *Store) applyRecallFeedbackSignals(ctx context.Context, hits []Hit) error {
	ids := make([]string, 0, len(hits))
	seen := make(map[string]bool, len(hits))
	for i := range hits {
		hits[i].ScoreBreakdown.Feedback = 1
		if hits[i].Source == "memory" && !seen[hits[i].ID] {
			seen[hits[i].ID] = true
			ids = append(ids, hits[i].ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	clause, args := stringInClause("memory_id", ids)
	rows, err := s.db.QueryContext(ctx, `
		SELECT memory_id, last_feedback FROM memory_access_stats
		WHERE `+clause, args...)
	if err != nil {
		return fmt.Errorf("read recall feedback signals: %w", err)
	}
	defer rows.Close()
	labels := make(map[string]string, len(ids))
	for rows.Next() {
		var id, label string
		if err := rows.Scan(&id, &label); err != nil {
			return fmt.Errorf("scan recall feedback signal: %w", err)
		}
		labels[id] = label
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate recall feedback signals: %w", err)
	}
	for i := range hits {
		weight := 1.0
		if hits[i].Source == "memory" {
			weight = recallFeedbackWeight(labels[hits[i].ID])
		}
		hits[i].ScoreBreakdown.Feedback = weight
		hits[i].Score *= weight
		hits[i].ScoreBreakdown.Final = hits[i].Score
	}
	return nil
}

// recallFeedbackWeight is intentionally conservative and bounded. One label
// can demote a questionable memory or provide a small helpful boost, but it
// cannot make an unrelated result dominate lexical/semantic relevance.
func recallFeedbackWeight(label string) float64 {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "helpful":
		return 1.05
	case "irrelevant":
		return 0.8
	case "stale":
		return 0.55
	case "wrong":
		return 0.35
	default:
		return 1
	}
}

type MemoryAccessStats struct {
	MemoryID       string
	RecallCount    int
	SelectedCount  int
	LastRecalledAt string
	LastSelectedAt string
	LastFeedback   string
}

func (s *Store) recordMemoryAccess(ctx context.Context, recalled, selected []Hit) error {
	recalledIDs, selectedIDs := uniqueMemoryHitIDs(recalled), uniqueMemoryHitIDs(selected)
	if len(recalledIDs) == 0 && len(selectedIDs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin memory access stats: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	for _, id := range recalledIDs {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO memory_access_stats (memory_id, recall_count, last_recalled_at)
			VALUES (?, 1, datetime('now'))
			ON CONFLICT(memory_id) DO UPDATE SET
				recall_count = recall_count + 1, last_recalled_at = excluded.last_recalled_at`, id); err != nil {
			return fmt.Errorf("record memory recall %q: %w", id, err)
		}
	}
	for _, id := range selectedIDs {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO memory_access_stats (memory_id, selected_count, last_selected_at)
			VALUES (?, 1, datetime('now'))
			ON CONFLICT(memory_id) DO UPDATE SET
				selected_count = selected_count + 1, last_selected_at = excluded.last_selected_at`, id); err != nil {
			return fmt.Errorf("record selected memory %q: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit memory access stats: %w", err)
	}
	committed = true
	return nil
}

func uniqueMemoryHitIDs(hits []Hit) []string {
	seen := make(map[string]bool)
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		if hit.Source != "memory" || seen[hit.ID] {
			continue
		}
		seen[hit.ID] = true
		ids = append(ids, hit.ID)
	}
	sort.Strings(ids)
	return ids
}

func (s *Store) GetMemoryAccessStats(ctx context.Context, memoryID string) (MemoryAccessStats, error) {
	if _, err := s.GetMemory(ctx, memoryID); err != nil {
		return MemoryAccessStats{}, err
	}
	stats := MemoryAccessStats{MemoryID: strings.TrimSpace(memoryID)}
	err := s.db.QueryRowContext(ctx, `
		SELECT recall_count, selected_count, COALESCE(last_recalled_at, ''),
		       COALESCE(last_selected_at, ''), last_feedback
		FROM memory_access_stats WHERE memory_id = ?`, stats.MemoryID).Scan(
		&stats.RecallCount, &stats.SelectedCount, &stats.LastRecalledAt,
		&stats.LastSelectedAt, &stats.LastFeedback)
	if err == sql.ErrNoRows {
		return stats, nil
	}
	if err != nil {
		return MemoryAccessStats{}, fmt.Errorf("read memory access stats: %w", err)
	}
	return stats, nil
}

type MemoryFeedback struct {
	ID       string
	TraceID  string
	MemoryID string
	Feedback string
	Detail   string
}

// RecordMemoryFeedback stores explicit retrieval quality feedback. Every label
// must reference an unexpired trace owned by the exact caller; non-missing
// labels must additionally reference a memory candidate present in that trace.
func (s *Store) RecordMemoryFeedback(ctx context.Context, feedback MemoryFeedback) (string, error) {
	if err := s.ensure(); err != nil {
		return "", err
	}
	_, owner, err := recallTraceScopedAccess(ctx)
	if err != nil {
		return "", fmt.Errorf("feedback trace access: %w", err)
	}
	feedback.ID = strings.TrimSpace(feedback.ID)
	feedback.TraceID = strings.TrimSpace(feedback.TraceID)
	feedback.MemoryID = strings.TrimSpace(feedback.MemoryID)
	feedback.Feedback = strings.ToLower(strings.TrimSpace(feedback.Feedback))
	feedback.Detail = hashedFeedbackDetail(feedback.Detail)
	if feedback.TraceID == "" {
		return "", fmt.Errorf("memory feedback requires trace_id")
	}
	switch feedback.Feedback {
	case "helpful", "irrelevant", "stale", "wrong":
		if feedback.MemoryID == "" {
			return "", fmt.Errorf("%s feedback requires memory_id", feedback.Feedback)
		}
	case "missing":
		if feedback.MemoryID != "" {
			return "", fmt.Errorf("missing feedback must not reference memory_id")
		}
	default:
		return "", fmt.Errorf("invalid memory feedback %q", feedback.Feedback)
	}
	if feedback.ID == "" {
		feedback.ID = "memory_feedback_" + uuid.NewString()
	}
	hash := sha256.Sum256([]byte(owner.Key()))
	ownerHash := hex.EncodeToString(hash[:16])
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin memory feedback: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	present, err := recallFeedbackTraceMembership(ctx, tx, owner, feedback.TraceID,
		feedback.MemoryID, time.Time{})
	if err != nil {
		return "", err
	}
	if feedback.MemoryID != "" && !present {
		return "", fmt.Errorf("memory %q was not recalled by trace %q",
			feedback.MemoryID, feedback.TraceID)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO memory_feedback (id, trace_id, memory_id, owner_hash, feedback, detail)
		VALUES (?, ?, ?, ?, ?, ?)`, feedback.ID, feedback.TraceID, feedback.MemoryID,
		ownerHash, feedback.Feedback, feedback.Detail); err != nil {
		return "", fmt.Errorf("insert memory feedback: %w", err)
	}
	if feedback.MemoryID != "" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO memory_access_stats (memory_id, last_feedback)
			VALUES (?, ?)
			ON CONFLICT(memory_id) DO UPDATE SET last_feedback = excluded.last_feedback`,
			feedback.MemoryID, feedback.Feedback); err != nil {
			return "", fmt.Errorf("update memory feedback stats: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit memory feedback: %w", err)
	}
	committed = true
	return feedback.ID, nil
}

func recallFeedbackTraceMembership(
	ctx context.Context,
	tx *sql.Tx,
	owner Owner,
	traceID string,
	memoryID string,
	now time.Time,
) (bool, error) {
	var present bool
	err := tx.QueryRowContext(ctx, `
		SELECT CASE WHEN ? = '' THEN 1 ELSE EXISTS (
			SELECT 1 FROM recall_trace_items i
			WHERE i.trace_id = t.id AND i.source = 'memory' AND i.item_id = ?
		) END
		FROM recall_traces t
		WHERE t.id = ? AND t.scope = ? AND t.user_id = ? AND t.session_id = ?
		  AND t.expires_at > ?`, memoryID, memoryID, traceID, owner.Scope,
		owner.UserID, owner.SessionID, formatRecallTraceTime(recallTraceNow(now))).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("feedback trace: %w: %s", ErrRecallTraceNotFound, traceID)
	}
	if err != nil {
		return false, fmt.Errorf("validate feedback trace: %w", err)
	}
	return present, nil
}

func hashedFeedbackDetail(detail string) string {
	detail = compactLine(detail)
	if detail == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(detail))
	return "sha256:" + hex.EncodeToString(digest[:])
}
