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
)

// RecallCandidate is one normalized item returned by the canonical World
// retrieval pipeline.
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
	QueryText     string
	Goal          string
	Kinds         []string
	Scopes        []MemoryScope
	UserID        string
	SessionID     string
	IncludeSecret bool
	Limit         int
	TokenBudget   int
}

// RecallTrace exposes the decisions needed to diagnose retrieval quality
// without leaking them into the model prompt.
type RecallTrace struct {
	Query            string
	WorldCandidates  int
	Sources          map[string]int
	Selected         int
	Dropped          int
	DroppedDuplicate int
	DroppedBudget    int
	Retrieval        RetrievalTrace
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

// AssembleContext retrieves canonical World candidates, removes cross-aggregate
// content duplicates, and packs the result under an estimated token budget.
// Partial retrieval results are returned with any degraded-source error.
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
	trace := RecallTrace{Query: query, Sources: make(map[string]int)}

	var (
		worldCandidates []RecallCandidate
		retrieveErr     error
	)
	if a == nil || a.store == nil {
		retrieveErr = fmt.Errorf("world context retrieval: store unavailable")
	} else {
		hits, retrievalTrace, err := a.store.RetrieveWithTrace(ctx, Query{
			Text: query, Kinds: req.Kinds, Scopes: req.Scopes,
			UserID: req.UserID, SessionID: req.SessionID,
			IncludeSecret: req.IncludeSecret, Limit: limit * 3,
		})
		trace.Retrieval = retrievalTrace
		if err != nil {
			retrieveErr = fmt.Errorf("world context retrieval: %w", err)
		}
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
			trace.Sources[hit.Source]++
		}
	}
	trace.WorldCandidates = len(worldCandidates)

	ranked := dedupeRecallCandidates(worldCandidates)
	text, selected, estimated := packRecallCandidates(ranked, limit, budget)
	trace.Selected = len(selected)
	trace.DroppedDuplicate = len(worldCandidates) - len(ranked)
	trace.DroppedBudget = len(ranked) - len(selected)
	trace.Dropped = trace.DroppedDuplicate + trace.DroppedBudget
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

func dedupeRecallCandidates(candidates []RecallCandidate) []RecallCandidate {
	all := append([]RecallCandidate(nil), candidates...)
	for i := range all {
		all[i].Source = compactLine(all[i].Source)
		if all[i].Source == "" {
			all[i].Source = "world"
		}
		all[i].Title = compactLine(all[i].Title)
		all[i].Text = compactLine(all[i].Text)
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Score != all[j].Score {
			return all[i].Score > all[j].Score
		}
		if all[i].Source != all[j].Source {
			return all[i].Source < all[j].Source
		}
		return all[i].ID < all[j].ID
	})
	deduped := make([]RecallCandidate, 0, len(all))
	for _, candidate := range all {
		if candidate.Title == "" && candidate.Text == "" {
			continue
		}
		duplicate := -1
		for i := range deduped {
			if recallContentSimilarity(candidate, deduped[i]) >= 0.82 {
				duplicate = i
				break
			}
		}
		if duplicate < 0 {
			deduped = append(deduped, candidate)
			continue
		}
		existing := &deduped[duplicate]
		if recallContentLength(candidate) > recallContentLength(*existing) {
			score := existing.Score
			*existing = candidate
			if score > existing.Score {
				existing.Score = score
			}
		}
	}

	sort.SliceStable(deduped, func(i, j int) bool {
		if deduped[i].Score != deduped[j].Score {
			return deduped[i].Score > deduped[j].Score
		}
		if deduped[i].Source != deduped[j].Source {
			return deduped[i].Source < deduped[j].Source
		}
		return deduped[i].ID < deduped[j].ID
	})

	return deduped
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
