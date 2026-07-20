package world

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

func ownerFromMemory(record MemoryRecord) Owner {
	return Owner{Scope: record.Scope, UserID: record.UserID, SessionID: record.SessionID}
}

// SubmitMemory is the canonical direct-write command. Episode mutations call
// the same policy primitives inside their enclosing Outcome transaction; this
// method supplies the equivalent transaction for CLI/MCP/maintenance callers.
func (s *Store) SubmitMemory(ctx context.Context, record MemoryRecord) (MemoryWriteResult, error) {
	if err := s.ensure(); err != nil {
		return MemoryWriteResult{}, err
	}
	ctx = s.withSecretCodec(ctx)
	write := MemoryWriteContextFromContext(ctx)
	access := DataAccessFromContext(ctx, UseToolSearch)
	if !access.AllOwners {
		if write.Actor == ActorUnknown {
			write.Actor = ActorUser
			write.EvidenceType = EvidenceUserExplicit
			write.ExplicitUserIntent = true
		}
		stampMemoryOwner(&record, OutcomeMeta{
			UserID: access.Principal.UserID, SessionID: access.Principal.SessionID,
			Actor: write.Actor,
		})
	}
	if write.SourceEpisode == "" {
		write.SourceEpisode = record.SourceEpisode
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MemoryWriteResult{}, fmt.Errorf("begin submit memory: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	result, err := applyMemoryWrite(ctx, tx, record, write)
	if err != nil {
		return MemoryWriteResult{}, err
	}

	if err := tx.Commit(); err != nil {
		return MemoryWriteResult{}, fmt.Errorf("commit submit memory: %w", err)
	}
	committed = true
	return result, nil
}

func applyMemoryWrite(ctx context.Context, exec sqlExecer, record MemoryRecord, write MemoryWriteContext) (MemoryWriteResult, error) {
	policy := EvaluateMemoryWrite(record, write)
	result := MemoryWriteResult{Decision: policy.Decision, ReasonCodes: append([]string(nil), policy.ReasonCodes...)}
	switch policy.Decision {
	case WriteRemember:
		memoryID, created, conflictEffect, err := rememberWithConflictResolution(ctx, exec, policy.Record, policy.WriteContext)
		if err != nil {
			return MemoryWriteResult{}, err
		}
		result.MemoryID, result.Created = memoryID, created
		result.Relations = append(result.Relations, conflictEffect.Relations...)
		stored, err := memoryOwnerByID(ctx, exec, memoryID)
		if err != nil {
			return MemoryWriteResult{}, err
		}
		revision := stored.Revision
		if err := appendMemoryRecordEvidence(ctx, exec, stored, MemoryEvidence{
			EvidenceType: policy.WriteContext.EvidenceType,
			EvidenceRef:  policy.WriteContext.EvidenceRef, Actor: policy.WriteContext.Actor,
			SourceEpisode: policy.WriteContext.SourceEpisode, Confidence: stored.Confidence,
		}); err != nil {
			return MemoryWriteResult{}, err
		}
		if err := appendMemoryDecision(ctx, exec, memoryID, "", WriteRemember,
			policy.ReasonCodes, policy.WriteContext); err != nil {
			return MemoryWriteResult{}, err
		}
		changeKind := conflictEffect.ChangeKind
		if changeKind == "" {
			changeKind = "remembered"
		}
		if !created && changeKind == "remembered" {
			changeKind = "evidence_appended"
		}
		for _, change := range conflictEffect.Changes {
			if err := appendWorldChange(ctx, exec, change); err != nil {
				return MemoryWriteResult{}, err
			}
		}
		if err := appendWorldChange(ctx, exec, WorldChange{
			AggregateKind: "memory", AggregateID: memoryID, Owner: ownerFromMemory(stored),
			ChangeKind: changeKind, Revision: revision, SourceEpisode: policy.WriteContext.SourceEpisode,
		}); err != nil {
			return MemoryWriteResult{}, err
		}
	case WriteRequestConfirmation:
		candidateID, err := proposeMemory(ctx, exec, policy.Record, policy.WriteContext, policy.ReasonCodes)
		if err != nil {
			return MemoryWriteResult{}, err
		}
		result.CandidateID, result.Created = candidateID, true
	case WriteJournalOnly:
		if err := journalMemoryCandidate(ctx, exec, policy.Record, policy.WriteContext, policy.ReasonCodes); err != nil {
			return MemoryWriteResult{}, err
		}
	case WriteReject:
		if err := appendMemoryDecision(ctx, exec, "", "", WriteReject,
			policy.ReasonCodes, policy.WriteContext); err != nil {
			return MemoryWriteResult{}, err
		}
	default:
		return MemoryWriteResult{}, fmt.Errorf("unsupported memory write decision %q", policy.Decision)
	}

	return result, nil
}

func appendWorldChange(ctx context.Context, exec sqlExecer, change WorldChange) error {
	owner, err := change.Owner.Normalize()
	if err != nil {
		return fmt.Errorf("normalize world change owner: %w", err)
	}
	if strings.TrimSpace(change.AggregateKind) == "" || strings.TrimSpace(change.AggregateID) == "" || strings.TrimSpace(change.ChangeKind) == "" {
		return fmt.Errorf("world change aggregate kind, id, and change kind are required")
	}
	if change.Revision <= 0 {
		change.Revision = 1
	}
	_, err = exec.ExecContext(ctx, `
		INSERT INTO world_changes
			(aggregate_kind, aggregate_id, scope, user_id, session_id, change_kind, revision, source_episode)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		change.AggregateKind, change.AggregateID, owner.Scope, owner.UserID, owner.SessionID,
		change.ChangeKind, change.Revision, strings.TrimSpace(change.SourceEpisode))
	if err != nil {
		return fmt.Errorf("append world change: %w", err)
	}
	return nil
}

func memoryRevision(ctx context.Context, exec sqlExecer, id string) (int, error) {
	var revision int
	if err := queryRowContext(ctx, exec, `SELECT revision FROM memories WHERE id = ?`, id).Scan(&revision); err != nil {
		return 0, fmt.Errorf("read memory revision %q: %w", id, err)
	}
	return revision, nil
}

func appendMemoryEvidence(ctx context.Context, exec sqlExecer, evidence MemoryEvidence) error {
	evidence.MemoryID = strings.TrimSpace(evidence.MemoryID)
	if evidence.MemoryID == "" || evidence.EvidenceType == "" || evidence.Actor == "" {
		return fmt.Errorf("memory evidence requires memory id, evidence type, and actor")
	}
	if evidence.Confidence < 0 || evidence.Confidence > 1 {
		return fmt.Errorf("memory evidence confidence must be between 0 and 1")
	}
	metadata, err := json.Marshal(evidence.Metadata)
	if err != nil {
		return fmt.Errorf("encode memory evidence metadata: %w", err)
	}
	if string(metadata) == "null" {
		metadata = []byte("{}")
	}
	if evidence.ID == "" {
		sum := sha256.Sum256([]byte(strings.Join([]string{
			evidence.MemoryID, string(evidence.EvidenceType), evidence.EvidenceRef,
			evidence.PayloadHash, evidence.SourceEpisode,
		}, "\x00")))
		evidence.ID = "evidence_" + hex.EncodeToString(sum[:16])
	}
	_, err = exec.ExecContext(ctx, `
		INSERT OR IGNORE INTO memory_evidence
			(id, memory_id, evidence_type, evidence_ref, actor_type, source_episode,
			 confidence, payload_hash, metadata_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		evidence.ID, evidence.MemoryID, evidence.EvidenceType, strings.TrimSpace(evidence.EvidenceRef),
		evidence.Actor, strings.TrimSpace(evidence.SourceEpisode), evidence.Confidence,
		evidence.PayloadHash, string(metadata))
	if err != nil {
		return fmt.Errorf("append memory evidence: %w", err)
	}
	return nil
}

// appendMemoryRecordEvidence uses the keyed blind index for secret records so
// the append-only evidence table cannot be used as a plaintext dictionary
// oracle. Public/private evidence retains the stable SHA-256 payload hash.
func appendMemoryRecordEvidence(ctx context.Context, exec sqlExecer, record MemoryRecord, evidence MemoryEvidence) error {
	evidence.MemoryID = record.ID
	if record.Sensitivity == MemorySecret {
		if strings.TrimSpace(record.blindIndex) == "" {
			return fmt.Errorf("secret memory %q has no blind index for evidence", record.ID)
		}
		evidence.PayloadHash = record.blindIndex
	} else {
		evidence.PayloadHash = memoryContentHash(record.Title, record.Content)
	}
	return appendMemoryEvidence(ctx, exec, evidence)
}

func appendMemoryDecision(
	ctx context.Context,
	exec sqlExecer,
	memoryID, candidateID string,
	decision MemoryWriteDecision,
	reasons []string,
	write MemoryWriteContext,
) error {
	reasonJSON, err := json.Marshal(reasons)
	if err != nil {
		return fmt.Errorf("encode memory decision reasons: %w", err)
	}
	seed := strings.Join([]string{memoryID, candidateID, string(decision), write.SourceEpisode, string(write.Actor)}, "\x00")
	sum := sha256.Sum256([]byte(seed))
	id := "memory_decision_" + hex.EncodeToString(sum[:16])
	_, err = exec.ExecContext(ctx, `
		INSERT OR IGNORE INTO memory_decisions
			(id, memory_id, candidate_id, decision, reason_codes_json, actor_type, source_episode)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, id, memoryID, candidateID, decision,
		string(reasonJSON), write.Actor, strings.TrimSpace(write.SourceEpisode))
	if err != nil {
		return fmt.Errorf("append memory decision: %w", err)
	}
	return nil
}

func proposeMemory(
	ctx context.Context,
	exec sqlExecer,
	record MemoryRecord,
	write MemoryWriteContext,
	reasons []string,
) (string, error) {
	record, err := NormalizeMemoryRecord(record)
	if err != nil {
		return "", err
	}
	reasonJSON, err := json.Marshal(reasons)
	if err != nil {
		return "", fmt.Errorf("encode candidate reasons: %w", err)
	}
	seed := strings.Join([]string{record.ID, write.SourceEpisode, record.contentHash}, "\x00")
	sum := sha256.Sum256([]byte(seed))
	id := "candidate_" + hex.EncodeToString(sum[:16])
	storage, storedMetadata, err := prepareMemoryStorage(ctx, record, "candidate:"+id)
	if err != nil {
		return "", err
	}
	_, err = exec.ExecContext(ctx, `
		INSERT OR IGNORE INTO memory_candidates
			(id, memory_id, kind, scope, user_id, session_id, title, content, content_hash,
			 sensitivity, importance, confidence, evidence_type, evidence_ref,
			 actor_type, source_episode, decision_state, reason_codes_json, metadata_json,
			 encrypted_payload, encryption_key_id, encryption_nonce, encryption_version, blind_index)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?, ?, ?, ?, ?)`,
		id, storage.ID, storage.Kind, storage.Scope, storage.UserID, storage.SessionID, storage.Title,
		storage.Content, storage.contentHash, storage.Sensitivity, storage.Importance,
		storage.Confidence, write.EvidenceType, strings.TrimSpace(write.EvidenceRef),
		write.Actor, strings.TrimSpace(write.SourceEpisode), string(reasonJSON), storedMetadata,
		storage.encryptedPayload, storage.encryptionKeyID, storage.encryptionNonce,
		storage.encryptionVersion, storage.blindIndex)
	if err != nil {
		return "", fmt.Errorf("propose memory: %w", err)
	}
	if err := appendMemoryDecision(ctx, exec, "", id, WriteRequestConfirmation, reasons, write); err != nil {
		return "", err
	}
	if err := appendWorldChange(ctx, exec, WorldChange{
		AggregateKind: "memory_candidate", AggregateID: id, Owner: ownerFromMemory(record),
		ChangeKind: "proposed", Revision: 1, SourceEpisode: write.SourceEpisode,
	}); err != nil {
		return "", err
	}
	return id, nil
}

func journalMemoryCandidate(
	ctx context.Context,
	exec sqlExecer,
	record MemoryRecord,
	write MemoryWriteContext,
	reasons []string,
) error {
	if record.Sensitivity == MemorySecret {
		return fmt.Errorf("secret memory cannot be written to plaintext journal storage")
	}
	seed := strings.Join([]string{record.ID, write.SourceEpisode, memoryContentHash(record.Title, record.Content)}, "\x00")
	sum := sha256.Sum256([]byte(seed))
	journalID := "journal_memory_candidate_" + hex.EncodeToString(sum[:16])
	entry := JournalEntry{
		ID:   journalID,
		Kind: "observation", Summary: compactLine(record.Title), Detail: strings.TrimSpace(record.Content),
		Scope: string(record.Scope), UserID: record.UserID, SessionID: record.SessionID,
		Sensitivity: record.Sensitivity, ActorType: write.Actor,
	}
	if entry.Summary == "" {
		entry.Summary = compactLine(record.Content)
	}
	if err := appendJournal(ctx, exec, entry); err != nil {
		return err
	}
	if err := appendMemoryDecision(ctx, exec, "", journalID, WriteJournalOnly, reasons, write); err != nil {
		return err
	}
	return appendWorldChange(ctx, exec, WorldChange{
		AggregateKind: "journal", AggregateID: journalID, Owner: ownerFromMemory(record),
		ChangeKind: "memory_candidate_journaled", Revision: 1, SourceEpisode: write.SourceEpisode,
	})
}

// ListMemoryCandidates returns candidate truth claims for one visible owner.
func (s *Store) ListMemoryCandidates(ctx context.Context, state CandidateState, owner MemoryOwner, limit int) ([]MemoryCandidate, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	ctx = s.withSecretCodec(ctx)
	if limit <= 0 {
		limit = 50
	}
	access := DataAccessFromContext(ctx, UseToolSearch)
	if owner.UserID == "" && owner.SessionID == "" && !access.AllOwners {
		owner = access.Principal
	}
	where := "1=1"
	var args []any
	if !access.AllOwners || owner.UserID != "" || owner.SessionID != "" {
		where, args = worldMemoryVisibility(nil, owner.SessionID, owner.UserID, "")
	}
	if !(DataHandlingPolicy{}).Allows(MemorySecret, access.Use, access.Principal, access.IncludeSecret) {
		where += " AND sensitivity != 'secret'"
	}
	if !access.Principal.Authenticated() && !access.AllOwners {
		where += " AND sensitivity != 'private'"
	}
	if state != "" {
		where += " AND decision_state = ?"
		args = append(args, state)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, memory_id, kind, scope, user_id, session_id, title, content, sensitivity,
		       importance, confidence, evidence_type, evidence_ref, actor_type,
		       source_episode, decision_state, reason_codes_json, metadata_json,
		       created_at, COALESCE(expires_at, ''), COALESCE(decided_at, ''),
		       encrypted_payload, encryption_key_id, encryption_nonce, encryption_version, blind_index
		FROM memory_candidates WHERE `+where+`
		ORDER BY created_at ASC, id ASC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("list memory candidates: %w", err)
	}
	defer rows.Close()
	var result []MemoryCandidate
	for rows.Next() {
		candidate, err := scanMemoryCandidate(ctx, rows)
		if err != nil {
			return nil, fmt.Errorf("scan memory candidate: %w", err)
		}
		result = append(result, candidate)
	}
	return result, rows.Err()
}

func scanMemoryCandidate(ctx context.Context, row rowScanner) (MemoryCandidate, error) {
	var candidate MemoryCandidate
	var reasonJSON, metadataJSON string
	err := row.Scan(
		&candidate.ID, &candidate.Record.ID, &candidate.Record.Kind, &candidate.Record.Scope,
		&candidate.Record.UserID, &candidate.Record.SessionID, &candidate.Record.Title,
		&candidate.Record.Content, &candidate.Record.Sensitivity, &candidate.Record.Importance,
		&candidate.Record.Confidence, &candidate.EvidenceType, &candidate.EvidenceRef,
		&candidate.Actor, &candidate.Record.SourceEpisode, &candidate.Decision,
		&reasonJSON, &metadataJSON, &candidate.CreatedAt, &candidate.ExpiresAt, &candidate.DecidedAt,
		&candidate.Record.encryptedPayload, &candidate.Record.encryptionKeyID,
		&candidate.Record.encryptionNonce, &candidate.Record.encryptionVersion, &candidate.Record.blindIndex,
	)
	if err != nil {
		return MemoryCandidate{}, err
	}
	if err := json.Unmarshal([]byte(reasonJSON), &candidate.ReasonCodes); err != nil {
		return MemoryCandidate{}, fmt.Errorf("decode candidate reasons: %w", err)
	}
	if metadataJSON != "" && metadataJSON != "{}" {
		if err := json.Unmarshal([]byte(metadataJSON), &candidate.Record.Metadata); err != nil {
			return MemoryCandidate{}, fmt.Errorf("decode candidate metadata: %w", err)
		}
	}
	candidate.Record.Source = "memory_candidate"
	candidate.Record.ActorType = candidate.Actor
	if candidate.Record.Sensitivity == MemorySecret {
		decrypted, err := secretCodecFromContext(ctx).openMemory(ctx, "candidate:"+candidate.ID, candidate.Record)
		if err != nil {
			return MemoryCandidate{}, err
		}
		candidate.Record = decrypted
	}
	return candidate, nil
}

// DecideMemoryCandidate atomically accepts or rejects a pending candidate. An
// accepted candidate is promoted deterministically; no second model call gets
// to reinterpret what the user approved.
func (s *Store) DecideMemoryCandidate(ctx context.Context, id string, accept bool) (string, error) {
	if err := s.ensure(); err != nil {
		return "", err
	}
	ctx = s.withSecretCodec(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin candidate decision: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	row := tx.QueryRowContext(ctx, `
		SELECT id, memory_id, kind, scope, user_id, session_id, title, content, sensitivity,
		       importance, confidence, evidence_type, evidence_ref, actor_type,
		       source_episode, decision_state, reason_codes_json, metadata_json,
		       created_at, COALESCE(expires_at, ''), COALESCE(decided_at, ''),
		       encrypted_payload, encryption_key_id, encryption_nonce, encryption_version, blind_index
		FROM memory_candidates WHERE id = ?`, strings.TrimSpace(id))
	candidate, err := scanMemoryCandidate(ctx, row)
	if err != nil {
		return "", fmt.Errorf("read memory candidate: %w", err)
	}
	if candidate.Decision != CandidatePending {
		return "", fmt.Errorf("memory candidate %q is already %s", id, candidate.Decision)
	}
	principal := MemoryOwnerFromContext(ctx)
	if principal.UserID != "" || principal.SessionID != "" {
		// Candidate ownership is checked directly to avoid broadening visibility
		// through an accidental AllOwners-style flag.
		if !recordVisibleToPrincipal(candidate.Record, principal) {
			return "", fmt.Errorf("memory candidate %q not found in current owner scope", id)
		}
	}

	state := CandidateRejected
	memoryID := ""
	write := MemoryWriteContext{
		Actor: ActorUser, EvidenceType: EvidenceUserExplicit, EvidenceRef: candidate.EvidenceRef,
		ExplicitUserIntent: true, SourceEpisode: candidate.Record.SourceEpisode,
	}
	if accept {
		state = CandidateAccepted
		candidate.Record.Source = "candidate_promotion"
		policy := EvaluateMemoryWrite(candidate.Record, write)
		candidate.Record = policy.Record
		var conflictEffect memoryConflictEffect
		memoryID, _, conflictEffect, err = rememberWithConflictResolution(ctx, tx, candidate.Record, write)
		if err != nil {
			return "", err
		}
		for _, change := range conflictEffect.Changes {
			if err := appendWorldChange(ctx, tx, change); err != nil {
				return "", err
			}
		}
		stored, err := memoryOwnerByID(ctx, tx, memoryID)
		if err != nil {
			return "", err
		}
		revision := stored.Revision
		if err := appendMemoryRecordEvidence(ctx, tx, stored, MemoryEvidence{
			EvidenceType: EvidenceUserExplicit, EvidenceRef: candidate.ID,
			Actor: ActorUser, SourceEpisode: candidate.Record.SourceEpisode,
			Confidence: stored.Confidence,
		}); err != nil {
			return "", err
		}
		if err := appendWorldChange(ctx, tx, WorldChange{
			AggregateKind: "memory", AggregateID: memoryID, Owner: ownerFromMemory(stored),
			ChangeKind: "candidate_promoted_" + conflictEffect.ChangeKind, Revision: revision, SourceEpisode: candidate.Record.SourceEpisode,
		}); err != nil {
			return "", err
		}
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE memory_candidates SET decision_state = ?, decided_at = datetime('now')
		WHERE id = ? AND decision_state = 'pending'`, state, id)
	if err != nil {
		return "", fmt.Errorf("decide memory candidate: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		return "", fmt.Errorf("memory candidate %q changed during decision", id)
	}
	decision := WriteReject
	if accept {
		decision = WriteRemember
	}
	if err := appendMemoryDecision(ctx, tx, memoryID, id, decision, []string{"user_review"}, write); err != nil {
		return "", err
	}
	if err := appendWorldChange(ctx, tx, WorldChange{
		AggregateKind: "memory_candidate", AggregateID: id, Owner: ownerFromMemory(candidate.Record),
		ChangeKind: string(state), Revision: 1, SourceEpisode: candidate.Record.SourceEpisode,
	}); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit candidate decision: %w", err)
	}
	committed = true
	return memoryID, nil
}

// ListWorldChanges is the common incremental input for derived maintenance.
func (s *Store) ListWorldChanges(ctx context.Context, after int64, limit int) ([]WorldChange, error) {
	if err := s.ensure(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT seq, aggregate_kind, aggregate_id, scope, user_id, session_id,
		       change_kind, revision, source_episode, occurred_at
		FROM world_changes WHERE seq > ? ORDER BY seq ASC LIMIT ?`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("list world changes: %w", err)
	}
	defer rows.Close()
	var changes []WorldChange
	for rows.Next() {
		var change WorldChange
		if err := rows.Scan(&change.Seq, &change.AggregateKind, &change.AggregateID,
			&change.Owner.Scope, &change.Owner.UserID, &change.Owner.SessionID,
			&change.ChangeKind, &change.Revision, &change.SourceEpisode, &change.OccurredAt); err != nil {
			return nil, fmt.Errorf("scan world change: %w", err)
		}
		changes = append(changes, change)
	}
	return changes, rows.Err()
}

func relationID(left, right string, relation RelationType, leftRevision, rightRevision int) string {
	if left > right {
		left, right = right, left
		leftRevision, rightRevision = rightRevision, leftRevision
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%d", left, right, relation, leftRevision, rightRevision)))
	return "relation_" + hex.EncodeToString(sum[:16])
}

func appendMemoryRelation(ctx context.Context, exec sqlExecer, relation MemoryRelation) error {
	if relation.LeftMemoryID == "" || relation.RightMemoryID == "" || relation.LeftMemoryID == relation.RightMemoryID {
		return fmt.Errorf("memory relation requires distinct memory ids")
	}
	switch relation.RelationType {
	case RelationDuplicate, RelationSupersedes, RelationContradicts, RelationSupports, RelationCoexists, RelationUncertain:
	default:
		return fmt.Errorf("invalid memory relation type %q", relation.RelationType)
	}
	if relation.Confidence < 0 || relation.Confidence > 1 {
		return fmt.Errorf("memory relation confidence must be between 0 and 1")
	}
	left, err := memoryOwnerByID(ctx, exec, relation.LeftMemoryID)
	if err != nil {
		return fmt.Errorf("read left relation memory: %w", err)
	}
	right, err := memoryOwnerByID(ctx, exec, relation.RightMemoryID)
	if err != nil {
		return fmt.Errorf("read right relation memory: %w", err)
	}
	if !sameMemoryOwner(left, right) {
		return fmt.Errorf("cannot relate memories across owner scopes")
	}
	if relation.LeftRevision == 0 {
		relation.LeftRevision = left.Revision
	}
	if relation.RightRevision == 0 {
		relation.RightRevision = right.Revision
	}
	if relation.LeftRevision != left.Revision || relation.RightRevision != right.Revision {
		return fmt.Errorf("memory relation snapshot is stale")
	}
	if relation.ID == "" {
		relation.ID = relationID(relation.LeftMemoryID, relation.RightMemoryID, relation.RelationType,
			relation.LeftRevision, relation.RightRevision)
	}
	if relation.DecisionState == "" {
		relation.DecisionState = "proposed"
	}
	evidenceJSON, err := json.Marshal(relation.Evidence)
	if err != nil {
		return fmt.Errorf("encode relation evidence: %w", err)
	}
	if string(evidenceJSON) == "null" {
		evidenceJSON = []byte("{}")
	}
	_, err = exec.ExecContext(ctx, `
		INSERT OR IGNORE INTO memory_relations
			(id, left_memory_id, right_memory_id, relation_type, decision_state,
			 confidence, reason, evidence_json, model, prompt_version, left_revision, right_revision)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, relation.ID, relation.LeftMemoryID,
		relation.RightMemoryID, relation.RelationType, relation.DecisionState, relation.Confidence,
		compactLine(relation.Reason), string(evidenceJSON), relation.Model, relation.PromptVersion,
		relation.LeftRevision, relation.RightRevision)
	if err != nil {
		return fmt.Errorf("append memory relation: %w", err)
	}
	return nil
}

// RestoreMemory reactivates a soft-forgotten memory with optimistic concurrency.
// Superseded rows are not restorable because doing so would create two canonical
// versions of the same fact chain.
func (s *Store) RestoreMemory(ctx context.Context, id string, expectedRevision int) error {
	if err := s.ensure(); err != nil {
		return err
	}
	ctx = s.withSecretCodec(ctx)
	if expectedRevision <= 0 {
		return fmt.Errorf("restore memory requires expected revision")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin restore memory: %w", err)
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
	owner := MemoryOwnerFromContext(ctx)
	if (owner.UserID != "" || owner.SessionID != "") && !recordVisibleToPrincipal(record, owner) {
		return fmt.Errorf("memory %q not found in current owner scope", id)
	}
	restored, err := restoreMemoryAtRevision(ctx, tx, id, expectedRevision)
	if err != nil {
		return err
	}
	if err := appendWorldChange(ctx, tx, WorldChange{
		AggregateKind: "memory", AggregateID: id, Owner: ownerFromMemory(record),
		ChangeKind: "restored", Revision: restored.Revision,
	}); err != nil {
		return err
	}
	write := MemoryWriteContextFromContext(ctx)
	if write.Actor == ActorUnknown {
		write.Actor = ActorSystem
	}
	if write.EvidenceType == "" {
		write.EvidenceType = EvidenceSystemDerived
	}
	if err := appendMemoryDecision(ctx, tx, id, "", WriteRemember,
		[]string{"restored_from_grace"}, write); err != nil {
		return err
	}
	if err := appendJournal(ctx, tx, JournalEntry{
		Kind: "correction", Summary: "Memory restored: " + id,
		Detail: compactLine(write.Reason),
		Scope:  string(record.Scope), UserID: record.UserID, SessionID: record.SessionID,
		Sensitivity: record.Sensitivity, ActorType: write.Actor,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit restore memory: %w", err)
	}
	committed = true
	return nil
}

func restoreMemoryAtRevision(ctx context.Context, exec sqlExecer, id string, expectedRevision int) (MemoryRecord, error) {
	id = strings.TrimSpace(id)
	if id == "" || expectedRevision <= 0 {
		return MemoryRecord{}, fmt.Errorf("restore memory requires id and expected revision")
	}
	record, err := memoryOwnerByID(ctx, exec, id)
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("read memory for restore: %w", err)
	}
	if record.Status != MemoryForgotten {
		return MemoryRecord{}, fmt.Errorf("memory %q is not forgotten", id)
	}
	res, err := exec.ExecContext(ctx, `
		UPDATE memories SET status = 'active', storage_tier = 'hot', valid_to = NULL,
		       revision = revision + 1, updated_at = datetime('now')
		WHERE id = ? AND revision = ? AND status = 'forgotten'
		  AND NOT EXISTS (
		      SELECT 1 FROM memories active
		      WHERE active.id != memories.id AND active.status = 'active'
		        AND active.kind = memories.kind AND active.scope = memories.scope
		        AND active.user_id = memories.user_id AND active.session_id = memories.session_id
		        AND active.content_hash = memories.content_hash
		  )`, id, expectedRevision)
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("restore memory %q: %w", id, err)
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		return MemoryRecord{}, fmt.Errorf("memory %q changed or conflicts with an active duplicate", id)
	}
	record.Status = MemoryActive
	record.StorageTier = StorageHot
	record.ValidTo = ""
	record.Revision = expectedRevision + 1
	return record, nil
}

func recordVisibleToPrincipal(record MemoryRecord, principal MemoryOwner) bool {
	switch record.Scope {
	case MemoryScopeGlobal:
		return true
	case MemoryScopeUser:
		return record.UserID == "" || (principal.UserID != "" && record.UserID == principal.UserID)
	case MemoryScopeSession:
		if principal.SessionID == "" || record.SessionID != principal.SessionID {
			return false
		}
		return record.UserID == "" || (principal.UserID != "" && record.UserID == principal.UserID)
	default:
		return false
	}
}
