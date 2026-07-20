package world

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func TestConfiguredSecretKeyProviderPrefersAndValidatesEnvironment(t *testing.T) {
	t.Run("environment overrides file", func(t *testing.T) {
		key := bytes.Repeat([]byte{0x4a}, secretKeySize)
		t.Setenv("DAIMON_MEMORY_SECRET_KEY", hex.EncodeToString(key))
		path := filepath.Join(t.TempDir(), "memory.key")
		provider, err := OpenConfiguredSecretKeyProvider(path)
		if err != nil {
			t.Fatal(err)
		}
		keyID, got, err := provider.CurrentKey(context.Background())
		if err != nil || !strings.HasPrefix(keyID, "env_") || !bytes.Equal(got, key) {
			t.Fatalf("configured key id=%q key=%x err=%v", keyID, got, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("environment override unexpectedly created key file: %v", err)
		}
	})
	t.Run("invalid environment fails closed", func(t *testing.T) {
		t.Setenv("DAIMON_MEMORY_SECRET_KEY", "not-a-valid-aes-key")
		path := filepath.Join(t.TempDir(), "memory.key")
		if _, err := OpenConfiguredSecretKeyProvider(path); err == nil {
			t.Fatal("invalid environment key silently fell back to a file")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("invalid environment unexpectedly created key file: %v", err)
		}
	})
}

func TestSecretMemoryEnvelopeFailsClosedAndDecryptsOnlyWithExplicitAccess(t *testing.T) {
	t.Setenv("DAIMON_MEMORY_SECRET_KEY", "")
	db := openWorldTestDB(t)
	t.Setenv("DAIMON_MEMORY_SECRET_KEY", "")
	worldStore := NewStore(db.DB)
	record := MemoryRecord{
		ID: "memory_encrypted_secret", Kind: MemoryProfile, Scope: MemoryScopeUser,
		UserID: "u1", Title: "Credential", Content: "vault password is cobalt-otter-947",
		Sensitivity: MemorySecret, Source: "vault account cobalt-otter-947",
		Metadata: map[string]string{"account": "primary"},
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
	var title, content, source, metadata, keyID, blind string
	var payload, nonce []byte
	var version int
	if err := db.QueryRow(`
		SELECT title, content, source, metadata_json, encrypted_payload, encryption_key_id,
		       encryption_nonce, encryption_version, blind_index
		FROM memories WHERE id = ?`, record.ID).Scan(&title, &content, &source, &metadata, &payload,
		&keyID, &nonce, &version, &blind); err != nil {
		t.Fatal(err)
	}
	if title != "" || content != "" || source != "" || metadata != "{}" || len(payload) == 0 ||
		keyID != "key-a" || len(nonce) != 12 || version != 1 || blind == "" {
		t.Fatalf("raw secret envelope title=%q content=%q source=%q metadata=%q payload=%d key=%q nonce=%d version=%d blind=%q",
			title, content, source, metadata, len(payload), keyID, len(nonce), version, blind)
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
		decrypted.Source != record.Source || decrypted.Metadata["account"] != "primary" {
		t.Fatalf("decrypted=%+v err=%v", decrypted, err)
	}
	if _, err := db.Exec(`UPDATE memories SET encrypted_payload = X'00' WHERE id = ?`, record.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := worldStore.GetMemory(secretCtx, record.ID); err == nil || !strings.Contains(err.Error(), "authenticate") {
		t.Fatalf("tampered secret read err=%v", err)
	}
}

func TestUnauthorizedSecretReadDoesNotRequireKeyOrAuthenticateCiphertext(t *testing.T) {
	db := openWorldTestDB(t)
	writer := NewStore(db.DB)
	if _, _, err := writer.Remember(context.Background(), MemoryRecord{
		ID: "memory_secret_without_reader_key", Scope: MemoryScopeUser, UserID: "u1",
		Content: "opaque secret", Sensitivity: MemorySecret,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE memories SET encrypted_payload = X'00' WHERE id = ?`,
		"memory_secret_without_reader_key"); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DAIMON_MEMORY_SECRET_KEY", "")
	reader := NewStore(db.DB)
	ordinary := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	if _, err := reader.GetMemory(ordinary, "memory_secret_without_reader_key"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unauthorized read reached key/ciphertext handling: %v", err)
	}
}

func TestSecretRelationAndPurgeAuditDoNotCopyFreeText(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	for _, record := range []MemoryRecord{
		{ID: "secret-relation-a", Scope: MemoryScopeUser, UserID: "u1", Content: "secret alpha", Sensitivity: MemorySecret},
		{ID: "secret-relation-b", Scope: MemoryScopeUser, UserID: "u1", Content: "secret beta", Sensitivity: MemorySecret},
		{ID: "secret-purge", Scope: MemoryScopeUser, UserID: "u1", Content: "secret retired", Sensitivity: MemorySecret, Status: MemoryForgotten},
	} {
		if _, _, err := store.Remember(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	relationSecret := "relation contains cobalt-619"
	relationID, err := store.RelateMemories(context.Background(), MemoryRelation{
		LeftMemoryID: "secret-relation-a", RightMemoryID: "secret-relation-b",
		RelationType: RelationSupports, Reason: relationSecret,
		Evidence: map[string]string{"note": relationSecret},
	})
	if err != nil {
		t.Fatal(err)
	}
	var reason, evidence string
	if err := store.db.QueryRow(`SELECT reason, evidence_json FROM memory_relations WHERE id = ?`, relationID).
		Scan(&reason, &evidence); err != nil {
		t.Fatal(err)
	}
	if reason != "protected_secret_relation" || strings.Contains(evidence, relationSecret) {
		t.Fatalf("relation reason=%q evidence=%q", reason, evidence)
	}
	resolutionSecret := "resolution contains cobalt-620"
	if err := store.ResolveMemoryRelation(context.Background(), relationID, false, "", resolutionSecret); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT reason FROM memory_relations WHERE id = ?`, relationID).
		Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != "protected_secret_relation" || strings.Contains(reason, resolutionSecret) {
		t.Fatalf("resolved relation reason=%q", reason)
	}

	purgeSecret := "purge because cobalt-721 was exposed"
	u1ctx := WithPrincipal(context.Background(), Principal{UserID: "u1"})
	if err := store.PurgeMemory(u1ctx, "secret-purge", 1, purgeSecret); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT reason FROM memory_purge_audit WHERE memory_id = 'secret-purge'`).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != "protected_secret_purge" {
		t.Fatalf("purge audit reason=%q", reason)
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
		Horizon: "before lunar-845 expires", State: "active", Sensitivity: MemorySecret,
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
	var commitmentTitle, commitmentBody, commitmentHorizon, commitmentKey string
	var commitmentPayload []byte
	if err := db.QueryRow(`
		SELECT title, body, horizon, encryption_key_id, encrypted_payload
		FROM commitments WHERE id = ?`, commitment.ID).Scan(&commitmentTitle, &commitmentBody,
		&commitmentHorizon,
		&commitmentKey, &commitmentPayload); err != nil {
		t.Fatal(err)
	}
	if commitmentTitle != "" || commitmentBody != "" || commitmentHorizon != "" ||
		commitmentKey != "aggregate-key" || len(commitmentPayload) == 0 {
		t.Fatalf("raw commitment leaked: title=%q body=%q horizon=%q key=%q payload=%d",
			commitmentTitle, commitmentBody, commitmentHorizon, commitmentKey, len(commitmentPayload))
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
	if err != nil || len(commitments) != 1 || commitments[0].Title != commitment.Title ||
		commitments[0].Body != commitment.Body || commitments[0].Horizon != commitment.Horizon {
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
			(id, kind, scope, user_id, title, content, content_hash, source, sensitivity)
		VALUES ('legacy_secret', 'semantic', 'user', 'u1', 'legacy credential', ?, ?,
		        'legacy source zephyr-481516', 'secret')`,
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
		INSERT INTO commitments (id, kind, title, body, horizon, state, scope, user_id, sensitivity)
		VALUES ('legacy_secret_commitment', 'project', 'legacy secret commitment', ?,
		        'legacy horizon ember-264', 'active', 'user', 'u1', 'secret')`,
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
	badProvider := testSecretProvider(t, "bad-key", map[string]byte{"bad-key": 0x77})
	if _, err := worldStore.ConfigureSecretStorage(context.Background(), badProvider); err == nil {
		t.Fatal("rotation without the old key unexpectedly succeeded")
	}
	oldCtx := WithDataAccess(context.Background(), DataAccess{
		Principal: Principal{UserID: "u1"}, Use: UseToolSearch, IncludeSecret: true,
	})
	if stillReadable, err := worldStore.GetMemory(oldCtx, "legacy_secret"); err != nil || stillReadable.Content != phrase {
		t.Fatalf("failed rotation replaced working codec: record=%+v err=%v", stillReadable, err)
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
	if err != nil || decrypted.Content != phrase || decrypted.Source != "legacy source zephyr-481516" {
		t.Fatalf("rotated secret=%+v err=%v", decrypted, err)
	}
	commitments, err := worldStore.ListCommitments(ctx, nil, "")
	if err != nil || len(commitments) != 1 || commitments[0].Horizon != "legacy horizon ember-264" {
		t.Fatalf("rotated commitment=%+v err=%v", commitments, err)
	}
}

func TestSecretCodecSwitchIsConcurrentSafe(t *testing.T) {
	store := NewStore(openWorldTestDB(t).DB)
	providerA := testSecretProvider(t, "key-a", map[string]byte{"key-a": 0x31, "key-b": 0x32})
	providerB := testSecretProvider(t, "key-b", map[string]byte{"key-a": 0x31, "key-b": 0x32})
	store.SetSecretKeyProvider(providerA)
	record := MemoryRecord{
		ID: "concurrent-secret", Kind: MemoryProfile, Scope: MemoryScopeUser,
		UserID: "u1", Sensitivity: MemorySecret, Content: "concurrent protected payload",
	}

	var wg sync.WaitGroup
	errorsCh := make(chan error, 128)
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iteration := 0; iteration < 32; iteration++ {
				ctx := store.withSecretCodec(context.Background())
				storage, _, err := prepareMemoryStorage(ctx, record, "memory")
				if err != nil {
					errorsCh <- err
					continue
				}
				if _, err := secretCodecFromContext(ctx).openMemory(ctx, "memory", storage); err != nil {
					errorsCh <- err
				}
			}
		}()
	}
	for iteration := 0; iteration < 64; iteration++ {
		if iteration%2 == 0 {
			store.SetSecretKeyProvider(providerB)
		} else {
			store.SetSecretKeyProvider(providerA)
		}
	}
	wg.Wait()
	close(errorsCh)
	for err := range errorsCh {
		t.Fatalf("concurrent secret codec operation: %v", err)
	}
}
