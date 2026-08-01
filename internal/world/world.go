package world

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
)

type Commitment struct {
	ID            string            `json:"id,omitempty"`
	Kind          string            `json:"kind,omitempty"`
	Title         string            `json:"title,omitempty"`
	Body          string            `json:"body,omitempty"`
	State         string            `json:"state,omitempty"`
	Horizon       string            `json:"horizon,omitempty"`
	SourceEpisode string            `json:"source_episode,omitempty"`
	DueAt         string            `json:"due_at,omitempty"`
	Scope         MemoryScope       `json:"scope,omitempty"`
	UserID        string            `json:"user_id,omitempty"`
	SessionID     string            `json:"session_id,omitempty"`
	Sensitivity   MemorySensitivity `json:"sensitivity,omitempty"`
	Revision      int               `json:"revision,omitempty"`
	CreatedAt     string            `json:"created_at,omitempty"`
	UpdatedAt     string            `json:"updated_at,omitempty"`

	encryptedPayload  []byte
	encryptionKeyID   string
	encryptionNonce   []byte
	encryptionVersion int
}

type JournalEntry struct {
	ID          string            `json:"id,omitempty"`
	EpisodeID   string            `json:"episode_id,omitempty"`
	Kind        string            `json:"kind,omitempty"`
	Summary     string            `json:"summary,omitempty"`
	Detail      string            `json:"detail,omitempty"`
	OccurredAt  string            `json:"occurred_at,omitempty"`
	RollupID    string            `json:"rollup_id,omitempty"`
	Scope       string            `json:"scope,omitempty"`
	UserID      string            `json:"user_id,omitempty"`
	SessionID   string            `json:"session_id,omitempty"`
	Sensitivity MemorySensitivity `json:"sensitivity,omitempty"`
	ActorType   ActorType         `json:"actor_type,omitempty"`

	encryptedPayload  []byte
	encryptionKeyID   string
	encryptionNonce   []byte
	encryptionVersion int
}

// Mutation is one element of an episode Outcome's WorldWrites.
type Mutation struct {
	Op               string          `json:"op,omitempty"`
	Target           string          `json:"target,omitempty"`
	Body             json.RawMessage `json:"body,omitempty"`
	ExpectedRevision int             `json:"expected_revision,omitempty"`
	RelationHint     RelationType    `json:"relation_hint,omitempty"`
	Reason           string          `json:"reason,omitempty"`
}

type Store struct {
	db                  *sql.DB
	embedder            Embedder
	vectorIndex         VectorIndex
	secretCodec         atomic.Pointer[SecretCodec]
	secretConfigureLock sync.Mutex
	memoryFiles         *MemoryFileStore
}

func NewStore(db *sql.DB) *Store {
	store := &Store{db: db, vectorIndex: NewExactVectorIndex(db)}
	if provider := secretKeyProviderFromEnvironment(); provider != nil {
		store.SetSecretKeyProvider(provider)
	}
	return store
}

func (s *Store) SetSecretKeyProvider(provider SecretKeyProvider) {
	if s == nil || provider == nil {
		return
	}
	s.secretConfigureLock.Lock()
	defer s.secretConfigureLock.Unlock()
	s.secretCodec.Store(NewSecretCodec(provider))
}

func (s *Store) withSecretCodec(ctx context.Context) context.Context {
	if s == nil {
		return ctx
	}
	return withSecretCodec(ctx, s.secretCodec.Load())
}

// SetEmbedder configures the optional semantic retrieval channel. Passing nil
// disables semantic retrieval and leaves lexical retrieval unchanged.
func (s *Store) SetEmbedder(e Embedder) {
	s.embedder = e
}

// SetVectorIndex replaces the rebuildable semantic index backend. Passing nil
// disables the derived index and preserves the canonical exact-scan fallback.
func (s *Store) SetVectorIndex(index VectorIndex) {
	if s == nil {
		return
	}
	s.vectorIndex = index
}

func (s *Store) Apply(ctx context.Context, episodeID string, muts []Mutation) error {
	if err := s.ensure(); err != nil {
		return err
	}
	ctx = s.withSecretCodec(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin world transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	meta := OutcomeMeta{Scope: MemoryScopeGlobal, Sensitivity: SensitivityForMutations(muts)}
	if err := applyMutations(ctx, tx, episodeID, muts, meta); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit world transaction: %w", err)
	}
	committed = true
	if s.memoryFiles != nil {
		if _, err := s.ApplyMemoryFileOutbox(ctx, episodeID); err != nil {
			slog.Error("world: apply memory file outbox failed", "episode", episodeID, "err", err)
		}
	}
	return nil
}

// OutcomeMeta is the per-episode metadata stamped onto the outcome journal
// marker's detail field, for downstream consumers (distill candidacy, ROI).
// Salvaged marks a framework-recovered episode (the model never called
// episode_close). AutoClosed marks a framework-closed no-tool conversational turn
// (clean delivered value, but not a distill candidate). ToolFailures is how many of the episode's tool calls returned
// an error — a clean-execution signal: 0 means every tool call the episode made
// succeeded. UnverifiedActions is how many of the episode's governed action calls
// were not verified this run (§4.8): 0 means every governed action earned
// objective trust (or it took none). All are observational, never affecting
// control flow.
type OutcomeMeta struct {
	Salvaged          bool
	AutoClosed        bool
	ToolFailures      int
	UnverifiedActions int
	// ParentEpisodeID is the parent episode id for a subagent episode; empty for top-level episodes.
	ParentEpisodeID string
	// ValueCreatedUSD is the episode's self-reported USD value; 0 means unreported.
	ValueCreatedUSD      float64
	Scope                MemoryScope
	UserID               string
	SessionID            string
	Actor                ActorType
	EvidenceType         EvidenceType
	EvidenceRef          string
	ExplicitMemoryIntent bool
	Sensitivity          MemorySensitivity
}

// ApplyOutcome applies world writes from an episode outcome, stamps episodeID,
// and appends one idempotent journal entry for the outcome summary. meta records
// per-episode signals (salvaged, tool-failure count) which the journal detail
// captures for the salvaged-rate metric and distill candidacy.
func (s *Store) ApplyOutcome(ctx context.Context, episodeID string, muts []Mutation, summary string, meta OutcomeMeta) error {
	if err := s.ensure(); err != nil {
		return err
	}
	ctx = s.withSecretCodec(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin world transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	resolvedSensitivity, err := resolveOutcomeSensitivity(ctx, tx, muts, meta.Sensitivity)
	if err != nil {
		return err
	}
	meta.Sensitivity = resolvedSensitivity

	// Claim the outcome marker first: its row id is deterministic in episodeID, so
	// a second ApplyOutcome for the same episode (a re-delivery the kernel's
	// OutcomeExists skip did not catch — e.g. a concurrent or direct double
	// dispatch) inserts nothing and is treated as already-applied. This keeps the
	// world write idempotent at the truth layer, not just at the kernel: mutations
	// (some non-idempotent, e.g. commitment.create) run only on the first claim.
	claimed, err := claimOutcomeJournal(ctx, tx, episodeID, summary, meta)
	if err != nil {
		return err
	}
	if !claimed {
		_ = tx.Rollback()
		committed = true
		if s.memoryFiles != nil {
			if _, err := s.ApplyMemoryFileOutbox(ctx, episodeID); err != nil {
				slog.Error("world: apply memory file outbox failed", "episode", episodeID, "err", err)
			}
		}
		return nil // outcome already applied by the original run; do not re-apply mutations
	}
	scope, userID, sessionID := normalizedOutcomeOwner(meta)
	if err := appendWorldChange(ctx, tx, WorldChange{
		AggregateKind: "journal", AggregateID: "journal_outcome_" + episodeID,
		Owner:      Owner{Scope: MemoryScope(scope), UserID: userID, SessionID: sessionID},
		ChangeKind: "outcome_appended", Revision: 1, SourceEpisode: episodeID,
	}); err != nil {
		return err
	}
	if err := applyMutations(ctx, tx, episodeID, muts, meta); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit world transaction: %w", err)
	}
	committed = true
	if s.memoryFiles != nil {
		if _, err := s.ApplyMemoryFileOutbox(ctx, episodeID); err != nil {
			slog.Error("world: apply memory file outbox failed", "episode", episodeID, "err", err)
		}
	}
	return nil
}

func (s *Store) CreateCommitment(ctx context.Context, c Commitment) error {
	if err := s.ensure(); err != nil {
		return err
	}
	ctx = s.withSecretCodec(ctx)
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners {
		stampCommitmentOwner(&c, OutcomeMeta{UserID: access.Principal.UserID, SessionID: access.Principal.SessionID})
	}
	if c.ID == "" {
		c.ID = "commitment_" + uuid.NewString()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin create commitment: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := createCommitment(ctx, tx, c); err != nil {
		return err
	}
	if err := appendWorldChange(ctx, tx, WorldChange{
		AggregateKind: "commitment", AggregateID: c.ID,
		Owner:      Owner{Scope: c.Scope, UserID: c.UserID, SessionID: c.SessionID},
		ChangeKind: "created", Revision: c.Revision, SourceEpisode: c.SourceEpisode,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit create commitment: %w", err)
	}
	committed = true
	return nil
}

func (s *Store) UpdateCommitment(ctx context.Context, id string, set map[string]any) error {
	return s.UpdateCommitmentCAS(ctx, id, 0, set)
}

func (s *Store) UpdateCommitmentCAS(ctx context.Context, id string, expectedRevision int, set map[string]any) error {
	if err := s.ensure(); err != nil {
		return err
	}
	ctx = s.withSecretCodec(ctx)
	principal := PrincipalFromContext(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update commitment: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners {
		if err := commitmentWritableToPrincipal(ctx, tx, id, principal); err != nil {
			return err
		}
	}
	before, err := commitmentOwnerByID(ctx, tx, id)
	if err != nil {
		return err
	}
	if expectedRevision == 0 {
		expectedRevision = before.Revision
	}
	if err := updateCommitment(ctx, tx, id, set, "", false, expectedRevision); err != nil {
		return err
	}
	commitment, err := commitmentOwnerByID(ctx, tx, id)
	if err != nil {
		return err
	}
	if err := appendWorldChange(ctx, tx, WorldChange{
		AggregateKind: "commitment", AggregateID: id,
		Owner:      Owner{Scope: commitment.Scope, UserID: commitment.UserID, SessionID: commitment.SessionID},
		ChangeKind: "updated", Revision: commitment.Revision,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit update commitment: %w", err)
	}
	committed = true
	return nil
}

func (s *Store) ListCommitments(ctx context.Context, states []string, dueBefore string) ([]Commitment, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	ctx = s.withSecretCodec(ctx)
	return s.listCommitments(ctx, states, dueBefore, 0)
}

// OutcomeExists reports whether the episode with the given id has already
// committed its outcome. The outcome journal row (id "journal_outcome_<id>") is
// written atomically with the episode's world writes in ApplyOutcome, so its
// presence means the whole episode completed. A re-delivered trigger (heart's
// at-least-once replay after a crash before the event was marked routed) uses
// this to skip an already-finished episode instead of re-running it.
func (s *Store) OutcomeExists(ctx context.Context, episodeID string) (bool, error) {
	if err := s.ensure(); err != nil {
		return false, err
	}
	visibility, visibilityArgs := journalOwnerVisibility(ctx, "")
	args := append([]any{"journal_outcome_" + episodeID}, visibilityArgs...)
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM journal WHERE id = ? AND `+visibility, args...).Scan(&n); err != nil {
		return false, fmt.Errorf("check outcome exists: %w", err)
	}
	return n > 0, nil
}

// OutcomeParentEpisodeID returns the parent episode id recorded on an episode's
// outcome journal row (§4.3 parent linkage), or "" when the episode has no parent
// (a top-level episode) or has not yet committed an outcome. Lets a consumer
// resolve the parent→child episode tree by child episode id.
func (s *Store) OutcomeParentEpisodeID(ctx context.Context, episodeID string) (string, error) {
	if err := s.ensure(); err != nil {
		return "", err
	}
	visibility, visibilityArgs := journalOwnerVisibility(ctx, "")
	args := append([]any{"journal_outcome_" + episodeID}, visibilityArgs...)
	var parentEpisodeID string
	if err := s.db.QueryRowContext(ctx,
		`SELECT parent_episode_id FROM journal WHERE id = ? AND `+visibility, args...).Scan(&parentEpisodeID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("get outcome parent episode id: %w", err)
	}
	return parentEpisodeID, nil
}

// JournalExists reports whether a journal row with the given id exists. It lets
// callers de-duplicate by a deterministic id independently of any recency window
// (e.g. the distill job, which must not re-record a candidate whose prior entry
// has scrolled out of a bounded ListJournal scan).
func (s *Store) JournalExists(ctx context.Context, id string) (bool, error) {
	if err := s.ensure(); err != nil {
		return false, err
	}
	if id == "" {
		return false, nil
	}
	visibility, visibilityArgs := journalOwnerVisibility(ctx, "")
	args := append([]any{id}, visibilityArgs...)
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM journal WHERE id = ? AND `+visibility, args...).Scan(&n); err != nil {
		return false, fmt.Errorf("check journal exists: %w", err)
	}
	return n > 0, nil
}

func (s *Store) AppendJournal(ctx context.Context, entry JournalEntry) error {
	if err := s.ensure(); err != nil {
		return err
	}
	ctx = s.withSecretCodec(ctx)
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners {
		stampJournalOwner(&entry, OutcomeMeta{
			UserID: access.Principal.UserID, SessionID: access.Principal.SessionID,
			Sensitivity: entry.Sensitivity, Actor: entry.ActorType,
		})
	}
	if entry.ID == "" {
		entry.ID = "journal_" + uuid.NewString()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin append journal: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := appendJournal(ctx, tx, entry); err != nil {
		return err
	}
	if entry.Kind != "fact" {
		if err := appendWorldChange(ctx, tx, WorldChange{
			AggregateKind: "journal", AggregateID: entry.ID,
			Owner:      Owner{Scope: MemoryScope(entry.Scope), UserID: entry.UserID, SessionID: entry.SessionID},
			ChangeKind: "appended", Revision: 1, SourceEpisode: entry.EpisodeID,
		}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit append journal: %w", err)
	}
	committed = true
	return nil
}

func (s *Store) ListJournal(ctx context.Context, sinceOccurredAt string, limit int) ([]JournalEntry, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	ctx = s.withSecretCodec(ctx)
	if limit <= 0 {
		limit = 20
	}
	query := `
		SELECT id, episode_id, kind, summary, detail, occurred_at, rollup_id,
		       scope, user_id, session_id, sensitivity, actor_type,
		       encrypted_payload, encryption_key_id, encryption_nonce, encryption_version
		FROM journal`
	var where []string
	var args []any
	if sinceOccurredAt != "" {
		where = append(where, "occurred_at >= ?")
		args = append(args, sinceOccurredAt)
	}
	policySQL, policyArgs := journalReadPolicy(ctx, "")
	where = append(where, policySQL)
	args = append(args, policyArgs...)
	query += ` WHERE ` + strings.Join(where, " AND ")
	query += ` ORDER BY occurred_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list journal: %w", err)
	}
	defer rows.Close()

	var out []JournalEntry
	for rows.Next() {
		entry, err := scanJournalEntry(ctx, rows)
		if err != nil {
			return nil, fmt.Errorf("scan journal entry: %w", err)
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate journal: %w", err)
	}
	return out, nil
}

// ListOutcomes returns up to limit episode-outcome journal entries (kind="outcome"),
// newest first. Unlike ListJournal it is window-independent over outcomes: the
// distill detection job needs to see recurring patterns across many episodes, and a
// fixed all-kinds slice lets accumulating decision/fact/correction rows crowd
// outcomes out so a pattern that recurs across time is never co-visible in one scan.
// Filtering to kind="outcome" in SQL keeps the last N outcomes regardless of other
// journal growth.
func (s *Store) ListOutcomes(ctx context.Context, limit int) ([]JournalEntry, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	ctx = s.withSecretCodec(ctx)
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, episode_id, kind, summary, detail, occurred_at, rollup_id,
		       scope, user_id, session_id, sensitivity, actor_type,
		       encrypted_payload, encryption_key_id, encryption_nonce, encryption_version
		FROM journal
		WHERE kind = 'outcome' AND `+mustJournalReadPolicy(ctx, "")+`
		ORDER BY occurred_at DESC, id DESC LIMIT ?`, append(journalReadPolicyArgs(ctx, ""), limit)...)
	if err != nil {
		return nil, fmt.Errorf("list outcomes: %w", err)
	}
	defer rows.Close()

	var out []JournalEntry
	for rows.Next() {
		entry, err := scanJournalEntry(ctx, rows)
		if err != nil {
			return nil, fmt.Errorf("scan outcome entry: %w", err)
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate outcomes: %w", err)
	}
	return out, nil
}

// ListDistillCandidatesWithoutDraft returns up to limit distill-candidate journal
// entries that do NOT yet have a draft marker, oldest first so the longest-waiting
// candidate is promoted before newer ones. A candidate is a kind="decision" entry
// whose summary begins "distill candidate: " (written by the distill sleep job); its
// draft marker is the entry with id "distill_draft_<candidate id>" (written by the
// distill-promote job after it stages or skips the candidate). This is
// window-independent: it filters in SQL over the whole journal, so a candidate is
// never starved by journal growth pushing it out of a recent-N slice. The
// "distill candidate: " / "distill_draft_" prefixes are the on-disk contract shared
// with internal/sleep; a regression there is caught by this method's test.
func (s *Store) ListDistillCandidatesWithoutDraft(ctx context.Context, limit int) ([]JournalEntry, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	ctx = s.withSecretCodec(ctx)
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, c.episode_id, c.kind, c.summary, c.detail, c.occurred_at, c.rollup_id,
		       c.scope, c.user_id, c.session_id, c.sensitivity, c.actor_type,
		       c.encrypted_payload, c.encryption_key_id, c.encryption_nonce, c.encryption_version
		FROM journal c
		WHERE c.kind = 'decision'
		  AND c.summary LIKE 'distill candidate: %'
		  AND `+mustJournalReadPolicy(ctx, "c.")+`
		  AND NOT EXISTS (SELECT 1 FROM journal m WHERE m.id = 'distill_draft_' || c.id)
		ORDER BY c.occurred_at ASC, c.id ASC
		LIMIT ?`, append(journalReadPolicyArgs(ctx, "c."), limit)...)
	if err != nil {
		return nil, fmt.Errorf("list distill candidates: %w", err)
	}
	defer rows.Close()

	var out []JournalEntry
	for rows.Next() {
		entry, err := scanJournalEntry(ctx, rows)
		if err != nil {
			return nil, fmt.Errorf("scan distill candidate: %w", err)
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate distill candidates: %w", err)
	}
	return out, nil
}

// UnrolledBeyond returns journal entries eligible to be folded into a rollup:
// regular (non-rollup) entries not yet rolled up, EXCEPT the most
// recent keepRecent of them, which stay raw so the recent window keeps full
// detail. Compatibility kind=fact rows and prior rollups are never folded.
// Results are oldest-first (a natural reading order for a summary);
// limit caps how many are folded in one pass.
func (s *Store) UnrolledBeyond(ctx context.Context, keepRecent, limit int) ([]JournalEntry, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	ctx = s.withSecretCodec(ctx)
	if keepRecent < 0 {
		keepRecent = 0
	}
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `
		WITH ranked AS (
			SELECT id, episode_id, kind, summary, detail, occurred_at, rollup_id,
			       scope, user_id, session_id, sensitivity, actor_type,
			       encrypted_payload, encryption_key_id, encryption_nonce, encryption_version,
			       ROW_NUMBER() OVER (
			           PARTITION BY scope, user_id, session_id
			           ORDER BY occurred_at DESC, id DESC
			       ) AS owner_rank
			FROM journal
			WHERE rollup_id = '' AND kind NOT IN ('fact', 'rollup')
			  AND `+mustJournalReadPolicy(ctx, "")+`
		), eligible AS (
			SELECT * FROM ranked WHERE owner_rank > ?
		), selected_owner AS (
			SELECT scope, user_id, session_id, MIN(occurred_at) AS oldest
			FROM eligible
			GROUP BY scope, user_id, session_id
			ORDER BY oldest ASC, scope ASC, user_id ASC, session_id ASC
			LIMIT 1
		)
		SELECT e.id, e.episode_id, e.kind, e.summary, e.detail, e.occurred_at,
		       e.rollup_id, e.scope, e.user_id, e.session_id, e.sensitivity, e.actor_type,
		       e.encrypted_payload, e.encryption_key_id, e.encryption_nonce, e.encryption_version
		FROM eligible e
		JOIN selected_owner o USING (scope, user_id, session_id)
		ORDER BY e.occurred_at ASC, e.id ASC
		LIMIT ?`, append(journalReadPolicyArgs(ctx, ""), keepRecent, limit)...)
	if err != nil {
		return nil, fmt.Errorf("list unrolled journal: %w", err)
	}
	defer rows.Close()

	var out []JournalEntry
	for rows.Next() {
		entry, err := scanJournalEntry(ctx, rows)
		if err != nil {
			return nil, fmt.Errorf("scan journal entry: %w", err)
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate journal: %w", err)
	}
	return out, nil
}

// Rollup folds the given journal entries into one summary: it appends a single
// kind="rollup" entry and stamps each folded entry's rollup_id so they are not
// folded again. It is atomic (one transaction) and non-destructive — folded
// entries are tagged, never deleted, so their detail stays recoverable. Returns
// the new rollup id.
func (s *Store) Rollup(ctx context.Context, summary string, foldedIDs []string) (string, error) {
	if err := s.ensure(); err != nil {
		return "", err
	}
	if strings.TrimSpace(summary) == "" {
		return "", fmt.Errorf("rollup requires a summary")
	}
	if len(foldedIDs) == 0 {
		return "", fmt.Errorf("rollup requires at least one entry to fold")
	}
	rollupID := "rollup_" + uuid.NewString()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin rollup transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	owner, err := rollupOwner(ctx, tx, foldedIDs)
	if err != nil {
		return "", err
	}
	if err := appendJournal(ctx, tx, JournalEntry{
		ID: rollupID, Kind: "rollup", Summary: "Journal rollup", Detail: summary,
		Scope: string(owner.Scope), UserID: owner.UserID, SessionID: owner.SessionID,
		Sensitivity: owner.Sensitivity, ActorType: ActorSleep,
	}); err != nil {
		return "", err
	}
	args := make([]any, 0, len(foldedIDs)+1)
	args = append(args, rollupID)
	for _, id := range foldedIDs {
		args = append(args, id)
	}
	// Re-assert eligibility in the UPDATE itself: only fold rows still untagged and
	// still regular (not a compatibility fact/rollup), so a stale id can never
	// overwrite an existing tag. The whole rollup is rolled back
	// if the eligible set changed since selection, so the summary never claims to
	// cover entries it did not tag.
	res, err := tx.ExecContext(ctx,
		`UPDATE journal SET rollup_id = ? WHERE rollup_id = '' AND kind NOT IN ('fact', 'rollup') AND id IN (`+placeholders(len(foldedIDs))+`)`, args...)
	if err != nil {
		return "", fmt.Errorf("tag folded entries: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("rollup rows affected: %w", err)
	}
	if int(affected) != len(foldedIDs) {
		return "", fmt.Errorf("rollup eligibility changed: tagged %d of %d entries", affected, len(foldedIDs))
	}
	if err := appendWorldChange(ctx, tx, WorldChange{
		AggregateKind: "journal", AggregateID: rollupID, Owner: ownerFromMemory(owner),
		ChangeKind: "rollup_created", Revision: 1,
	}); err != nil {
		return "", err
	}

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit rollup: %w", err)
	}
	committed = true
	return rollupID, nil
}

func (s *Store) CommitmentsDigest(ctx context.Context, dueWithin string) (string, error) {
	if err := s.ensure(); err != nil {
		return "", err
	}
	ctx = s.withSecretCodec(ctx)
	commitments, err := s.listCommitments(ctx, []string{"active"}, dueWithin, 20)
	if err != nil {
		return "", err
	}
	lines := make([]string, 0, len(commitments))
	for _, c := range commitments {
		due := c.DueAt
		if due == "" {
			due = "no due"
		}
		lines = append(lines, fmt.Sprintf("%s/%s/%s/%s", compactLine(c.Kind), compactLine(c.Title), compactLine(c.State), compactLine(due)))
	}
	return strings.Join(lines, "\n"), nil
}

type Identity struct {
	Dir string
}

func (i Identity) Digest() string {
	data, err := os.ReadFile(filepath.Join(i.Dir, "digest.md"))
	if err != nil {
		return ""
	}
	return string(data)
}

func (i Identity) EnsureDir() error {
	if err := os.MkdirAll(i.Dir, 0o755); err != nil {
		return fmt.Errorf("ensure identity dir: %w", err)
	}
	return nil
}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func (s *Store) ensure() error {
	if s == nil || s.db == nil {
		return fmt.Errorf("world store unavailable")
	}
	return nil
}

func applyMutations(ctx context.Context, exec sqlExecer, episodeID string, muts []Mutation, owner OutcomeMeta) error {
	implicitMemoryWrites := 0
	const implicitMemoryWriteLimit = 3
	for ordinal, mut := range muts {
		switch mut.Op {
		case "commitment.create":
			var c Commitment
			if err := json.Unmarshal(mut.Body, &c); err != nil {
				return fmt.Errorf("decode commitment.create: %w", err)
			}
			c.SourceEpisode = episodeID
			stampCommitmentOwner(&c, owner)
			if c.ID == "" {
				c.ID = "commitment_" + uuid.NewString()
			}
			if err := createCommitment(ctx, exec, c); err != nil {
				return err
			}
			if err := appendWorldChange(ctx, exec, WorldChange{
				AggregateKind: "commitment", AggregateID: c.ID,
				Owner:      Owner{Scope: c.Scope, UserID: c.UserID, SessionID: c.SessionID},
				ChangeKind: "created", Revision: 1, SourceEpisode: episodeID,
			}); err != nil {
				return err
			}
		case "commitment.update":
			set, err := decodeUpdate(mut.Body)
			if err != nil {
				return fmt.Errorf("decode commitment.update: %w", err)
			}
			id := strings.TrimSpace(mut.Target)
			if id == "" {
				id = stringFromUpdate(set, "id", "ID")
			}
			delete(set, "id")
			delete(set, "ID")
			if err := commitmentWritableToOutcomeOwner(ctx, exec, id, owner); err != nil {
				return err
			}
			expectedRevision := intFromUpdate(set, "expected_revision", "expectedRevision", "ExpectedRevision")
			delete(set, "expected_revision")
			delete(set, "expectedRevision")
			delete(set, "ExpectedRevision")
			if expectedRevision == 0 {
				current, err := commitmentOwnerByID(ctx, exec, id)
				if err != nil {
					return err
				}
				expectedRevision = current.Revision
			}
			if err := updateCommitment(ctx, exec, id, set, episodeID, true, expectedRevision); err != nil {
				return err
			}
			commitment, err := commitmentOwnerByID(ctx, exec, id)
			if err != nil {
				return err
			}
			if err := appendWorldChange(ctx, exec, WorldChange{
				AggregateKind: "commitment", AggregateID: id,
				Owner:      Owner{Scope: commitment.Scope, UserID: commitment.UserID, SessionID: commitment.SessionID},
				ChangeKind: "updated", Revision: commitment.Revision, SourceEpisode: episodeID,
			}); err != nil {
				return err
			}
		case "journal.append":
			var entry JournalEntry
			if err := json.Unmarshal(mut.Body, &entry); err != nil {
				return fmt.Errorf("decode journal.append: %w", err)
			}
			entry.EpisodeID = episodeID
			stampJournalOwner(&entry, owner)
			if entry.ID == "" {
				entry.ID = "journal_" + uuid.NewString()
			}
			if err := appendJournal(ctx, exec, entry); err != nil {
				return err
			}
			if err := appendWorldChange(ctx, exec, WorldChange{
				AggregateKind: "journal", AggregateID: entry.ID,
				Owner:      Owner{Scope: MemoryScope(entry.Scope), UserID: entry.UserID, SessionID: entry.SessionID},
				ChangeKind: "appended", Revision: 1, SourceEpisode: episodeID,
			}); err != nil {
				return err
			}
		case "memory.remember":
			var record MemoryRecord
			if err := json.Unmarshal(mut.Body, &record); err != nil {
				return fmt.Errorf("decode memory.remember: %w", err)
			}
			if record.SourceEpisode == "" {
				record.SourceEpisode = episodeID
			}
			if record.Source == "" {
				record.Source = "episode"
			}
			stampMemoryOwner(&record, owner)
			write := MemoryWriteContext{
				Actor: owner.Actor, EvidenceType: owner.EvidenceType, EvidenceRef: owner.EvidenceRef,
				ExplicitUserIntent: owner.ExplicitMemoryIntent, SourceEpisode: episodeID,
				ImplicitWrites: implicitMemoryWrites, ImplicitWriteLimit: implicitMemoryWriteLimit,
				RelatedMemoryID: strings.TrimSpace(mut.Target), RelationHint: mut.RelationHint,
				ExpectedRevision: mut.ExpectedRevision, Reason: compactLine(mut.Reason),
			}
			if _, err := applyMemoryWrite(ctx, exec, record, write); err != nil {
				return err
			}
			if write.Actor == ActorModel && !write.ExplicitUserIntent {
				implicitMemoryWrites++
			}
		case "memory.supersede":
			if mut.RelationHint != "" && mut.RelationHint != RelationSupersedes {
				return fmt.Errorf("memory.supersede only accepts the supersedes relation")
			}
			var replacement MemoryRecord
			if err := json.Unmarshal(mut.Body, &replacement); err != nil {
				return fmt.Errorf("decode memory.supersede: %w", err)
			}
			if replacement.SourceEpisode == "" {
				replacement.SourceEpisode = episodeID
			}
			if replacement.Source == "" {
				replacement.Source = "episode"
			}
			oldID := strings.TrimSpace(mut.Target)
			if err := memoryWritableToOutcomeOwner(ctx, exec, oldID, owner); err != nil {
				return err
			}
			write := MemoryWriteContext{
				Actor: owner.Actor, EvidenceType: owner.EvidenceType, EvidenceRef: owner.EvidenceRef,
				ExplicitUserIntent: owner.ExplicitMemoryIntent, SourceEpisode: episodeID,
				ImplicitWrites: implicitMemoryWrites, ImplicitWriteLimit: implicitMemoryWriteLimit,
				RelatedMemoryID: oldID, RelationHint: RelationSupersedes,
				ExpectedRevision: mut.ExpectedRevision, Reason: compactLine(mut.Reason),
			}
			replacement.SupersedesID = oldID
			policy := EvaluateMemoryWrite(replacement, write)
			if policy.Decision != WriteRemember {
				if _, err := applyMemoryWrite(ctx, exec, policy.Record, write); err != nil {
					return err
				}
				if write.Actor == ActorModel && !write.ExplicitUserIntent {
					implicitMemoryWrites++
				}
				continue
			}
			if write.Actor == ActorModel && !write.ExplicitUserIntent {
				implicitMemoryWrites++
			}
			oldRecord, err := memoryOwnerByID(ctx, exec, oldID)
			if err != nil {
				return err
			}
			expectedRevision := mut.ExpectedRevision
			if expectedRevision == 0 {
				expectedRevision = oldRecord.Revision
			}
			newID, _, err := supersedeMemoryAtRevision(ctx, exec, oldID, expectedRevision, policy.Record)
			if err != nil {
				return err
			}
			newRecord, err := memoryOwnerByID(ctx, exec, newID)
			if err != nil {
				return err
			}
			oldRecord, err = memoryOwnerByID(ctx, exec, oldID)
			if err != nil {
				return err
			}
			oldRevision, newRevision := oldRecord.Revision, newRecord.Revision
			if err := appendMemoryRecordEvidence(ctx, exec, newRecord, MemoryEvidence{
				EvidenceType: policy.WriteContext.EvidenceType,
				EvidenceRef:  policy.WriteContext.EvidenceRef, Actor: policy.WriteContext.Actor,
				SourceEpisode: episodeID, Confidence: newRecord.Confidence,
			}); err != nil {
				return err
			}
			if err := appendMemoryDecision(ctx, exec, newID, "", WriteRemember,
				[]string{"explicit_supersede"}, policy.WriteContext); err != nil {
				return err
			}
			if err := appendMemoryRelation(ctx, exec, MemoryRelation{
				LeftMemoryID: newID, RightMemoryID: oldID, RelationType: RelationSupersedes,
				DecisionState: "accepted", Confidence: 1, Reason: conflictReason(write, "explicit memory supersede"),
				LeftRevision: newRevision, RightRevision: oldRevision,
			}); err != nil {
				return err
			}
			for _, change := range []WorldChange{
				{AggregateKind: "memory", AggregateID: oldID, Owner: ownerFromMemory(oldRecord), ChangeKind: "superseded", Revision: oldRevision, SourceEpisode: episodeID},
				{AggregateKind: "memory", AggregateID: newID, Owner: ownerFromMemory(newRecord), ChangeKind: "replacement_created", Revision: newRevision, SourceEpisode: episodeID},
			} {
				if err := appendWorldChange(ctx, exec, change); err != nil {
					return err
				}
			}
			if err := appendJournal(ctx, exec, JournalEntry{
				EpisodeID: episodeID, Kind: "correction",
				Summary: fmt.Sprintf("Memory %s superseded by %s", oldID, newID),
				Detail:  compactLine(mut.Reason),
				Scope:   string(oldRecord.Scope), UserID: oldRecord.UserID, SessionID: oldRecord.SessionID,
				Sensitivity: stricterMemorySensitivity(oldRecord.Sensitivity, newRecord.Sensitivity),
				ActorType:   policy.WriteContext.Actor,
			}); err != nil {
				return err
			}
		case "memory.restore":
			id := strings.TrimSpace(mut.Target)
			if mut.ExpectedRevision <= 0 {
				return fmt.Errorf("memory.restore requires expected_revision")
			}
			if err := memoryWritableToOutcomeOwner(ctx, exec, id, owner); err != nil {
				return err
			}
			restored, err := restoreMemoryAtRevision(ctx, exec, id, mut.ExpectedRevision)
			if err != nil {
				return err
			}
			write := MemoryWriteContext{
				Actor: owner.Actor, EvidenceType: owner.EvidenceType, EvidenceRef: owner.EvidenceRef,
				ExplicitUserIntent: owner.ExplicitMemoryIntent, SourceEpisode: episodeID,
				ExpectedRevision: mut.ExpectedRevision, Reason: compactLine(mut.Reason),
			}
			if err := appendMemoryDecision(ctx, exec, id, "", WriteRemember,
				[]string{"restored_from_grace"}, write); err != nil {
				return err
			}
			if err := appendWorldChange(ctx, exec, WorldChange{
				AggregateKind: "memory", AggregateID: id, Owner: ownerFromMemory(restored),
				ChangeKind: "restored", Revision: restored.Revision, SourceEpisode: episodeID,
			}); err != nil {
				return err
			}
			if err := appendJournal(ctx, exec, JournalEntry{
				EpisodeID: episodeID, Kind: "correction", Summary: "Memory restored: " + id,
				Detail: compactLine(mut.Reason), Scope: string(restored.Scope), UserID: restored.UserID,
				SessionID: restored.SessionID, Sensitivity: restored.Sensitivity, ActorType: owner.Actor,
			}); err != nil {
				return err
			}
		case "memory.purge":
			id := strings.TrimSpace(mut.Target)
			if mut.ExpectedRevision <= 0 || compactLine(mut.Reason) == "" {
				return fmt.Errorf("memory.purge requires expected_revision and reason")
			}
			if err := memoryWritableToOutcomeOwner(ctx, exec, id, owner); err != nil {
				return err
			}
			actor := owner.Actor
			if actor == ActorUnknown {
				actor = ActorUser
			}
			if err := hardPurgeMemory(ctx, exec, id, mut.ExpectedRevision, mut.Reason, actor); err != nil {
				return err
			}
		case "memory.forget":
			id := strings.TrimSpace(mut.Target)
			if err := memoryWritableToOutcomeOwner(ctx, exec, id, owner); err != nil {
				return err
			}
			if _, err := forgetMemoryAtRevision(ctx, exec, id, MemoryForgotten, mut.ExpectedRevision); err != nil {
				return err
			}
			forgotten, err := memoryOwnerByID(ctx, exec, id)
			if err != nil {
				return err
			}
			if err := appendWorldChange(ctx, exec, WorldChange{
				AggregateKind: "memory", AggregateID: id, Owner: ownerFromMemory(forgotten),
				ChangeKind: "forgotten", Revision: forgotten.Revision, SourceEpisode: episodeID,
			}); err != nil {
				return err
			}
			correction := JournalEntry{
				EpisodeID:   episodeID,
				Kind:        "correction",
				Summary:     "Memory forgotten: " + id,
				Detail:      compactLine(mut.Reason),
				Sensitivity: forgotten.Sensitivity,
				ActorType:   owner.Actor,
			}
			stampJournalOwner(&correction, owner)
			if err := appendJournal(ctx, exec, correction); err != nil {
				return err
			}
		case "fact.upsert":
			var entry JournalEntry
			if err := json.Unmarshal(mut.Body, &entry); err != nil {
				return fmt.Errorf("decode fact.upsert: %w", err)
			}
			content := entry.Detail
			if strings.TrimSpace(content) == "" {
				content = entry.Summary
			}
			record := MemoryRecord{
				ID: entry.ID, Kind: MemorySemantic,
				Title: entry.Summary, Content: content, Source: "fact_compat",
				SourceEpisode: episodeID, Sensitivity: entry.Sensitivity,
				ActorType: owner.Actor,
			}
			stampMemoryOwner(&record, owner)
			write := MemoryWriteContext{
				Actor: owner.Actor, EvidenceType: owner.EvidenceType, EvidenceRef: owner.EvidenceRef,
				ExplicitUserIntent: owner.ExplicitMemoryIntent, SourceEpisode: episodeID,
				ImplicitWrites: implicitMemoryWrites, ImplicitWriteLimit: implicitMemoryWriteLimit,
			}
			policy := EvaluateMemoryWrite(record, write)
			if policy.Decision != WriteRemember {
				if _, err := applyMemoryWrite(ctx, exec, record, write); err != nil {
					return err
				}
				if write.Actor == ActorModel && !write.ExplicitUserIntent {
					implicitMemoryWrites++
				}
				continue
			}
			if write.Actor == ActorModel && !write.ExplicitUserIntent {
				implicitMemoryWrites++
			}
			record, err := NormalizeMemoryRecord(policy.Record)
			if err != nil {
				return err
			}
			if entry.ID != "" {
				var auditRows int
				if err := queryRowContext(ctx, exec, `SELECT COUNT(1) FROM journal WHERE id = ?`, entry.ID).Scan(&auditRows); err != nil {
					return fmt.Errorf("check fact id against journal: %w", err)
				}
				if auditRows > 0 {
					return fmt.Errorf("fact.upsert id %q belongs to an append-only journal row", entry.ID)
				}
			}
			expectedRevision := mut.ExpectedRevision
			if entry.ID != "" {
				var existing int
				if err := queryRowContext(ctx, exec,
					`SELECT COUNT(1) FROM memories WHERE id = ?`, entry.ID).Scan(&existing); err != nil {
					return fmt.Errorf("check fact.upsert memory target: %w", err)
				}
				if existing > 0 {
					if err := memoryWritableToOutcomeOwner(ctx, exec, entry.ID, owner); err != nil {
						return err
					}
					current, err := memoryLifecycleRecordByID(ctx, exec, entry.ID)
					if err != nil {
						return err
					}
					if expectedRevision == 0 {
						expectedRevision = current.Revision
					}
					record.Sensitivity = stricterMemorySensitivity(current.Sensitivity, record.Sensitivity)
				}
			}
			if err := upsertMemoryByIDAtRevision(ctx, exec, record, expectedRevision); err != nil {
				return err
			}
			stored, err := memoryOwnerByID(ctx, exec, record.ID)
			if err != nil {
				return err
			}
			if err := appendMemoryRecordEvidence(ctx, exec, stored, MemoryEvidence{
				EvidenceType: policy.WriteContext.EvidenceType,
				EvidenceRef:  policy.WriteContext.EvidenceRef, Actor: policy.WriteContext.Actor,
				SourceEpisode: episodeID, Confidence: stored.Confidence,
			}); err != nil {
				return err
			}
			if err := appendMemoryDecision(ctx, exec, stored.ID, "", WriteRemember,
				[]string{"fact_compat"}, policy.WriteContext); err != nil {
				return err
			}
			if err := appendWorldChange(ctx, exec, WorldChange{
				AggregateKind: "memory", AggregateID: stored.ID, Owner: ownerFromMemory(stored),
				ChangeKind: "fact_compat_upserted", Revision: stored.Revision, SourceEpisode: episodeID,
			}); err != nil {
				return err
			}
		case "fact.delete":
			id := strings.TrimSpace(mut.Target)
			if id == "" {
				return fmt.Errorf("fact.delete requires a non-empty target id")
			}
			var n int
			if err := queryRowContext(ctx, exec, `SELECT COUNT(1) FROM memories WHERE id = ?`, id).Scan(&n); err != nil {
				return fmt.Errorf("check fact.delete target: %w", err)
			}
			if n > 0 {
				if err := memoryWritableToOutcomeOwner(ctx, exec, id, owner); err != nil {
					return err
				}
				forgotten, err := forgetMemoryAtRevision(ctx, exec, id, MemoryForgotten, 0)
				if err != nil {
					return err
				}
				if err := appendWorldChange(ctx, exec, WorldChange{
					AggregateKind: "memory", AggregateID: id, Owner: ownerFromMemory(forgotten),
					ChangeKind: "fact_compat_forgotten", Revision: forgotten.Revision, SourceEpisode: episodeID,
				}); err != nil {
					return err
				}
			}
		case "identity.write":
			if err := enqueueIdentityWrite(ctx, exec, episodeID, ordinal, mut); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown world mutation op %q", mut.Op)
		}
	}
	return nil
}

func stampMemoryOwner(record *MemoryRecord, owner OutcomeMeta) {
	if record == nil {
		return
	}
	if owner.Sensitivity != "" {
		record.Sensitivity = stricterMemorySensitivity(record.Sensitivity, owner.Sensitivity)
	}
	if owner.UserID != "" && owner.Actor != ActorAdmin && owner.Actor != ActorSystem {
		if record.Scope == MemoryScopeSession && owner.SessionID != "" {
			record.Scope = MemoryScopeSession
			record.UserID, record.SessionID = owner.UserID, owner.SessionID
		} else {
			record.Scope = MemoryScopeUser
			record.UserID, record.SessionID = owner.UserID, ""
		}
		return
	}
	if record.Scope == "" {
		switch {
		case owner.Scope != "":
			record.Scope = owner.Scope
		case owner.UserID != "":
			record.Scope = MemoryScopeUser
		default:
			record.Scope = MemoryScopeGlobal
		}
	}
	switch record.Scope {
	case MemoryScopeSession:
		record.UserID = owner.UserID
		record.SessionID = owner.SessionID
	case MemoryScopeUser:
		record.UserID = owner.UserID
		record.SessionID = ""
	case MemoryScopeGlobal:
		record.UserID = ""
		record.SessionID = ""
	}
}

func stampJournalOwner(entry *JournalEntry, owner OutcomeMeta) {
	if entry == nil {
		return
	}
	if owner.Sensitivity != "" {
		entry.Sensitivity = stricterMemorySensitivity(entry.Sensitivity, owner.Sensitivity)
	}
	if owner.UserID != "" && owner.Actor != ActorAdmin && owner.Actor != ActorSystem {
		if MemoryScope(entry.Scope) == MemoryScopeSession && owner.SessionID != "" {
			entry.Scope = string(MemoryScopeSession)
			entry.UserID, entry.SessionID = owner.UserID, owner.SessionID
		} else {
			entry.Scope = string(MemoryScopeUser)
			entry.UserID, entry.SessionID = owner.UserID, ""
		}
	} else if entry.Scope == "" {
		if owner.Scope != "" {
			entry.Scope = string(owner.Scope)
		} else if owner.UserID != "" {
			entry.Scope = string(MemoryScopeUser)
		} else {
			entry.Scope = string(MemoryScopeGlobal)
		}
	}
	switch MemoryScope(entry.Scope) {
	case MemoryScopeSession:
		entry.UserID = owner.UserID
		entry.SessionID = owner.SessionID
	case MemoryScopeUser:
		entry.UserID = owner.UserID
		entry.SessionID = ""
	case MemoryScopeGlobal:
		entry.UserID = ""
		entry.SessionID = ""
	}
	if entry.Sensitivity == "" {
		entry.Sensitivity = owner.Sensitivity
		if entry.Sensitivity == "" {
			entry.Sensitivity = MemoryPublic
		}
	}
	if entry.ActorType == "" {
		entry.ActorType = owner.Actor
	}
}

func stampCommitmentOwner(commitment *Commitment, owner OutcomeMeta) {
	if commitment == nil {
		return
	}
	if owner.Sensitivity != "" {
		commitment.Sensitivity = stricterMemorySensitivity(commitment.Sensitivity, owner.Sensitivity)
	}
	if owner.UserID != "" && owner.Actor != ActorAdmin && owner.Actor != ActorSystem {
		if commitment.Scope == MemoryScopeSession && owner.SessionID != "" {
			commitment.Scope = MemoryScopeSession
			commitment.UserID, commitment.SessionID = owner.UserID, owner.SessionID
		} else {
			commitment.Scope = MemoryScopeUser
			commitment.UserID, commitment.SessionID = owner.UserID, ""
		}
	} else if commitment.Scope == "" {
		if owner.Scope != "" {
			commitment.Scope = owner.Scope
		} else if owner.UserID != "" {
			commitment.Scope = MemoryScopeUser
		} else {
			commitment.Scope = MemoryScopeGlobal
		}
	}
	switch commitment.Scope {
	case MemoryScopeSession:
		commitment.UserID, commitment.SessionID = owner.UserID, owner.SessionID
	case MemoryScopeUser:
		commitment.UserID, commitment.SessionID = owner.UserID, ""
	case MemoryScopeGlobal:
		commitment.UserID, commitment.SessionID = "", ""
	}
	if commitment.Sensitivity == "" {
		commitment.Sensitivity = owner.Sensitivity
		if commitment.Sensitivity == "" {
			commitment.Sensitivity = MemoryPublic
		}
	}
	if commitment.Revision <= 0 {
		commitment.Revision = 1
	}
}

func createCommitment(ctx context.Context, exec sqlExecer, c Commitment) error {
	if c.ID == "" {
		c.ID = "commitment_" + uuid.NewString()
	}
	if c.State == "" {
		c.State = "active"
	}
	owner, err := (Owner{Scope: c.Scope, UserID: c.UserID, SessionID: c.SessionID}).Normalize()
	if err != nil {
		return fmt.Errorf("normalize commitment owner: %w", err)
	}
	c.Scope, c.UserID, c.SessionID = owner.Scope, owner.UserID, owner.SessionID
	if c.Sensitivity == "" {
		c.Sensitivity = MemoryPublic
	}
	if c.Revision <= 0 {
		c.Revision = 1
	}
	storage, err := prepareCommitmentStorage(ctx, c)
	if err != nil {
		return err
	}
	_, err = exec.ExecContext(ctx, `
		INSERT INTO commitments
			(id, kind, title, body, state, due_at, horizon, source_episode,
			 scope, user_id, session_id, sensitivity, revision, encrypted_payload,
			 encryption_key_id, encryption_nonce, encryption_version)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		storage.ID, storage.Kind, storage.Title, storage.Body, storage.State,
		nullableDue(storage.DueAt), storage.Horizon, storage.SourceEpisode,
		storage.Scope, storage.UserID, storage.SessionID, storage.Sensitivity, storage.Revision,
		storage.encryptedPayload, storage.encryptionKeyID, storage.encryptionNonce,
		storage.encryptionVersion)
	if err != nil {
		return fmt.Errorf("create commitment: %w", err)
	}
	return nil
}

func updateCommitment(ctx context.Context, exec sqlExecer, id string, set map[string]any, sourceEpisode string, stampSource bool, expectedRevision int) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("commitment id is required")
	}
	normalized := make(map[string]any, len(set)+1)
	for key, value := range set {
		column, ok := commitmentUpdateColumn(key)
		if !ok {
			return fmt.Errorf("commitment field %q is not updatable", key)
		}
		if column == "due_at" {
			value = nullableDueValue(value)
		}
		normalized[column] = value
	}
	if stampSource {
		normalized["source_episode"] = sourceEpisode
	}
	current, err := commitmentOwnerByID(ctx, exec, id)
	if err != nil {
		return fmt.Errorf("read commitment for update: %w", err)
	}
	if value, ok := normalized["title"]; ok {
		title, ok := value.(string)
		if !ok {
			return fmt.Errorf("commitment title must be a string")
		}
		current.Title = title
	}
	if value, ok := normalized["body"]; ok {
		body, ok := value.(string)
		if !ok {
			return fmt.Errorf("commitment body must be a string")
		}
		current.Body = body
	}
	if value, ok := normalized["horizon"]; ok {
		horizon, ok := value.(string)
		if !ok {
			return fmt.Errorf("commitment horizon must be a string")
		}
		current.Horizon = horizon
	}
	storage, err := prepareCommitmentStorage(ctx, current)
	if err != nil {
		return err
	}
	// Always rewrite the payload columns together. For a secret row this prevents
	// an update from putting new title/body plaintext beside an old envelope.
	normalized["title"] = storage.Title
	normalized["body"] = storage.Body
	normalized["horizon"] = storage.Horizon
	normalized["encrypted_payload"] = storage.encryptedPayload
	normalized["encryption_key_id"] = storage.encryptionKeyID
	normalized["encryption_nonce"] = storage.encryptionNonce
	normalized["encryption_version"] = storage.encryptionVersion

	order := []string{"title", "body", "state", "due_at", "horizon", "source_episode",
		"encrypted_payload", "encryption_key_id", "encryption_nonce", "encryption_version"}
	sets := make([]string, 0, len(normalized)+1)
	args := make([]any, 0, len(normalized)+1)
	for _, column := range order {
		value, ok := normalized[column]
		if !ok {
			continue
		}
		sets = append(sets, column+" = ?")
		args = append(args, value)
	}
	sets = append(sets, "revision = revision + 1", "updated_at = CURRENT_TIMESTAMP")
	args = append(args, id)

	query := `UPDATE commitments SET ` + strings.Join(sets, ", ") + ` WHERE id = ?`
	if expectedRevision > 0 {
		query += ` AND revision = ?`
		args = append(args, expectedRevision)
	}
	result, err := exec.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("update commitment: %w", err)
	}
	if rows, err := result.RowsAffected(); err == nil && rows == 0 {
		if expectedRevision > 0 {
			return fmt.Errorf("commitment %q changed since revision %d", id, expectedRevision)
		}
		return fmt.Errorf("commitment %q not found", id)
	}
	return nil
}

// claimOutcomeJournal inserts the deterministic outcome marker for an episode and
// reports whether this call inserted it (true) or it already existed (false). The
// id is "journal_outcome_<episodeID>" with INSERT OR IGNORE, so it doubles as an
// idempotency claim: a false return means the episode's outcome was already
// recorded and the caller must not re-apply its world writes.
func claimOutcomeJournal(ctx context.Context, exec sqlExecer, episodeID string, summary string, meta OutcomeMeta) (bool, error) {
	// Detail encodes one per-episode signal, by precedence (salvaged > auto_closed >
	// tool_failures > unverified_actions). Each is independently an exclusion signal
	// downstream (distill), so which one wins the single detail slot does not change
	// any decision — it only picks what is displayed (auto_closed never co-occurs
	// with the others: a no-tool turn has no tool failures or actions). Salvaged
	// is preserved byte-exact for backward compatibility; a fully clean, fully
	// verified episode records "" exactly as before.
	detail := ""
	switch {
	case meta.Salvaged:
		detail = "salvaged=true"
	case meta.AutoClosed:
		detail = "auto_closed=true"
	case meta.ToolFailures > 0:
		detail = fmt.Sprintf("tool_failures=%d", meta.ToolFailures)
	case meta.UnverifiedActions > 0:
		detail = fmt.Sprintf("unverified_actions=%d", meta.UnverifiedActions)
	}
	scope, userID, sessionID := normalizedOutcomeOwner(meta)
	entry, err := prepareJournalStorage(ctx, JournalEntry{
		ID: "journal_outcome_" + episodeID, EpisodeID: episodeID, Kind: "outcome",
		Summary: summary, Detail: detail, Scope: scope, UserID: userID, SessionID: sessionID,
		Sensitivity: defaultSensitivity(meta.Sensitivity), ActorType: meta.Actor,
	})
	if err != nil {
		return false, err
	}
	res, err := exec.ExecContext(ctx, `
			INSERT OR IGNORE INTO journal
				(id, episode_id, kind, summary, detail, parent_episode_id, value_created_usd,
				 scope, user_id, session_id, sensitivity, actor_type, encrypted_payload,
				 encryption_key_id, encryption_nonce, encryption_version)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.ID, episodeID, entry.Kind, entry.Summary, entry.Detail,
		meta.ParentEpisodeID, meta.ValueCreatedUSD, entry.Scope, entry.UserID, entry.SessionID,
		entry.Sensitivity, entry.ActorType, entry.encryptedPayload, entry.encryptionKeyID,
		entry.encryptionNonce, entry.encryptionVersion)
	if err != nil {
		return false, fmt.Errorf("append outcome journal: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("append outcome journal: rows affected: %w", err)
	}
	return affected > 0, nil
}

func appendJournal(ctx context.Context, exec sqlExecer, entry JournalEntry) error {
	owner, err := (Owner{
		Scope:  MemoryScope(defaultJournalScope(entry.Scope)),
		UserID: entry.UserID, SessionID: entry.SessionID,
	}).Normalize()
	if err != nil {
		return fmt.Errorf("normalize journal owner: %w", err)
	}
	entry.Scope, entry.UserID, entry.SessionID = string(owner.Scope), owner.UserID, owner.SessionID
	if entry.Kind == "fact" {
		content := entry.Detail
		if strings.TrimSpace(content) == "" {
			content = entry.Summary
		}
		write := MemoryWriteContext{
			Actor: entry.ActorType, EvidenceType: EvidenceSystemDerived,
			EvidenceRef: entry.ID, SourceEpisode: entry.EpisodeID,
		}
		if write.Actor == ActorUnknown {
			write.Actor = ActorSystem
		}
		_, err := applyMemoryWrite(ctx, exec, MemoryRecord{
			ID: entry.ID, Kind: MemorySemantic, Scope: MemoryScope(defaultJournalScope(entry.Scope)),
			UserID: entry.UserID, SessionID: entry.SessionID,
			Title: entry.Summary, Content: content, Source: "fact_compat",
			SourceEpisode: entry.EpisodeID, ValidFrom: entry.OccurredAt,
			CreatedAt: entry.OccurredAt, UpdatedAt: entry.OccurredAt,
			Sensitivity: entry.Sensitivity, ActorType: write.Actor,
		}, write)
		return err
	}
	if entry.ID == "" {
		entry.ID = "journal_" + uuid.NewString()
	}
	storage, err := prepareJournalStorage(ctx, entry)
	if err != nil {
		return err
	}
	if entry.OccurredAt == "" {
		_, err := exec.ExecContext(ctx, `
				INSERT INTO journal
					(id, episode_id, kind, summary, detail, rollup_id, scope, user_id, session_id,
					 sensitivity, actor_type, encrypted_payload, encryption_key_id,
					 encryption_nonce, encryption_version)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			storage.ID, storage.EpisodeID, storage.Kind, storage.Summary, storage.Detail,
			storage.RollupID, storage.Scope, storage.UserID, storage.SessionID,
			storage.Sensitivity, storage.ActorType, storage.encryptedPayload,
			storage.encryptionKeyID, storage.encryptionNonce, storage.encryptionVersion)
		if err != nil {
			return fmt.Errorf("append journal: %w", err)
		}
		return nil
	}
	_, err = exec.ExecContext(ctx, `
			INSERT INTO journal
				(id, episode_id, kind, summary, detail, occurred_at, rollup_id, scope, user_id, session_id,
				 sensitivity, actor_type, encrypted_payload, encryption_key_id,
				 encryption_nonce, encryption_version)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		storage.ID, storage.EpisodeID, storage.Kind, storage.Summary, storage.Detail,
		storage.OccurredAt, storage.RollupID, storage.Scope, storage.UserID, storage.SessionID,
		storage.Sensitivity, storage.ActorType, storage.encryptedPayload,
		storage.encryptionKeyID, storage.encryptionNonce, storage.encryptionVersion)
	if err != nil {
		return fmt.Errorf("append journal: %w", err)
	}
	return nil
}

func defaultSensitivity(value MemorySensitivity) MemorySensitivity {
	if value == "" {
		return MemoryPublic
	}
	return value
}

func outcomeScope(meta OutcomeMeta) string {
	if meta.Scope != "" {
		return string(meta.Scope)
	}
	if meta.UserID != "" {
		return string(MemoryScopeUser)
	}
	return string(MemoryScopeGlobal)
}

func normalizedOutcomeOwner(meta OutcomeMeta) (scope, userID, sessionID string) {
	scope = outcomeScope(meta)
	switch MemoryScope(scope) {
	case MemoryScopeSession:
		return scope, meta.UserID, meta.SessionID
	case MemoryScopeUser:
		return scope, meta.UserID, ""
	default:
		return string(MemoryScopeGlobal), "", ""
	}
}

func defaultJournalScope(scope string) string {
	if scope == "" {
		return string(MemoryScopeGlobal)
	}
	return scope
}

func journalReadPolicy(ctx context.Context, prefix string) (string, []any) {
	access := DataAccessFromContext(ctx, UseToolSearch)
	var clauses []string
	var args []any
	if !access.AllOwners {
		visibility, visibilityArgs := worldMemoryVisibility(nil,
			access.Principal.SessionID, access.Principal.UserID, prefix)
		clauses = append(clauses, visibility)
		args = append(args, visibilityArgs...)
	}
	col := func(name string) string { return prefix + name }
	if !(DataHandlingPolicy{}).Allows(MemorySecret, access.Use, access.Principal, access.IncludeSecret) {
		clauses = append(clauses, col("sensitivity")+" != 'secret'")
	}
	if !access.Principal.Authenticated() && !access.AllOwners {
		clauses = append(clauses, col("sensitivity")+" != 'private'")
	}
	if len(clauses) == 0 {
		return "1=1", nil
	}
	return strings.Join(clauses, " AND "), args
}

// journalOwnerVisibility protects metadata-only existence and parent-link
// queries without requiring decryption access. A caller may learn that its own
// secret outcome exists (needed for idempotency) but cannot read its payload
// through this predicate.
func journalOwnerVisibility(ctx context.Context, prefix string) (string, []any) {
	access := DataAccessFromContext(ctx, UseToolSearch)
	if access.AllOwners {
		return "1=1", nil
	}
	return worldMemoryVisibility(nil, access.Principal.SessionID,
		access.Principal.UserID, prefix)
}

func mustJournalReadPolicy(ctx context.Context, prefix string) string {
	clause, _ := journalReadPolicy(ctx, prefix)
	return clause
}

func journalReadPolicyArgs(ctx context.Context, prefix string) []any {
	_, args := journalReadPolicy(ctx, prefix)
	return args
}

const commitmentSelect = `id, kind, title, body, state, horizon, source_episode,
	COALESCE(due_at, ''), scope, user_id, session_id, sensitivity,
	revision, created_at, updated_at, encrypted_payload, encryption_key_id,
	encryption_nonce, encryption_version`

func (s *Store) listCommitments(ctx context.Context, states []string, dueBefore string, limit int) ([]Commitment, error) {
	query := `SELECT ` + commitmentSelect + ` FROM commitments`
	var where []string
	var args []any
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners {
		visibility, visibilityArgs := worldMemoryVisibility(nil, access.Principal.SessionID, access.Principal.UserID, "")
		where = append(where, visibility)
		args = append(args, visibilityArgs...)
	}
	if !(DataHandlingPolicy{}).Allows(MemorySecret, access.Use, access.Principal, access.IncludeSecret) {
		where = append(where, "sensitivity != 'secret'")
	}
	if !access.Principal.Authenticated() && !access.AllOwners {
		where = append(where, "sensitivity != 'private'")
	}
	if len(states) > 0 {
		where = append(where, "state IN ("+placeholders(len(states))+")")
		for _, state := range states {
			args = append(args, state)
		}
	}
	if dueBefore != "" {
		where = append(where, "due_at IS NOT NULL AND due_at <= ?")
		args = append(args, dueBefore)
	}
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	query += ` ORDER BY due_at IS NULL, due_at ASC, updated_at DESC, title ASC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list commitments: %w", err)
	}
	defer rows.Close()

	var out []Commitment
	for rows.Next() {
		c, err := scanCommitment(ctx, rows)
		if err != nil {
			return nil, fmt.Errorf("scan commitment: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate commitments: %w", err)
	}
	return out, nil
}

func scanCommitment(ctx context.Context, row rowScanner) (Commitment, error) {
	var c Commitment
	err := row.Scan(
		&c.ID,
		&c.Kind,
		&c.Title,
		&c.Body,
		&c.State,
		&c.Horizon,
		&c.SourceEpisode,
		&c.DueAt,
		&c.Scope,
		&c.UserID,
		&c.SessionID,
		&c.Sensitivity,
		&c.Revision,
		&c.CreatedAt,
		&c.UpdatedAt,
		&c.encryptedPayload,
		&c.encryptionKeyID,
		&c.encryptionNonce,
		&c.encryptionVersion,
	)
	if err != nil {
		return Commitment{}, err
	}
	return openCommitmentStorage(ctx, c)
}

func commitmentWritableToOutcomeOwner(ctx context.Context, exec sqlExecer, id string, owner OutcomeMeta) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("commitment id is required")
	}
	target, err := commitmentOwnerForAuthorization(ctx, exec, id)
	if err != nil {
		return err
	}
	principal := Principal{UserID: owner.UserID, SessionID: owner.SessionID}
	if (principal.UserID != "" || principal.SessionID != "") &&
		ownerWritableByPrincipal(target, principal) {
		return nil
	}
	if principal.UserID == "" && principal.SessionID == "" && target.Scope == MemoryScopeGlobal {
		return nil
	}
	return fmt.Errorf("commitment %q not found in current owner scope", id)
}

func commitmentWritableToPrincipal(ctx context.Context, exec sqlExecer, id string, principal Principal) error {
	target, err := commitmentOwnerForAuthorization(ctx, exec, strings.TrimSpace(id))
	if err != nil {
		return err
	}
	if !ownerWritableByPrincipal(target, principal) {
		return fmt.Errorf("commitment %q not found in current owner scope", id)
	}
	return nil
}

func commitmentOwnerForAuthorization(ctx context.Context, exec sqlExecer, id string) (Owner, error) {
	if id == "" {
		return Owner{}, fmt.Errorf("commitment id is required")
	}
	var owner Owner
	if err := queryRowContext(ctx, exec,
		`SELECT scope, user_id, session_id FROM commitments WHERE id = ?`, id).Scan(
		&owner.Scope, &owner.UserID, &owner.SessionID); err != nil {
		return Owner{}, fmt.Errorf("read commitment %q owner: %w", id, err)
	}
	return owner, nil
}

func commitmentOwnerByID(ctx context.Context, exec sqlExecer, id string) (Commitment, error) {
	return scanCommitment(ctx, queryRowContext(ctx, exec, `
		SELECT `+commitmentSelect+` FROM commitments WHERE id = ?`, strings.TrimSpace(id)))
}

func scanJournalEntry(ctx context.Context, row rowScanner) (JournalEntry, error) {
	var entry JournalEntry
	err := row.Scan(
		&entry.ID,
		&entry.EpisodeID,
		&entry.Kind,
		&entry.Summary,
		&entry.Detail,
		&entry.OccurredAt,
		&entry.RollupID,
		&entry.Scope,
		&entry.UserID,
		&entry.SessionID,
		&entry.Sensitivity,
		&entry.ActorType,
		&entry.encryptedPayload,
		&entry.encryptionKeyID,
		&entry.encryptionNonce,
		&entry.encryptionVersion,
	)
	if err != nil {
		return JournalEntry{}, err
	}
	return openJournalStorage(ctx, entry)
}

func rollupOwner(ctx context.Context, tx *sql.Tx, ids []string) (MemoryRecord, error) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, scope, user_id, session_id, kind, rollup_id, sensitivity
		FROM journal WHERE id IN (`+placeholders(len(ids))+`)`, args...)
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("read rollup entries: %w", err)
	}
	defer rows.Close()
	var owner MemoryRecord
	count := 0
	for rows.Next() {
		var id, scope, userID, sessionID, kind, rollupID string
		var sensitivity MemorySensitivity
		if err := rows.Scan(&id, &scope, &userID, &sessionID, &kind, &rollupID, &sensitivity); err != nil {
			return MemoryRecord{}, fmt.Errorf("scan rollup entry: %w", err)
		}
		if kind == "fact" || kind == "rollup" || rollupID != "" {
			return MemoryRecord{}, fmt.Errorf("journal entry %q is not rollup-eligible", id)
		}
		candidate := MemoryRecord{Scope: MemoryScope(scope), UserID: userID, SessionID: sessionID, Sensitivity: sensitivity}
		if count > 0 && !sameMemoryOwner(owner, candidate) {
			return MemoryRecord{}, fmt.Errorf("cannot roll up journal entries across owner scopes")
		}
		if count > 0 {
			candidate.Sensitivity = stricterMemorySensitivity(owner.Sensitivity, candidate.Sensitivity)
		}
		owner = candidate
		count++
	}
	if err := rows.Err(); err != nil {
		return MemoryRecord{}, fmt.Errorf("iterate rollup entries: %w", err)
	}
	if count != len(ids) {
		return MemoryRecord{}, fmt.Errorf("rollup entries changed: found %d of %d", count, len(ids))
	}
	return owner, nil
}

func decodeUpdate(body json.RawMessage) (map[string]any, error) {
	if len(body) == 0 {
		return map[string]any{}, nil
	}
	var set map[string]any
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, err
	}
	if set == nil {
		set = map[string]any{}
	}
	return set, nil
}

func stringFromUpdate(set map[string]any, keys ...string) string {
	for _, key := range keys {
		value, ok := set[key]
		if !ok {
			continue
		}
		if s, ok := value.(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func intFromUpdate(set map[string]any, keys ...string) int {
	for _, key := range keys {
		value, ok := set[key]
		if !ok {
			continue
		}
		switch typed := value.(type) {
		case int:
			return typed
		case int64:
			return int(typed)
		case float64:
			return int(typed)
		case json.Number:
			parsed, _ := strconv.Atoi(string(typed))
			return parsed
		case string:
			parsed, _ := strconv.Atoi(strings.TrimSpace(typed))
			return parsed
		}
	}
	return 0
}

func commitmentUpdateColumn(key string) (string, bool) {
	switch key {
	case "title", "Title":
		return "title", true
	case "body", "Body":
		return "body", true
	case "state", "State":
		return "state", true
	case "due_at", "dueAt", "DueAt":
		return "due_at", true
	case "horizon", "Horizon":
		return "horizon", true
	default:
		return "", false
	}
}

func nullableDue(due string) any {
	if due == "" {
		return nil
	}
	return due
}

func nullableDueValue(value any) any {
	if value == nil {
		return nil
	}
	if s, ok := value.(string); ok && s == "" {
		return nil
	}
	return value
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimRight(strings.Repeat("?,", n), ",")
}

func compactLine(s string) string {
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}
