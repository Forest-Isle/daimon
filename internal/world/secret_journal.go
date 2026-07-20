package world

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

type secretJournalPayload struct {
	Summary string `json:"summary"`
	Detail  string `json:"detail,omitempty"`
}

func prepareJournalStorage(ctx context.Context, entry JournalEntry) (JournalEntry, error) {
	entry.Sensitivity = defaultSensitivity(entry.Sensitivity)
	if entry.Sensitivity != MemorySecret {
		entry.encryptedPayload = nil
		entry.encryptionKeyID = ""
		entry.encryptionNonce = nil
		entry.encryptionVersion = 0
		return entry, nil
	}
	plaintext, err := json.Marshal(secretJournalPayload{Summary: entry.Summary, Detail: entry.Detail})
	if err != nil {
		return JournalEntry{}, fmt.Errorf("encode secret journal payload: %w", err)
	}
	sealed, err := secretCodecFromContext(ctx).sealData(ctx, journalSecretAAD(entry), plaintext)
	if err != nil {
		return JournalEntry{}, fmt.Errorf("encrypt secret journal %q: %w", entry.ID, err)
	}
	entry.Summary, entry.Detail = "", ""
	entry.encryptedPayload = sealed.payload
	entry.encryptionKeyID = sealed.keyID
	entry.encryptionNonce = sealed.nonce
	entry.encryptionVersion = sealed.version
	return entry, nil
}

func openJournalStorage(ctx context.Context, entry JournalEntry) (JournalEntry, error) {
	if entry.Sensitivity != MemorySecret {
		return entry, nil
	}
	plaintext, err := secretCodecFromContext(ctx).openData(ctx, entry.encryptionKeyID,
		entry.encryptionNonce, entry.encryptedPayload, journalSecretAAD(entry), entry.encryptionVersion)
	if err != nil {
		return JournalEntry{}, fmt.Errorf("open secret journal %q: %w", entry.ID, err)
	}
	var payload secretJournalPayload
	if err := json.Unmarshal(plaintext, &payload); err != nil {
		return JournalEntry{}, fmt.Errorf("decode secret journal %q: %w", entry.ID, err)
	}
	entry.Summary, entry.Detail = payload.Summary, payload.Detail
	return entry, nil
}

func journalSecretAAD(entry JournalEntry) []byte {
	return []byte(strings.Join([]string{
		"daimon-journal-v1", entry.ID, entry.Kind, entry.Scope,
		entry.UserID, entry.SessionID, string(entry.Sensitivity),
	}, "\x00"))
}
