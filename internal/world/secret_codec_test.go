package world

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Forest-Isle/daimon/internal/store"
)

func testSecretProvider(t *testing.T, active string, keys map[string]byte) SecretKeyProvider {
	t.Helper()
	material := make(map[string][]byte, len(keys))
	for id, value := range keys {
		material[id] = bytes.Repeat([]byte{value}, secretKeySize)
	}
	provider, err := NewStaticSecretKeyProvider(active, material)
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func TestSecretMemoryEnvelopeFailsClosedAndDecryptsOnlyWithExplicitAccess(t *testing.T) {
	t.Setenv("DAIMON_MEMORY_SECRET_KEY", "")
	db := openWorldTestDB(t)
	t.Setenv("DAIMON_MEMORY_SECRET_KEY", "")
	worldStore := NewStore(db.DB)
	record := MemoryRecord{
		ID: "memory_encrypted_secret", Kind: MemoryProfile, Scope: MemoryScopeUser,
		UserID: "u1", Title: "Credential", Content: "vault password is cobalt-otter-947",
		Sensitivity: MemorySecret, Metadata: map[string]string{"account": "primary"},
	}
	if _, _, err := worldStore.Remember(context.Background(), record); !errors.Is(err, ErrSecretKeyUnavailable) {
		t.Fatalf("secret write without key err=%v", err)
	}
	provider := testSecretProvider(t, "key-a", map[string]byte{"key-a": 0x31})
	if _, err := worldStore.ConfigureSecretStorage(context.Background(), provider); err != nil {
		t.Fatal(err)
	}
	if _, _, err := worldStore.Remember(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	var title, content, metadata, keyID, blind string
	var payload, nonce []byte
	var version int
	if err := db.QueryRow(`
		SELECT title, content, metadata_json, encrypted_payload, encryption_key_id,
		       encryption_nonce, encryption_version, blind_index
		FROM memories WHERE id = ?`, record.ID).Scan(&title, &content, &metadata, &payload,
		&keyID, &nonce, &version, &blind); err != nil {
		t.Fatal(err)
	}
	if title != "" || content != "" || metadata != "{}" || len(payload) == 0 ||
		keyID != "key-a" || len(nonce) != 12 || version != 1 || blind == "" {
		t.Fatalf("raw secret envelope title=%q content=%q metadata=%q payload=%d key=%q nonce=%d version=%d blind=%q",
			title, content, metadata, len(payload), keyID, len(nonce), version, blind)
	}
	var evidenceHash string
	if err := db.QueryRow(`SELECT payload_hash FROM memory_evidence WHERE memory_id = ?`, record.ID).
		Scan(&evidenceHash); err != nil {
		t.Fatal(err)
	}
	if evidenceHash != blind || evidenceHash == memoryContentHash(record.Title, record.Content) {
		t.Fatalf("secret evidence hash=%q blind=%q", evidenceHash, blind)
	}
	var indexed int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memories_fts WHERE memory_id = ?`, record.ID).Scan(&indexed); err != nil || indexed != 0 {
		t.Fatalf("secret FTS rows=%d err=%v", indexed, err)
	}
	plainCtx := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	if _, err := worldStore.GetMemory(plainCtx, record.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("secret read without explicit access err=%v", err)
	}
	secretCtx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: "u1"}, Use: UseToolSearch, IncludeSecret: true,
	})
	decrypted, err := worldStore.GetMemory(secretCtx, record.ID)
	if err != nil || decrypted.Title != record.Title || decrypted.Content != record.Content ||
		decrypted.Metadata["account"] != "primary" {
		t.Fatalf("decrypted=%+v err=%v", decrypted, err)
	}
	if _, err := db.Exec(`UPDATE memories SET encrypted_payload = X'00' WHERE id = ?`, record.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := worldStore.GetMemory(secretCtx, record.ID); err == nil || !strings.Contains(err.Error(), "authenticate") {
		t.Fatalf("tampered secret read err=%v", err)
	}
}

func TestSecretCandidateUsesEnvelopeAndPromotesAfterReview(t *testing.T) {
	worldStore := NewStore(openWorldTestDB(t).DB)
	provider := testSecretProvider(t, "candidate-key", map[string]byte{"candidate-key": 0x44})
	if _, err := worldStore.ConfigureSecretStorage(context.Background(), provider); err != nil {
		t.Fatal(err)
	}
	ctx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: "u1"}, Use: UseToolSearch, IncludeSecret: true,
	})
	ctx = WithMemoryWriteContext(ctx, MemoryWriteContext{
		Actor: ActorModel, EvidenceType: EvidenceModelInference,
	})
	result, err := worldStore.SubmitMemory(ctx, MemoryRecord{
		ID: "memory_secret_candidate", Scope: MemoryScopeUser, UserID: "u1",
		Content: "recovery phrase is maple river", Sensitivity: MemorySecret,
	})
	if err != nil || result.Decision != WriteRequestConfirmation || result.CandidateID == "" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	var title, content, metadata string
	var payload []byte
	if err := worldStore.db.QueryRow(`
		SELECT title, content, metadata_json, encrypted_payload
		FROM memory_candidates WHERE id = ?`, result.CandidateID).Scan(&title, &content, &metadata, &payload); err != nil {
		t.Fatal(err)
	}
	if title != "" || content != "" || metadata != "{}" || len(payload) == 0 {
		t.Fatalf("candidate leaked plaintext: title=%q content=%q metadata=%q payload=%d", title, content, metadata, len(payload))
	}
	candidates, err := worldStore.ListMemoryCandidates(ctx, CandidatePending, Principal{UserID: "u1"}, 10)
	if err != nil || len(candidates) != 1 || candidates[0].Record.Content != "recovery phrase is maple river" {
		t.Fatalf("candidates=%+v err=%v", candidates, err)
	}
	memoryID, err := worldStore.DecideMemoryCandidate(ctx, result.CandidateID, true)
	if err != nil || memoryID != "memory_secret_candidate" {
		t.Fatalf("promotion id=%q err=%v", memoryID, err)
	}
	stored, err := worldStore.GetMemory(ctx, memoryID)
	if err != nil || stored.Content != "recovery phrase is maple river" {
		t.Fatalf("stored=%+v err=%v", stored, err)
	}
}

func TestSecretJournalAndCommitmentUseAuthenticatedEnvelopes(t *testing.T) {
	db := openWorldTestDB(t)
	worldStore := NewStore(db.DB)
	provider := testSecretProvider(t, "aggregate-key", map[string]byte{"aggregate-key": 0x51})
	if _, err := worldStore.ConfigureSecretStorage(context.Background(), provider); err != nil {
		t.Fatal(err)
	}
	journal := JournalEntry{
		ID: "journal_secret_envelope", Kind: "decision", Scope: "user", UserID: "u1",
		Summary: "rotate the vault token", Detail: "new token is obsidian-729",
		Sensitivity: MemorySecret,
	}
	if err := worldStore.AppendJournal(context.Background(), journal); err != nil {
		t.Fatal(err)
	}
	commitment := Commitment{
		ID: "commitment_secret_envelope", Kind: "project", Scope: MemoryScopeUser,
		UserID: "u1", Title: "private acquisition", Body: "budget code is lunar-845",
		State: "active", Sensitivity: MemorySecret,
	}
	if err := worldStore.CreateCommitment(context.Background(), commitment); err != nil {
		t.Fatal(err)
	}

	var journalSummary, journalDetail, journalKey string
	var journalPayload []byte
	if err := db.QueryRow(`
		SELECT summary, detail, encryption_key_id, encrypted_payload
		FROM journal WHERE id = ?`, journal.ID).Scan(&journalSummary, &journalDetail,
		&journalKey, &journalPayload); err != nil {
		t.Fatal(err)
	}
	if journalSummary != "" || journalDetail != "" || journalKey != "aggregate-key" || len(journalPayload) == 0 {
		t.Fatalf("raw journal leaked: summary=%q detail=%q key=%q payload=%d",
			journalSummary, journalDetail, journalKey, len(journalPayload))
	}
	var commitmentTitle, commitmentBody, commitmentKey string
	var commitmentPayload []byte
	if err := db.QueryRow(`
		SELECT title, body, encryption_key_id, encrypted_payload
		FROM commitments WHERE id = ?`, commitment.ID).Scan(&commitmentTitle, &commitmentBody,
		&commitmentKey, &commitmentPayload); err != nil {
		t.Fatal(err)
	}
	if commitmentTitle != "" || commitmentBody != "" || commitmentKey != "aggregate-key" || len(commitmentPayload) == 0 {
		t.Fatalf("raw commitment leaked: title=%q body=%q key=%q payload=%d",
			commitmentTitle, commitmentBody, commitmentKey, len(commitmentPayload))
	}
	for table, key := range map[string][2]string{
		"journal_fts":     {"journal_id", journal.ID},
		"commitments_fts": {"commitment_id", commitment.ID},
	} {
		var indexed int
		if err := db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE `+key[0]+` = ?`, key[1]).Scan(&indexed); err != nil || indexed != 0 {
			t.Fatalf("%s secret rows=%d err=%v", table, indexed, err)
		}
	}
	if pending, err := worldStore.ListPendingEmbeddings(context.Background(), "test-model", 3, 100); err != nil {
		t.Fatal(err)
	} else {
		for _, target := range pending {
			if target.ID == journal.ID {
				t.Fatal("secret journal entered embedding backlog")
			}
		}
	}

	ordinary := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	if journals, err := worldStore.ListJournal(ordinary, "", 20); err != nil || containsJournal(journals, journal.ID) {
		t.Fatalf("ordinary journal read=%+v err=%v", journals, err)
	}
	if commitments, err := worldStore.ListCommitments(ordinary, nil, ""); err != nil || len(commitments) != 0 {
		t.Fatalf("ordinary commitment read=%+v err=%v", commitments, err)
	}
	secretCtx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: "u1"}, Use: UseToolSearch, IncludeSecret: true,
	})
	if journals, err := worldStore.ListJournal(secretCtx, "", 20); err != nil ||
		len(journals) != 1 || journals[0].Summary != journal.Summary || journals[0].Detail != journal.Detail {
		t.Fatalf("decrypted journal=%+v err=%v", journals, err)
	}
	commitments, err := worldStore.ListCommitments(secretCtx, nil, "")
	if err != nil || len(commitments) != 1 || commitments[0].Title != commitment.Title || commitments[0].Body != commitment.Body {
		t.Fatalf("decrypted commitment=%+v err=%v", commitments, err)
	}
	if err := worldStore.UpdateCommitmentCAS(secretCtx, commitment.ID, commitments[0].Revision,
		map[string]any{"body": "budget code is solar-912", "state": "waiting"}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT title, body FROM commitments WHERE id = ?`, commitment.ID).
		Scan(&commitmentTitle, &commitmentBody); err != nil || commitmentTitle != "" || commitmentBody != "" {
		t.Fatalf("commitment update leaked title=%q body=%q err=%v", commitmentTitle, commitmentBody, err)
	}
	commitments, err = worldStore.ListCommitments(secretCtx, []string{"waiting"}, "")
	if err != nil || len(commitments) != 1 || commitments[0].Body != "budget code is solar-912" {
		t.Fatalf("updated commitment=%+v err=%v", commitments, err)
	}
	if _, err := db.Exec(`UPDATE journal SET encrypted_payload = X'00' WHERE id = ?`, journal.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := worldStore.ListJournal(secretCtx, "", 20); err == nil || !strings.Contains(err.Error(), "authenticate") {
		t.Fatalf("tampered secret journal err=%v", err)
	}
}

func TestConfigureSecretStorageMigratesCompactsAndRotates(t *testing.T) {
	t.Setenv("DAIMON_MEMORY_SECRET_KEY", "")
	dbPath := filepath.Join(t.TempDir(), "world.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	phrase := "legacy plaintext secret zephyr-481516"
	if _, err := db.Exec(`
		INSERT INTO memories
			(id, kind, scope, user_id, title, content, content_hash, sensitivity)
		VALUES ('legacy_secret', 'semantic', 'user', 'u1', 'legacy credential', ?, ?, 'secret')`,
		phrase, memoryContentHash("legacy credential", phrase)); err != nil {
		t.Fatal(err)
	}
	journalPhrase := "legacy journal secret aurora-193"
	if _, err := db.Exec(`
		INSERT INTO journal (id, kind, summary, detail, scope, user_id, sensitivity)
		VALUES ('legacy_secret_journal', 'decision', 'legacy secret journal', ?, 'user', 'u1', 'secret')`,
		journalPhrase); err != nil {
		t.Fatal(err)
	}
	commitmentPhrase := "legacy commitment secret ember-264"
	if _, err := db.Exec(`
		INSERT INTO commitments (id, kind, title, body, state, scope, user_id, sensitivity)
		VALUES ('legacy_secret_commitment', 'project', 'legacy secret commitment', ?, 'active', 'user', 'u1', 'secret')`,
		commitmentPhrase); err != nil {
		t.Fatal(err)
	}
	worldStore := NewStore(db.DB)
	oldProvider := testSecretProvider(t, "old-key", map[string]byte{"old-key": 0x55})
	report, err := worldStore.ConfigureSecretStorage(context.Background(), oldProvider)
	if err != nil || report.MemoriesEncrypted != 1 || report.JournalsEncrypted != 1 ||
		report.CommitmentsEncrypted != 1 || !report.Compacted {
		t.Fatalf("migration report=%+v err=%v", report, err)
	}
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(phrase)) || bytes.Contains(raw, []byte(journalPhrase)) ||
		bytes.Contains(raw, []byte(commitmentPhrase)) {
		t.Fatal("VACUUM left legacy secret plaintext in the SQLite file")
	}
	if wal, err := os.ReadFile(dbPath + "-wal"); err == nil &&
		(bytes.Contains(wal, []byte(phrase)) || bytes.Contains(wal, []byte(journalPhrase)) ||
			bytes.Contains(wal, []byte(commitmentPhrase))) {
		t.Fatal("WAL retained legacy secret plaintext")
	}
	rotatedProvider := testSecretProvider(t, "new-key", map[string]byte{"old-key": 0x55, "new-key": 0x66})
	report, err = worldStore.ConfigureSecretStorage(context.Background(), rotatedProvider)
	if err != nil || report.MemoriesEncrypted != 1 || report.JournalsEncrypted != 1 ||
		report.CommitmentsEncrypted != 1 || report.KeyID != "new-key" {
		t.Fatalf("rotation report=%+v err=%v", report, err)
	}
	var keyID string
	if err := db.QueryRow(`SELECT encryption_key_id FROM memories WHERE id='legacy_secret'`).Scan(&keyID); err != nil || keyID != "new-key" {
		t.Fatalf("key id=%q err=%v", keyID, err)
	}
	ctx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: "u1"}, Use: UseToolSearch, IncludeSecret: true,
	})
	decrypted, err := worldStore.GetMemory(ctx, "legacy_secret")
	if err != nil || decrypted.Content != phrase {
		t.Fatalf("rotated secret=%+v err=%v", decrypted, err)
	}
}
