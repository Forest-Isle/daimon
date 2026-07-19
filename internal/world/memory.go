package world

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

type MemoryKind string

const (
	MemorySemantic         MemoryKind = "semantic"
	MemoryEpisodic         MemoryKind = "episodic"
	MemoryProcedural       MemoryKind = "procedural"
	MemoryProfile          MemoryKind = "profile"
	MemoryAutobiographical MemoryKind = "autobiographical"
)

type MemoryScope string

const (
	MemoryScopeSession MemoryScope = "session"
	MemoryScopeUser    MemoryScope = "user"
	MemoryScopeGlobal  MemoryScope = "global"
)

type MemoryStatus string

const (
	MemoryActive     MemoryStatus = "active"
	MemorySuperseded MemoryStatus = "superseded"
	MemoryForgotten  MemoryStatus = "forgotten"
)

type MemorySensitivity string

const (
	MemoryPublic  MemorySensitivity = "public"
	MemoryPrivate MemorySensitivity = "private"
	MemorySecret  MemorySensitivity = "secret"
)

// MemoryRecord is the canonical mutable long-term memory entity. Journal rows
// remain append-only episode/audit events; commitments and identity retain their
// own typed aggregates behind the same World boundary.
type MemoryRecord struct {
	ID                 string            `json:"id,omitempty"`
	Kind               MemoryKind        `json:"kind,omitempty"`
	Scope              MemoryScope       `json:"scope,omitempty"`
	UserID             string            `json:"user_id,omitempty"`
	SessionID          string            `json:"session_id,omitempty"`
	Title              string            `json:"title,omitempty"`
	Content            string            `json:"content"`
	Status             MemoryStatus      `json:"status,omitempty"`
	Sensitivity        MemorySensitivity `json:"sensitivity,omitempty"`
	Importance         int               `json:"importance,omitempty"`
	Confidence         float64           `json:"confidence,omitempty"`
	Source             string            `json:"source,omitempty"`
	SourceEpisode      string            `json:"source_episode,omitempty"`
	ValidFrom          string            `json:"valid_from,omitempty"`
	ValidTo            string            `json:"valid_to,omitempty"`
	SupersedesID       string            `json:"supersedes_id,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
	EmbeddingModel     string            `json:"embedding_model,omitempty"`
	EmbeddingDimension int               `json:"embedding_dimension,omitempty"`
	CreatedAt          string            `json:"created_at,omitempty"`
	UpdatedAt          string            `json:"updated_at,omitempty"`

	contentHash string
	embedding   []byte
}

type MemoryQuery struct {
	Kinds             []MemoryKind
	Scopes            []MemoryScope
	UserID            string
	SessionID         string
	Statuses          []MemoryStatus
	IncludeHistorical bool
	IncludeSecret     bool
	AllOwners         bool
	Limit             int
}

type MemoryOwner struct {
	UserID    string
	SessionID string
}

type memoryOwnerContextKey struct{}

func WithMemoryOwner(ctx context.Context, owner MemoryOwner) context.Context {
	return context.WithValue(ctx, memoryOwnerContextKey{}, owner)
}

func MemoryOwnerFromContext(ctx context.Context) MemoryOwner {
	owner, _ := ctx.Value(memoryOwnerContextKey{}).(MemoryOwner)
	return owner
}

// NormalizeMemoryRecord applies canonical defaults and validates one memory
// without persisting it. Callers that stage a mutation use this to reject an
// invalid write before it can poison the enclosing Outcome transaction.
func NormalizeMemoryRecord(record MemoryRecord) (MemoryRecord, error) {
	record.ID = strings.TrimSpace(record.ID)
	record.Title = compactLine(record.Title)
	record.Content = strings.TrimSpace(record.Content)
	record.UserID = strings.TrimSpace(record.UserID)
	record.SessionID = strings.TrimSpace(record.SessionID)
	record.Source = compactLine(record.Source)
	record.SourceEpisode = strings.TrimSpace(record.SourceEpisode)
	record.SupersedesID = strings.TrimSpace(record.SupersedesID)
	if record.Content == "" {
		return MemoryRecord{}, fmt.Errorf("memory content is required")
	}
	if record.ID == "" {
		record.ID = "memory_" + uuid.NewString()
	}
	if record.Kind == "" {
		record.Kind = MemorySemantic
	}
	switch record.Kind {
	case MemorySemantic, MemoryEpisodic, MemoryProcedural, MemoryProfile, MemoryAutobiographical:
	default:
		return MemoryRecord{}, fmt.Errorf("invalid memory kind %q", record.Kind)
	}
	if record.Scope == "" {
		record.Scope = MemoryScopeUser
	}
	switch record.Scope {
	case MemoryScopeSession:
		if record.SessionID == "" {
			return MemoryRecord{}, fmt.Errorf("session-scoped memory requires session_id")
		}
	case MemoryScopeUser:
		record.SessionID = ""
	case MemoryScopeGlobal:
		record.UserID = ""
		record.SessionID = ""
	default:
		return MemoryRecord{}, fmt.Errorf("invalid memory scope %q", record.Scope)
	}
	if record.Status == "" {
		record.Status = MemoryActive
	}
	switch record.Status {
	case MemoryActive, MemorySuperseded, MemoryForgotten:
	default:
		return MemoryRecord{}, fmt.Errorf("invalid memory status %q", record.Status)
	}
	if record.Status != MemoryActive && record.ValidTo == "" {
		record.ValidTo = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if record.Status == MemoryActive && record.ValidTo != "" {
		return MemoryRecord{}, fmt.Errorf("active memory cannot have valid_to")
	}
	if record.Sensitivity == "" {
		record.Sensitivity = MemoryPublic
	}
	switch record.Sensitivity {
	case MemoryPublic, MemoryPrivate, MemorySecret:
	default:
		return MemoryRecord{}, fmt.Errorf("invalid memory sensitivity %q", record.Sensitivity)
	}
	if record.Importance == 0 {
		record.Importance = 5
	}
	if record.Importance < 0 || record.Importance > 10 {
		return MemoryRecord{}, fmt.Errorf("memory importance must be between 0 and 10")
	}
	if record.Confidence == 0 {
		record.Confidence = 1
	}
	if record.Confidence < 0 || record.Confidence > 1 {
		return MemoryRecord{}, fmt.Errorf("memory confidence must be between 0 and 1")
	}
	if record.ValidFrom == "" {
		record.ValidFrom = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if record.CreatedAt == "" {
		record.CreatedAt = record.ValidFrom
	}
	if record.UpdatedAt == "" {
		record.UpdatedAt = record.CreatedAt
	}
	record.contentHash = memoryContentHash(record.Title, record.Content)
	return record, nil
}

func memoryContentHash(title, content string) string {
	sum := sha256.Sum256([]byte(compactLine(title) + "\x00" + strings.TrimSpace(content)))
	return hex.EncodeToString(sum[:])
}

// Remember inserts one active canonical memory. Exact active duplicates in the
// same owner/scope are idempotent and return the existing id with created=false.
func (s *Store) Remember(ctx context.Context, record MemoryRecord) (id string, created bool, err error) {
	if err := s.ensure(); err != nil {
		return "", false, err
	}
	record, err = NormalizeMemoryRecord(record)
	if err != nil {
		return "", false, err
	}
	return rememberMemory(ctx, s.db, record)
}

// FindExactActiveMemoryID returns the active record with identical canonical
// kind/scope/owner/title/content. It is the read-only counterpart to Remember's
// idempotency check and lets buffered tools return the durable id up front.
func (s *Store) FindExactActiveMemoryID(ctx context.Context, record MemoryRecord) (string, bool, error) {
	if err := s.ensure(); err != nil {
		return "", false, err
	}
	record, err := NormalizeMemoryRecord(record)
	if err != nil {
		return "", false, err
	}
	var id string
	err = s.db.QueryRowContext(ctx, `
		SELECT id FROM memories
		WHERE kind = ? AND scope = ? AND user_id = ? AND session_id = ?
		  AND title = ? AND content = ? AND status = 'active'
		LIMIT 1`, record.Kind, record.Scope, record.UserID, record.SessionID,
		record.Title, record.Content).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("find exact active memory: %w", err)
	}
	return id, true, nil
}

func rememberMemory(ctx context.Context, exec sqlExecer, record MemoryRecord) (string, bool, error) {
	record, err := NormalizeMemoryRecord(record)
	if err != nil {
		return "", false, err
	}
	metadata, err := json.Marshal(record.Metadata)
	if err != nil {
		return "", false, fmt.Errorf("encode memory metadata: %w", err)
	}
	if string(metadata) == "null" {
		metadata = []byte("{}")
	}
	// Migration 045 could not compute SHA-256 inside portable SQLite, so facts
	// carried over from the journal have a deterministic migration hash. Compare
	// canonical content as well to keep exact deduplication correct across that
	// boundary and across future hash-format changes.
	var existing string
	var existingSensitivity MemorySensitivity
	var existingImportance int
	var existingConfidence float64
	err = queryRowContext(ctx, exec, `
		SELECT id, sensitivity, importance, confidence FROM memories
		WHERE kind = ? AND scope = ? AND user_id = ? AND session_id = ?
		  AND title = ? AND content = ? AND status = 'active'
		LIMIT 1`, record.Kind, record.Scope, record.UserID, record.SessionID,
		record.Title, record.Content).Scan(
		&existing, &existingSensitivity, &existingImportance, &existingConfidence)
	if err == nil {
		if err := mergeDuplicateMemoryPolicy(ctx, exec, existing, existingSensitivity,
			existingImportance, existingConfidence, record); err != nil {
			return "", false, err
		}
		return existing, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, fmt.Errorf("find exact duplicate memory: %w", err)
	}
	res, err := exec.ExecContext(ctx, `
		INSERT OR IGNORE INTO memories
			(id, kind, scope, user_id, session_id, title, content, content_hash,
			 status, sensitivity, importance, confidence, source, source_episode,
			 valid_from, valid_to, supersedes_id, metadata_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		record.ID, record.Kind, record.Scope, record.UserID, record.SessionID,
		record.Title, record.Content, record.contentHash, record.Status,
		record.Sensitivity, record.Importance, record.Confidence, record.Source,
		record.SourceEpisode, record.ValidFrom, nullableMemoryTime(record.ValidTo), record.SupersedesID,
		string(metadata), record.CreatedAt, record.UpdatedAt)
	if err != nil {
		return "", false, fmt.Errorf("remember memory: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return "", false, fmt.Errorf("remember memory rows affected: %w", err)
	}
	if affected > 0 {
		return record.ID, true, nil
	}
	err = queryRowContext(ctx, exec, `
		SELECT id, sensitivity, importance, confidence FROM memories
		WHERE kind = ? AND scope = ? AND user_id = ? AND session_id = ?
		  AND title = ? AND content = ? AND content_hash = ? AND status = 'active'
		LIMIT 1`, record.Kind, record.Scope, record.UserID, record.SessionID,
		record.Title, record.Content, record.contentHash).Scan(
		&existing, &existingSensitivity, &existingImportance, &existingConfidence)
	if err == nil {
		if err := mergeDuplicateMemoryPolicy(ctx, exec, existing, existingSensitivity,
			existingImportance, existingConfidence, record); err != nil {
			return "", false, err
		}
		return existing, false, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, fmt.Errorf("memory id %q already exists with different content", record.ID)
	}
	return "", false, fmt.Errorf("find duplicate memory: %w", err)
}

// mergeDuplicateMemoryPolicy makes exact deduplication conservative: a later
// duplicate may tighten sensitivity or add stronger ranking evidence, but it
// can never declassify or weaken the canonical active row.
func mergeDuplicateMemoryPolicy(
	ctx context.Context,
	exec sqlExecer,
	id string,
	currentSensitivity MemorySensitivity,
	currentImportance int,
	currentConfidence float64,
	candidate MemoryRecord,
) error {
	sensitivity := stricterMemorySensitivity(currentSensitivity, candidate.Sensitivity)
	importance := max(currentImportance, candidate.Importance)
	confidence := max(currentConfidence, candidate.Confidence)
	if sensitivity == currentSensitivity && importance == currentImportance && confidence == currentConfidence {
		return nil
	}
	if _, err := exec.ExecContext(ctx, `
		UPDATE memories
		SET sensitivity = ?, importance = ?, confidence = ?, updated_at = datetime('now')
		WHERE id = ? AND status = 'active'`, sensitivity, importance, confidence, id); err != nil {
		return fmt.Errorf("merge duplicate memory policy: %w", err)
	}
	return nil
}

func stricterMemorySensitivity(a, b MemorySensitivity) MemorySensitivity {
	rank := func(value MemorySensitivity) int {
		switch value {
		case MemorySecret:
			return 3
		case MemoryPrivate:
			return 2
		default:
			return 1
		}
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

// upsertMemoryByID is reserved for stable system memories such as the sleep
// digest. User/model writes use remember/supersede so history remains explicit.
func upsertMemoryByID(ctx context.Context, exec sqlExecer, record MemoryRecord) error {
	record, err := NormalizeMemoryRecord(record)
	if err != nil {
		return err
	}
	metadata, err := json.Marshal(record.Metadata)
	if err != nil {
		return fmt.Errorf("encode memory metadata: %w", err)
	}
	if string(metadata) == "null" {
		metadata = []byte("{}")
	}
	res, err := exec.ExecContext(ctx, `
		UPDATE memories SET
			kind = ?, scope = ?, user_id = ?, session_id = ?, title = ?, content = ?,
			content_hash = ?, status = 'active', sensitivity = ?, importance = ?,
			confidence = ?, source = ?, source_episode = ?, valid_from = ?, valid_to = NULL,
			supersedes_id = ?, metadata_json = ?, embedding = NULL,
			embedding_model = '', embedding_dimension = 0, updated_at = ?
		WHERE id = ?`,
		record.Kind, record.Scope, record.UserID, record.SessionID, record.Title,
		record.Content, record.contentHash, record.Sensitivity, record.Importance,
		record.Confidence, record.Source, record.SourceEpisode, record.ValidFrom,
		record.SupersedesID, string(metadata), record.UpdatedAt, record.ID)
	if err != nil {
		return fmt.Errorf("update stable memory %q: %w", record.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update stable memory rows affected: %w", err)
	}
	if affected > 0 {
		return nil
	}
	_, _, err = rememberMemory(ctx, exec, record)
	return err
}

func nullableMemoryTime(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

// ForgetMemory soft-invalidates an active memory. Repeating the operation is
// idempotent; includeHistorical queries keep the full record recoverable.
func (s *Store) ForgetMemory(ctx context.Context, id string) error {
	if err := s.ensure(); err != nil {
		return err
	}
	owner := MemoryOwnerFromContext(ctx)
	if owner.UserID != "" || owner.SessionID != "" {
		if err := memoryVisibleToOwner(ctx, s.db, id, OutcomeMeta{UserID: owner.UserID, SessionID: owner.SessionID}); err != nil {
			return err
		}
	}
	return forgetMemory(ctx, s.db, id, MemoryForgotten)
}

func forgetMemory(ctx context.Context, exec sqlExecer, id string, status MemoryStatus) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("memory id is required")
	}
	res, err := exec.ExecContext(ctx, `
		UPDATE memories
		SET status = ?, valid_to = COALESCE(valid_to, datetime('now')), updated_at = datetime('now')
		WHERE id = ? AND status = 'active'`, status, id)
	if err != nil {
		return fmt.Errorf("forget memory %q: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err == nil && affected > 0 {
		return nil
	}
	var n int
	if scanErr := queryRowContext(ctx, exec, `SELECT COUNT(1) FROM memories WHERE id = ?`, id).Scan(&n); scanErr != nil {
		return fmt.Errorf("check memory %q: %w", id, scanErr)
	}
	if n == 0 {
		return fmt.Errorf("memory %q not found", id)
	}
	return nil
}

func (s *Store) SupersedeMemory(ctx context.Context, oldID string, replacement MemoryRecord) (string, bool, error) {
	if err := s.ensure(); err != nil {
		return "", false, err
	}
	owner := MemoryOwnerFromContext(ctx)
	if owner.UserID != "" || owner.SessionID != "" {
		if err := memoryVisibleToOwner(ctx, s.db, oldID, OutcomeMeta{UserID: owner.UserID, SessionID: owner.SessionID}); err != nil {
			return "", false, err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, fmt.Errorf("begin supersede memory: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	id, created, err := supersedeMemory(ctx, tx, oldID, replacement)
	if err != nil {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, fmt.Errorf("commit supersede memory: %w", err)
	}
	committed = true
	return id, created, nil
}

// PutSystemMemory updates a stable, system-owned memory id in place. It is for
// derived singleton state such as the sleep digest; user/model writes must use
// Remember or SupersedeMemory so their history remains explicit.
func (s *Store) PutSystemMemory(ctx context.Context, record MemoryRecord) error {
	if err := s.ensure(); err != nil {
		return err
	}
	if strings.TrimSpace(record.ID) == "" {
		return fmt.Errorf("system memory id is required")
	}
	return upsertMemoryByID(ctx, s.db, record)
}

// ReconcileMemories atomically soft-supersedes a stale memory in favor of an
// already-existing canonical memory and appends a correction audit event. It
// refuses cross-owner reconciliation so a sleep pass cannot collapse two
// users' or sessions' independent facts.
func (s *Store) ReconcileMemories(ctx context.Context, staleID, canonicalID, reason string) error {
	if err := s.ensure(); err != nil {
		return err
	}
	staleID, canonicalID = strings.TrimSpace(staleID), strings.TrimSpace(canonicalID)
	if staleID == "" || canonicalID == "" || staleID == canonicalID {
		return fmt.Errorf("distinct stale and canonical memory ids are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin memory reconciliation: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	stale, err := memoryOwnerByID(ctx, tx, staleID)
	if err != nil {
		return fmt.Errorf("read stale memory: %w", err)
	}
	canonical, err := memoryOwnerByID(ctx, tx, canonicalID)
	if err != nil {
		return fmt.Errorf("read canonical memory: %w", err)
	}
	if stale.Status != MemoryActive || canonical.Status != MemoryActive {
		return fmt.Errorf("memory reconciliation requires two active records")
	}
	if !sameMemoryOwner(stale, canonical) {
		return fmt.Errorf("cannot reconcile memories across owner scopes")
	}
	if err := forgetMemory(ctx, tx, staleID, MemorySuperseded); err != nil {
		return err
	}
	detail := "superseded content: " + compactLine(stale.Content)
	if reason = compactLine(reason); reason != "" {
		detail += " | reason: " + reason
	}
	if err := appendJournal(ctx, tx, JournalEntry{
		Kind: "correction", Summary: fmt.Sprintf("Memory %s superseded by %s", staleID, canonicalID),
		Detail: detail, Scope: string(stale.Scope), UserID: stale.UserID, SessionID: stale.SessionID,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit memory reconciliation: %w", err)
	}
	committed = true
	return nil
}

func sameMemoryOwner(a, b MemoryRecord) bool {
	return a.Scope == b.Scope && a.UserID == b.UserID && a.SessionID == b.SessionID
}

func supersedeMemory(ctx context.Context, exec sqlExecer, oldID string, replacement MemoryRecord) (string, bool, error) {
	old, err := memoryOwnerByID(ctx, exec, oldID)
	if err != nil {
		return "", false, fmt.Errorf("read superseded memory: %w", err)
	}
	if old.Status != MemoryActive {
		return "", false, fmt.Errorf("memory %q is not active", oldID)
	}
	replacement.Scope, replacement.UserID, replacement.SessionID = old.Scope, old.UserID, old.SessionID
	if replacement.Kind == "" {
		replacement.Kind = old.Kind
	}
	if replacement.Sensitivity == "" {
		replacement.Sensitivity = old.Sensitivity
	}
	if replacement.Importance == 0 {
		replacement.Importance = old.Importance
	}
	if replacement.Confidence == 0 {
		replacement.Confidence = old.Confidence
	}
	replacement.SupersedesID = strings.TrimSpace(oldID)
	if err := forgetMemory(ctx, exec, oldID, MemorySuperseded); err != nil {
		return "", false, err
	}
	return rememberMemory(ctx, exec, replacement)
}

func (s *Store) GetMemory(ctx context.Context, id string) (MemoryRecord, error) {
	if err := s.ensure(); err != nil {
		return MemoryRecord{}, err
	}
	return scanMemoryRow(s.db.QueryRowContext(ctx, memorySelect+` WHERE id = ?`, strings.TrimSpace(id)))
}

func (s *Store) ListMemories(ctx context.Context, q MemoryQuery) ([]MemoryRecord, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	where, args := memoryQueryWhere(q, "")
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, memorySelect+` WHERE `+where+`
		ORDER BY updated_at DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("list memories: %w", err)
	}
	defer rows.Close()
	result := make([]MemoryRecord, 0)
	for rows.Next() {
		record, err := scanMemoryRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan memory: %w", err)
		}
		result = append(result, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate memories: %w", err)
	}
	return result, nil
}

const memorySelect = `SELECT id, kind, scope, user_id, session_id, title, content,
	status, sensitivity, importance, confidence, source, source_episode,
	valid_from, COALESCE(valid_to, ''), supersedes_id, metadata_json,
	embedding, embedding_model, embedding_dimension, created_at, updated_at
	FROM memories`

func scanMemoryRow(row rowScanner) (MemoryRecord, error) {
	var record MemoryRecord
	var metadata string
	if err := row.Scan(
		&record.ID, &record.Kind, &record.Scope, &record.UserID, &record.SessionID,
		&record.Title, &record.Content, &record.Status, &record.Sensitivity,
		&record.Importance, &record.Confidence, &record.Source, &record.SourceEpisode,
		&record.ValidFrom, &record.ValidTo, &record.SupersedesID, &metadata,
		&record.embedding, &record.EmbeddingModel, &record.EmbeddingDimension,
		&record.CreatedAt, &record.UpdatedAt,
	); err != nil {
		return MemoryRecord{}, err
	}
	if metadata != "" && metadata != "{}" {
		if err := json.Unmarshal([]byte(metadata), &record.Metadata); err != nil {
			return MemoryRecord{}, fmt.Errorf("decode memory metadata: %w", err)
		}
	}
	return record, nil
}

func memoryQueryWhere(q MemoryQuery, prefix string) (string, []any) {
	col := func(name string) string { return prefix + name }
	where := []string{"1=1"}
	var args []any
	if len(q.Kinds) > 0 {
		clause, values := stringInClause(col("kind"), memoryKinds(q.Kinds))
		where = append(where, clause)
		args = append(args, values...)
	}
	if len(q.Statuses) > 0 {
		clause, values := stringInClause(col("status"), memoryStatuses(q.Statuses))
		where = append(where, clause)
		args = append(args, values...)
	} else if !q.IncludeHistorical {
		where = append(where, col("status")+" = 'active'")
	}
	if !q.AllOwners {
		visibility, visibilityArgs := worldMemoryVisibility(q.Scopes, q.SessionID, q.UserID, prefix)
		where = append(where, visibility)
		args = append(args, visibilityArgs...)
	}
	if !q.IncludeSecret {
		where = append(where, col("sensitivity")+" != 'secret'")
	}
	if q.UserID == "" && !q.AllOwners {
		where = append(where, col("sensitivity")+" != 'private'")
	}
	return strings.Join(where, " AND "), args
}

func worldMemoryVisibility(scopes []MemoryScope, sessionID, userID, prefix string) (string, []any) {
	if len(scopes) == 0 {
		scopes = []MemoryScope{MemoryScopeSession, MemoryScopeUser, MemoryScopeGlobal}
	}
	col := func(name string) string { return prefix + name }
	seen := make(map[MemoryScope]bool, len(scopes))
	var clauses []string
	var args []any
	for _, scope := range scopes {
		if seen[scope] {
			continue
		}
		seen[scope] = true
		switch scope {
		case MemoryScopeSession:
			if sessionID == "" {
				continue
			}
			if userID == "" {
				clauses = append(clauses, "("+col("scope")+" = 'session' AND "+col("session_id")+" = ? AND "+col("user_id")+" = '')")
				args = append(args, sessionID)
			} else {
				clauses = append(clauses, "("+col("scope")+" = 'session' AND "+col("session_id")+" = ? AND ("+col("user_id")+" = ? OR "+col("user_id")+" = ''))")
				args = append(args, sessionID, userID)
			}
		case MemoryScopeUser:
			if userID == "" {
				clauses = append(clauses, "("+col("scope")+" = 'user' AND "+col("user_id")+" = '')")
			} else {
				clauses = append(clauses, "("+col("scope")+" = 'user' AND ("+col("user_id")+" = ? OR "+col("user_id")+" = ''))")
				args = append(args, userID)
			}
		case MemoryScopeGlobal:
			clauses = append(clauses, "("+col("scope")+" = 'global')")
		}
	}
	if len(clauses) == 0 {
		return "0=1", nil
	}
	return "(" + strings.Join(clauses, " OR ") + ")", args
}

func memoryVisibleToOwner(ctx context.Context, exec sqlExecer, id string, owner OutcomeMeta) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("memory id is required")
	}
	visibility, args := worldMemoryVisibility(nil, owner.SessionID, owner.UserID, "")
	args = append([]any{id}, args...)
	var count int
	if err := queryRowContext(ctx, exec,
		`SELECT COUNT(1) FROM memories WHERE id = ? AND `+visibility, args...).Scan(&count); err != nil {
		return fmt.Errorf("check memory %q visibility: %w", id, err)
	}
	if count == 0 {
		return fmt.Errorf("memory %q not found in current owner scope", id)
	}
	return nil
}

func memoryOwnerByID(ctx context.Context, exec sqlExecer, id string) (MemoryRecord, error) {
	return scanMemoryRow(queryRowContext(ctx, exec, memorySelect+` WHERE id = ?`, strings.TrimSpace(id)))
}

func stringInClause(column string, values []string) (string, []any) {
	if len(values) == 0 {
		return "0=1", nil
	}
	marks := make([]string, len(values))
	args := make([]any, len(values))
	for i, value := range values {
		marks[i] = "?"
		args[i] = value
	}
	return column + " IN (" + strings.Join(marks, ",") + ")", args
}

func memoryKinds(values []MemoryKind) []string {
	result := make([]string, len(values))
	for i, value := range values {
		result[i] = string(value)
	}
	return result
}

func memoryStatuses(values []MemoryStatus) []string {
	result := make([]string, len(values))
	for i, value := range values {
		result[i] = string(value)
	}
	return result
}

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func queryRowContext(ctx context.Context, exec sqlExecer, query string, args ...any) rowScanner {
	if q, ok := exec.(queryRower); ok {
		return q.QueryRowContext(ctx, query, args...)
	}
	return errorRow{err: fmt.Errorf("query row unsupported by %T", exec)}
}

type errorRow struct{ err error }

func (r errorRow) Scan(...any) error { return r.err }
