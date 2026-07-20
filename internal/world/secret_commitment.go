package world

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

type secretCommitmentPayload struct {
	Title   string `json:"title"`
	Body    string `json:"body,omitempty"`
	Horizon string `json:"horizon,omitempty"`
}

func prepareCommitmentStorage(ctx context.Context, commitment Commitment) (Commitment, error) {
	commitment.Sensitivity = defaultSensitivity(commitment.Sensitivity)
	if commitment.Sensitivity != MemorySecret {
		commitment.encryptedPayload = nil
		commitment.encryptionKeyID = ""
		commitment.encryptionNonce = nil
		commitment.encryptionVersion = 0
		return commitment, nil
	}
	plaintext, err := json.Marshal(secretCommitmentPayload{
		Title: commitment.Title, Body: commitment.Body, Horizon: commitment.Horizon,
	})
	if err != nil {
		return Commitment{}, fmt.Errorf("encode secret commitment payload: %w", err)
	}
	sealed, err := secretCodecFromContext(ctx).sealData(ctx, commitmentSecretAAD(commitment), plaintext)
	if err != nil {
		return Commitment{}, fmt.Errorf("encrypt secret commitment %q: %w", commitment.ID, err)
	}
	commitment.Title, commitment.Body, commitment.Horizon = "", "", ""
	commitment.encryptedPayload = sealed.payload
	commitment.encryptionKeyID = sealed.keyID
	commitment.encryptionNonce = sealed.nonce
	commitment.encryptionVersion = sealed.version
	return commitment, nil
}

func openCommitmentStorage(ctx context.Context, commitment Commitment) (Commitment, error) {
	if commitment.Sensitivity != MemorySecret {
		return commitment, nil
	}
	plaintext, err := secretCodecFromContext(ctx).openData(ctx, commitment.encryptionKeyID,
		commitment.encryptionNonce, commitment.encryptedPayload, commitmentSecretAAD(commitment),
		commitment.encryptionVersion)
	if err != nil {
		return Commitment{}, fmt.Errorf("open secret commitment %q: %w", commitment.ID, err)
	}
	var payload secretCommitmentPayload
	if err := json.Unmarshal(plaintext, &payload); err != nil {
		return Commitment{}, fmt.Errorf("decode secret commitment %q: %w", commitment.ID, err)
	}
	commitment.Title, commitment.Body, commitment.Horizon = payload.Title, payload.Body, payload.Horizon
	return commitment, nil
}

func commitmentSecretAAD(commitment Commitment) []byte {
	return []byte(strings.Join([]string{
		"daimon-commitment-v1", commitment.ID, commitment.Kind, string(commitment.Scope),
		commitment.UserID, commitment.SessionID, string(commitment.Sensitivity),
	}, "\x00"))
}
