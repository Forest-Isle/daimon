package world

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

const (
	// DefaultContextTokenBudget bounds the estimated tokens spent on recalled
	// long-term memory in one episode prompt. Identity, commitments, values, and
	// the conversation transcript have their own prompt sections and are not
	// charged to this budget.
	DefaultContextTokenBudget = 1200
	defaultContextLimit       = 8
	recallRRFConstant         = 60.0
)

// RecallCandidate is a normalized memory supplied by a transitional external
// source. The canonical World store and the legacy Cortex both become ranked
// candidates inside ContextAssembler; callers no longer choose one source by
// checking which returned a non-empty result first.
type RecallCandidate struct {
	Source string
	ID     string
	Kind   string
	Title  string
	Text   string
	Score  float64
}

// RecallRequest contains the query intent and prompt budget for one episode.
// QueryText should be the actual trigger/user text; Goal supplements it for
// autonomous episodes whose trigger is only an event name.
type RecallRequest struct {
	QueryText   string
	Goal        string
	Kinds       []string
	Legacy      []RecallCandidate
	Limit       int
	TokenBudget int
}

// RecallTrace exposes the decisions needed to diagnose retrieval quality
// without leaking them into the model prompt.
type RecallTrace struct {
	Query            string
	WorldCandidates  int
	LegacyCandidates int
	Selected         int
	Dropped          int
}

// ContextPack is the token-bounded memory section and its structured trace.
type ContextPack struct {
	Text            string
	Query           string
	Items           []RecallCandidate
	EstimatedTokens int
	Trace           RecallTrace
}

// ContextAssembler owns retrieval fusion, cross-source deduplication, and
// prompt packing. Store remains the typed World truth layer behind this deeper
// read interface.
type ContextAssembler struct {
	store *Store
}

// NewContextAssembler creates the canonical World memory read facade.
func NewContextAssembler(store *Store) *ContextAssembler {
	return &ContextAssembler{store: store}
}

// AssembleContext retrieves canonical World candidates, fuses transitional
// legacy candidates by reciprocal rank, removes content duplicates, and packs
// the result under an estimated token budget. A World retrieval error is
// returned together with any usable legacy ContextPack so callers can degrade
// gracefully while still making the failure observable.
func (a *ContextAssembler) AssembleContext(ctx context.Context, req RecallRequest) (ContextPack, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = defaultContextLimit
	}
	budget := req.TokenBudget
	if budget <= 0 {
		budget = DefaultContextTokenBudget
	}
	query := buildRecallQuery(req.QueryText, req.Goal)
	trace := RecallTrace{Query: query, LegacyCandidates: len(req.Legacy)}

	var (
		worldCandidates []RecallCandidate
		retrieveErr     error
	)
	if a == nil || a.store == nil {
		retrieveErr = fmt.Errorf("world context retrieval: store unavailable")
	} else {
		hits, err := a.store.Retrieve(ctx, Query{Text: query, Kinds: req.Kinds, Limit: limit * 3})
		if err != nil {
			retrieveErr = fmt.Errorf("world context retrieval: %w", err)
		} else {
			worldCandidates = make([]RecallCandidate, 0, len(hits))
			for _, hit := range hits {
				worldCandidates = append(worldCandidates, RecallCandidate{
					Source: "world/" + hit.Source,
					ID:     hit.ID,
					Kind:   hit.Kind,
					Title:  hit.Title,
					Text:   hit.Text,
					Score:  hit.Score,
				})
			}
		}
	}
	trace.WorldCandidates = len(worldCandidates)

	ranked := fuseRecallCandidates(worldCandidates, req.Legacy)
	text, selected, estimated := packRecallCandidates(ranked, limit, budget)
	trace.Selected = len(selected)
	trace.Dropped = trace.WorldCandidates + trace.LegacyCandidates - trace.Selected
	return ContextPack{
		Text:            text,
		Query:           query,
		Items:           selected,
		EstimatedTokens: estimated,
		Trace:           trace,
	}, retrieveErr
}

func buildRecallQuery(queryText, goal string) string {
	queryText = compactLine(queryText)
	goal = compactLine(goal)
	if queryText == "" {
		return goal
	}
	if goal == "" || strings.EqualFold(queryText, goal) || strings.EqualFold(goal, "Respond to the user's message") {
		return queryText
	}
	return queryText + "\n" + goal
}

type scoredRecallCandidate struct {
	RecallCandidate
	fusedScore float64
}

func fuseRecallCandidates(worldCandidates, legacyCandidates []RecallCandidate) []RecallCandidate {
	all := make([]scoredRecallCandidate, 0, len(worldCandidates)+len(legacyCandidates))
	appendRanked := func(candidates []RecallCandidate, sourceWeight float64, defaultSource string) {
		candidates = append([]RecallCandidate(nil), candidates...)
		sort.SliceStable(candidates, func(i, j int) bool {
			return candidates[i].Score > candidates[j].Score
		})
		for rank, candidate := range candidates {
			candidate.Source = compactLine(candidate.Source)
			if candidate.Source == "" {
				candidate.Source = defaultSource
			}
			candidate.Title = compactLine(candidate.Title)
			candidate.Text = compactLine(candidate.Text)
			if candidate.Title == "" && candidate.Text == "" {
				continue
			}
			all = append(all, scoredRecallCandidate{
				RecallCandidate: candidate,
				fusedScore:      sourceWeight / (recallRRFConstant + float64(rank+1)),
			})
		}
	}
	appendRanked(worldCandidates, 1, "world")
	appendRanked(legacyCandidates, 0.95, "legacy")

	sort.SliceStable(all, func(i, j int) bool {
		if all[i].fusedScore != all[j].fusedScore {
			return all[i].fusedScore > all[j].fusedScore
		}
		if all[i].Source != all[j].Source {
			return all[i].Source < all[j].Source
		}
		return all[i].ID < all[j].ID
	})

	deduped := make([]scoredRecallCandidate, 0, len(all))
	for _, candidate := range all {
		duplicate := -1
		for i := range deduped {
			if recallContentSimilarity(candidate.RecallCandidate, deduped[i].RecallCandidate) >= 0.82 {
				duplicate = i
				break
			}
		}
		if duplicate < 0 {
			deduped = append(deduped, candidate)
			continue
		}
		existing := &deduped[duplicate]
		existing.fusedScore += candidate.fusedScore
		if recallContentLength(candidate.RecallCandidate) > recallContentLength(existing.RecallCandidate) {
			score := existing.fusedScore
			*existing = candidate
			existing.fusedScore = score
		}
	}

	sort.SliceStable(deduped, func(i, j int) bool {
		if deduped[i].fusedScore != deduped[j].fusedScore {
			return deduped[i].fusedScore > deduped[j].fusedScore
		}
		if deduped[i].Source != deduped[j].Source {
			return deduped[i].Source < deduped[j].Source
		}
		return deduped[i].ID < deduped[j].ID
	})

	result := make([]RecallCandidate, len(deduped))
	for i, candidate := range deduped {
		candidate.Score = candidate.fusedScore
		result[i] = candidate.RecallCandidate
	}
	return result
}

func recallContentSimilarity(a, b RecallCandidate) float64 {
	aTokens := recallTokenSet(recallContent(a))
	bTokens := recallTokenSet(recallContent(b))
	if len(aTokens) == 0 || len(bTokens) == 0 {
		return 0
	}
	matches := 0
	for token := range aTokens {
		if _, ok := bTokens[token]; ok {
			matches++
		}
	}
	denominator := len(aTokens)
	if len(bTokens) > denominator {
		denominator = len(bTokens)
	}
	return float64(matches) / float64(denominator)
}

func recallTokenSet(text string) map[string]struct{} {
	fields := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	tokens := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		if field != "" {
			tokens[field] = struct{}{}
		}
	}
	return tokens
}

func recallContent(candidate RecallCandidate) string {
	return compactLine(candidate.Title + " " + candidate.Text)
}

func recallContentLength(candidate RecallCandidate) int {
	return len([]rune(recallContent(candidate)))
}

func packRecallCandidates(candidates []RecallCandidate, limit, budget int) (string, []RecallCandidate, int) {
	if len(candidates) == 0 || limit <= 0 || budget <= 0 {
		return "", nil, 0
	}
	perItemBudget := budget / min(limit, 4)
	if perItemBudget < 16 {
		perItemBudget = 16
	}
	if perItemBudget > 256 {
		perItemBudget = 256
	}

	lines := make([]string, 0, min(limit, len(candidates)))
	selected := make([]RecallCandidate, 0, cap(lines))
	for _, candidate := range candidates {
		if len(selected) >= limit {
			break
		}
		used := estimateRecallTokens(strings.Join(lines, "\n"))
		remaining := budget - used
		if len(lines) > 0 {
			remaining-- // newline separator
		}
		if remaining <= 0 {
			break
		}
		lineBudget := min(perItemBudget, remaining)
		line := truncateRecallTokens(formatRecallCandidate(candidate), lineBudget)
		if line == "" {
			continue
		}
		lines = append(lines, line)
		selected = append(selected, candidate)
	}
	text := strings.Join(lines, "\n")
	for estimateRecallTokens(text) > budget && len(lines) > 0 {
		lines = lines[:len(lines)-1]
		selected = selected[:len(selected)-1]
		text = strings.Join(lines, "\n")
	}
	return text, selected, estimateRecallTokens(text)
}

func formatRecallCandidate(candidate RecallCandidate) string {
	label := compactLine(strings.Trim(candidate.Source+"/"+candidate.Kind, "/"))
	if label == "" {
		label = "memory"
	}
	title := compactLine(candidate.Title)
	detail := compactLine(candidate.Text)
	content := title
	if content == "" {
		content = detail
	} else if detail != "" && !strings.EqualFold(title, detail) {
		content += " — " + detail
	}
	return fmt.Sprintf("- [%s] %s", label, content)
}

// estimateRecallTokens is deliberately conservative for non-ASCII text: one
// rune counts as one token, while four ASCII runes count as one. It is stable,
// dependency-free, and prevents CJK memories from overrunning a byte-based
// estimate even when the active model tokenizer changes.
func estimateRecallTokens(text string) int {
	ascii, nonASCII := 0, 0
	for _, r := range text {
		if r <= unicode.MaxASCII {
			ascii++
		} else {
			nonASCII++
		}
	}
	return (ascii+3)/4 + nonASCII
}

func truncateRecallTokens(text string, maxTokens int) string {
	text = compactLine(text)
	if text == "" || maxTokens <= 0 {
		return ""
	}
	if estimateRecallTokens(text) <= maxTokens {
		return text
	}
	runes := []rune(text)
	low, high := 0, len(runes)
	for low < high {
		mid := (low + high + 1) / 2
		if estimateRecallTokens(string(runes[:mid])+"…") <= maxTokens {
			low = mid
		} else {
			high = mid - 1
		}
	}
	if low == 0 {
		return ""
	}
	return strings.TrimSpace(string(runes[:low])) + "…"
}
