package world

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	// RecallTraceTTL bounds how long retrieval metadata remains available for
	// feedback validation and offline quality measurement.
	RecallTraceTTL = 30 * 24 * time.Hour

	// RecallRankingVersion identifies the deterministic planner/reranker whose
	// score explanation is captured by this schema.
	RecallRankingVersion = "memory-quality-v4"

	recallTraceTimeLayout          = "2006-01-02T15:04:05.000000000Z"
	defaultRecallTraceCleanupLimit = 500
)

// ErrRecallTraceNotFound hides whether a trace is absent, expired, or owned by
// another principal.
var ErrRecallTraceNotFound = errors.New("recall trace not found")

// RecallTraceSourceSummary deliberately omits RetrievalSourceTrace.Error: an
// upstream error may contain query or provider payload text. Only bounded
// numeric telemetry crosses the persistence boundary.
type RecallTraceSourceSummary struct {
	Candidates int   `json:"candidates"`
	LatencyMS  int64 `json:"latency_ms"`
}

// RecallTraceItemRecord is one content-free ranking explanation. ItemID is the
// stable World aggregate id, never its title, body, or memory content.
type RecallTraceItemRecord struct {
	Source         string               `json:"source"`
	ItemID         string               `json:"item_id"`
	OriginalRank   int                  `json:"original_rank"`
	SelectedRank   int                  `json:"selected_rank,omitempty"`
	DropReason     string               `json:"drop_reason,omitempty"`
	ScoreBreakdown RecallScoreBreakdown `json:"score_breakdown"`
}

// RecallTraceRecord is the durable, privacy-safe projection of RetrievalTrace.
// It intentionally has no query, title, text, content, or source-error field.
type RecallTraceRecord struct {
	ID             string                              `json:"id"`
	Owner          Owner                               `json:"owner"`
	DataUse        DataUse                             `json:"data_use"`
	Intent         RecallIntent                        `json:"intent"`
	QueryHash      string                              `json:"query_hash"`
	QueryBytes     int                                 `json:"query_bytes"`
	RankingVersion string                              `json:"ranking_version"`
	CandidateCount int                                 `json:"candidate_count"`
	SelectedCount  int                                 `json:"selected_count"`
	SourceSummary  map[string]RecallTraceSourceSummary `json:"source_summary"`
	Items          []RecallTraceItemRecord             `json:"items,omitempty"`
	CreatedAt      time.Time                           `json:"created_at"`
	ExpiresAt      time.Time                           `json:"expires_at"`
}

type RecallTraceStorageReport struct {
	Total    int64 `json:"total"`
	Expired  int64 `json:"expired"`
	Items    int64 `json:"items"`
	Feedback int64 `json:"feedback"`
}

// BuildRecallTraceRecord projects an in-memory retrieval trace into the only
// representation accepted by the durable store. The exact owner and data use
// come from ctx, never from caller-controlled Query owner fields.
func BuildRecallTraceRecord(
	ctx context.Context,
	trace RetrievalTrace,
	query Query,
	now time.Time,
) (RecallTraceRecord, error) {
	access, owner, err := recallTraceScopedAccess(ctx)
	if err != nil {
		return RecallTraceRecord{}, err
	}
	traceID := strings.TrimSpace(trace.TraceID)
	if traceID == "" {
		return RecallTraceRecord{}, fmt.Errorf("recall trace id is required")
	}
	intent := trace.Plan.Intent
	if intent == "" {
		intent = RecallGeneral
	}
	if !validRecallIntent(intent) {
		return RecallTraceRecord{}, fmt.Errorf("invalid recall intent %q", intent)
	}

	queryBytes := []byte(query.Text)
	digest := sha256.Sum256(queryBytes)
	createdAt := recallTraceNow(now)
	record := RecallTraceRecord{
		ID: traceID, Owner: owner, DataUse: access.Use, Intent: intent,
		QueryHash: hex.EncodeToString(digest[:]), QueryBytes: len(queryBytes),
		RankingVersion: RecallRankingVersion,
		CandidateCount: max(trace.TotalCandidates, len(trace.Rankings)),
		SourceSummary:  make(map[string]RecallTraceSourceSummary, len(trace.Sources)),
		Items:          make([]RecallTraceItemRecord, 0, len(trace.Rankings)),
		CreatedAt:      createdAt,
		ExpiresAt:      createdAt.Add(RecallTraceTTL),
	}
	for source, summary := range trace.Sources {
		source = strings.TrimSpace(source)
		if !validRecallTraceSummarySource(source) {
			return RecallTraceRecord{}, fmt.Errorf("invalid recall trace summary source %q", source)
		}
		if err := validateRecallTraceToken("source", source, false); err != nil {
			return RecallTraceRecord{}, err
		}
		record.SourceSummary[source] = RecallTraceSourceSummary{
			Candidates: max(summary.Candidates, 0),
			LatencyMS:  max(summary.LatencyMS, 0),
		}
	}
	seen := make(map[string]struct{}, len(trace.Rankings))
	for _, ranking := range trace.Rankings {
		item := RecallTraceItemRecord{
			Source: strings.TrimSpace(ranking.Source), ItemID: strings.TrimSpace(ranking.ID),
			OriginalRank: ranking.OriginalRank, SelectedRank: ranking.SelectedRank,
			DropReason: strings.TrimSpace(ranking.DropReason), ScoreBreakdown: ranking.ScoreBreakdown,
		}
		if err := validateRecallTraceItem(item); err != nil {
			return RecallTraceRecord{}, err
		}
		key := item.Source + "\x00" + item.ItemID
		if _, duplicate := seen[key]; duplicate {
			return RecallTraceRecord{}, fmt.Errorf("duplicate recall trace item %q/%q", item.Source, item.ItemID)
		}
		seen[key] = struct{}{}
		if item.SelectedRank > 0 {
			record.SelectedCount++
		}
		record.Items = append(record.Items, item)
	}
	return record, nil
}

// PersistRecallTrace builds and atomically saves the privacy-safe projection.
func (s *Store) PersistRecallTrace(
	ctx context.Context,
	trace RetrievalTrace,
	query Query,
	now time.Time,
) (RecallTraceRecord, error) {
	record, err := BuildRecallTraceRecord(ctx, trace, query, now)
	if err != nil {
		return RecallTraceRecord{}, err
	}
	if err := s.SaveRecallTrace(ctx, record); err != nil {
		return RecallTraceRecord{}, err
	}
	return record, nil
}

// SaveRecallTrace atomically writes a pre-built trace after re-authorizing its
// exact owner and data use against ctx. This prevents a record built for one
// principal from being replayed into another principal's partition.
func (s *Store) SaveRecallTrace(ctx context.Context, record RecallTraceRecord) error {
	if err := s.ensure(); err != nil {
		return err
	}
	access, owner, err := recallTraceScopedAccess(ctx)
	if err != nil {
		return err
	}
	recordOwner, err := record.Owner.Normalize()
	if err != nil {
		return fmt.Errorf("normalize recall trace owner: %w", err)
	}
	if recordOwner != owner || record.DataUse != access.Use {
		return fmt.Errorf("recall trace owner or data use does not match caller")
	}
	record.Owner = recordOwner
	record.ID = strings.TrimSpace(record.ID)
	record.QueryHash = strings.ToLower(strings.TrimSpace(record.QueryHash))
	record.RankingVersion = strings.TrimSpace(record.RankingVersion)
	if record.SourceSummary == nil {
		record.SourceSummary = map[string]RecallTraceSourceSummary{}
	}
	for i := range record.Items {
		record.Items[i].Source = strings.TrimSpace(record.Items[i].Source)
		record.Items[i].ItemID = strings.TrimSpace(record.Items[i].ItemID)
		record.Items[i].DropReason = strings.TrimSpace(record.Items[i].DropReason)
	}
	if err := validateRecallTraceRecord(record); err != nil {
		return err
	}
	sourceSummary, err := json.Marshal(record.SourceSummary)
	if err != nil {
		return fmt.Errorf("encode recall trace source summary: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin recall trace: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO recall_traces
			(id, scope, user_id, session_id, data_use, intent, query_hash,
			 query_bytes, ranking_version, candidate_count, selected_count,
			 source_summary_json, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		record.ID, record.Owner.Scope, record.Owner.UserID, record.Owner.SessionID,
		record.DataUse, record.Intent, record.QueryHash, record.QueryBytes,
		record.RankingVersion, record.CandidateCount, record.SelectedCount,
		string(sourceSummary), formatRecallTraceTime(record.CreatedAt),
		formatRecallTraceTime(record.ExpiresAt)); err != nil {
		return fmt.Errorf("insert recall trace %q: %w", record.ID, err)
	}
	for _, item := range record.Items {
		breakdown := item.ScoreBreakdown
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO recall_trace_items
				(trace_id, source, item_id, original_rank, selected_rank, drop_reason,
				 fusion_score, relevance_score, quality_score, planner_score,
				 feedback_score, diversity_penalty, final_score)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			record.ID, item.Source, item.ItemID, item.OriginalRank, item.SelectedRank,
			item.DropReason, breakdown.Fusion, breakdown.Relevance, breakdown.Quality,
			breakdown.Planner, breakdown.Feedback, breakdown.DiversityPenalty,
			breakdown.Final); err != nil {
			return fmt.Errorf("insert recall trace item %q/%q: %w", item.Source, item.ItemID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit recall trace %q: %w", record.ID, err)
	}
	committed = true
	return nil
}

// GetRecallTrace returns one unexpired trace owned by the exact calling
// principal. Cross-owner, expired, and unknown ids are deliberately
// indistinguishable.
func (s *Store) GetRecallTrace(ctx context.Context, traceID string, now time.Time) (RecallTraceRecord, error) {
	if err := s.ensure(); err != nil {
		return RecallTraceRecord{}, err
	}
	_, owner, err := recallTraceScopedAccess(ctx)
	if err != nil {
		return RecallTraceRecord{}, err
	}
	traceID = strings.TrimSpace(traceID)
	if traceID == "" {
		return RecallTraceRecord{}, fmt.Errorf("recall trace id is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RecallTraceRecord{}, fmt.Errorf("begin recall trace read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	record := RecallTraceRecord{ID: traceID, Owner: owner}
	var sourceSummary, createdAt, expiresAt string
	err = tx.QueryRowContext(ctx, `
		SELECT data_use, intent, query_hash, query_bytes, ranking_version,
		       candidate_count, selected_count, source_summary_json, created_at, expires_at
		FROM recall_traces
		WHERE id = ? AND scope = ? AND user_id = ? AND session_id = ?
		  AND expires_at > ?`, traceID, owner.Scope, owner.UserID, owner.SessionID,
		formatRecallTraceTime(recallTraceNow(now))).Scan(
		&record.DataUse, &record.Intent, &record.QueryHash, &record.QueryBytes,
		&record.RankingVersion, &record.CandidateCount, &record.SelectedCount,
		&sourceSummary, &createdAt, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return RecallTraceRecord{}, fmt.Errorf("%w: %s", ErrRecallTraceNotFound, traceID)
	}
	if err != nil {
		return RecallTraceRecord{}, fmt.Errorf("read recall trace %q: %w", traceID, err)
	}
	if err := json.Unmarshal([]byte(sourceSummary), &record.SourceSummary); err != nil {
		return RecallTraceRecord{}, fmt.Errorf("decode recall trace source summary: %w", err)
	}
	record.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return RecallTraceRecord{}, fmt.Errorf("decode recall trace creation time: %w", err)
	}
	record.ExpiresAt, err = time.Parse(time.RFC3339Nano, expiresAt)
	if err != nil {
		return RecallTraceRecord{}, fmt.Errorf("decode recall trace expiry: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT source, item_id, original_rank, selected_rank, drop_reason,
		       fusion_score, relevance_score, quality_score, planner_score,
		       feedback_score, diversity_penalty, final_score
		FROM recall_trace_items WHERE trace_id = ?
		ORDER BY original_rank, source, item_id`, traceID)
	if err != nil {
		return RecallTraceRecord{}, fmt.Errorf("read recall trace items: %w", err)
	}
	for rows.Next() {
		var item RecallTraceItemRecord
		if err := rows.Scan(&item.Source, &item.ItemID, &item.OriginalRank,
			&item.SelectedRank, &item.DropReason, &item.ScoreBreakdown.Fusion,
			&item.ScoreBreakdown.Relevance, &item.ScoreBreakdown.Quality,
			&item.ScoreBreakdown.Planner, &item.ScoreBreakdown.Feedback,
			&item.ScoreBreakdown.DiversityPenalty, &item.ScoreBreakdown.Final); err != nil {
			return RecallTraceRecord{}, fmt.Errorf("scan recall trace item: %w", err)
		}
		record.Items = append(record.Items, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return RecallTraceRecord{}, fmt.Errorf("iterate recall trace items: %w", err)
	}
	if err := rows.Close(); err != nil {
		return RecallTraceRecord{}, fmt.Errorf("close recall trace items: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return RecallTraceRecord{}, fmt.Errorf("commit recall trace read: %w", err)
	}
	return record, nil
}

// RecallTraceContainsMemory verifies that memoryID was a ranked candidate in
// an unexpired trace owned by the caller. It does not accept journal or
// commitment items that happen to share the same id.
func (s *Store) RecallTraceContainsMemory(
	ctx context.Context,
	traceID string,
	memoryID string,
	now time.Time,
) (bool, error) {
	if err := s.ensure(); err != nil {
		return false, err
	}
	_, owner, err := recallTraceScopedAccess(ctx)
	if err != nil {
		return false, err
	}
	traceID, memoryID = strings.TrimSpace(traceID), strings.TrimSpace(memoryID)
	if traceID == "" || memoryID == "" {
		return false, fmt.Errorf("recall trace id and memory id are required")
	}
	var present bool
	err = s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM recall_trace_items i
			WHERE i.trace_id = t.id AND i.source = 'memory' AND i.item_id = ?
		)
		FROM recall_traces t
		WHERE t.id = ? AND t.scope = ? AND t.user_id = ? AND t.session_id = ?
		  AND t.expires_at > ?`, memoryID, traceID, owner.Scope, owner.UserID,
		owner.SessionID, formatRecallTraceTime(recallTraceNow(now))).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("%w: %s", ErrRecallTraceNotFound, traceID)
	}
	if err != nil {
		return false, fmt.Errorf("validate recall trace memory: %w", err)
	}
	return present, nil
}

// HasExpiredRecallTraces reports whether lifecycle maintenance has trace work
// even when no canonical World aggregate changed.
func (s *Store) HasExpiredRecallTraces(ctx context.Context, now time.Time) (bool, error) {
	if err := s.ensure(); err != nil {
		return false, err
	}
	if err := requireRecallTraceMaintenance(ctx); err != nil {
		return false, err
	}
	var backlog bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM recall_traces WHERE expires_at <= ? LIMIT 1)`,
		formatRecallTraceTime(recallTraceNow(now))).Scan(&backlog)
	if err != nil {
		return false, fmt.Errorf("check expired recall traces: %w", err)
	}
	return backlog, nil
}

func (s *Store) RecallTraceStorageReport(ctx context.Context, now time.Time) (RecallTraceStorageReport, error) {
	if err := s.ensure(); err != nil {
		return RecallTraceStorageReport{}, err
	}
	if err := requireRecallTraceMaintenance(ctx); err != nil {
		return RecallTraceStorageReport{}, err
	}
	var report RecallTraceStorageReport
	err := s.db.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM recall_traces),
			(SELECT COUNT(*) FROM recall_traces WHERE expires_at <= ?),
			(SELECT COUNT(*) FROM recall_trace_items),
			(SELECT COUNT(*) FROM memory_feedback f
			 JOIN recall_traces t ON t.id = f.trace_id)`,
		formatRecallTraceTime(recallTraceNow(now))).Scan(
		&report.Total, &report.Expired, &report.Items, &report.Feedback)
	if err != nil {
		return RecallTraceStorageReport{}, fmt.Errorf("read recall trace storage report: %w", err)
	}
	return report, nil
}

// CleanupExpiredRecallTraces removes one bounded expiry batch. Feedback detail
// rows share the trace retention window; durable aggregate ranking signals in
// memory_access_stats remain available. Trace items cascade with their parent.
func (s *Store) CleanupExpiredRecallTraces(ctx context.Context, now time.Time, limits ...int) (int64, error) {
	if err := s.ensure(); err != nil {
		return 0, err
	}
	if err := requireRecallTraceMaintenance(ctx); err != nil {
		return 0, err
	}
	limit := defaultRecallTraceCleanupLimit
	if len(limits) > 0 && limits[0] > 0 {
		limit = limits[0]
	}
	expiresAt := formatRecallTraceTime(recallTraceNow(now))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin recall trace cleanup: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM memory_feedback WHERE trace_id IN (
			SELECT id FROM recall_traces WHERE expires_at <= ?
			ORDER BY expires_at, id LIMIT ?
		)`, expiresAt, limit); err != nil {
		return 0, fmt.Errorf("cleanup expired recall feedback: %w", err)
	}
	result, err := tx.ExecContext(ctx, `
		DELETE FROM recall_traces WHERE id IN (
			SELECT id FROM recall_traces WHERE expires_at <= ?
			ORDER BY expires_at, id LIMIT ?
		)`, expiresAt, limit)
	if err != nil {
		return 0, fmt.Errorf("cleanup expired recall traces: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count expired recall traces: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit recall trace cleanup: %w", err)
	}
	committed = true
	return deleted, nil
}

func requireRecallTraceMaintenance(ctx context.Context) error {
	access := DataAccessFromContext(ctx, UseMaintenance)
	if access.Use != UseMaintenance || !access.AllOwners {
		return fmt.Errorf("recall trace maintenance requires all-owner maintenance access")
	}
	return nil
}

func recallTraceScopedAccess(ctx context.Context) (DataAccess, Owner, error) {
	access := DataAccessFromContext(ctx, UseToolSearch)
	if access.AllOwners || access.Use == UseMaintenance {
		return DataAccess{}, Owner{}, fmt.Errorf("recall trace access requires one exact principal owner")
	}
	if !validRecallTraceDataUse(access.Use) {
		return DataAccess{}, Owner{}, fmt.Errorf("invalid recall trace data use %q", access.Use)
	}
	owner, err := (Owner{
		UserID: access.Principal.UserID, SessionID: access.Principal.SessionID,
	}).Normalize()
	if err != nil {
		return DataAccess{}, Owner{}, fmt.Errorf("normalize recall trace principal: %w", err)
	}
	return access, owner, nil
}

func validateRecallTraceRecord(record RecallTraceRecord) error {
	record.ID = strings.TrimSpace(record.ID)
	if err := validateRecallTraceIdentifier("id", record.ID); err != nil {
		return err
	}
	if !validRecallTraceDataUse(record.DataUse) {
		return fmt.Errorf("invalid recall trace data use %q", record.DataUse)
	}
	if !validRecallIntent(record.Intent) {
		return fmt.Errorf("invalid recall intent %q", record.Intent)
	}
	decodedHash, err := hex.DecodeString(record.QueryHash)
	if err != nil || len(decodedHash) != sha256.Size {
		return fmt.Errorf("recall trace query hash must be a SHA-256 digest")
	}
	if record.QueryBytes < 0 || record.CandidateCount < len(record.Items) || record.SelectedCount < 0 ||
		record.SelectedCount > record.CandidateCount {
		return fmt.Errorf("invalid recall trace counts")
	}
	if record.RankingVersion != RecallRankingVersion {
		return fmt.Errorf("invalid recall trace ranking version %q", record.RankingVersion)
	}
	if record.CreatedAt.IsZero() || record.ExpiresAt.IsZero() ||
		record.ExpiresAt.Sub(record.CreatedAt) != RecallTraceTTL {
		return fmt.Errorf("recall trace expiry must equal the %s retention window", RecallTraceTTL)
	}
	if record.CreatedAt.After(recallTraceNow(time.Time{})) {
		return fmt.Errorf("recall trace creation time must not be in the future")
	}
	selected := 0
	seen := make(map[string]struct{}, len(record.Items))
	originalRanks := make(map[int]struct{}, len(record.Items))
	selectedRanks := make(map[int]struct{}, record.SelectedCount)
	for _, item := range record.Items {
		if err := validateRecallTraceItem(item); err != nil {
			return err
		}
		key := item.Source + "\x00" + item.ItemID
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("duplicate recall trace item %q/%q", item.Source, item.ItemID)
		}
		seen[key] = struct{}{}
		if item.OriginalRank > record.CandidateCount {
			return fmt.Errorf("recall trace original rank exceeds candidate count")
		}
		if _, duplicate := originalRanks[item.OriginalRank]; duplicate {
			return fmt.Errorf("duplicate recall trace original rank %d", item.OriginalRank)
		}
		originalRanks[item.OriginalRank] = struct{}{}
		if item.SelectedRank > 0 {
			if item.SelectedRank > record.SelectedCount {
				return fmt.Errorf("recall trace selected rank exceeds selected count")
			}
			if _, duplicate := selectedRanks[item.SelectedRank]; duplicate {
				return fmt.Errorf("duplicate recall trace selected rank %d", item.SelectedRank)
			}
			selectedRanks[item.SelectedRank] = struct{}{}
			selected++
		}
	}
	if selected != record.SelectedCount {
		return fmt.Errorf("recall trace selected_count=%d does not match items=%d", record.SelectedCount, selected)
	}
	for source, summary := range record.SourceSummary {
		if !validRecallTraceSummarySource(source) {
			return fmt.Errorf("invalid recall trace summary source %q", source)
		}
		if err := validateRecallTraceToken("source", source, false); err != nil {
			return err
		}
		if summary.Candidates < 0 || summary.LatencyMS < 0 {
			return fmt.Errorf("negative recall source summary for %q", source)
		}
	}
	return nil
}

func validateRecallTraceItem(item RecallTraceItemRecord) error {
	if !validRecallTraceItemSource(item.Source) {
		return fmt.Errorf("invalid recall trace item source %q", item.Source)
	}
	if err := validateRecallTraceToken("source", item.Source, false); err != nil {
		return err
	}
	if err := validateRecallTraceIdentifier("item id", item.ItemID); err != nil {
		return err
	}
	if item.OriginalRank < 1 || item.SelectedRank < 0 {
		return fmt.Errorf("invalid recall trace ranks for %q/%q", item.Source, item.ItemID)
	}
	if item.SelectedRank > 0 && item.DropReason != "" {
		return fmt.Errorf("selected recall trace item %q/%q has a drop reason", item.Source, item.ItemID)
	}
	if !validRecallTraceDropReason(item.DropReason) {
		return fmt.Errorf("invalid recall trace drop reason %q", item.DropReason)
	}
	values := []float64{
		item.ScoreBreakdown.Fusion, item.ScoreBreakdown.Relevance,
		item.ScoreBreakdown.Quality, item.ScoreBreakdown.Planner,
		item.ScoreBreakdown.Feedback, item.ScoreBreakdown.DiversityPenalty,
		item.ScoreBreakdown.Final,
	}
	for _, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return fmt.Errorf("non-finite recall trace score for %q/%q", item.Source, item.ItemID)
		}
	}
	return nil
}

func validateRecallTraceIdentifier(name, value string) error {
	if value == "" || len(value) > 128 {
		return fmt.Errorf("invalid recall trace %s", name)
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '_' || char == '-' ||
			char == '.' || char == ':' {
			continue
		}
		return fmt.Errorf("invalid recall trace %s", name)
	}
	return nil
}

func validateRecallTraceToken(name, value string, allowEmpty bool) error {
	if value == "" && allowEmpty {
		return nil
	}
	if value == "" || len(value) > 64 {
		return fmt.Errorf("invalid recall trace %s %q", name, value)
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') ||
			char == '_' || char == '-' || char == '.' || char == ':' {
			continue
		}
		return fmt.Errorf("invalid recall trace %s %q", name, value)
	}
	return nil
}

func validRecallIntent(intent RecallIntent) bool {
	switch intent {
	case RecallGeneral, RecallPreference, RecallProcedure, RecallCommitment,
		RecallHistory, RecallCorrection:
		return true
	default:
		return false
	}
}

func validRecallTraceSummarySource(source string) bool {
	switch source {
	case "journal_recent", "journal_lexical", "commitment_lexical", "memory_lexical",
		"journal_archive", "query_embedding", "journal_semantic", "memory_semantic":
		return true
	default:
		return false
	}
}

func validRecallTraceItemSource(source string) bool {
	switch source {
	case "journal", "journal_archive", "commitment", "memory":
		return true
	default:
		return false
	}
}

func validRecallTraceDropReason(reason string) bool {
	switch reason {
	case "", "source_quota", "kind_quota", "limit_or_diversity":
		return true
	default:
		return false
	}
}

func validRecallTraceDataUse(use DataUse) bool {
	switch use {
	case UsePromptInjection, UseToolSearch, UseEmbedding, UseRemoteLLM,
		UseLocalLLM, UseTelemetry, UseTraining, UseExport:
		return true
	default:
		return false
	}
}

func recallTraceNow(now time.Time) time.Time {
	if now.IsZero() {
		now = time.Now()
	}
	return now.UTC()
}

func formatRecallTraceTime(value time.Time) string {
	return value.UTC().Format(recallTraceTimeLayout)
}
