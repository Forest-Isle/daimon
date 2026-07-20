package world

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// Query is a retrieval request against the world model.
type Query struct {
	Text            string   // free text; empty returns the most recent journal entries
	Limit           int      // max hits to return; defaults to 8
	Kinds           []string // optional cross-source kind filter (memory, journal, commitment kinds)
	IncludeRolledUp bool     // include source rows already represented by a rollup
	Scopes          []MemoryScope
	UserID          string
	SessionID       string
	IncludeSecret   bool
	includePrivate  bool
}

// Hit is one retrieved world item, ranked across sources.
type Hit struct {
	Source            string               `json:"source"` // "memory" | "journal" | "journal_archive" | "commitment"
	ID                string               `json:"id"`
	Kind              string               `json:"kind,omitempty"`
	Title             string               `json:"title"` // journal summary / commitment title
	Text              string               `json:"text,omitempty"`
	OccurredAt        string               `json:"occurred_at,omitempty"`
	Scope             string               `json:"scope,omitempty"`
	UserID            string               `json:"user_id,omitempty"`
	SessionID         string               `json:"session_id,omitempty"`
	Importance        int                  `json:"importance,omitempty"`
	Confidence        float64              `json:"confidence,omitempty"`
	Sensitivity       MemorySensitivity    `json:"sensitivity,omitempty"`
	TrustLevel        TrustLevel           `json:"trust_level,omitempty"`
	ConfirmationState ConfirmationState    `json:"confirmation_state,omitempty"`
	ConflictState     ConflictState        `json:"conflict_state,omitempty"`
	Revision          int                  `json:"revision,omitempty"`
	Score             float64              `json:"score"`
	ScoreBreakdown    RecallScoreBreakdown `json:"score_breakdown"`
}

type RecallScoreBreakdown struct {
	Fusion           float64 `json:"fusion"`
	Relevance        float64 `json:"relevance"`
	Quality          float64 `json:"quality"`
	Feedback         float64 `json:"feedback"`
	Planner          float64 `json:"planner"`
	DiversityPenalty float64 `json:"diversity_penalty"`
	Final            float64 `json:"final"`
}

type RetrievalSourceTrace struct {
	Candidates int    `json:"candidates"`
	LatencyMS  int64  `json:"latency_ms"`
	Error      string `json:"error,omitempty"`
}

type RetrievalTrace struct {
	TraceID          string                          `json:"trace_id"`
	Query            string                          `json:"query"`
	Plan             RecallPlan                      `json:"plan"`
	Sources          map[string]RetrievalSourceTrace `json:"sources"`
	TotalCandidates  int                             `json:"total_candidates"`
	Rankings         []RecallRankTrace               `json:"rankings,omitempty"`
	QuotaRelaxations int                             `json:"quota_relaxations,omitempty"`
	AccessStatsError string                          `json:"access_stats_error,omitempty"`
	FeedbackError    string                          `json:"feedback_error,omitempty"`
	PersistenceError string                          `json:"persistence_error,omitempty"`
}

const defaultRetrieveLimit = 8

const (
	correctionRankWeight = 1.30
	decisionRankWeight   = 1.15
	outcomeRankWeight    = 1.05
	factRankWeight       = 1.00
	commitmentRankWeight = 1.10
	neutralRankWeight    = 1.00
	maxRecencyRankBump   = 1.15
	// minBoostRelevance gates provenance and recency boosts to genuinely relevant
	// hits, blocking recent high-kind rows that only share one incidental query term.
	minBoostRelevance = 0.4
)

// Retrieve does a hybrid search across memories, journal history, and
// commitments and returns the top hits fused by reciprocal-rank. It prefers FTS5 (BM25) and falls back
// to LIKE per source when FTS5 is unavailable or the query is malformed, so
// retrieval degrades gracefully rather than failing. An empty query returns the
// most recent journal entries (a useful default context).
func (s *Store) Retrieve(ctx context.Context, q Query) ([]Hit, error) {
	hits, _, err := s.RetrieveWithTrace(ctx, q)
	return hits, err
}

// RetrieveWithTrace runs the canonical retrieval pipeline and exposes each
// source's candidate count, latency, and degradation error. Successful source
// results are preserved even when another source fails.
func (s *Store) RetrieveWithTrace(ctx context.Context, q Query) ([]Hit, RetrievalTrace, error) {
	trace := RetrievalTrace{TraceID: "recall_" + uuid.NewString(), Query: q.Text, Sources: make(map[string]RetrievalSourceTrace)}
	if err := s.ensure(); err != nil {
		return nil, trace, err
	}
	q = authorizeRetrievalQuery(ctx, q)
	limit := q.Limit
	if limit <= 0 {
		limit = defaultRetrieveLimit
	}
	plan := PlanRecall(q, limit)
	trace.Plan = plan

	rawText := strings.TrimSpace(q.Text)
	if rawText == "" {
		hits, err := s.recentJournal(ctx, q, limit)
		trace.Sources["journal_recent"] = RetrievalSourceTrace{Candidates: len(hits)}
		trace.TotalCandidates = len(hits)
		trace.Rankings = directRecallRankings(hits)
		s.persistRecallTraceBestEffort(ctx, q, &trace)
		return hits, trace, err
	}
	text := sanitizeFTSQuery(rawText)
	if text == "" {
		// A non-empty query made only of stripped operators/punctuation is not an
		// empty-query request for recent history. Returning no candidates avoids
		// surprising disclosure and lets the caller ask a meaningful query.
		trace.Query = ""
		s.persistRecallTraceBestEffort(ctx, q, &trace)
		return nil, trace, nil
	}
	trace.Query = text

	journalRanked, journalErr, latency := timedRetrieveSource(func() ([]rankedHit, error) {
		return s.searchJournal(ctx, text, q, plan.CandidateLimit)
	})
	trace.addSource("journal_lexical", journalRanked, latency, journalErr)
	var commitRanked []rankedHit
	var commitErr error
	if queryAllowsCommitments(q.Kinds) {
		commitRanked, commitErr, latency = timedRetrieveSource(func() ([]rankedHit, error) {
			return s.searchCommitments(ctx, text, q, plan.CandidateLimit)
		})
		trace.addSource("commitment_lexical", commitRanked, latency, commitErr)
	}
	memoryRanked, memoryErr, latency := timedRetrieveSource(func() ([]rankedHit, error) {
		return s.searchMemories(ctx, text, q, plan.CandidateLimit)
	})
	trace.addSource("memory_lexical", memoryRanked, latency, memoryErr)

	var archiveRanked []rankedHit
	var archiveErr error
	if !q.IncludeRolledUp {
		archiveRanked, archiveErr, latency = timedRetrieveSource(func() ([]rankedHit, error) {
			return s.searchRolledJournal(ctx, text, q, plan.CandidateLimit)
		})
		for i := range archiveRanked {
			archiveRanked[i].rank += 120
		}
		trace.addSource("journal_archive", archiveRanked, latency, archiveErr)
	}

	var (
		queryVec []float32
		embedErr error
	)
	if s.embedder != nil {
		started := time.Now()
		queryVec, embedErr = s.embedder.Embed(ctx, q.Text)
		if embedErr != nil {
			embedErr = fmt.Errorf("world semantic query: %w", embedErr)
		}
		trace.Sources["query_embedding"] = sourceTrace(0, time.Since(started), embedErr)
	}
	semanticRanked, journalSemanticErr, latency := timedRetrieveSource(func() ([]rankedHit, error) {
		return s.searchSemanticJournal(ctx, queryVec, q, plan.CandidateLimit)
	})
	trace.addSource("journal_semantic", semanticRanked, latency, journalSemanticErr)
	memorySemanticRanked, memorySemanticErr, latency := timedRetrieveSource(func() ([]rankedHit, error) {
		return s.searchSemanticMemories(ctx, queryVec, q, plan.CandidateLimit)
	})
	trace.addSource("memory_semantic", memorySemanticRanked, latency, memorySemanticErr)

	candidates := rrfMerge(journalRanked, commitRanked, memoryRanked, archiveRanked, semanticRanked, memorySemanticRanked)
	if feedbackErr := s.applyRecallFeedbackSignals(ctx, candidates); feedbackErr != nil {
		// Feedback is an optional ranking hint. A corrupt or unavailable signal
		// store must not turn successful source retrieval into an empty result.
		trace.FeedbackError = feedbackErr.Error()
	}
	hits, rankings, quotaRelaxations := rerankRecallCandidates(q.Text, candidates, plan, limit)
	trace.Rankings = rankings
	trace.QuotaRelaxations = quotaRelaxations
	accessErr := s.recordMemoryAccess(ctx, candidates, hits)
	if accessErr != nil {
		trace.AccessStatsError = accessErr.Error()
	}
	s.persistRecallTraceBestEffort(ctx, q, &trace)
	return hits, trace, errors.Join(journalErr, commitErr, memoryErr, archiveErr,
		embedErr, journalSemanticErr, memorySemanticErr, accessErr)
}

func directRecallRankings(hits []Hit) []RecallRankTrace {
	rankings := make([]RecallRankTrace, len(hits))
	for i, hit := range hits {
		breakdown := hit.ScoreBreakdown
		if breakdown.Feedback == 0 {
			breakdown.Feedback = 1
		}
		if breakdown.Planner == 0 {
			breakdown.Planner = 1
		}
		if breakdown.Final == 0 {
			breakdown.Final = hit.Score
		}
		rankings[i] = RecallRankTrace{
			Source: hit.Source, ID: hit.ID, Kind: hit.Kind,
			OriginalRank: i + 1, SelectedRank: i + 1, ScoreBreakdown: breakdown,
		}
	}
	return rankings
}

func (s *Store) persistRecallTraceBestEffort(ctx context.Context, q Query, trace *RetrievalTrace) {
	if trace == nil {
		return
	}
	access := DataAccessFromContext(ctx, UseToolSearch)
	if access.AllOwners || access.Use == UseMaintenance {
		return
	}
	if _, err := s.PersistRecallTrace(ctx, *trace, q, time.Time{}); err != nil {
		trace.PersistenceError = err.Error()
	}
}

func authorizeRetrievalQuery(ctx context.Context, q Query) Query {
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners {
		q.UserID = access.Principal.UserID
		q.SessionID = access.Principal.SessionID
	}
	policy := DataHandlingPolicy{}
	q.IncludeSecret = q.IncludeSecret &&
		policy.Allows(MemorySecret, access.Use, access.Principal, access.IncludeSecret)
	q.includePrivate = policy.Allows(MemoryPrivate, access.Use, access.Principal, false)
	return q
}

func timedRetrieveSource(fn func() ([]rankedHit, error)) ([]rankedHit, error, time.Duration) {
	started := time.Now()
	hits, err := fn()
	return hits, err, time.Since(started)
}

func sourceTrace(candidates int, latency time.Duration, err error) RetrievalSourceTrace {
	result := RetrievalSourceTrace{Candidates: candidates, LatencyMS: latency.Milliseconds()}
	if err != nil {
		result.Error = err.Error()
	}
	return result
}

func (t *RetrievalTrace) addSource(name string, hits []rankedHit, latency time.Duration, err error) {
	t.Sources[name] = sourceTrace(len(hits), latency, err)
	t.TotalCandidates += len(hits)
}

// rankedHit pairs a hit with its within-source rank (0-based) and query
// relevance for RRF fusion.
type rankedHit struct {
	hit       Hit
	rank      int
	relevance float64
}

// rrfMerge fuses every canonical source list into one ordering by
// reciprocal-rank fusion (k=60), then sorts by the fused score.
func rrfMerge(lists ...[]rankedHit) []Hit {
	const k = 60.0
	type acc struct {
		hit       Hit
		score     float64
		relevance float64
	}
	merged := make(map[string]*acc)
	for _, list := range lists {
		for _, rh := range list {
			key := rh.hit.Source + ":" + rh.hit.ID
			a, ok := merged[key]
			if !ok {
				a = &acc{hit: rh.hit}
				merged[key] = a
			}
			a.score += 1.0 / (k + float64(rh.rank+1))
			if rh.relevance > a.relevance {
				a.relevance = rh.relevance
			}
		}
	}
	out := make([]Hit, 0, len(merged))
	candidates := make([]Hit, 0, len(merged))
	for _, a := range merged {
		candidates = append(candidates, a.hit)
	}
	recencyRanks, recencyTotal := recencyRankByHits(candidates)
	for _, a := range merged {
		recencyRank, ok := recencyRanks[a.hit.Source+":"+a.hit.ID]
		if !ok {
			recencyRank = -1
		}
		boost := neutralRankWeight
		if a.relevance >= minBoostRelevance {
			boost = rankBoost(a.hit, recencyRank, recencyTotal)
		}
		// RRF normalizes each source's top result to the same base score. Preserve
		// query coverage as a cross-source signal so a one-term recent distractor
		// cannot outrank a memory matching the complete query merely because each
		// is rank 0 in its own source.
		relevanceWeight := 0.5 + clampRelevance(a.relevance)
		a.hit.ScoreBreakdown = RecallScoreBreakdown{
			Fusion: a.score, Relevance: relevanceWeight, Quality: boost, Feedback: 1, Planner: 1,
		}
		a.hit.Score = a.score * boost * relevanceWeight
		a.hit.ScoreBreakdown.Final = a.hit.Score
		out = append(out, a.hit)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		// Stable tiebreak: newer first, then id for determinism.
		if out[i].OccurredAt != out[j].OccurredAt {
			return out[i].OccurredAt > out[j].OccurredAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// rankBoost returns the multiplicative provenance and recency weight for a hit.
// recencyRank is 0-based among journal hits ordered by newest OccurredAt first;
// negative ranks, commitments, and hits without OccurredAt get a neutral recency
// weight.
func rankBoost(h Hit, recencyRank, recencyTotal int) float64 {
	kindWeight := neutralRankWeight
	switch {
	case h.Source == "commitment":
		kindWeight = commitmentRankWeight
	case h.Kind == "correction":
		kindWeight = correctionRankWeight
	case h.Kind == "decision":
		kindWeight = decisionRankWeight
	case h.Kind == "outcome":
		kindWeight = outcomeRankWeight
	case h.Kind == "fact":
		kindWeight = factRankWeight
	case h.Source == "memory" && h.Kind == string(MemoryProfile):
		kindWeight = 1.10
	case h.Source == "memory" && h.Kind == string(MemoryProcedural):
		kindWeight = 1.08
	case h.Source == "memory" && h.Kind == string(MemoryAutobiographical):
		kindWeight = 1.05
	}
	if h.Source == "memory" {
		importance := h.Importance
		if importance <= 0 {
			importance = 5
		}
		kindWeight *= 0.85 + 0.03*float64(importance)
		confidence := h.Confidence
		if confidence <= 0 {
			confidence = 1
		}
		kindWeight *= 0.75 + 0.25*confidence
		switch h.TrustLevel {
		case TrustUntrusted:
			kindWeight *= 0.55
		case TrustInferred:
			kindWeight *= 0.75
		case TrustVerified, TrustUserConfirmed, TrustSystem:
			kindWeight *= 1.05
		}
		if h.ConflictState == ConflictNeedsReview || h.ConflictState == ConflictContested {
			kindWeight *= 0.5
		}
	}

	recencyWeight := neutralRankWeight
	if h.Source == "journal" && h.OccurredAt != "" && recencyRank >= 0 && recencyTotal > 0 {
		if recencyTotal == 1 {
			recencyWeight = maxRecencyRankBump
		} else {
			step := (maxRecencyRankBump - neutralRankWeight) / float64(recencyTotal-1)
			recencyWeight = maxRecencyRankBump - step*float64(recencyRank)
		}
	}
	return kindWeight * recencyWeight
}

func recencyRankByHits(hits []Hit) (map[string]int, int) {
	candidates := make([]Hit, 0, len(hits))
	for _, hit := range hits {
		if hit.Source == "journal" && hit.OccurredAt != "" {
			candidates = append(candidates, hit)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].OccurredAt != candidates[j].OccurredAt {
			return candidates[i].OccurredAt > candidates[j].OccurredAt
		}
		return candidates[i].ID < candidates[j].ID
	})
	ranks := make(map[string]int, len(candidates))
	for i, hit := range candidates {
		ranks[hit.Source+":"+hit.ID] = i
	}
	return ranks, len(candidates)
}

func (s *Store) searchJournal(ctx context.Context, ftsText string, q Query, limit int) ([]rankedHit, error) {
	// FTS5 first. OR the terms so any one can match (recall-oriented for memory
	// retrieval); RRF + bm25 rank handle relevance ordering. The kind filter is
	// pushed into SQL so it applies before LIMIT (filtering after LIMIT could
	// drop all of a small result page and return too few).
	journalKinds := queryJournalKinds(q.Kinds)
	if len(q.Kinds) > 0 && len(journalKinds) == 0 {
		return nil, nil
	}
	kindSQL, kindArgs := kindClause(journalKinds, "j.kind")
	visibilitySQL, visibilityArgs := journalVisibilityClause(q, "j.")
	args := append([]any{ftsOrExpr(ftsText)}, kindArgs...)
	args = append(args, visibilityArgs...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
			SELECT j.id, j.kind, j.summary, j.detail, j.occurred_at,
			       j.scope, j.user_id, j.session_id, j.sensitivity
			FROM journal_fts f
			JOIN journal j ON j.id = f.journal_id
				WHERE journal_fts MATCH ?`+rolledUpClause(q.IncludeRolledUp, "j.rollup_id")+kindSQL+` AND `+visibilitySQL+`
			ORDER BY f.rank
			LIMIT ?`, args...)
	if err != nil {
		fallback, fallbackErr := s.likeJournal(ctx, ftsText, q, limit)
		return fallback, errors.Join(fmt.Errorf("journal FTS: %w", err), fallbackErr)
	}
	defer func() { _ = rows.Close() }()
	hits, scanErr := scanJournalHits(rows, limit, queryTerms(ftsText), "journal")
	if scanErr != nil {
		fallback, fallbackErr := s.likeJournal(ctx, ftsText, q, limit)
		return fallback, errors.Join(fmt.Errorf("scan journal FTS: %w", scanErr), fallbackErr)
	}
	if len(hits) == 0 {
		return s.likeJournal(ctx, ftsText, q, limit)
	}
	return hits, nil
}

func (s *Store) likeJournal(ctx context.Context, text string, q Query, limit int) ([]rankedHit, error) {
	like := "%" + strings.ReplaceAll(text, " ", "%") + "%"
	journalKinds := queryJournalKinds(q.Kinds)
	if len(q.Kinds) > 0 && len(journalKinds) == 0 {
		return nil, nil
	}
	kindSQL, kindArgs := kindClause(journalKinds, "kind")
	visibilitySQL, visibilityArgs := journalVisibilityClause(q, "")
	args := append([]any{like, like}, kindArgs...)
	args = append(args, visibilityArgs...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
			SELECT id, kind, summary, detail, occurred_at, scope, user_id, session_id,
			       sensitivity
			FROM journal
				WHERE (summary LIKE ? OR detail LIKE ?)`+rolledUpClause(q.IncludeRolledUp, "rollup_id")+kindSQL+` AND `+visibilitySQL+`
		ORDER BY occurred_at DESC
		LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("journal LIKE: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanJournalHits(rows, limit, queryTerms(text), "journal")
}

// searchRolledJournal keeps raw rolled-up history reachable as a low-weight
// archive source. It is separate from the primary journal list so lossy rollup
// summaries cannot make a stored detail permanently unrecoverable.
func (s *Store) searchRolledJournal(ctx context.Context, text string, q Query, limit int) ([]rankedHit, error) {
	journalKinds := queryJournalKinds(q.Kinds)
	if len(q.Kinds) > 0 && len(journalKinds) == 0 {
		return nil, nil
	}
	kindSQL, kindArgs := kindClause(journalKinds, "j.kind")
	visibilitySQL, visibilityArgs := journalVisibilityClause(q, "j.")
	args := append([]any{ftsOrExpr(text)}, kindArgs...)
	args = append(args, visibilityArgs...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT j.id, j.kind, j.summary, j.detail, j.occurred_at,
		       j.scope, j.user_id, j.session_id, j.sensitivity
		FROM journal_fts f
		JOIN journal j ON j.id = f.journal_id
		WHERE journal_fts MATCH ? AND COALESCE(j.rollup_id, '') != ''`+kindSQL+` AND `+visibilitySQL+`
		ORDER BY f.rank LIMIT ?`, args...)
	if err != nil {
		fallback, fallbackErr := s.likeRolledJournal(ctx, text, q, limit)
		return fallback, errors.Join(fmt.Errorf("journal archive FTS: %w", err), fallbackErr)
	}
	defer rows.Close()
	hits, scanErr := scanJournalHits(rows, limit, queryTerms(text), "journal_archive")
	if scanErr != nil {
		fallback, fallbackErr := s.likeRolledJournal(ctx, text, q, limit)
		return fallback, errors.Join(fmt.Errorf("scan journal archive FTS: %w", scanErr), fallbackErr)
	}
	if len(hits) == 0 {
		return s.likeRolledJournal(ctx, text, q, limit)
	}
	return hits, nil
}

func (s *Store) likeRolledJournal(ctx context.Context, text string, q Query, limit int) ([]rankedHit, error) {
	journalKinds := queryJournalKinds(q.Kinds)
	if len(q.Kinds) > 0 && len(journalKinds) == 0 {
		return nil, nil
	}
	like := "%" + strings.ReplaceAll(text, " ", "%") + "%"
	kindSQL, kindArgs := kindClause(journalKinds, "kind")
	visibilitySQL, visibilityArgs := journalVisibilityClause(q, "")
	args := append([]any{like, like}, kindArgs...)
	args = append(args, visibilityArgs...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, summary, detail, occurred_at, scope, user_id, session_id,
		       sensitivity
		FROM journal
		WHERE (summary LIKE ? OR detail LIKE ?) AND COALESCE(rollup_id, '') != ''`+kindSQL+` AND `+visibilitySQL+`
		ORDER BY occurred_at DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("journal archive LIKE: %w", err)
	}
	defer rows.Close()
	return scanJournalHits(rows, limit, queryTerms(text), "journal_archive")
}

func scanJournalHits(rows *sql.Rows, limit int, terms []string, source string) ([]rankedHit, error) {
	var out []rankedHit
	for rows.Next() {
		var id, kind, summary, detail, occurred, scope, userID, sessionID string
		var sensitivity MemorySensitivity
		if err := rows.Scan(&id, &kind, &summary, &detail, &occurred, &scope, &userID,
			&sessionID, &sensitivity); err != nil {
			return nil, err
		}
		out = append(out, rankedHit{
			hit: Hit{
				Source: source, ID: id, Kind: kind,
				Title: summary, Text: detail, OccurredAt: occurred,
				Scope: scope, UserID: userID, SessionID: sessionID,
				Sensitivity: sensitivity,
			},
			rank:      len(out),
			relevance: matchFraction(terms, summary+" "+detail),
		})
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// kindClause builds an " AND <col> IN (?,?...)" SQL fragment and its args for an
// optional journal-kind filter. Empty kinds yields an empty fragment.
func kindClause(kinds []string, col string) (string, []any) {
	if len(kinds) == 0 {
		return "", nil
	}
	ph := make([]string, len(kinds))
	args := make([]any, len(kinds))
	for i, k := range kinds {
		ph[i] = "?"
		args[i] = k
	}
	return " AND " + col + " IN (" + strings.Join(ph, ",") + ")", args
}

func rolledUpClause(includeRolledUp bool, col string) string {
	if includeRolledUp {
		return ""
	}
	return " AND COALESCE(" + col + ", '') = ''"
}

func queryJournalKinds(kinds []string) []string {
	allowed := map[string]bool{
		"outcome": true, "decision": true, "correction": true, "rollup": true, "fact": true,
	}
	seen := make(map[string]bool)
	var result []string
	for _, raw := range kinds {
		kind := strings.ToLower(strings.TrimSpace(raw))
		if !allowed[kind] || seen[kind] {
			continue
		}
		seen[kind] = true
		result = append(result, kind)
	}
	return result
}

func queryAllowsCommitments(kinds []string) bool {
	if len(kinds) == 0 {
		return true
	}
	for _, kind := range kinds {
		if strings.EqualFold(strings.TrimSpace(kind), "commitment") {
			return true
		}
	}
	return false
}

func journalVisibilityClause(q Query, prefix string) (string, []any) {
	scopes := q.Scopes
	if len(scopes) == 0 {
		scopes = []MemoryScope{MemoryScopeSession, MemoryScopeUser, MemoryScopeGlobal}
	}
	col := func(name string) string { return prefix + name }
	seen := make(map[MemoryScope]bool)
	var clauses []string
	var args []any
	for _, scope := range scopes {
		if seen[scope] {
			continue
		}
		seen[scope] = true
		switch scope {
		case MemoryScopeSession:
			if q.SessionID != "" {
				if q.UserID == "" {
					clauses = append(clauses, "("+col("scope")+" = 'session' AND "+col("session_id")+" = ? AND "+col("user_id")+" = '')")
					args = append(args, q.SessionID)
				} else {
					clauses = append(clauses, "("+col("scope")+" = 'session' AND "+col("session_id")+" = ? AND ("+col("user_id")+" = ? OR "+col("user_id")+" = ''))")
					args = append(args, q.SessionID, q.UserID)
				}
			}
		case MemoryScopeUser:
			if q.UserID != "" {
				clauses = append(clauses, "("+col("scope")+" = 'user' AND "+col("user_id")+" = ?)")
				args = append(args, q.UserID)
			}
		case MemoryScopeGlobal:
			clauses = append(clauses, "("+col("scope")+" = 'global')")
		}
	}
	if len(clauses) == 0 {
		return "0=1", nil
	}
	visibility := "(" + strings.Join(clauses, " OR ") + ")"
	if !q.IncludeSecret || strings.TrimSpace(q.UserID) == "" {
		visibility += " AND " + col("sensitivity") + " != 'secret'"
	}
	if !q.includePrivate || strings.TrimSpace(q.UserID) == "" {
		visibility += " AND " + col("sensitivity") + " != 'private'"
	}
	return visibility, args
}

func (s *Store) searchCommitments(ctx context.Context, ftsText string, q Query, limit int) ([]rankedHit, error) {
	visibilitySQL, visibilityArgs := journalVisibilityClause(q, "c.")
	args := append([]any{ftsOrExpr(ftsText)}, visibilityArgs...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, c.kind, c.title, c.body, c.scope, c.user_id, c.session_id,
		       c.sensitivity
		FROM commitments_fts f
		JOIN commitments c ON c.id = f.commitment_id
		WHERE commitments_fts MATCH ? AND `+visibilitySQL+`
		ORDER BY f.rank
		LIMIT ?`, args...)
	if err != nil {
		fallback, fallbackErr := s.likeCommitments(ctx, ftsText, q, limit)
		return fallback, errors.Join(fmt.Errorf("commitment FTS: %w", err), fallbackErr)
	}
	defer func() { _ = rows.Close() }()
	hits, scanErr := scanCommitmentHits(rows, limit, queryTerms(ftsText))
	if scanErr != nil {
		fallback, fallbackErr := s.likeCommitments(ctx, ftsText, q, limit)
		return fallback, errors.Join(fmt.Errorf("scan commitment FTS: %w", scanErr), fallbackErr)
	}
	if len(hits) == 0 {
		return s.likeCommitments(ctx, ftsText, q, limit)
	}
	return hits, nil
}

func (s *Store) likeCommitments(ctx context.Context, text string, q Query, limit int) ([]rankedHit, error) {
	like := "%" + strings.ReplaceAll(text, " ", "%") + "%"
	visibilitySQL, visibilityArgs := journalVisibilityClause(q, "")
	args := append([]any{like, like}, visibilityArgs...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, title, body, scope, user_id, session_id, sensitivity
		FROM commitments
		WHERE (title LIKE ? OR body LIKE ?) AND `+visibilitySQL+`
		ORDER BY updated_at DESC
		LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("commitment LIKE: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanCommitmentHits(rows, limit, queryTerms(text))
}

func scanCommitmentHits(rows *sql.Rows, limit int, terms []string) ([]rankedHit, error) {
	var out []rankedHit
	for rows.Next() {
		var id, kind, title, body, scope, userID, sessionID string
		var sensitivity MemorySensitivity
		if err := rows.Scan(&id, &kind, &title, &body, &scope, &userID, &sessionID,
			&sensitivity); err != nil {
			return nil, err
		}
		out = append(out, rankedHit{
			hit: Hit{
				Source: "commitment", ID: id, Kind: kind,
				Title: title, Text: body, Scope: scope, UserID: userID, SessionID: sessionID,
				Sensitivity: sensitivity,
			},
			rank:      len(out),
			relevance: matchFraction(terms, title+" "+body),
		})
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// recentJournal returns the newest journal entries when there is no query text.
func (s *Store) recentJournal(ctx context.Context, q Query, limit int) ([]Hit, error) {
	journalKinds := queryJournalKinds(q.Kinds)
	if len(q.Kinds) > 0 && len(journalKinds) == 0 {
		return nil, nil
	}
	kindSQL, kindArgs := kindClause(journalKinds, "kind")
	var whereParts []string
	if !q.IncludeRolledUp {
		whereParts = append(whereParts, "COALESCE(rollup_id, '') = ''")
	}
	if kindSQL != "" {
		whereParts = append(whereParts, strings.TrimPrefix(kindSQL, " AND "))
	}
	visibilitySQL, visibilityArgs := journalVisibilityClause(q, "")
	whereParts = append(whereParts, visibilitySQL)
	where := ""
	if len(whereParts) > 0 {
		where = " WHERE " + strings.Join(whereParts, " AND ")
	}
	args := append(append([]any{}, kindArgs...), visibilityArgs...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, summary, detail, occurred_at, scope, user_id, session_id,
		       sensitivity
		FROM journal`+where+`
		ORDER BY occurred_at DESC
		LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	ranked, err := scanJournalHits(rows, limit, nil, "journal")
	if err != nil {
		return nil, err
	}
	out := make([]Hit, 0, len(ranked))
	for i, rh := range ranked {
		// Recency-ordered: score by position so callers can treat it uniformly.
		rh.hit.Score = 1.0 / float64(i+1)
		out = append(out, rh.hit)
	}
	return out, nil
}

// ftsOrExpr turns a sanitized term list into an FTS5 OR expression of quoted
// phrases ("daimon p2-f" -> "\"daimon\" OR \"p2-f\""), so a row matching any term
// is retrieved. Quoting each term as a phrase neutralizes FTS5 operator
// characters that survive sanitization (notably the hyphen, which is otherwise
// the NOT/column syntax), avoiding the error path.
func ftsOrExpr(sanitized string) string {
	fields := strings.Fields(sanitized)
	if len(fields) == 0 {
		return sanitized
	}
	quoted := make([]string, len(fields))
	for i, f := range fields {
		quoted[i] = `"` + f + `"` // sanitize already stripped any embedded quote
	}
	return strings.Join(quoted, " OR ")
}

// sanitizeFTSQuery strips FTS5 operators and punctuation and drops bare boolean
// keywords, so arbitrary user text is a safe MATCH query. Quoting in ftsOrExpr
// makes single-character terms safe; retaining them is important for legitimate
// queries such as C, R, or a one-character CJK keyword.
func sanitizeFTSQuery(text string) string {
	if text == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune(' ')
		}
	}
	words := strings.Fields(b.String())
	clean := make([]string, 0, len(words))
	for _, w := range words {
		switch strings.ToUpper(w) {
		case "AND", "OR", "NOT", "NEAR":
			continue
		}
		clean = append(clean, w)
	}
	return strings.Join(clean, " ")
}

func queryTerms(sanitized string) []string {
	seen := make(map[string]bool)
	var terms []string
	for _, field := range strings.FieldsFunc(strings.ToLower(sanitized), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if !seen[field] {
			seen[field] = true
			terms = append(terms, field)
		}
	}
	return terms
}

func matchFraction(terms []string, text string) float64 {
	if len(terms) == 0 {
		return 0
	}
	textTerms := make(map[string]bool)
	for _, field := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		textTerms[field] = true
	}
	matches := 0
	for _, term := range terms {
		if textTerms[term] {
			matches++
		}
	}
	return float64(matches) / float64(len(terms))
}
