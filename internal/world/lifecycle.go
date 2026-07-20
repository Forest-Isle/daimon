package world

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

type MemoryLifecycleAction struct {
	MemoryID         string
	Action           string
	Reason           string
	ExpectedRevision int
	Owner            Owner
}

type MemoryGCOptions struct {
	Now                   time.Time
	GracePeriod           time.Duration
	MaxActivePerOwnerKind int
	Limit                 int
	DryRun                bool
}

type MemoryGCReport struct {
	DryRun            bool
	Forgotten         int
	Purged            int
	ExpiredCandidates int
	Actions           []MemoryLifecycleAction
}

// PlanMemoryGC creates deterministic retention actions. Expiry and quota only
// soft-forget into warm storage; permanent deletion requires an elapsed grace
// period. Importance/access signals choose quota victims but never independently
// trigger a purge.
func (s *Store) PlanMemoryGC(ctx context.Context, options MemoryGCOptions) ([]MemoryLifecycleAction, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	access := DataAccessFromContext(ctx, UseMaintenance)
	if access.Use != UseMaintenance || !access.AllOwners {
		return nil, fmt.Errorf("memory GC requires all-owner maintenance access")
	}
	if options.Now.IsZero() {
		options.Now = time.Now().UTC()
	}
	if options.GracePeriod <= 0 {
		options.GracePeriod = 30 * 24 * time.Hour
	}
	if options.Limit <= 0 {
		options.Limit = 1000
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.id, m.kind, m.scope, m.user_id, m.session_id, m.status,
		       m.sensitivity, m.importance, m.confidence, m.revision,
		       COALESCE(m.expires_at, ''), COALESCE(m.valid_to, ''), m.updated_at,
		       COALESCE(a.selected_count, 0)
		FROM memories m
		LEFT JOIN memory_access_stats a ON a.memory_id = m.id
		ORDER BY m.scope, m.user_id, m.session_id, m.kind,
		         m.importance ASC, m.confidence ASC, COALESCE(a.selected_count, 0) ASC,
		         m.updated_at ASC, m.id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list lifecycle memories: %w", err)
	}
	defer rows.Close()
	type lifecycleRow struct {
		record   MemoryRecord
		selected int
	}
	var records []lifecycleRow
	for rows.Next() {
		var row lifecycleRow
		if err := rows.Scan(&row.record.ID, &row.record.Kind, &row.record.Scope,
			&row.record.UserID, &row.record.SessionID, &row.record.Status,
			&row.record.Sensitivity, &row.record.Importance, &row.record.Confidence,
			&row.record.Revision, &row.record.ExpiresAt, &row.record.ValidTo,
			&row.record.UpdatedAt, &row.selected); err != nil {
			return nil, fmt.Errorf("scan lifecycle memory: %w", err)
		}
		records = append(records, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate lifecycle memories: %w", err)
	}

	actions := make([]MemoryLifecycleAction, 0)
	planned := make(map[string]bool)
	activeByPartition := make(map[string][]lifecycleRow)
	for _, row := range records {
		record := row.record
		owner := ownerFromMemory(record)
		switch record.Status {
		case MemoryActive:
			if expiry, ok := parseLifecycleTime(record.ExpiresAt); ok && !expiry.After(options.Now) {
				actions = append(actions, MemoryLifecycleAction{
					MemoryID: record.ID, Action: "forget", Reason: "ttl_expired",
					ExpectedRevision: record.Revision, Owner: owner,
				})
				planned[record.ID] = true
				continue
			}
			key := owner.Key() + "\x00" + string(record.Kind)
			activeByPartition[key] = append(activeByPartition[key], row)
		case MemoryForgotten, MemorySuperseded:
			if retiredAt, ok := parseLifecycleTime(record.ValidTo); ok &&
				!retiredAt.Add(options.GracePeriod).After(options.Now) {
				actions = append(actions, MemoryLifecycleAction{
					MemoryID: record.ID, Action: "purge", Reason: "grace_elapsed",
					ExpectedRevision: record.Revision, Owner: owner,
				})
				planned[record.ID] = true
			}
		}
	}
	if options.MaxActivePerOwnerKind > 0 {
		keys := make([]string, 0, len(activeByPartition))
		for key := range activeByPartition {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			partition := activeByPartition[key]
			excess := len(partition) - options.MaxActivePerOwnerKind
			for i := 0; i < excess; i++ {
				record := partition[i].record
				if planned[record.ID] {
					continue
				}
				actions = append(actions, MemoryLifecycleAction{
					MemoryID: record.ID, Action: "forget", Reason: "owner_kind_quota",
					ExpectedRevision: record.Revision, Owner: ownerFromMemory(record),
				})
				planned[record.ID] = true
			}
		}
	}
	sort.SliceStable(actions, func(i, j int) bool {
		if actions[i].Action != actions[j].Action {
			return actions[i].Action < actions[j].Action
		}
		return actions[i].MemoryID < actions[j].MemoryID
	})
	if len(actions) > options.Limit {
		actions = actions[:options.Limit]
	}
	return actions, nil
}

func (s *Store) RunMemoryGC(ctx context.Context, options MemoryGCOptions) (MemoryGCReport, error) {
	if options.Now.IsZero() {
		options.Now = time.Now().UTC()
	} else {
		options.Now = options.Now.UTC()
	}
	if options.Limit <= 0 {
		options.Limit = 1000
	}
	actions, err := s.PlanMemoryGC(ctx, options)
	if err != nil {
		return MemoryGCReport{}, err
	}
	expiredCandidates, err := s.listExpiredMemoryCandidates(ctx, options.Now, options.Limit)
	if err != nil {
		return MemoryGCReport{}, err
	}
	report := MemoryGCReport{
		DryRun: options.DryRun, Actions: actions, ExpiredCandidates: len(expiredCandidates),
	}
	if options.DryRun || (len(actions) == 0 && len(expiredCandidates) == 0) {
		return report, nil
	}
	ctx = s.withSecretCodec(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MemoryGCReport{}, fmt.Errorf("begin memory GC: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	for _, action := range actions {
		switch action.Action {
		case "forget":
			record, err := memoryLifecycleRecordByID(ctx, tx, action.MemoryID)
			if err != nil {
				return MemoryGCReport{}, err
			}
			record, err = forgetLifecycleRecord(ctx, tx, record, action.ExpectedRevision)
			if err != nil {
				return MemoryGCReport{}, err
			}
			if err := appendWorldChange(ctx, tx, WorldChange{
				AggregateKind: "memory", AggregateID: record.ID, Owner: ownerFromMemory(record),
				ChangeKind: action.Reason, Revision: record.Revision,
			}); err != nil {
				return MemoryGCReport{}, err
			}
			report.Forgotten++
		case "purge":
			if err := hardPurgeMemory(ctx, tx, action.MemoryID, action.ExpectedRevision, action.Reason, ActorSystem); err != nil {
				return MemoryGCReport{}, err
			}
			report.Purged++
		default:
			return MemoryGCReport{}, fmt.Errorf("unknown lifecycle action %q", action.Action)
		}
	}
	for _, candidate := range expiredCandidates {
		result, err := tx.ExecContext(ctx, `
			UPDATE memory_candidates SET decision_state = 'expired', decided_at = ?
			WHERE id = ? AND decision_state = 'pending'
			  AND expires_at IS NOT NULL AND julianday(expires_at) <= julianday(?)`,
			maintenanceTime(options.Now), candidate.ID,
			options.Now.Format(time.RFC3339Nano))
		if err != nil {
			return MemoryGCReport{}, fmt.Errorf("expire memory candidate %q: %w", candidate.ID, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return MemoryGCReport{}, fmt.Errorf("expire memory candidate rows: %w", err)
		}
		if affected != 1 {
			return MemoryGCReport{}, fmt.Errorf("memory candidate %q changed during expiry", candidate.ID)
		}
		proposalResult, err := tx.ExecContext(ctx, `
			UPDATE proposals SET state = 'expired', decided_at = ?,
			       revision = revision + 1
			WHERE source_kind = 'memory_candidate' AND source_ref = ? AND state = 'pending'`,
			options.Now.Unix(), candidate.ID)
		if err != nil {
			return MemoryGCReport{}, fmt.Errorf("expire candidate proposal: %w", err)
		}
		proposalAffected, err := proposalResult.RowsAffected()
		if err != nil {
			return MemoryGCReport{}, fmt.Errorf("expire candidate proposal rows: %w", err)
		}
		if proposalAffected != 1 {
			return MemoryGCReport{}, fmt.Errorf("memory candidate %q review proposal changed during expiry", candidate.ID)
		}
		for _, change := range []WorldChange{{
			AggregateKind: "memory_candidate", AggregateID: candidate.ID,
			Owner: candidate.Owner, ChangeKind: "expired", Revision: 1,
			SourceEpisode: candidate.SourceEpisode,
		}} {
			if err := appendWorldChange(ctx, tx, change); err != nil {
				return MemoryGCReport{}, err
			}
		}
		if err := appendWorldChange(ctx, tx, WorldChange{
			AggregateKind: "proposal", AggregateID: "proposal_" + candidate.ID,
			Owner: candidate.Owner, ChangeKind: "decided_expired", Revision: 2,
			SourceEpisode: candidate.SourceEpisode,
		}); err != nil {
			return MemoryGCReport{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return MemoryGCReport{}, fmt.Errorf("commit memory GC: %w", err)
	}
	committed = true
	return report, nil
}

type expiringMemoryCandidate struct {
	ID            string
	Owner         Owner
	SourceEpisode string
}

func (s *Store) listExpiredMemoryCandidates(
	ctx context.Context,
	now time.Time,
	limit int,
) ([]expiringMemoryCandidate, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, scope, user_id, session_id, source_episode
		FROM memory_candidates
		WHERE decision_state = 'pending' AND expires_at IS NOT NULL
		  AND julianday(expires_at) <= julianday(?)
		ORDER BY expires_at ASC, id ASC LIMIT ?`, now.Format(time.RFC3339Nano), limit)
	if err != nil {
		return nil, fmt.Errorf("list expired memory candidates: %w", err)
	}
	defer rows.Close()
	var result []expiringMemoryCandidate
	for rows.Next() {
		var candidate expiringMemoryCandidate
		if err := rows.Scan(&candidate.ID, &candidate.Owner.Scope, &candidate.Owner.UserID,
			&candidate.Owner.SessionID, &candidate.SourceEpisode); err != nil {
			return nil, fmt.Errorf("scan expired memory candidate: %w", err)
		}
		result = append(result, candidate)
	}
	return result, rows.Err()
}

// PurgeMemory permanently removes an already-inactive memory and all derived
// indexes. The caller must provide the observed revision; active rows must be
// soft-forgotten first so accidental destructive calls retain an undo window.
func (s *Store) PurgeMemory(ctx context.Context, id string, expectedRevision int, reason string) error {
	if err := s.ensure(); err != nil {
		return err
	}
	if expectedRevision <= 0 || compactLine(reason) == "" {
		return fmt.Errorf("purge memory requires expected revision and reason")
	}
	ctx = s.withSecretCodec(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin purge memory: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	record, err := memoryLifecycleRecordByID(ctx, tx, id)
	if err != nil {
		return err
	}
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners && !recordOwnedByPrincipal(record, access.Principal) {
		return sql.ErrNoRows
	}
	write := MemoryWriteContextFromContext(ctx)
	actor := write.Actor
	if actor == ActorUnknown {
		actor = ActorUser
	}
	if err := hardPurgeMemory(ctx, tx, id, expectedRevision, reason, actor); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit purge memory: %w", err)
	}
	committed = true
	return nil
}

func hardPurgeMemory(ctx context.Context, exec sqlExecer, id string, expectedRevision int, reason string, actor ActorType) error {
	record, err := memoryLifecycleRecordByID(ctx, exec, id)
	if err != nil {
		return fmt.Errorf("read memory for purge: %w", err)
	}
	if record.Status == MemoryActive {
		return fmt.Errorf("active memory %q must be forgotten before purge", id)
	}
	if record.Revision != expectedRevision {
		return fmt.Errorf("memory %q changed since revision %d", id, expectedRevision)
	}
	auditReason := compactLine(reason)
	if record.Sensitivity == MemorySecret {
		auditReason = "protected_secret_purge"
	}
	auditID := "memory_purge_" + uuid.NewString()
	if _, err := exec.ExecContext(ctx, `
		INSERT INTO memory_purge_audit
			(id, memory_id, scope, user_id, session_id, sensitivity, reason, actor_type, prior_revision)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, auditID, record.ID, record.Scope,
		record.UserID, record.SessionID, record.Sensitivity, auditReason, actor,
		record.Revision); err != nil {
		return fmt.Errorf("audit memory purge: %w", err)
	}
	for _, statement := range []string{
		`DELETE FROM memory_feedback WHERE memory_id = ?`,
		`DELETE FROM memory_candidates WHERE memory_id = ?`,
		`DELETE FROM vector_index_entries WHERE source_kind = 'memory' AND aggregate_id = ?`,
	} {
		if _, err := exec.ExecContext(ctx, statement, id); err != nil {
			return fmt.Errorf("clean memory purge dependency: %w", err)
		}
	}
	result, err := exec.ExecContext(ctx, `DELETE FROM memories WHERE id = ? AND revision = ? AND status != 'active'`, id, expectedRevision)
	if err != nil {
		return fmt.Errorf("purge memory: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected != 1 {
		return fmt.Errorf("memory %q changed during purge", id)
	}
	return appendWorldChange(ctx, exec, WorldChange{
		AggregateKind: "memory", AggregateID: id, Owner: ownerFromMemory(record),
		ChangeKind: "purged", Revision: expectedRevision,
	})
}

type MemoryStorageReport struct {
	Total          int
	Active         int
	Forgotten      int
	Superseded     int
	Hot            int
	Warm           int
	Public         int
	Private        int
	Secret         int
	DatabaseBytes  int64
	CandidateCount int
}

func (s *Store) MemoryStorageReport(ctx context.Context) (MemoryStorageReport, error) {
	if err := s.ensure(); err != nil {
		return MemoryStorageReport{}, err
	}
	where, args := lifecycleReadPolicy(ctx, "")
	var report MemoryStorageReport
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(status = 'active'), 0), COALESCE(SUM(status = 'forgotten'), 0), COALESCE(SUM(status = 'superseded'), 0),
		       COALESCE(SUM(storage_tier = 'hot'), 0), COALESCE(SUM(storage_tier = 'warm'), 0),
		       COALESCE(SUM(sensitivity = 'public'), 0), COALESCE(SUM(sensitivity = 'private'), 0), COALESCE(SUM(sensitivity = 'secret'), 0)
		FROM memories WHERE `+where, args...).Scan(&report.Total, &report.Active, &report.Forgotten, &report.Superseded,
		&report.Hot, &report.Warm, &report.Public, &report.Private, &report.Secret); err != nil {
		return MemoryStorageReport{}, fmt.Errorf("read memory storage report: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_candidates WHERE `+where, args...).Scan(&report.CandidateCount); err != nil {
		return MemoryStorageReport{}, fmt.Errorf("count memory candidates: %w", err)
	}
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners || access.Use != UseMaintenance {
		return report, nil
	}
	var pageCount, pageSize int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pageCount); err != nil {
		return MemoryStorageReport{}, err
	}
	if err := s.db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return MemoryStorageReport{}, err
	}
	report.DatabaseBytes = pageCount * pageSize
	return report, nil
}

type BulkForgetRequest struct {
	Owner  Owner
	Kinds  []MemoryKind
	IDs    []string
	Reason string
	DryRun bool
}

func (s *Store) BulkForgetMemories(ctx context.Context, request BulkForgetRequest) ([]string, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	if compactLine(request.Reason) == "" {
		return nil, fmt.Errorf("bulk forget requires reason")
	}
	if len(request.IDs) == 0 {
		owner, err := request.Owner.Normalize()
		if err != nil {
			return nil, err
		}
		request.Owner = owner
	}
	access := DataAccessFromContext(ctx, UseToolSearch)
	if len(request.IDs) == 0 && !access.AllOwners &&
		!ownerWritableByPrincipal(request.Owner, access.Principal) {
		return nil, fmt.Errorf("bulk forget owner is not writable by current principal")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	records, err := selectBulkForgetRecords(ctx, tx, request, access)
	if err != nil {
		return nil, err
	}
	sort.Slice(records, func(i, j int) bool { return records[i].ID < records[j].ID })
	ids := make([]string, len(records))
	for i := range records {
		ids[i] = records[i].ID
	}
	if request.DryRun || len(records) == 0 {
		return ids, nil
	}
	for _, record := range records {
		record, err := forgetLifecycleRecord(ctx, tx, record, record.Revision)
		if err != nil {
			return nil, err
		}
		if err := appendWorldChange(ctx, tx, WorldChange{
			AggregateKind: "memory", AggregateID: record.ID, Owner: ownerFromMemory(record),
			ChangeKind: "bulk_forgotten", Revision: record.Revision,
		}); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return ids, nil
}

// selectBulkForgetRecords reads only ownership and CAS metadata. In particular,
// it never decrypts secret payloads, so an authorized erasure remains possible
// when content access is intentionally unavailable or key custody is offline.
func selectBulkForgetRecords(
	ctx context.Context,
	tx *sql.Tx,
	request BulkForgetRequest,
	access DataAccess,
) ([]MemoryRecord, error) {
	allowedKinds := make(map[MemoryKind]bool, len(request.Kinds))
	for _, kind := range request.Kinds {
		allowedKinds[kind] = true
	}
	const columns = `id, kind, scope, user_id, session_id, status, revision, source_episode`
	scan := func(row rowScanner) (MemoryRecord, error) {
		var record MemoryRecord
		err := row.Scan(&record.ID, &record.Kind, &record.Scope, &record.UserID,
			&record.SessionID, &record.Status, &record.Revision, &record.SourceEpisode)
		return record, err
	}

	if len(request.IDs) > 0 {
		seen := make(map[string]bool, len(request.IDs))
		records := make([]MemoryRecord, 0, len(request.IDs))
		for _, rawID := range request.IDs {
			id := strings.TrimSpace(rawID)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			record, err := scan(tx.QueryRowContext(ctx,
				`SELECT `+columns+` FROM memories WHERE id = ?`, id))
			if err != nil {
				return nil, err
			}
			if !access.AllOwners && !recordOwnedByPrincipal(record, access.Principal) {
				return nil, sql.ErrNoRows
			}
			if record.Status == MemoryActive &&
				(len(allowedKinds) == 0 || allowedKinds[record.Kind]) {
				records = append(records, record)
			}
		}
		return records, nil
	}

	where := []string{"scope = ?", "user_id = ?", "session_id = ?", "status = 'active'"}
	args := []any{request.Owner.Scope, request.Owner.UserID, request.Owner.SessionID}
	if len(request.Kinds) > 0 {
		clause, values := stringInClause("kind", memoryKinds(request.Kinds))
		where = append(where, clause)
		args = append(args, values...)
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT `+columns+` FROM memories WHERE `+strings.Join(where, " AND "), args...)
	if err != nil {
		return nil, fmt.Errorf("list memories for bulk forget: %w", err)
	}
	defer rows.Close()
	records := make([]MemoryRecord, 0)
	for rows.Next() {
		record, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("scan memory for bulk forget: %w", err)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate memories for bulk forget: %w", err)
	}
	return records, nil
}

func memoryLifecycleRecordByID(ctx context.Context, exec sqlExecer, id string) (MemoryRecord, error) {
	var record MemoryRecord
	err := queryRowContext(ctx, exec, `
			SELECT id, kind, scope, user_id, session_id, status, sensitivity, revision,
			       source_episode, storage_tier, conflict_state
			FROM memories WHERE id = ?`, strings.TrimSpace(id)).Scan(
		&record.ID, &record.Kind, &record.Scope, &record.UserID, &record.SessionID,
		&record.Status, &record.Sensitivity, &record.Revision, &record.SourceEpisode,
		&record.StorageTier, &record.ConflictState)
	return record, err
}

func forgetLifecycleRecord(
	ctx context.Context,
	exec sqlExecer,
	record MemoryRecord,
	expectedRevision int,
) (MemoryRecord, error) {
	return retireLifecycleRecord(ctx, exec, record, MemoryForgotten, expectedRevision)
}

func retireLifecycleRecord(
	ctx context.Context,
	exec sqlExecer,
	record MemoryRecord,
	status MemoryStatus,
	expectedRevision int,
) (MemoryRecord, error) {
	if record.Status != MemoryActive {
		return record, nil
	}
	if status != MemoryForgotten && status != MemorySuperseded {
		return MemoryRecord{}, fmt.Errorf("invalid retired memory status %q", status)
	}
	if expectedRevision <= 0 {
		expectedRevision = record.Revision
	}
	if record.Revision != expectedRevision {
		return MemoryRecord{}, fmt.Errorf("memory %q changed since revision %d", record.ID, expectedRevision)
	}
	res, err := exec.ExecContext(ctx, `
		UPDATE memories
		SET status = ?, storage_tier = 'warm',
		    conflict_state = 'none',
		    valid_to = COALESCE(valid_to, datetime('now')),
		    revision = revision + 1, updated_at = datetime('now')
		WHERE id = ? AND status = 'active' AND revision = ?`, status, record.ID, expectedRevision)
	if err != nil {
		return MemoryRecord{}, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("forget memory %q rows affected: %w", record.ID, err)
	}
	if affected != 1 {
		return MemoryRecord{}, fmt.Errorf("memory %q changed since revision %d", record.ID, expectedRevision)
	}
	record.Status = status
	record.StorageTier = StorageWarm
	record.ConflictState = ConflictNone
	record.Revision++
	return record, nil
}

func lifecycleReadPolicy(ctx context.Context, prefix string) (string, []any) {
	access := DataAccessFromContext(ctx, UseToolSearch)
	var clauses []string
	var args []any
	if !access.AllOwners {
		visibility, visibilityArgs := worldMemoryVisibility(nil, access.Principal.SessionID,
			access.Principal.UserID, prefix)
		clauses = append(clauses, visibility)
		args = append(args, visibilityArgs...)
	}
	column := func(name string) string { return prefix + name }
	maintenanceAggregate := access.AllOwners && access.Use == UseMaintenance
	if !maintenanceAggregate && !(DataHandlingPolicy{}).Allows(MemorySecret, access.Use,
		access.Principal, access.IncludeSecret) {
		clauses = append(clauses, column("sensitivity")+" != 'secret'")
	}
	if !access.Principal.Authenticated() && !access.AllOwners {
		clauses = append(clauses, column("sensitivity")+" != 'private'")
	}
	if len(clauses) == 0 {
		return "1=1", nil
	}
	return strings.Join(clauses, " AND "), args
}

func recordOwnedByPrincipal(record MemoryRecord, principal Principal) bool {
	return ownerWritableByPrincipal(ownerFromMemory(record), principal)
}

func ownerWritableByPrincipal(owner Owner, principal Principal) bool {
	switch owner.Scope {
	case MemoryScopeSession:
		return owner.SessionID != "" && owner.SessionID == principal.SessionID &&
			(owner.UserID == "" || owner.UserID == principal.UserID)
	case MemoryScopeUser:
		return owner.UserID != "" && owner.UserID == principal.UserID
	default:
		return false
	}
}

func parseLifecycleTime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed.UTC(), true
		}
	}
	return time.Time{}, false
}
