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
	DryRun    bool
	Forgotten int
	Purged    int
	Actions   []MemoryLifecycleAction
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
	actions, err := s.PlanMemoryGC(ctx, options)
	if err != nil {
		return MemoryGCReport{}, err
	}
	report := MemoryGCReport{DryRun: options.DryRun, Actions: actions}
	if options.DryRun || len(actions) == 0 {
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
			record, err := forgetMemoryAtRevision(ctx, tx, action.MemoryID, MemoryForgotten, action.ExpectedRevision)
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
	if err := tx.Commit(); err != nil {
		return MemoryGCReport{}, fmt.Errorf("commit memory GC: %w", err)
	}
	committed = true
	return report, nil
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
	record, err := memoryOwnerByID(ctx, tx, id)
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
	record, err := memoryOwnerByID(ctx, exec, id)
	if err != nil {
		return fmt.Errorf("read memory for purge: %w", err)
	}
	if record.Status == MemoryActive {
		return fmt.Errorf("active memory %q must be forgotten before purge", id)
	}
	if record.Revision != expectedRevision {
		return fmt.Errorf("memory %q changed since revision %d", id, expectedRevision)
	}
	auditID := "memory_purge_" + uuid.NewString()
	if _, err := exec.ExecContext(ctx, `
		INSERT INTO memory_purge_audit
			(id, memory_id, scope, user_id, session_id, sensitivity, reason, actor_type, prior_revision)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, auditID, record.ID, record.Scope,
		record.UserID, record.SessionID, record.Sensitivity, compactLine(reason), actor,
		record.Revision); err != nil {
		return fmt.Errorf("audit memory purge: %w", err)
	}
	for _, statement := range []string{
		`DELETE FROM memory_feedback WHERE memory_id = ?`,
		`DELETE FROM memory_candidates WHERE memory_id = ?`,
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
	Cold           int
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
		       COALESCE(SUM(storage_tier = 'hot'), 0), COALESCE(SUM(storage_tier = 'warm'), 0), COALESCE(SUM(storage_tier = 'cold'), 0),
		       COALESCE(SUM(sensitivity = 'public'), 0), COALESCE(SUM(sensitivity = 'private'), 0), COALESCE(SUM(sensitivity = 'secret'), 0)
		FROM memories WHERE `+where, args...).Scan(&report.Total, &report.Active, &report.Forgotten, &report.Superseded,
		&report.Hot, &report.Warm, &report.Cold, &report.Public, &report.Private, &report.Secret); err != nil {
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
	ctx = s.withSecretCodec(ctx)
	access := DataAccessFromContext(ctx, UseToolSearch)
	ids := make([]string, 0)
	if len(request.IDs) > 0 {
		allowedKinds := make(map[MemoryKind]bool, len(request.Kinds))
		for _, kind := range request.Kinds {
			allowedKinds[kind] = true
		}
		seen := make(map[string]bool)
		for _, rawID := range request.IDs {
			id := strings.TrimSpace(rawID)
			if id == "" || seen[id] {
				continue
			}
			record, err := s.GetMemory(ctx, id)
			if err != nil {
				return nil, err
			}
			if !access.AllOwners && !recordOwnedByPrincipal(record, access.Principal) {
				return nil, sql.ErrNoRows
			}
			if record.Status == MemoryActive && (len(allowedKinds) == 0 || allowedKinds[record.Kind]) {
				ids = append(ids, id)
				seen[id] = true
			}
		}
	} else {
		if !access.AllOwners && !ownerWritableByPrincipal(request.Owner, access.Principal) {
			return nil, fmt.Errorf("bulk forget owner is not writable by current principal")
		}
		records, err := s.ListMemories(ctx, MemoryQuery{
			Kinds: request.Kinds, Scopes: []MemoryScope{request.Owner.Scope},
			UserID: request.Owner.UserID, SessionID: request.Owner.SessionID,
			Statuses: []MemoryStatus{MemoryActive}, IncludeSecret: true, Limit: 100000,
		})
		if err != nil {
			return nil, err
		}
		for _, record := range records {
			ids = append(ids, record.ID)
		}
	}
	sort.Strings(ids)
	if request.DryRun || len(ids) == 0 {
		return ids, nil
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
	for _, id := range ids {
		record, err := memoryOwnerByID(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		forgotten, err := forgetMemoryAtRevision(ctx, tx, id, MemoryForgotten, record.Revision)
		if err != nil {
			return nil, err
		}
		if err := appendWorldChange(ctx, tx, WorldChange{
			AggregateKind: "memory", AggregateID: id, Owner: ownerFromMemory(forgotten),
			ChangeKind: "bulk_forgotten", Revision: forgotten.Revision,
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
