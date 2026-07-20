package world

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type memoryConflictEffect struct {
	ChangeKind string
	Relations  []string
	Changes    []WorldChange
}

// rememberWithConflictResolution performs conservative same-owner conflict
// handling before a canonical insert. Only an explicit relation hint or a
// stable single-valued fact key can auto-supersede. Ambiguous conflicts keep
// both records active, mark them needs_review, and create a user proposal.
func rememberWithConflictResolution(
	ctx context.Context,
	exec sqlExecer,
	record MemoryRecord,
	write MemoryWriteContext,
) (string, bool, memoryConflictEffect, error) {
	record, err := NormalizeMemoryRecord(record)
	if err != nil {
		return "", false, memoryConflictEffect{}, err
	}
	existing, relation, err := findWriteConflict(ctx, exec, record, write)
	if err != nil {
		return "", false, memoryConflictEffect{}, err
	}
	effect := memoryConflictEffect{ChangeKind: "remembered"}
	if existing.ID == "" {
		id, created, err := rememberMemory(ctx, exec, record)
		return id, created, effect, err
	}

	switch relation {
	case RelationDuplicate:
		if err := mergeDuplicateMemoryPolicy(ctx, exec, existing.ID, existing.Sensitivity,
			existing.Importance, existing.Confidence, record); err != nil {
			return "", false, effect, err
		}
		effect.ChangeKind = "duplicate_evidence_appended"
		return existing.ID, false, effect, nil

	case RelationSupersedes:
		expected := write.ExpectedRevision
		if expected == 0 {
			expected = existing.Revision
		}
		id, created, err := supersedeMemoryAtRevision(ctx, exec, existing.ID, expected, record)
		if err != nil {
			return "", false, effect, err
		}
		old, err := memoryOwnerByID(ctx, exec, existing.ID)
		if err != nil {
			return "", false, effect, err
		}
		newRecord, err := memoryOwnerByID(ctx, exec, id)
		if err != nil {
			return "", false, effect, err
		}
		relationRecord := MemoryRelation{
			LeftMemoryID: id, RightMemoryID: existing.ID, RelationType: RelationSupersedes,
			DecisionState: "accepted", Confidence: 1, Reason: conflictReason(write, "explicit or keyed correction"),
			LeftRevision: newRecord.Revision, RightRevision: old.Revision,
		}
		relationRecord.ID = relationID(relationRecord.LeftMemoryID, relationRecord.RightMemoryID,
			relationRecord.RelationType, relationRecord.LeftRevision, relationRecord.RightRevision)
		if err := appendMemoryRelation(ctx, exec, relationRecord); err != nil {
			return "", false, effect, err
		}
		if err := appendJournal(ctx, exec, JournalEntry{
			EpisodeID: write.SourceEpisode, Kind: "correction",
			Summary: fmt.Sprintf("Memory %s superseded by %s", old.ID, newRecord.ID),
			Detail:  conflictReason(write, "write-time correction"),
			Scope:   string(old.Scope), UserID: old.UserID, SessionID: old.SessionID,
			Sensitivity: stricterMemorySensitivity(old.Sensitivity, newRecord.Sensitivity),
			ActorType:   write.Actor,
		}); err != nil {
			return "", false, effect, err
		}
		effect.ChangeKind = "replacement_created"
		effect.Relations = append(effect.Relations, relationRecord.ID)
		effect.Changes = append(effect.Changes, WorldChange{
			AggregateKind: "memory", AggregateID: old.ID, Owner: ownerFromMemory(old),
			ChangeKind: "superseded", Revision: old.Revision, SourceEpisode: write.SourceEpisode,
		})
		return id, created, effect, nil

	case RelationCoexists, RelationSupports:
		id, created, err := rememberMemory(ctx, exec, record)
		if err != nil {
			return "", false, effect, err
		}
		newRecord, err := memoryOwnerByID(ctx, exec, id)
		if err != nil {
			return "", false, effect, err
		}
		relationRecord := MemoryRelation{
			LeftMemoryID: id, RightMemoryID: existing.ID, RelationType: relation,
			DecisionState: "accepted", Confidence: 1, Reason: conflictReason(write, "contextual facts coexist"),
			LeftRevision: newRecord.Revision, RightRevision: existing.Revision,
		}
		relationRecord.ID = relationID(relationRecord.LeftMemoryID, relationRecord.RightMemoryID,
			relationRecord.RelationType, relationRecord.LeftRevision, relationRecord.RightRevision)
		if err := appendMemoryRelation(ctx, exec, relationRecord); err != nil {
			return "", false, effect, err
		}
		effect.ChangeKind = string(relation) + "_remembered"
		effect.Relations = append(effect.Relations, relationRecord.ID)
		return id, created, effect, nil

	case RelationContradicts, RelationUncertain:
		id, created, err := rememberMemory(ctx, exec, record)
		if err != nil {
			return "", false, effect, err
		}
		if !created && id == existing.ID {
			effect.ChangeKind = "duplicate_evidence_appended"
			return id, false, effect, nil
		}
		left, err := markMemoryConflict(ctx, exec, id, ConflictNeedsReview)
		if err != nil {
			return "", false, effect, err
		}
		right, err := markMemoryConflict(ctx, exec, existing.ID, ConflictNeedsReview)
		if err != nil {
			return "", false, effect, err
		}
		relationRecord := MemoryRelation{
			LeftMemoryID: left.ID, RightMemoryID: right.ID, RelationType: relation,
			DecisionState: "needs_review", Confidence: 0.5,
			Reason:       conflictReason(write, "ambiguous same-key conflict"),
			LeftRevision: left.Revision, RightRevision: right.Revision,
		}
		relationRecord.ID = relationID(relationRecord.LeftMemoryID, relationRecord.RightMemoryID,
			relationRecord.RelationType, relationRecord.LeftRevision, relationRecord.RightRevision)
		if err := appendMemoryRelation(ctx, exec, relationRecord); err != nil {
			return "", false, effect, err
		}
		if err := createConflictReviewProposal(ctx, exec, relationRecord, left, right); err != nil {
			return "", false, effect, err
		}
		effect.ChangeKind = "conflict_needs_review"
		effect.Relations = append(effect.Relations, relationRecord.ID)
		effect.Changes = append(effect.Changes, WorldChange{
			AggregateKind: "memory", AggregateID: right.ID, Owner: ownerFromMemory(right),
			ChangeKind: "conflict_needs_review", Revision: right.Revision, SourceEpisode: write.SourceEpisode,
		})
		return id, created, effect, nil
	default:
		id, created, err := rememberMemory(ctx, exec, record)
		return id, created, effect, err
	}
}

func findWriteConflict(ctx context.Context, exec sqlExecer, record MemoryRecord, write MemoryWriteContext) (MemoryRecord, RelationType, error) {
	if relatedID := strings.TrimSpace(write.RelatedMemoryID); relatedID != "" {
		metadata, err := memoryLifecycleRecordByID(ctx, exec, relatedID)
		if err != nil {
			return MemoryRecord{}, "", fmt.Errorf("read related memory: %w", err)
		}
		if metadata.Status != MemoryActive || !sameMemoryOwner(metadata, record) {
			return MemoryRecord{}, "", fmt.Errorf("related memory must be active and have the same owner")
		}
		if write.ExpectedRevision > 0 && metadata.Revision != write.ExpectedRevision {
			return MemoryRecord{}, "", fmt.Errorf("memory %q changed since revision %d", metadata.ID, write.ExpectedRevision)
		}
		existing, err := memoryOwnerByID(ctx, exec, relatedID)
		if err != nil {
			return MemoryRecord{}, "", fmt.Errorf("open related memory: %w", err)
		}
		relation := write.RelationHint
		if relation == "" {
			relation = RelationSupersedes
		}
		return existing, relation, nil
	}

	key, keyed := memoryConflictKey(record)
	if !keyed {
		return MemoryRecord{}, "", nil
	}
	rows, err := queryRowsContext(ctx, exec, memorySelect+`
		WHERE kind = ? AND scope = ? AND user_id = ? AND session_id = ?
		  AND status = 'active' AND id != ?
		ORDER BY updated_at DESC, id ASC LIMIT 50`, record.Kind, record.Scope,
		record.UserID, record.SessionID, record.ID)
	if err != nil {
		return MemoryRecord{}, "", fmt.Errorf("find write conflicts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		existing, err := scanMemoryRow(ctx, rows)
		if err != nil {
			return MemoryRecord{}, "", fmt.Errorf("scan write conflict: %w", err)
		}
		existingKey, ok := memoryConflictKey(existing)
		if !ok || existingKey != key {
			continue
		}
		if memoryContentHash(existing.Title, existing.Content) == memoryContentHash(record.Title, record.Content) {
			return existing, RelationDuplicate, nil
		}
		if write.RelationHint != "" {
			return existing, write.RelationHint, nil
		}
		if contextsCoexist(existing, record) {
			return existing, RelationCoexists, nil
		}
		if record.SupersedesID == existing.ID ||
			(write.ExplicitUserIntent && (record.Kind == MemoryProfile || hasEntityAttributeKey(record))) ||
			(record.Metadata != nil && strings.EqualFold(record.Metadata["temporal_update"], "true")) {
			return existing, RelationSupersedes, nil
		}
		return existing, RelationUncertain, nil
	}
	if err := rows.Err(); err != nil {
		return MemoryRecord{}, "", fmt.Errorf("iterate write conflicts: %w", err)
	}
	return MemoryRecord{}, "", nil
}

func memoryConflictKey(record MemoryRecord) (string, bool) {
	if record.Metadata != nil {
		if key := compactLine(record.Metadata["fact_key"]); key != "" {
			return string(record.Kind) + "\x00key\x00" + strings.ToLower(key), true
		}
		entity := strings.ToLower(compactLine(record.Metadata["entity"]))
		attribute := strings.ToLower(compactLine(record.Metadata["attribute"]))
		if entity != "" && attribute != "" {
			return string(record.Kind) + "\x00" + entity + "\x00" + attribute, true
		}
	}
	if title := strings.ToLower(compactLine(record.Title)); title != "" {
		return string(record.Kind) + "\x00title\x00" + title, true
	}
	return "", false
}

func hasEntityAttributeKey(record MemoryRecord) bool {
	return record.Metadata != nil && compactLine(record.Metadata["entity"]) != "" && compactLine(record.Metadata["attribute"]) != ""
}

func contextsCoexist(a, b MemoryRecord) bool {
	if a.Metadata == nil || b.Metadata == nil {
		return false
	}
	aContext := strings.ToLower(compactLine(a.Metadata["context"]))
	bContext := strings.ToLower(compactLine(b.Metadata["context"]))
	return aContext != "" && bContext != "" && aContext != bContext
}

func conflictReason(write MemoryWriteContext, fallback string) string {
	if reason := compactLine(write.Reason); reason != "" {
		return reason
	}
	return fallback
}

func markMemoryConflict(ctx context.Context, exec sqlExecer, id string, state ConflictState) (MemoryRecord, error) {
	record, err := memoryLifecycleRecordByID(ctx, exec, id)
	if err != nil {
		return MemoryRecord{}, err
	}
	if record.ConflictState == state {
		return record, nil
	}
	res, err := exec.ExecContext(ctx, `
		UPDATE memories SET conflict_state = ?, revision = revision + 1,
		       updated_at = datetime('now')
		WHERE id = ? AND revision = ? AND status = 'active'`, state, id, record.Revision)
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("mark memory conflict: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		return MemoryRecord{}, fmt.Errorf("memory %q changed during conflict resolution", id)
	}
	record.ConflictState = state
	record.Revision++
	return record, nil
}

func createConflictReviewProposal(ctx context.Context, exec sqlExecer, relation MemoryRelation, left, right MemoryRecord) error {
	if !sameMemoryOwner(left, right) {
		return fmt.Errorf("cannot create cross-owner conflict proposal")
	}
	id := "proposal_" + relation.ID
	desiredSensitivity := stricterMemorySensitivity(left.Sensitivity, right.Sensitivity)
	result, err := exec.ExecContext(ctx, `
		INSERT INTO proposals
			(id, title, body, action_plan, urgency, source_commitment, state,
			 created_at, expires_at, decided_at, action_kind, action_ref,
			 scope, user_id, session_id, sensitivity, source_kind, source_ref, revision)
		VALUES (?, ?, ?, '', 2, '', 'pending', CAST(strftime('%s','now') AS INTEGER),
		        0, 0, 'memory_relation', ?, ?, ?, ?, ?, 'memory_relation', ?, 1)
		ON CONFLICT(id) DO NOTHING`,
		id, "Review conflicting memories",
		"Accept selects the newly proposed memory; dismiss keeps both active. Stored content is not copied into this proposal.",
		relation.ID,
		left.Scope, left.UserID, left.SessionID,
		desiredSensitivity, relation.ID)
	if err != nil {
		return fmt.Errorf("create conflict review proposal: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("create conflict review proposal rows affected: %w", err)
	}
	if affected == 0 {
		var actionKind, actionRef, state, scope, userID, sessionID, sensitivity, sourceKind, sourceRef string
		if err := queryRowContext(ctx, exec, `
			SELECT action_kind, action_ref, state, scope, user_id, session_id,
			       sensitivity, source_kind, source_ref
			FROM proposals WHERE id = ?`, id).Scan(
			&actionKind, &actionRef, &state, &scope, &userID, &sessionID,
			&sensitivity, &sourceKind, &sourceRef); err != nil {
			return fmt.Errorf("read existing conflict review proposal: %w", err)
		}
		if actionKind != "memory_relation" || actionRef != relation.ID ||
			state != "pending" || sourceKind != "memory_relation" || sourceRef != relation.ID ||
			MemoryScope(scope) != left.Scope || userID != left.UserID || sessionID != left.SessionID ||
			MemorySensitivity(sensitivity) != desiredSensitivity {
			return fmt.Errorf("proposal id %q is not the pending review for memory relation %q", id, relation.ID)
		}
		return nil
	}
	if affected != 1 {
		return fmt.Errorf("create conflict review proposal affected %d rows", affected)
	}
	return appendWorldChange(ctx, exec, WorldChange{
		AggregateKind: "proposal", AggregateID: id, Owner: ownerFromMemory(left),
		ChangeKind: "conflict_review_requested", Revision: 1,
	})
}

// RelateMemories records an explicit same-owner relation using the current
// revisions. It never mutates memory status; callers use ResolveMemoryRelation
// for a reviewed conflict decision.
func (s *Store) RelateMemories(ctx context.Context, relation MemoryRelation) (string, error) {
	if err := s.ensure(); err != nil {
		return "", err
	}
	ctx = s.withSecretCodec(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin relate memories: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	left, err := memoryLifecycleRecordByID(ctx, tx, relation.LeftMemoryID)
	if err != nil {
		return "", err
	}
	right, err := memoryLifecycleRecordByID(ctx, tx, relation.RightMemoryID)
	if err != nil {
		return "", err
	}
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners && (!recordOwnedByPrincipal(left, access.Principal) || !recordOwnedByPrincipal(right, access.Principal)) {
		return "", fmt.Errorf("memory relation targets are not writable by current owner")
	}
	relation.LeftRevision, relation.RightRevision = left.Revision, right.Revision
	if relation.DecisionState == "" {
		relation.DecisionState = "proposed"
	}
	if relation.ID == "" {
		relation.ID = relationID(relation.LeftMemoryID, relation.RightMemoryID,
			relation.RelationType, relation.LeftRevision, relation.RightRevision)
	}
	if err := appendMemoryRelation(ctx, tx, relation); err != nil {
		return "", err
	}
	if err := appendWorldChange(ctx, tx, WorldChange{
		AggregateKind: "memory_relation", AggregateID: relation.ID, Owner: ownerFromMemory(left),
		ChangeKind: "created", Revision: 1,
	}); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit relate memories: %w", err)
	}
	committed = true
	return relation.ID, nil
}

func (s *Store) ListMemoryRelations(ctx context.Context, memoryID, decisionState string, limit int) ([]MemoryRelation, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 50
	}
	if strings.TrimSpace(memoryID) != "" {
		if _, err := s.visibleRelationMemory(ctx, memoryID); err != nil {
			return nil, fmt.Errorf("read relation memory: %w", err)
		}
	}
	query := `
		SELECT id, left_memory_id, right_memory_id, relation_type, decision_state,
		       confidence, reason, evidence_json, model, prompt_version,
		       left_revision, right_revision, created_at, COALESCE(resolved_at, '')
		FROM memory_relations WHERE 1=1`
	var args []any
	if strings.TrimSpace(memoryID) != "" {
		query += ` AND (left_memory_id = ? OR right_memory_id = ?)`
		args = append(args, memoryID, memoryID)
	}
	if strings.TrimSpace(decisionState) != "" {
		query += ` AND decision_state = ?`
		args = append(args, decisionState)
	}
	query += ` ORDER BY created_at DESC, id ASC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list memory relations: %w", err)
	}
	defer rows.Close()
	var relations []MemoryRelation
	for rows.Next() {
		relation, err := scanMemoryRelation(rows)
		if err != nil {
			return nil, fmt.Errorf("scan memory relation: %w", err)
		}
		left, err := s.visibleRelationMemory(ctx, relation.LeftMemoryID)
		if err != nil {
			continue
		}
		right, err := s.visibleRelationMemory(ctx, relation.RightMemoryID)
		if err != nil || !sameMemoryOwner(left, right) {
			continue
		}
		relations = append(relations, relation)
	}
	return relations, rows.Err()
}

// GetMemoryRelation returns one relation only when both endpoints are visible to
// the current caller. Endpoint checks use ownership and sensitivity metadata, so
// deciding whether a protected relation is visible never decrypts either memory.
func (s *Store) GetMemoryRelation(ctx context.Context, id string) (MemoryRelation, error) {
	if err := s.ensure(); err != nil {
		return MemoryRelation{}, err
	}
	relation, err := scanMemoryRelation(s.db.QueryRowContext(ctx, `
		SELECT id, left_memory_id, right_memory_id, relation_type, decision_state,
		       confidence, reason, evidence_json, model, prompt_version,
		       left_revision, right_revision, created_at, COALESCE(resolved_at, '')
		FROM memory_relations WHERE id = ?`, strings.TrimSpace(id)))
	if err != nil {
		return MemoryRelation{}, err
	}
	left, err := s.visibleRelationMemory(ctx, relation.LeftMemoryID)
	if err != nil {
		return MemoryRelation{}, err
	}
	right, err := s.visibleRelationMemory(ctx, relation.RightMemoryID)
	if err != nil || !sameMemoryOwner(left, right) {
		if err != nil {
			return MemoryRelation{}, err
		}
		return MemoryRelation{}, sql.ErrNoRows
	}
	return relation, nil
}

func (s *Store) visibleRelationMemory(ctx context.Context, id string) (MemoryRecord, error) {
	record, err := memoryLifecycleRecordByID(ctx, s.db, id)
	if err != nil {
		return MemoryRecord{}, err
	}
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners && !recordVisibleToPrincipal(record, access.Principal) {
		return MemoryRecord{}, sql.ErrNoRows
	}
	if !(DataHandlingPolicy{}).Allows(record.Sensitivity, access.Use,
		access.Principal, access.IncludeSecret) {
		return MemoryRecord{}, sql.ErrNoRows
	}
	return record, nil
}

// ResolveMemoryRelation applies a human decision to a proposed/needs-review
// relation. For contradictions, canonicalID is required when accepting and the
// other record is superseded with revision checks. Reject/coexist decisions keep
// both facts active and clear their conflict flags.
func (s *Store) ResolveMemoryRelation(ctx context.Context, id string, accept bool, canonicalID, reason string) error {
	if err := s.ensure(); err != nil {
		return err
	}
	ctx = s.withSecretCodec(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin resolve memory relation: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	relation, err := scanMemoryRelation(tx.QueryRowContext(ctx, `
		SELECT id, left_memory_id, right_memory_id, relation_type, decision_state,
		       confidence, reason, evidence_json, model, prompt_version,
		       left_revision, right_revision, created_at, COALESCE(resolved_at, '')
		FROM memory_relations WHERE id = ?`, strings.TrimSpace(id)))
	if err != nil {
		return fmt.Errorf("read memory relation: %w", err)
	}
	if relation.DecisionState != "proposed" && relation.DecisionState != "needs_review" {
		return fmt.Errorf("memory relation %q is already %s", id, relation.DecisionState)
	}
	var reviewState string
	reviewErr := tx.QueryRowContext(ctx, `
		SELECT state FROM proposals
		WHERE source_kind = 'memory_relation' AND source_ref = ?`, id).Scan(&reviewState)
	hasReviewProposal := reviewErr == nil
	if reviewErr != nil {
		if !errors.Is(reviewErr, sql.ErrNoRows) {
			return fmt.Errorf("read conflict proposal state: %w", reviewErr)
		}
		if relation.DecisionState == "needs_review" {
			return fmt.Errorf("memory relation %q has no pending review proposal", id)
		}
	}
	if hasReviewProposal && reviewState != "pending" {
		return fmt.Errorf("memory relation %q proposal is already %s", id, reviewState)
	}
	left, err := memoryLifecycleRecordByID(ctx, tx, relation.LeftMemoryID)
	if err != nil {
		return err
	}
	right, err := memoryLifecycleRecordByID(ctx, tx, relation.RightMemoryID)
	if err != nil {
		return err
	}
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners && (!recordOwnedByPrincipal(left, access.Principal) || !recordOwnedByPrincipal(right, access.Principal)) {
		return fmt.Errorf("memory relation not found in current owner scope")
	}
	if left.Revision != relation.LeftRevision || right.Revision != relation.RightRevision {
		return fmt.Errorf("memory relation %q is stale", id)
	}
	resolutionReason := compactLine(reason)
	if left.Sensitivity == MemorySecret || right.Sensitivity == MemorySecret {
		resolutionReason = "protected_secret_relation"
	}
	decision := "rejected"
	if accept {
		decision = "accepted"
	}
	if accept && (relation.RelationType == RelationContradicts || relation.RelationType == RelationUncertain) {
		canonicalID = strings.TrimSpace(canonicalID)
		if canonicalID != left.ID && canonicalID != right.ID {
			return fmt.Errorf("canonical memory must be one of the related records")
		}
		canonical, stale := left, right
		if canonicalID == right.ID {
			canonical, stale = right, left
		}
		canonical, err = clearMemoryConflict(ctx, tx, canonical)
		if err != nil {
			return err
		}
		stale, err = retireLifecycleRecord(ctx, tx, stale, MemorySuperseded, stale.Revision)
		if err != nil {
			return err
		}
		supersedes := MemoryRelation{
			LeftMemoryID: canonical.ID, RightMemoryID: stale.ID, RelationType: RelationSupersedes,
			DecisionState: "accepted", Confidence: 1, Reason: resolutionReason,
			LeftRevision: canonical.Revision, RightRevision: stale.Revision,
		}
		if err := appendMemoryRelation(ctx, tx, supersedes); err != nil {
			return err
		}
		for _, change := range []WorldChange{
			{AggregateKind: "memory", AggregateID: canonical.ID, Owner: ownerFromMemory(canonical), ChangeKind: "conflict_resolved", Revision: canonical.Revision},
			{AggregateKind: "memory", AggregateID: stale.ID, Owner: ownerFromMemory(stale), ChangeKind: "conflict_superseded", Revision: stale.Revision},
		} {
			if err := appendWorldChange(ctx, tx, change); err != nil {
				return err
			}
		}
	} else {
		left, err = clearMemoryConflict(ctx, tx, left)
		if err != nil {
			return err
		}
		right, err = clearMemoryConflict(ctx, tx, right)
		if err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE memory_relations SET decision_state = ?, reason = ?, resolved_at = datetime('now')
		WHERE id = ? AND decision_state IN ('proposed', 'needs_review')`, decision, resolutionReason, id)
	if err != nil {
		return fmt.Errorf("resolve memory relation: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		return fmt.Errorf("memory relation %q changed during resolution", id)
	}
	proposalState := "dismissed"
	if accept {
		proposalState = "accepted"
	}
	proposalResult, err := tx.ExecContext(ctx, `
		UPDATE proposals SET state = ?, decided_at = CAST(strftime('%s','now') AS INTEGER),
		       revision = revision + 1
		WHERE source_kind = 'memory_relation' AND source_ref = ? AND state = 'pending'`, proposalState, id)
	if err != nil {
		return fmt.Errorf("resolve conflict proposal: %w", err)
	}
	proposalAffected, err := proposalResult.RowsAffected()
	if err != nil {
		return fmt.Errorf("resolve conflict proposal rows affected: %w", err)
	}
	if hasReviewProposal && proposalAffected != 1 {
		return fmt.Errorf("memory relation %q proposal changed during resolution", id)
	}
	if !hasReviewProposal && proposalAffected != 0 {
		return fmt.Errorf("memory relation %q unexpectedly changed %d proposals", id, proposalAffected)
	}
	if proposalAffected == 1 {
		if err := appendWorldChange(ctx, tx, WorldChange{
			AggregateKind: "proposal", AggregateID: "proposal_" + id,
			Owner: ownerFromMemory(left), ChangeKind: "decided_" + proposalState, Revision: 2,
		}); err != nil {
			return err
		}
	}
	if err := appendWorldChange(ctx, tx, WorldChange{
		AggregateKind: "memory_relation", AggregateID: id, Owner: ownerFromMemory(left),
		ChangeKind: decision, Revision: 1,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit resolve memory relation: %w", err)
	}
	committed = true
	return nil
}

func clearMemoryConflict(ctx context.Context, exec sqlExecer, record MemoryRecord) (MemoryRecord, error) {
	if record.Status != MemoryActive || record.ConflictState == ConflictNone {
		return record, nil
	}
	res, err := exec.ExecContext(ctx, `
		UPDATE memories SET conflict_state = 'none', revision = revision + 1,
		       updated_at = datetime('now')
		WHERE id = ? AND revision = ? AND status = 'active'`, record.ID, record.Revision)
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("clear memory conflict: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		return MemoryRecord{}, fmt.Errorf("memory %q changed during conflict resolution", record.ID)
	}
	record.ConflictState = ConflictNone
	record.Revision++
	return record, nil
}

func scanMemoryRelation(row rowScanner) (MemoryRelation, error) {
	var relation MemoryRelation
	var evidenceJSON string
	if err := row.Scan(&relation.ID, &relation.LeftMemoryID, &relation.RightMemoryID,
		&relation.RelationType, &relation.DecisionState, &relation.Confidence,
		&relation.Reason, &evidenceJSON, &relation.Model, &relation.PromptVersion,
		&relation.LeftRevision, &relation.RightRevision, &relation.CreatedAt,
		&relation.ResolvedAt); err != nil {
		return MemoryRelation{}, err
	}
	if evidenceJSON != "" && evidenceJSON != "{}" {
		if err := json.Unmarshal([]byte(evidenceJSON), &relation.Evidence); err != nil {
			return MemoryRelation{}, fmt.Errorf("decode memory relation evidence: %w", err)
		}
	}
	return relation, nil
}

type queryRows interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func queryRowsContext(ctx context.Context, exec sqlExecer, query string, args ...any) (*sql.Rows, error) {
	queryer, ok := exec.(queryRows)
	if !ok {
		return nil, fmt.Errorf("query rows unsupported by %T", exec)
	}
	return queryer.QueryContext(ctx, query, args...)
}
