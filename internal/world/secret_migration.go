package world

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

type SecretMigrationReport struct {
	MemoriesEncrypted    int
	CandidatesEncrypted  int
	JournalsEncrypted    int
	CommitmentsEncrypted int
	KeyID                string
	Compacted            bool
}

// ConfigureSecretStorage installs key custody, encrypts legacy plaintext
// secret rows (or rotates envelopes to the provider's active key), verifies the
// visible columns are blank, then checkpoints and compacts SQLite so plaintext
// is not retained in free pages or WAL frames.
func (s *Store) ConfigureSecretStorage(ctx context.Context, provider SecretKeyProvider) (SecretMigrationReport, error) {
	if err := s.ensure(); err != nil {
		return SecretMigrationReport{}, err
	}
	s.secretConfigureLock.Lock()
	defer s.secretConfigureLock.Unlock()
	if err := requirePartitionMaintenance(ctx); err != nil {
		return SecretMigrationReport{}, err
	}
	if provider == nil {
		return SecretMigrationReport{}, ErrSecretKeyUnavailable
	}
	codec := NewSecretCodec(provider)
	ctx = withSecretCodec(ctx, codec)
	keyID, _, err := provider.CurrentKey(ctx)
	if err != nil {
		return SecretMigrationReport{}, err
	}
	report := SecretMigrationReport{KeyID: keyID}
	if _, err := s.db.ExecContext(ctx, `PRAGMA secure_delete = ON`); err != nil {
		return report, fmt.Errorf("enable secure delete: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return report, fmt.Errorf("begin secret migration: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	memoryRows, err := tx.QueryContext(ctx, memorySelect+` WHERE sensitivity = 'secret' ORDER BY id`)
	if err != nil {
		return report, fmt.Errorf("list secret memories: %w", err)
	}
	var memories []MemoryRecord
	for memoryRows.Next() {
		record, scanErr := scanMemoryRowRaw(memoryRows)
		if scanErr != nil {
			_ = memoryRows.Close()
			return report, fmt.Errorf("scan secret memory: %w", scanErr)
		}
		memories = append(memories, record)
	}
	if err := memoryRows.Close(); err != nil {
		return report, fmt.Errorf("close secret memory rows: %w", err)
	}
	for _, raw := range memories {
		if raw.encryptionVersion == secretEnvelopeVersion && raw.encryptionKeyID == keyID &&
			raw.Title == "" && raw.Content == "" && raw.Source == "" && len(raw.Metadata) == 0 &&
			len(raw.encryptedPayload) > 0 {
			continue
		}
		plaintext := raw
		if raw.encryptionVersion > 0 || len(raw.encryptedPayload) > 0 {
			plaintext, err = codec.openMemory(ctx, "memory", raw)
			if err != nil {
				return report, err
			}
			if plaintext.Source == "" {
				plaintext.Source = raw.Source
			}
			if len(plaintext.Metadata) == 0 && len(raw.Metadata) > 0 {
				plaintext.Metadata = raw.Metadata
			}
		}
		storage, _, err := prepareMemoryStorage(ctx, plaintext, "memory")
		if err != nil {
			return report, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE memories
				SET title = '', content = '', source = '', content_hash = ?, metadata_json = '{}',
			    embedding = NULL, embedding_model = '', embedding_dimension = 0,
			    encrypted_payload = ?, encryption_key_id = ?, encryption_nonce = ?,
			    encryption_version = ?, blind_index = ?
			WHERE id = ? AND sensitivity = 'secret'`, storage.contentHash,
			storage.encryptedPayload, storage.encryptionKeyID, storage.encryptionNonce,
			storage.encryptionVersion, storage.blindIndex, storage.ID); err != nil {
			return report, fmt.Errorf("encrypt secret memory %q: %w", storage.ID, err)
		}
		report.MemoriesEncrypted++
	}

	candidates, err := loadRawSecretCandidates(ctx, tx)
	if err != nil {
		return report, err
	}
	for _, candidate := range candidates {
		raw := candidate.Record
		if raw.encryptionVersion == secretEnvelopeVersion && raw.encryptionKeyID == keyID &&
			raw.Title == "" && raw.Content == "" && len(raw.Metadata) == 0 &&
			len(raw.encryptedPayload) > 0 {
			continue
		}
		plaintext := raw
		if raw.encryptionVersion > 0 || len(raw.encryptedPayload) > 0 {
			plaintext, err = codec.openMemory(ctx, "candidate:"+candidate.ID, raw)
			if err != nil {
				return report, err
			}
			if len(plaintext.Metadata) == 0 && len(raw.Metadata) > 0 {
				plaintext.Metadata = raw.Metadata
			}
		}
		storage, _, err := prepareMemoryStorage(ctx, plaintext, "candidate:"+candidate.ID)
		if err != nil {
			return report, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE memory_candidates
			SET title = '', content = '', content_hash = ?, metadata_json = '{}',
			    encrypted_payload = ?, encryption_key_id = ?, encryption_nonce = ?,
			    encryption_version = ?, blind_index = ?
			WHERE id = ? AND sensitivity = 'secret'`, storage.contentHash,
			storage.encryptedPayload, storage.encryptionKeyID, storage.encryptionNonce,
			storage.encryptionVersion, storage.blindIndex, candidate.ID); err != nil {
			return report, fmt.Errorf("encrypt secret candidate %q: %w", candidate.ID, err)
		}
		report.CandidatesEncrypted++
	}
	journals, err := loadRawSecretJournals(ctx, tx)
	if err != nil {
		return report, err
	}
	for _, raw := range journals {
		if raw.encryptionVersion == secretEnvelopeVersion && raw.encryptionKeyID == keyID &&
			raw.Summary == "" && raw.Detail == "" && len(raw.encryptedPayload) > 0 {
			continue
		}
		plaintext := raw
		if raw.encryptionVersion > 0 || len(raw.encryptedPayload) > 0 {
			plaintext, err = openJournalStorage(ctx, raw)
			if err != nil {
				return report, err
			}
		}
		storage, err := prepareJournalStorage(ctx, plaintext)
		if err != nil {
			return report, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE journal
			SET summary = '', detail = '', embedding = NULL, embedding_model = '',
			    embedding_dimension = 0, encrypted_payload = ?, encryption_key_id = ?,
			    encryption_nonce = ?, encryption_version = ?
			WHERE id = ? AND sensitivity = 'secret'`, storage.encryptedPayload,
			storage.encryptionKeyID, storage.encryptionNonce, storage.encryptionVersion,
			storage.ID); err != nil {
			return report, fmt.Errorf("encrypt secret journal %q: %w", storage.ID, err)
		}
		report.JournalsEncrypted++
	}
	commitments, err := loadRawSecretCommitments(ctx, tx)
	if err != nil {
		return report, err
	}
	for _, raw := range commitments {
		if raw.encryptionVersion == secretEnvelopeVersion && raw.encryptionKeyID == keyID &&
			raw.Title == "" && raw.Body == "" && raw.Horizon == "" && len(raw.encryptedPayload) > 0 {
			continue
		}
		plaintext := raw
		if raw.encryptionVersion > 0 || len(raw.encryptedPayload) > 0 {
			plaintext, err = openCommitmentStorage(ctx, raw)
			if err != nil {
				return report, err
			}
			if plaintext.Horizon == "" {
				plaintext.Horizon = raw.Horizon
			}
		}
		storage, err := prepareCommitmentStorage(ctx, plaintext)
		if err != nil {
			return report, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE commitments
				SET title = '', body = '', horizon = '', encrypted_payload = ?, encryption_key_id = ?,
			    encryption_nonce = ?, encryption_version = ?
			WHERE id = ? AND sensitivity = 'secret'`, storage.encryptedPayload,
			storage.encryptionKeyID, storage.encryptionNonce, storage.encryptionVersion,
			storage.ID); err != nil {
			return report, fmt.Errorf("encrypt secret commitment %q: %w", storage.ID, err)
		}
		report.CommitmentsEncrypted++
	}
	if err := verifySecretStorage(ctx, tx); err != nil {
		return report, err
	}
	if err := tx.Commit(); err != nil {
		return report, fmt.Errorf("commit secret migration: %w", err)
	}
	committed = true
	// Switch the live store only after every row has been successfully migrated
	// and verified. A bad replacement provider must not evict a working codec.
	s.secretCodec.Store(codec)

	if report.MemoriesEncrypted+report.CandidatesEncrypted+report.JournalsEncrypted+
		report.CommitmentsEncrypted > 0 {
		if err := checkpointSQLite(ctx, s.db); err != nil {
			return report, err
		}
		if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
			return report, fmt.Errorf("compact encrypted secret storage: %w", err)
		}
		if err := checkpointSQLite(ctx, s.db); err != nil {
			return report, err
		}
		report.Compacted = true
	}
	return report, nil
}

func loadRawSecretCommitments(ctx context.Context, tx *sql.Tx) ([]Commitment, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+commitmentSelect+`
		FROM commitments WHERE sensitivity = 'secret' ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list secret commitments: %w", err)
	}
	defer rows.Close()
	var commitments []Commitment
	for rows.Next() {
		var commitment Commitment
		if err := rows.Scan(&commitment.ID, &commitment.Kind, &commitment.Title,
			&commitment.Body, &commitment.State, &commitment.Horizon,
			&commitment.SourceEpisode, &commitment.DueAt, &commitment.Scope,
			&commitment.UserID, &commitment.SessionID, &commitment.Sensitivity,
			&commitment.Revision, &commitment.CreatedAt, &commitment.UpdatedAt,
			&commitment.encryptedPayload, &commitment.encryptionKeyID,
			&commitment.encryptionNonce, &commitment.encryptionVersion); err != nil {
			return nil, fmt.Errorf("scan secret commitment: %w", err)
		}
		commitments = append(commitments, commitment)
	}
	return commitments, rows.Err()
}

func loadRawSecretJournals(ctx context.Context, tx *sql.Tx) ([]JournalEntry, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, episode_id, kind, summary, detail, occurred_at, rollup_id,
		       scope, user_id, session_id, sensitivity, actor_type,
		       encrypted_payload, encryption_key_id, encryption_nonce, encryption_version
		FROM journal WHERE sensitivity = 'secret' ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list secret journals: %w", err)
	}
	defer rows.Close()
	var entries []JournalEntry
	for rows.Next() {
		var entry JournalEntry
		if err := rows.Scan(&entry.ID, &entry.EpisodeID, &entry.Kind, &entry.Summary,
			&entry.Detail, &entry.OccurredAt, &entry.RollupID, &entry.Scope,
			&entry.UserID, &entry.SessionID, &entry.Sensitivity, &entry.ActorType,
			&entry.encryptedPayload, &entry.encryptionKeyID, &entry.encryptionNonce,
			&entry.encryptionVersion); err != nil {
			return nil, fmt.Errorf("scan secret journal: %w", err)
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func loadRawSecretCandidates(ctx context.Context, tx *sql.Tx) ([]MemoryCandidate, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, memory_id, kind, scope, user_id, session_id, title, content,
		       metadata_json, encrypted_payload, encryption_key_id, encryption_nonce,
		       encryption_version, blind_index
		FROM memory_candidates WHERE sensitivity = 'secret' ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list secret candidates: %w", err)
	}
	defer rows.Close()
	var candidates []MemoryCandidate
	for rows.Next() {
		var candidate MemoryCandidate
		var metadataJSON string
		candidate.Record.Sensitivity = MemorySecret
		if err := rows.Scan(&candidate.ID, &candidate.Record.ID, &candidate.Record.Kind,
			&candidate.Record.Scope, &candidate.Record.UserID, &candidate.Record.SessionID,
			&candidate.Record.Title, &candidate.Record.Content, &metadataJSON,
			&candidate.Record.encryptedPayload, &candidate.Record.encryptionKeyID,
			&candidate.Record.encryptionNonce, &candidate.Record.encryptionVersion,
			&candidate.Record.blindIndex); err != nil {
			return nil, fmt.Errorf("scan secret candidate: %w", err)
		}
		if metadataJSON != "" && metadataJSON != "{}" {
			if err := json.Unmarshal([]byte(metadataJSON), &candidate.Record.Metadata); err != nil {
				return nil, fmt.Errorf("decode secret candidate metadata: %w", err)
			}
		}
		candidates = append(candidates, candidate)
	}
	return candidates, rows.Err()
}

func verifySecretStorage(ctx context.Context, tx *sql.Tx) error {
	var invalid int
	if err := tx.QueryRowContext(ctx, `
		SELECT
			  (SELECT COUNT(*) FROM memories
			   WHERE sensitivity = 'secret' AND
			     (title != '' OR content != '' OR source != '' OR metadata_json != '{}' OR encrypted_payload IS NULL OR encryption_version != 1)) +
		  (SELECT COUNT(*) FROM memory_candidates
		   WHERE sensitivity = 'secret' AND
		     (title != '' OR content != '' OR metadata_json != '{}' OR encrypted_payload IS NULL OR encryption_version != 1)) +
		  (SELECT COUNT(*) FROM journal
		   WHERE sensitivity = 'secret' AND
		     (summary != '' OR detail != '' OR encrypted_payload IS NULL OR encryption_version != 1)) +
			  (SELECT COUNT(*) FROM commitments
			   WHERE sensitivity = 'secret' AND
			     (title != '' OR body != '' OR horizon != '' OR encrypted_payload IS NULL OR encryption_version != 1))`).Scan(&invalid); err != nil {
		return fmt.Errorf("verify encrypted secret storage: %w", err)
	}
	if invalid != 0 {
		return fmt.Errorf("secret storage verification failed for %d row(s)", invalid)
	}
	return nil
}

func checkpointSQLite(ctx context.Context, db *sql.DB) error {
	var busy, logFrames, checkpointed int
	if err := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("checkpoint secret storage WAL: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("checkpoint secret storage WAL remained busy")
	}
	return nil
}
