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
	Revision           int               `json:"revision,omitempty"`
	ConfirmationState  ConfirmationState `json:"confirmation_state,omitempty"`
	TrustLevel         TrustLevel        `json:"trust_level,omitempty"`
	ConflictState      ConflictState     `json:"conflict_state,omitempty"`
	StorageTier        StorageTier       `json:"storage_tier,omitempty"`
	ExpiresAt          string            `json:"expires_at,omitempty"`
	ActorType          ActorType         `json:"actor_type,omitempty"`
	CreatedAt          string            `json:"created_at,omitempty"`
	UpdatedAt          string            `json:"updated_at,omitempty"`

	contentHash       string
	embedding         []byte
	encryptedPayload  []byte
	encryptionKeyID   string
	encryptionNonce   []byte
	encryptionVersion int
	blindIndex        string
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
	includePrivate    bool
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
	record.ExpiresAt = strings.TrimSpace(record.ExpiresAt)
	record.ActorType = ActorType(strings.TrimSpace(string(record.ActorType)))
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
	owner, err := (Owner{
		Scope: record.Scope, UserID: record.UserID, SessionID: record.SessionID,
	}).Normalize()
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("normalize memory owner: %w", err)
	}
	record.Scope, record.UserID, record.SessionID = owner.Scope, owner.UserID, owner.SessionID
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
		switch record.ActorType {
		case ActorModel:
			record.Confidence = 0.35
		case ActorUser, ActorVerifiedTool:
			record.Confidence = 0.95
		case ActorImporter:
			record.Confidence = 0.7
		default:
			record.Confidence = 1
		}
	}
	if record.Confidence < 0 || record.Confidence > 1 {
		return MemoryRecord{}, fmt.Errorf("memory confidence must be between 0 and 1")
	}
	if record.Revision <= 0 {
		record.Revision = 1
	}
	if record.ConfirmationState == "" {
		record.ConfirmationState = ConfirmationConfirmed
	}
	switch record.ConfirmationState {
	case ConfirmationConfirmed, ConfirmationInferred, ConfirmationImported, ConfirmationSystem:
	default:
		return MemoryRecord{}, fmt.Errorf("invalid memory confirmation state %q", record.ConfirmationState)
	}
	if record.TrustLevel == "" {
		record.TrustLevel = TrustUnknown
	}
	switch record.TrustLevel {
	case TrustUnknown, TrustUntrusted, TrustInferred, TrustObserved, TrustVerified, TrustUserConfirmed, TrustSystem:
	default:
		return MemoryRecord{}, fmt.Errorf("invalid memory trust level %q", record.TrustLevel)
	}
	if record.ConflictState == "" {
		record.ConflictState = ConflictNone
	}
	switch record.ConflictState {
	case ConflictNone, ConflictContested, ConflictNeedsReview:
	default:
		return MemoryRecord{}, fmt.Errorf("invalid memory conflict state %q", record.ConflictState)
	}
	if record.StorageTier == "" {
		record.StorageTier = StorageHot
	}
	switch record.StorageTier {
	case StorageHot, StorageWarm:
	default:
		return MemoryRecord{}, fmt.Errorf("invalid memory storage tier %q", record.StorageTier)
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
	result, err := s.SubmitMemory(ctx, record)
	if err != nil {
		return "", false, err
	}
	if result.Decision == WriteRequestConfirmation {
		return result.CandidateID, result.Created, nil
	}
	return result.MemoryID, result.Created, nil
}

// FindExactActiveMemoryID returns the active record with identical canonical
// kind/scope/owner/title/content. It is the read-only counterpart to Remember's
// idempotency check and lets buffered tools return the durable id up front.
func (s *Store) FindExactActiveMemoryID(ctx context.Context, record MemoryRecord) (string, bool, error) {
	if err := s.ensure(); err != nil {
		return "", false, err
	}
	ctx = s.withSecretCodec(ctx)
	record, err := NormalizeMemoryRecord(record)
	if err != nil {
		return "", false, err
	}
	storage, _, err := prepareMemoryStorage(ctx, record, "memory")
	if err != nil {
		return "", false, err
	}
	var id string
	if record.Sensitivity == MemorySecret {
		err = s.db.QueryRowContext(ctx, `
			SELECT id FROM memories
			WHERE kind = ? AND scope = ? AND user_id = ? AND session_id = ?
			  AND (blind_index = ? OR (sensitivity != 'secret' AND title = ? AND content = ?))
			  AND status = 'active'
			LIMIT 1`, record.Kind, record.Scope, record.UserID, record.SessionID,
			storage.blindIndex, record.Title, record.Content).Scan(&id)
	} else {
		err = s.db.QueryRowContext(ctx, `
			SELECT id FROM memories
			WHERE kind = ? AND scope = ? AND user_id = ? AND session_id = ?
			  AND title = ? AND content = ? AND status = 'active'
			LIMIT 1`, record.Kind, record.Scope, record.UserID, record.SessionID,
			record.Title, record.Content).Scan(&id)
	}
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
	storage, metadata, err := prepareMemoryStorage(ctx, record, "memory")
	if err != nil {
		return "", false, err
	}
	// Migration 045 could not compute SHA-256 inside portable SQLite, so facts
	// carried over from the journal have a deterministic migration hash. Compare
	// canonical content as well to keep exact deduplication correct across that
	// boundary and across future hash-format changes.
	var existing string
	var existingSensitivity MemorySensitivity
	var existingImportance int
	var existingConfidence float64
	if record.Sensitivity == MemorySecret {
		err = queryRowContext(ctx, exec, `
			SELECT id, sensitivity, importance, confidence FROM memories
			WHERE kind = ? AND scope = ? AND user_id = ? AND session_id = ?
			  AND (blind_index = ? OR (sensitivity != 'secret' AND title = ? AND content = ?))
			  AND status = 'active'
			LIMIT 1`, record.Kind, record.Scope, record.UserID, record.SessionID,
			storage.blindIndex, record.Title, record.Content).Scan(
			&existing, &existingSensitivity, &existingImportance, &existingConfidence)
	} else {
		err = queryRowContext(ctx, exec, `
			SELECT id, sensitivity, importance, confidence FROM memories
			WHERE kind = ? AND scope = ? AND user_id = ? AND session_id = ?
			  AND title = ? AND content = ? AND status = 'active'
			LIMIT 1`, record.Kind, record.Scope, record.UserID, record.SessionID,
			record.Title, record.Content).Scan(
			&existing, &existingSensitivity, &existingImportance, &existingConfidence)
	}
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
			 valid_from, valid_to, supersedes_id, metadata_json, revision,
			 confirmation_state, trust_level, conflict_state, storage_tier, expires_at,
			 actor_type, encrypted_payload, encryption_key_id, encryption_nonce,
			 encryption_version, blind_index, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		storage.ID, storage.Kind, storage.Scope, storage.UserID, storage.SessionID,
		storage.Title, storage.Content, storage.contentHash, storage.Status,
		storage.Sensitivity, storage.Importance, storage.Confidence, storage.Source,
		storage.SourceEpisode, storage.ValidFrom, nullableMemoryTime(storage.ValidTo), storage.SupersedesID,
		metadata, storage.Revision, storage.ConfirmationState, storage.TrustLevel,
		storage.ConflictState, storage.StorageTier, nullableMemoryTime(storage.ExpiresAt), storage.ActorType,
		storage.encryptedPayload, storage.encryptionKeyID, storage.encryptionNonce,
		storage.encryptionVersion, storage.blindIndex, storage.CreatedAt, storage.UpdatedAt)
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
		  AND content_hash = ? AND status = 'active'
		LIMIT 1`, storage.Kind, storage.Scope, storage.UserID, storage.SessionID,
		storage.contentHash).Scan(
		&existing, &existingSensitivity, &existingImportance, &existingConfidence)
	if err == nil {
		if err := mergeDuplicateMemoryPolicy(ctx, exec, existing, existingSensitivity,
			existingImportance, existingConfidence, record); err != nil {
			return "", false, err
		}
		return existing, false, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		byID, idErr := memoryOwnerByID(ctx, exec, record.ID)
		if idErr == nil && byID.Kind == record.Kind && sameMemoryOwner(byID, record) &&
			memoryContentHash(byID.Title, byID.Content) == memoryContentHash(record.Title, record.Content) {
			if err := mergeDuplicateMemoryPolicy(ctx, exec, byID.ID, byID.Sensitivity,
				byID.Importance, byID.Confidence, record); err != nil {
				return "", false, err
			}
			return byID.ID, false, nil
		}
		return "", false, fmt.Errorf("memory id %q already exists with different content", record.ID)
	}
	return "", false, fmt.Errorf("find duplicate memory: %w", err)
}

func prepareMemoryStorage(ctx context.Context, record MemoryRecord, purpose string) (MemoryRecord, string, error) {
	metadata, err := json.Marshal(record.Metadata)
	if err != nil {
		return MemoryRecord{}, "", fmt.Errorf("encode memory metadata: %w", err)
	}
	if string(metadata) == "null" {
		metadata = []byte("{}")
	}
	if record.Sensitivity != MemorySecret {
		record.encryptedPayload = nil
		record.encryptionKeyID = ""
		record.encryptionNonce = nil
		record.encryptionVersion = 0
		record.blindIndex = ""
		return record, string(metadata), nil
	}
	sealed, err := secretCodecFromContext(ctx).sealMemory(ctx, purpose, record)
	if err != nil {
		return MemoryRecord{}, "", fmt.Errorf("encrypt secret memory %q: %w", record.ID, err)
	}
	record.Title, record.Content, record.Source, record.Metadata = "", "", "", nil
	record.contentHash = sealed.blindIndex
	record.encryptedPayload = sealed.payload
	record.encryptionKeyID = sealed.keyID
	record.encryptionNonce = sealed.nonce
	record.encryptionVersion = sealed.version
	record.blindIndex = sealed.blindIndex
	return record, "{}", nil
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
	if sensitivity == MemorySecret && currentSensitivity != MemorySecret {
		candidate.ID = id
		candidate.Sensitivity = MemorySecret
		storage, _, err := prepareMemoryStorage(ctx, candidate, "memory")
		if err != nil {
			return err
		}
		if _, err := exec.ExecContext(ctx, `
			UPDATE memories
			SET title = '', content = '', source = '', content_hash = ?, metadata_json = '{}',
			    sensitivity = 'secret', importance = ?, confidence = ?, embedding = NULL,
			    embedding_model = '', embedding_dimension = 0, encrypted_payload = ?,
			    encryption_key_id = ?, encryption_nonce = ?, encryption_version = ?,
			    blind_index = ?, revision = revision + 1, updated_at = datetime('now')
			WHERE id = ? AND status = 'active'`, storage.contentHash, importance, confidence,
			storage.encryptedPayload, storage.encryptionKeyID, storage.encryptionNonce,
			storage.encryptionVersion, storage.blindIndex, id); err != nil {
			return fmt.Errorf("encrypt tightened memory policy: %w", err)
		}
		return nil
	}
	if _, err := exec.ExecContext(ctx, `
		UPDATE memories
		SET sensitivity = ?, importance = ?, confidence = ?,
		    revision = revision + 1, updated_at = datetime('now')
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
	return upsertMemoryByIDAtRevision(ctx, exec, record, 0)
}

func upsertMemoryByIDAtRevision(ctx context.Context, exec sqlExecer, record MemoryRecord, expectedRevision int) error {
	record, err := NormalizeMemoryRecord(record)
	if err != nil {
		return err
	}
	var currentOwner Owner
	var currentSensitivity MemorySensitivity
	err = queryRowContext(ctx, exec, `
		SELECT scope, user_id, session_id, sensitivity
		FROM memories WHERE id = ?`, record.ID).Scan(
		&currentOwner.Scope, &currentOwner.UserID, &currentOwner.SessionID,
		&currentSensitivity)
	if err == nil {
		if currentOwner != ownerFromMemory(record) {
			return fmt.Errorf("stable memory %q cannot move between owners", record.ID)
		}
		record.Sensitivity = stricterMemorySensitivity(currentSensitivity, record.Sensitivity)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read stable memory %q policy: %w", record.ID, err)
	}
	storage, metadata, err := prepareMemoryStorage(ctx, record, "memory")
	if err != nil {
		return err
	}
	res, err := exec.ExecContext(ctx, `
		UPDATE memories SET
			kind = ?, scope = ?, user_id = ?, session_id = ?, title = ?, content = ?,
			content_hash = ?, status = 'active', sensitivity = ?, importance = ?,
			confidence = ?, source = ?, source_episode = ?, valid_from = ?, valid_to = NULL,
			supersedes_id = ?, metadata_json = ?, embedding = NULL,
			embedding_model = '', embedding_dimension = 0,
			confirmation_state = ?, trust_level = ?, conflict_state = ?, storage_tier = ?,
			expires_at = ?, actor_type = ?, encrypted_payload = ?, encryption_key_id = ?,
			encryption_nonce = ?, encryption_version = ?, blind_index = ?,
			revision = revision + 1, updated_at = ?
		WHERE id = ?`+memoryRevisionPredicate(expectedRevision),
		storage.Kind, storage.Scope, storage.UserID, storage.SessionID, storage.Title,
		storage.Content, storage.contentHash, storage.Sensitivity, storage.Importance,
		storage.Confidence, storage.Source, storage.SourceEpisode, storage.ValidFrom,
		storage.SupersedesID, metadata, storage.ConfirmationState, storage.TrustLevel,
		storage.ConflictState, storage.StorageTier, nullableMemoryTime(storage.ExpiresAt),
		storage.ActorType, storage.encryptedPayload, storage.encryptionKeyID,
		storage.encryptionNonce, storage.encryptionVersion, storage.blindIndex,
		storage.UpdatedAt, storage.ID, nullableExpectedRevision(expectedRevision))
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
	if expectedRevision > 0 {
		return fmt.Errorf("memory %q changed since revision %d", record.ID, expectedRevision)
	}
	_, _, err = rememberMemory(ctx, exec, record)
	return err
}

func memoryRevisionPredicate(expectedRevision int) string {
	if expectedRevision > 0 {
		return " AND revision = ?"
	}
	return " AND ? IS NULL"
}

func nullableExpectedRevision(expectedRevision int) any {
	if expectedRevision <= 0 {
		return nil
	}
	return expectedRevision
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
	return s.ForgetMemoryCAS(ctx, id, 0)
}

// ForgetMemoryCAS soft-invalidates a memory and optionally requires the caller's
// observed revision. expectedRevision=0 preserves the compatibility API while
// still reading and updating the row in one transaction.
func (s *Store) ForgetMemoryCAS(ctx context.Context, id string, expectedRevision int) error {
	if err := s.ensure(); err != nil {
		return err
	}
	ctx = s.withSecretCodec(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin forget memory: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	record, err := memoryLifecycleRecordByID(ctx, tx, id)
	if err != nil {
		return fmt.Errorf("read memory for forget: %w", err)
	}
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners && !recordOwnedByPrincipal(record, access.Principal) {
		return fmt.Errorf("memory %q not found in current owner scope", id)
	}
	if record.Status != MemoryActive {
		return nil
	}
	if expectedRevision == 0 {
		expectedRevision = record.Revision
	}
	forgotten, err := forgetLifecycleRecord(ctx, tx, record, expectedRevision)
	if err != nil {
		return err
	}
	if err := appendWorldChange(ctx, tx, WorldChange{
		AggregateKind: "memory", AggregateID: id, Owner: ownerFromMemory(forgotten),
		ChangeKind: "forgotten", Revision: forgotten.Revision, SourceEpisode: forgotten.SourceEpisode,
	}); err != nil {
		return err
	}
	write := MemoryWriteContextFromContext(ctx)
	if write.Actor == ActorUnknown {
		write.Actor = ActorSystem
	}
	if err := appendJournal(ctx, tx, JournalEntry{
		Kind: "correction", Summary: "Memory forgotten: " + id,
		Detail: compactLine(write.Reason),
		Scope:  string(forgotten.Scope), UserID: forgotten.UserID, SessionID: forgotten.SessionID,
		Sensitivity: forgotten.Sensitivity, ActorType: write.Actor,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit forget memory: %w", err)
	}
	committed = true
	return nil
}

func forgetMemory(ctx context.Context, exec sqlExecer, id string, status MemoryStatus) error {
	_, err := forgetMemoryAtRevision(ctx, exec, id, status, 0)
	return err
}

func forgetMemoryAtRevision(ctx context.Context, exec sqlExecer, id string, status MemoryStatus, expectedRevision int) (MemoryRecord, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return MemoryRecord{}, fmt.Errorf("memory id is required")
	}
	record, err := memoryOwnerByID(ctx, exec, id)
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("read memory %q: %w", id, err)
	}
	if record.Status != MemoryActive {
		return record, nil
	}
	if expectedRevision == 0 {
		expectedRevision = record.Revision
	}
	res, err := exec.ExecContext(ctx, `
		UPDATE memories
		SET status = ?, storage_tier = 'warm', valid_to = COALESCE(valid_to, datetime('now')),
		    revision = revision + 1, updated_at = datetime('now')
		WHERE id = ? AND status = 'active' AND revision = ?`, status, id, expectedRevision)
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("forget memory %q: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err == nil && affected > 0 {
		record.Status = status
		record.StorageTier = StorageWarm
		record.Revision = expectedRevision + 1
		if record.ValidTo == "" {
			record.ValidTo = time.Now().UTC().Format(time.RFC3339Nano)
		}
		return record, nil
	}
	return MemoryRecord{}, fmt.Errorf("memory %q changed since revision %d", id, expectedRevision)
}

func (s *Store) SupersedeMemory(ctx context.Context, oldID string, replacement MemoryRecord) (string, bool, error) {
	return s.SupersedeMemoryCAS(ctx, oldID, 0, replacement)
}

func (s *Store) SupersedeMemoryCAS(ctx context.Context, oldID string, expectedRevision int, replacement MemoryRecord) (string, bool, error) {
	if err := s.ensure(); err != nil {
		return "", false, err
	}
	ctx = s.withSecretCodec(ctx)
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
	oldMeta, err := memoryLifecycleRecordByID(ctx, tx, oldID)
	if err != nil {
		return "", false, fmt.Errorf("read superseded memory: %w", err)
	}
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners && !recordOwnedByPrincipal(oldMeta, access.Principal) {
		return "", false, fmt.Errorf("memory %q not found in current owner scope", oldID)
	}
	old, err := memoryOwnerByID(ctx, tx, oldID)
	if err != nil {
		return "", false, fmt.Errorf("open superseded memory: %w", err)
	}
	if expectedRevision == 0 {
		expectedRevision = old.Revision
	}
	write := MemoryWriteContextFromContext(ctx)
	policy := EvaluateMemoryWrite(replacement, write)
	if policy.Decision != WriteRemember {
		return "", false, fmt.Errorf("memory supersede requires canonical write approval: decision=%s", policy.Decision)
	}
	id, created, err := supersedeMemoryAtRevision(ctx, tx, oldID, expectedRevision, policy.Record)
	if err != nil {
		return "", false, err
	}
	newRecord, err := memoryOwnerByID(ctx, tx, id)
	if err != nil {
		return "", false, err
	}
	oldRecord, err := memoryOwnerByID(ctx, tx, oldID)
	if err != nil {
		return "", false, err
	}
	if err := appendMemoryRecordEvidence(ctx, tx, newRecord, MemoryEvidence{
		EvidenceType: policy.WriteContext.EvidenceType,
		EvidenceRef:  policy.WriteContext.EvidenceRef, Actor: policy.WriteContext.Actor,
		SourceEpisode: policy.WriteContext.SourceEpisode, Confidence: newRecord.Confidence,
	}); err != nil {
		return "", false, err
	}
	if err := appendMemoryDecision(ctx, tx, id, "", WriteRemember,
		[]string{"explicit_supersede"}, policy.WriteContext); err != nil {
		return "", false, err
	}
	if err := appendMemoryRelation(ctx, tx, MemoryRelation{
		LeftMemoryID: id, RightMemoryID: oldID, RelationType: RelationSupersedes,
		DecisionState: "accepted", Confidence: 1, Reason: conflictReason(write, "explicit memory supersede"),
		LeftRevision: newRecord.Revision, RightRevision: oldRecord.Revision,
	}); err != nil {
		return "", false, err
	}
	for _, change := range []WorldChange{
		{AggregateKind: "memory", AggregateID: oldID, Owner: ownerFromMemory(oldRecord), ChangeKind: "superseded", Revision: oldRecord.Revision, SourceEpisode: policy.WriteContext.SourceEpisode},
		{AggregateKind: "memory", AggregateID: id, Owner: ownerFromMemory(newRecord), ChangeKind: "replacement_created", Revision: newRecord.Revision, SourceEpisode: policy.WriteContext.SourceEpisode},
	} {
		if err := appendWorldChange(ctx, tx, change); err != nil {
			return "", false, err
		}
	}
	if err := appendJournal(ctx, tx, JournalEntry{
		Kind: "correction", Summary: fmt.Sprintf("Memory %s superseded by %s", oldID, id),
		Detail: compactLine(write.Reason),
		Scope:  string(oldRecord.Scope), UserID: oldRecord.UserID, SessionID: oldRecord.SessionID,
		Sensitivity: stricterMemorySensitivity(oldRecord.Sensitivity, newRecord.Sensitivity),
		ActorType:   policy.WriteContext.Actor,
	}); err != nil {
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
	if err := requirePartitionMaintenance(ctx); err != nil {
		return err
	}
	ctx = s.withSecretCodec(ctx)
	if strings.TrimSpace(record.ID) == "" {
		return fmt.Errorf("system memory id is required")
	}
	write := MemoryWriteContextFromContext(ctx)
	if write.Actor == ActorUnknown {
		write.Actor = ActorSystem
	}
	if write.EvidenceType == "" {
		write.EvidenceType = EvidenceSystemDerived
	}
	policy := EvaluateMemoryWrite(record, write)
	if policy.Decision != WriteRemember {
		return fmt.Errorf("system memory write rejected by policy: %s", policy.Decision)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin put system memory: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := upsertMemoryByID(ctx, tx, policy.Record); err != nil {
		return err
	}
	stored, err := memoryOwnerByID(ctx, tx, policy.Record.ID)
	if err != nil {
		return err
	}
	if err := appendMemoryRecordEvidence(ctx, tx, stored, MemoryEvidence{
		EvidenceType: policy.WriteContext.EvidenceType,
		EvidenceRef:  policy.WriteContext.EvidenceRef, Actor: policy.WriteContext.Actor,
		SourceEpisode: policy.WriteContext.SourceEpisode, Confidence: stored.Confidence,
	}); err != nil {
		return err
	}
	if err := appendMemoryDecision(ctx, tx, stored.ID, "", WriteRemember,
		[]string{"system_derived_state"}, policy.WriteContext); err != nil {
		return err
	}
	if err := appendWorldChange(ctx, tx, WorldChange{
		AggregateKind: "memory", AggregateID: stored.ID, Owner: ownerFromMemory(stored),
		ChangeKind: "system_upserted", Revision: stored.Revision,
		SourceEpisode: policy.WriteContext.SourceEpisode,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit put system memory: %w", err)
	}
	committed = true
	return nil
}

// ReconcileMemories atomically soft-supersedes a stale memory in favor of an
// already-existing canonical memory and appends a correction audit event. It
// refuses cross-owner reconciliation so a sleep pass cannot collapse two
// users' or sessions' independent facts.
func (s *Store) ReconcileMemories(ctx context.Context, staleID, canonicalID, reason string) error {
	return s.ReconcileMemoriesCAS(ctx, staleID, 0, canonicalID, 0, reason)
}

func (s *Store) ReconcileMemoriesCAS(ctx context.Context, staleID string, staleRevision int, canonicalID string, canonicalRevision int, reason string) error {
	if err := s.ensure(); err != nil {
		return err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return err
	}
	ctx = s.withSecretCodec(ctx)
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
	if staleRevision == 0 {
		staleRevision = stale.Revision
	}
	if canonicalRevision == 0 {
		canonicalRevision = canonical.Revision
	}
	if stale.Revision != staleRevision || canonical.Revision != canonicalRevision {
		return fmt.Errorf("memory reconciliation snapshot is stale")
	}
	forgotten, err := retireLifecycleRecord(ctx, tx, MemoryRecord{
		ID: stale.ID, Kind: stale.Kind, Scope: stale.Scope, UserID: stale.UserID,
		SessionID: stale.SessionID, Status: stale.Status, Sensitivity: stale.Sensitivity,
		Revision: stale.Revision, SourceEpisode: stale.SourceEpisode, StorageTier: stale.StorageTier,
	}, MemorySuperseded, staleRevision)
	if err != nil {
		return err
	}
	stale.Status, stale.StorageTier, stale.Revision = forgotten.Status, forgotten.StorageTier, forgotten.Revision
	detail := "superseded content: " + compactLine(stale.Content)
	if reason = compactLine(reason); reason != "" {
		detail += " | reason: " + reason
	}
	if err := appendJournal(ctx, tx, JournalEntry{
		Kind: "correction", Summary: fmt.Sprintf("Memory %s superseded by %s", staleID, canonicalID),
		Detail: detail, Scope: string(stale.Scope), UserID: stale.UserID, SessionID: stale.SessionID,
		Sensitivity: stricterMemorySensitivity(stale.Sensitivity, canonical.Sensitivity), ActorType: ActorSleep,
	}); err != nil {
		return err
	}
	if err := appendMemoryRelation(ctx, tx, MemoryRelation{
		LeftMemoryID: canonicalID, RightMemoryID: staleID, RelationType: RelationSupersedes,
		DecisionState: "accepted", Confidence: 1, Reason: reason,
		LeftRevision: canonicalRevision, RightRevision: stale.Revision,
	}); err != nil {
		return err
	}
	if err := appendWorldChange(ctx, tx, WorldChange{
		AggregateKind: "memory", AggregateID: staleID, Owner: ownerFromMemory(stale),
		ChangeKind: "reconciled", Revision: stale.Revision,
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
	return supersedeMemoryAtRevision(ctx, exec, oldID, 0, replacement)
}

func supersedeMemoryAtRevision(ctx context.Context, exec sqlExecer, oldID string, expectedRevision int, replacement MemoryRecord) (string, bool, error) {
	old, err := memoryOwnerByID(ctx, exec, oldID)
	if err != nil {
		return "", false, fmt.Errorf("read superseded memory: %w", err)
	}
	if old.Status != MemoryActive {
		return "", false, fmt.Errorf("memory %q is not active", oldID)
	}
	if expectedRevision == 0 {
		expectedRevision = old.Revision
	}
	if old.Revision != expectedRevision {
		return "", false, fmt.Errorf("memory %q changed since revision %d", oldID, expectedRevision)
	}
	replacement.Scope, replacement.UserID, replacement.SessionID = old.Scope, old.UserID, old.SessionID
	if replacement.Kind == "" {
		replacement.Kind = old.Kind
	}
	replacement.Sensitivity = stricterMemorySensitivity(old.Sensitivity, replacement.Sensitivity)
	if replacement.Importance == 0 {
		replacement.Importance = old.Importance
	}
	if replacement.Confidence == 0 {
		replacement.Confidence = old.Confidence
	}
	replacement.SupersedesID = strings.TrimSpace(oldID)
	if _, err := forgetMemoryAtRevision(ctx, exec, oldID, MemorySuperseded, expectedRevision); err != nil {
		return "", false, err
	}
	return rememberMemory(ctx, exec, replacement)
}

func (s *Store) GetMemory(ctx context.Context, id string) (MemoryRecord, error) {
	if err := s.ensure(); err != nil {
		return MemoryRecord{}, err
	}
	ctx = s.withSecretCodec(ctx)
	if err := s.RefreshMemoryFileProjection(ctx); err != nil {
		return MemoryRecord{}, err
	}
	access := DataAccessFromContext(ctx, UseToolSearch)
	where := []string{"id = ?"}
	args := []any{strings.TrimSpace(id)}
	if !access.AllOwners {
		visibility, visibilityArgs := worldMemoryVisibility(nil, access.Principal.SessionID,
			access.Principal.UserID, "")
		where = append(where, visibility)
		args = append(args, visibilityArgs...)
	}
	policy := DataHandlingPolicy{}
	if !policy.Allows(MemoryPrivate, access.Use, access.Principal, false) {
		where = append(where, "sensitivity != 'private'")
	}
	if !policy.Allows(MemorySecret, access.Use, access.Principal, access.IncludeSecret) {
		where = append(where, "sensitivity != 'secret'")
	}
	return scanMemoryRow(ctx, s.db.QueryRowContext(ctx,
		memorySelect+` WHERE `+strings.Join(where, " AND "), args...))
}

func (s *Store) ListMemories(ctx context.Context, q MemoryQuery) ([]MemoryRecord, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	ctx = s.withSecretCodec(ctx)
	if err := s.RefreshMemoryFileProjection(ctx); err != nil {
		return nil, err
	}
	access := DataAccessFromContext(ctx, UseToolSearch)
	q.AllOwners = q.AllOwners && access.AllOwners
	if !q.AllOwners && !access.AllOwners {
		q.UserID, q.SessionID = access.Principal.UserID, access.Principal.SessionID
	}
	policy := DataHandlingPolicy{}
	q.IncludeSecret = q.IncludeSecret &&
		policy.Allows(MemorySecret, access.Use, access.Principal, access.IncludeSecret)
	q.includePrivate = policy.Allows(MemoryPrivate, access.Use, access.Principal, false)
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
		record, err := scanMemoryRow(ctx, rows)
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
	embedding, embedding_model, embedding_dimension, revision, confirmation_state,
	trust_level, conflict_state, storage_tier, COALESCE(expires_at, ''), actor_type,
	encrypted_payload, encryption_key_id, encryption_nonce, encryption_version,
	blind_index, created_at, updated_at
	FROM memories`

func scanMemoryRow(ctx context.Context, row rowScanner) (MemoryRecord, error) {
	record, err := scanMemoryRowRaw(row)
	if err != nil {
		return MemoryRecord{}, err
	}
	if record.Sensitivity == MemorySecret {
		return secretCodecFromContext(ctx).openMemory(ctx, "memory", record)
	}
	return record, nil
}

func scanMemoryRowRaw(row rowScanner) (MemoryRecord, error) {
	var record MemoryRecord
	var metadata string
	if err := row.Scan(
		&record.ID, &record.Kind, &record.Scope, &record.UserID, &record.SessionID,
		&record.Title, &record.Content, &record.Status, &record.Sensitivity,
		&record.Importance, &record.Confidence, &record.Source, &record.SourceEpisode,
		&record.ValidFrom, &record.ValidTo, &record.SupersedesID, &metadata,
		&record.embedding, &record.EmbeddingModel, &record.EmbeddingDimension,
		&record.Revision, &record.ConfirmationState, &record.TrustLevel,
		&record.ConflictState, &record.StorageTier, &record.ExpiresAt, &record.ActorType,
		&record.encryptedPayload, &record.encryptionKeyID, &record.encryptionNonce,
		&record.encryptionVersion, &record.blindIndex,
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
	if !q.includePrivate || (q.UserID == "" && !q.AllOwners) {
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
			if userID != "" {
				clauses = append(clauses, "("+col("scope")+" = 'user' AND "+col("user_id")+" = ?)")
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

func memoryWritableToOutcomeOwner(ctx context.Context, exec sqlExecer, id string, owner OutcomeMeta) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("memory id is required")
	}
	record, err := memoryLifecycleRecordByID(ctx, exec, id)
	if err != nil {
		return fmt.Errorf("read memory %q owner: %w", id, err)
	}
	principal := Principal{UserID: owner.UserID, SessionID: owner.SessionID}
	if (principal.UserID != "" || principal.SessionID != "") &&
		recordOwnedByPrincipal(record, principal) {
		return nil
	}
	if principal.UserID == "" && principal.SessionID == "" && record.Scope == MemoryScopeGlobal {
		return nil
	}
	return fmt.Errorf("memory %q not found in current owner scope", id)
}

func memoryOwnerByID(ctx context.Context, exec sqlExecer, id string) (MemoryRecord, error) {
	return scanMemoryRow(ctx, queryRowContext(ctx, exec, memorySelect+` WHERE id = ?`, strings.TrimSpace(id)))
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
