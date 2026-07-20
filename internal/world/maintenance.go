package world

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	defaultMaintenanceLease = 3 * time.Minute
	maxMaintenanceBackoff   = time.Hour
	maintenanceRunRetention = 200
)

type MaintenanceLease struct {
	JobName             string
	PartitionKey        string
	LeaseOwner          string
	RunID               string
	Cursor              int64
	SourceRevision      int64
	ConsecutiveFailures int
	NeverSucceeded      bool
	AcquiredAt          time.Time
	LeaseUntil          time.Time
}

type MaintenanceLeaseOptions struct {
	JobName       string
	PartitionKey  string
	LeaseOwner    string
	Now           time.Time
	LeaseDuration time.Duration
}

type MaintenanceCompletion struct {
	Cursor         int64
	SourceRevision int64
	ProcessedCount int
	TokenCost      int
	Stats          map[string]any
	FinishedAt     time.Time
}

type MaintenanceFailure struct {
	Err            error
	ProcessedCount int
	TokenCost      int
	FinishedAt     time.Time
	BaseBackoff    time.Duration
	Cancelled      bool
}

type MaintenanceJobState struct {
	JobName             string
	PartitionKey        string
	Cursor              int64
	SourceRevision      int64
	LastSuccessAt       string
	LastAttemptAt       string
	NextRunAt           string
	ConsecutiveFailures int
	LeaseOwner          string
	LeaseUntil          string
	LastError           string
	StatsJSON           string
}

// AcquireMaintenanceLease atomically claims one persisted job/partition. A
// crashed worker becomes recoverable when lease_until elapses; a failed job is
// held until next_run_at so repeated sleep cycles respect exponential backoff.
func (s *Store) AcquireMaintenanceLease(ctx context.Context, options MaintenanceLeaseOptions) (MaintenanceLease, bool, error) {
	if err := s.ensure(); err != nil {
		return MaintenanceLease{}, false, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return MaintenanceLease{}, false, err
	}
	options.JobName = strings.TrimSpace(options.JobName)
	options.PartitionKey = strings.TrimSpace(options.PartitionKey)
	options.LeaseOwner = strings.TrimSpace(options.LeaseOwner)
	if options.JobName == "" {
		return MaintenanceLease{}, false, fmt.Errorf("maintenance job name is required")
	}
	if options.LeaseOwner == "" {
		options.LeaseOwner = "worker_" + uuid.NewString()
	}
	if options.Now.IsZero() {
		options.Now = time.Now().UTC()
	} else {
		options.Now = options.Now.UTC()
	}
	if options.LeaseDuration <= 0 {
		options.LeaseDuration = defaultMaintenanceLease
	}
	leaseUntil := options.Now.Add(options.LeaseDuration)
	nowText, leaseText := maintenanceTime(options.Now), maintenanceTime(leaseUntil)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MaintenanceLease{}, false, fmt.Errorf("begin maintenance lease: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO maintenance_job_state(job_name, partition_key)
		VALUES (?, ?)`, options.JobName, options.PartitionKey); err != nil {
		return MaintenanceLease{}, false, fmt.Errorf("initialize maintenance state: %w", err)
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE maintenance_job_state
		SET lease_owner = ?, lease_until = ?, last_attempt_at = ?
		WHERE job_name = ? AND partition_key = ?
		  AND (lease_owner = '' OR lease_until IS NULL OR lease_until <= ?)
		  AND (next_run_at IS NULL OR next_run_at <= ?)`,
		options.LeaseOwner, leaseText, nowText, options.JobName, options.PartitionKey,
		nowText, nowText)
	if err != nil {
		return MaintenanceLease{}, false, fmt.Errorf("acquire maintenance lease: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return MaintenanceLease{}, false, fmt.Errorf("acquire maintenance lease rows: %w", err)
	}
	if affected == 0 {
		if err := tx.Commit(); err != nil {
			return MaintenanceLease{}, false, fmt.Errorf("commit skipped maintenance lease: %w", err)
		}
		committed = true
		return MaintenanceLease{}, false, nil
	}
	lease := MaintenanceLease{
		JobName: options.JobName, PartitionKey: options.PartitionKey,
		LeaseOwner: options.LeaseOwner, RunID: "maintenance_run_" + uuid.NewString(),
		AcquiredAt: options.Now, LeaseUntil: leaseUntil,
	}
	var lastSuccess sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT cursor, source_revision, consecutive_failures, last_success_at
		FROM maintenance_job_state WHERE job_name = ? AND partition_key = ?`,
		options.JobName, options.PartitionKey).Scan(&lease.Cursor, &lease.SourceRevision,
		&lease.ConsecutiveFailures, &lastSuccess); err != nil {
		return MaintenanceLease{}, false, fmt.Errorf("read acquired maintenance state: %w", err)
	}
	lease.NeverSucceeded = !lastSuccess.Valid
	if _, err := tx.ExecContext(ctx, `
		UPDATE maintenance_runs
		SET finished_at = ?, status = 'cancelled', error = 'maintenance lease expired'
		WHERE job_name = ? AND partition_key = ? AND status = 'running'`,
		nowText, lease.JobName, lease.PartitionKey); err != nil {
		return MaintenanceLease{}, false, fmt.Errorf("close expired maintenance run: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO maintenance_runs
			(id, job_name, partition_key, started_at, status)
		VALUES (?, ?, ?, ?, 'running')`, lease.RunID, lease.JobName,
		lease.PartitionKey, nowText); err != nil {
		return MaintenanceLease{}, false, fmt.Errorf("start maintenance run: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return MaintenanceLease{}, false, fmt.Errorf("commit maintenance lease: %w", err)
	}
	committed = true
	return lease, true, nil
}

func (s *Store) CompleteMaintenanceLease(ctx context.Context, lease MaintenanceLease, completion MaintenanceCompletion) error {
	if err := s.ensure(); err != nil {
		return err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return err
	}
	if completion.FinishedAt.IsZero() {
		completion.FinishedAt = time.Now().UTC()
	}
	stats, err := json.Marshal(completion.Stats)
	if err != nil {
		return fmt.Errorf("encode maintenance stats: %w", err)
	}
	if string(stats) == "null" {
		stats = []byte("{}")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin complete maintenance: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	result, err := tx.ExecContext(ctx, `
		UPDATE maintenance_job_state
		SET cursor = CASE WHEN cursor > ? THEN cursor ELSE ? END,
		    source_revision = CASE WHEN source_revision > ? THEN source_revision ELSE ? END,
		    last_success_at = ?, next_run_at = NULL, consecutive_failures = 0,
		    lease_owner = '', lease_until = NULL, last_error = '', stats_json = ?
		WHERE job_name = ? AND partition_key = ? AND lease_owner = ?`,
		completion.Cursor, completion.Cursor, completion.SourceRevision, completion.SourceRevision,
		maintenanceTime(completion.FinishedAt), string(stats), lease.JobName,
		lease.PartitionKey, lease.LeaseOwner)
	if err != nil {
		return fmt.Errorf("complete maintenance state: %w", err)
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return fmt.Errorf("maintenance lease for %s/%s was lost", lease.JobName, lease.PartitionKey)
	}
	runResult, err := tx.ExecContext(ctx, `
		UPDATE maintenance_runs
		SET finished_at = ?, status = 'succeeded', processed_count = ?, token_cost = ?
		WHERE id = ? AND status = 'running'`, maintenanceTime(completion.FinishedAt),
		completion.ProcessedCount, completion.TokenCost, lease.RunID)
	if err != nil {
		return fmt.Errorf("complete maintenance run: %w", err)
	}
	if affected, err := runResult.RowsAffected(); err != nil {
		return fmt.Errorf("complete maintenance run rows: %w", err)
	} else if affected != 1 {
		return fmt.Errorf("maintenance run %q was lost", lease.RunID)
	}
	if err := pruneMaintenanceRuns(ctx, tx, lease.JobName, lease.PartitionKey); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit complete maintenance: %w", err)
	}
	committed = true
	return nil
}

func (s *Store) FailMaintenanceLease(ctx context.Context, lease MaintenanceLease, failure MaintenanceFailure) (time.Time, error) {
	if err := s.ensure(); err != nil {
		return time.Time{}, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return time.Time{}, err
	}
	if failure.FinishedAt.IsZero() {
		failure.FinishedAt = time.Now().UTC()
	}
	if failure.BaseBackoff <= 0 {
		failure.BaseBackoff = time.Minute
	}
	backoff := failure.BaseBackoff
	for i := 0; i < lease.ConsecutiveFailures && backoff < maxMaintenanceBackoff; i++ {
		backoff *= 2
	}
	if backoff > maxMaintenanceBackoff {
		backoff = maxMaintenanceBackoff
	}
	nextRun := failure.FinishedAt.UTC().Add(backoff)
	errText := "maintenance job failed"
	status := "failed"
	if failure.Cancelled {
		status = "cancelled"
		errText = "maintenance job cancelled"
	} else if errors.Is(failure.Err, context.DeadlineExceeded) {
		errText = "maintenance job timed out"
	} else if errors.Is(failure.Err, context.Canceled) {
		errText = "maintenance job cancelled"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("begin fail maintenance: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	result, err := tx.ExecContext(ctx, `
		UPDATE maintenance_job_state
		SET next_run_at = ?, consecutive_failures = consecutive_failures + 1,
		    lease_owner = '', lease_until = NULL, last_error = ?
		WHERE job_name = ? AND partition_key = ? AND lease_owner = ?`,
		maintenanceTime(nextRun), errText, lease.JobName, lease.PartitionKey, lease.LeaseOwner)
	if err != nil {
		return time.Time{}, fmt.Errorf("fail maintenance state: %w", err)
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return time.Time{}, fmt.Errorf("maintenance lease for %s/%s was lost", lease.JobName, lease.PartitionKey)
	}
	runResult, err := tx.ExecContext(ctx, `
		UPDATE maintenance_runs
		SET finished_at = ?, status = ?, processed_count = ?, token_cost = ?, error = ?
		WHERE id = ? AND status = 'running'`, maintenanceTime(failure.FinishedAt), status,
		failure.ProcessedCount, failure.TokenCost, errText, lease.RunID)
	if err != nil {
		return time.Time{}, fmt.Errorf("fail maintenance run: %w", err)
	}
	if affected, err := runResult.RowsAffected(); err != nil {
		return time.Time{}, fmt.Errorf("fail maintenance run rows: %w", err)
	} else if affected != 1 {
		return time.Time{}, fmt.Errorf("maintenance run %q was lost", lease.RunID)
	}
	if err := pruneMaintenanceRuns(ctx, tx, lease.JobName, lease.PartitionKey); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, fmt.Errorf("commit fail maintenance: %w", err)
	}
	committed = true
	return nextRun, nil
}

func (s *Store) GetMaintenanceJobState(ctx context.Context, jobName, partitionKey string) (MaintenanceJobState, error) {
	if err := s.ensure(); err != nil {
		return MaintenanceJobState{}, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return MaintenanceJobState{}, err
	}
	var state MaintenanceJobState
	var lastSuccess, lastAttempt, nextRun, leaseUntil sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT job_name, partition_key, cursor, source_revision, last_success_at,
		       last_attempt_at, next_run_at, consecutive_failures, lease_owner,
		       lease_until, last_error, stats_json
		FROM maintenance_job_state WHERE job_name = ? AND partition_key = ?`,
		strings.TrimSpace(jobName), strings.TrimSpace(partitionKey)).Scan(
		&state.JobName, &state.PartitionKey, &state.Cursor, &state.SourceRevision,
		&lastSuccess, &lastAttempt, &nextRun, &state.ConsecutiveFailures,
		&state.LeaseOwner, &leaseUntil, &state.LastError, &state.StatsJSON)
	if err != nil {
		return MaintenanceJobState{}, err
	}
	state.LastSuccessAt, state.LastAttemptAt = lastSuccess.String, lastAttempt.String
	state.NextRunAt, state.LeaseUntil = nextRun.String, leaseUntil.String
	return state, nil
}

// ListMaintenanceJobStates exposes persisted cursors, retry/backoff state, and
// active leases for operator inspection. Partition keys can identify owners,
// so this aggregate view is restricted to maintenance access.
func (s *Store) ListMaintenanceJobStates(ctx context.Context, limit int) ([]MaintenanceJobState, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	access := DataAccessFromContext(ctx, UseMaintenance)
	if access.Use != UseMaintenance || !access.AllOwners {
		return nil, fmt.Errorf("maintenance state inspection requires all-owner maintenance access")
	}
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT job_name, partition_key, cursor, source_revision, last_success_at,
		       last_attempt_at, next_run_at, consecutive_failures, lease_owner,
		       lease_until, last_error, stats_json
		FROM maintenance_job_state
		ORDER BY job_name, partition_key
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list maintenance job states: %w", err)
	}
	defer rows.Close()
	states := make([]MaintenanceJobState, 0)
	for rows.Next() {
		var state MaintenanceJobState
		var lastSuccess, lastAttempt, nextRun, leaseUntil sql.NullString
		if err := rows.Scan(&state.JobName, &state.PartitionKey, &state.Cursor,
			&state.SourceRevision, &lastSuccess, &lastAttempt, &nextRun,
			&state.ConsecutiveFailures, &state.LeaseOwner, &leaseUntil,
			&state.LastError, &state.StatsJSON); err != nil {
			return nil, fmt.Errorf("scan maintenance job state: %w", err)
		}
		state.LastSuccessAt, state.LastAttemptAt = lastSuccess.String, lastAttempt.String
		state.NextRunAt, state.LeaseUntil = nextRun.String, leaseUntil.String
		states = append(states, state)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate maintenance job states: %w", err)
	}
	return states, nil
}

func (s *Store) MaxWorldChangeSeq(ctx context.Context) (int64, error) {
	if err := s.ensure(); err != nil {
		return 0, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return 0, err
	}
	var seq int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM world_changes`).Scan(&seq); err != nil {
		return 0, fmt.Errorf("read world change high watermark: %w", err)
	}
	return seq, nil
}

func maintenanceTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

func pruneMaintenanceRuns(ctx context.Context, tx *sql.Tx, jobName, partitionKey string) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM maintenance_runs WHERE id IN (
			SELECT id FROM maintenance_runs
			WHERE job_name = ? AND partition_key = ?
			ORDER BY started_at DESC, id DESC
			LIMIT -1 OFFSET ?
		)`, jobName, partitionKey, maintenanceRunRetention)
	if err != nil {
		return fmt.Errorf("prune maintenance runs: %w", err)
	}
	return nil
}
