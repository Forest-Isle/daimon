package world

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	secretKeySize         = 32
	secretEnvelopeVersion = 1
)

var ErrSecretKeyUnavailable = errors.New("memory secret key unavailable")

// SecretKeyProvider separates encrypted database state from key custody. A
// provider may be backed by a local 0600 key file, an OS keychain, or a remote
// KMS without changing the World storage format.
type SecretKeyProvider interface {
	CurrentKey(ctx context.Context) (keyID string, key []byte, err error)
	Key(ctx context.Context, keyID string) ([]byte, error)
}

type StaticSecretKeyProvider struct {
	active string
	keys   map[string][]byte
}

func NewStaticSecretKeyProvider(active string, keys map[string][]byte) (*StaticSecretKeyProvider, error) {
	active = strings.TrimSpace(active)
	if active == "" {
		return nil, fmt.Errorf("active secret key id is required")
	}
	result := &StaticSecretKeyProvider{active: active, keys: make(map[string][]byte, len(keys))}
	for id, key := range keys {
		if len(key) != secretKeySize {
			return nil, fmt.Errorf("secret key %q must be %d bytes", id, secretKeySize)
		}
		result.keys[strings.TrimSpace(id)] = append([]byte(nil), key...)
	}
	if _, ok := result.keys[active]; !ok {
		return nil, fmt.Errorf("active secret key %q not found", active)
	}
	return result, nil
}

func (p *StaticSecretKeyProvider) CurrentKey(ctx context.Context) (string, []byte, error) {
	if p == nil {
		return "", nil, ErrSecretKeyUnavailable
	}
	key, err := p.Key(ctx, p.active)
	return p.active, key, err
}

func (p *StaticSecretKeyProvider) Key(_ context.Context, keyID string) ([]byte, error) {
	if p == nil {
		return nil, ErrSecretKeyUnavailable
	}
	key, ok := p.keys[strings.TrimSpace(keyID)]
	if !ok {
		return nil, fmt.Errorf("%w: key id %q", ErrSecretKeyUnavailable, keyID)
	}
	return append([]byte(nil), key...), nil
}

// OpenFileSecretKeyProvider loads or creates one local AES-256 key. The raw key
// is deliberately outside SQLite so a copied database alone cannot reveal
// secret payloads. Soul export still includes the key when it lives under the
// exported state directory, preserving recoverability.
func OpenFileSecretKeyProvider(path string) (SecretKeyProvider, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("secret key path is required")
	}
	key, err := readOrCreateSecretKey(path)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(key)
	keyID := "local_" + hex.EncodeToString(sum[:8])
	return NewStaticSecretKeyProvider(keyID, map[string][]byte{keyID: key})
}

// OpenConfiguredSecretKeyProvider uses the explicit environment key when set,
// otherwise it loads or creates the local key file. An invalid environment
// value is an error rather than a silent fallback, preventing an accidental key
// rotation when an operator mistypes DAIMON_MEMORY_SECRET_KEY.
func OpenConfiguredSecretKeyProvider(path string) (SecretKeyProvider, error) {
	raw := strings.TrimSpace(os.Getenv("DAIMON_MEMORY_SECRET_KEY"))
	if raw == "" {
		return OpenFileSecretKeyProvider(path)
	}
	key, err := hex.DecodeString(raw)
	if err != nil || len(key) != secretKeySize {
		return nil, fmt.Errorf("DAIMON_MEMORY_SECRET_KEY must be exactly %d bytes encoded as hex", secretKeySize)
	}
	sum := sha256.Sum256(key)
	keyID := "env_" + hex.EncodeToString(sum[:8])
	return NewStaticSecretKeyProvider(keyID, map[string][]byte{keyID: key})
}

func secretKeyProviderFromEnvironment() SecretKeyProvider {
	raw := strings.TrimSpace(os.Getenv("DAIMON_MEMORY_SECRET_KEY"))
	if raw == "" {
		return nil
	}
	key, err := hex.DecodeString(raw)
	if err != nil || len(key) != secretKeySize {
		return nil
	}
	sum := sha256.Sum256(key)
	keyID := "env_" + hex.EncodeToString(sum[:8])
	provider, err := NewStaticSecretKeyProvider(keyID, map[string][]byte{keyID: key})
	if err != nil {
		return nil
	}
	return provider
}

func readOrCreateSecretKey(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		if len(data) != secretKeySize {
			return nil, fmt.Errorf("secret key file %s must contain exactly %d bytes", path, secretKeySize)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, fmt.Errorf("secure secret key file: %w", err)
		}
		return data, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read secret key file: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create secret key directory: %w", err)
	}
	key := make([]byte, secretKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate secret key: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if os.IsExist(err) {
		return readOrCreateSecretKey(path)
	}
	if err != nil {
		return nil, fmt.Errorf("create secret key file: %w", err)
	}
	written := false
	defer func() {
		_ = file.Close()
		if !written {
			_ = os.Remove(path)
		}
	}()
	if _, err := file.Write(key); err != nil {
		return nil, fmt.Errorf("write secret key file: %w", err)
	}
	if err := file.Sync(); err != nil {
		return nil, fmt.Errorf("sync secret key file: %w", err)
	}
	written = true
	return key, nil
}

type SecretCodec struct {
	provider SecretKeyProvider
	random   io.Reader
}

func NewSecretCodec(provider SecretKeyProvider) *SecretCodec {
	return &SecretCodec{provider: provider, random: rand.Reader}
}

type sealedMemoryPayload struct {
	Title    string            `json:"title,omitempty"`
	Content  string            `json:"content"`
	Source   string            `json:"source,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

type sealedMemoryRecord struct {
	payload    []byte
	keyID      string
	nonce      []byte
	version    int
	blindIndex string
}

type sealedSecretData struct {
	payload []byte
	keyID   string
	nonce   []byte
	version int
}

func (c *SecretCodec) sealData(ctx context.Context, aad, plaintext []byte) (sealedSecretData, error) {
	if c == nil || c.provider == nil {
		return sealedSecretData{}, ErrSecretKeyUnavailable
	}
	keyID, key, err := c.provider.CurrentKey(ctx)
	if err != nil {
		return sealedSecretData{}, err
	}
	if len(key) != secretKeySize || strings.TrimSpace(keyID) == "" {
		return sealedSecretData{}, fmt.Errorf("invalid current secret key")
	}
	aead, err := secretAEAD(key)
	if err != nil {
		return sealedSecretData{}, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(c.random, nonce); err != nil {
		return sealedSecretData{}, fmt.Errorf("generate secret nonce: %w", err)
	}
	return sealedSecretData{
		payload: aead.Seal(nil, nonce, plaintext, aad), keyID: keyID,
		nonce: nonce, version: secretEnvelopeVersion,
	}, nil
}

func (c *SecretCodec) openData(ctx context.Context, keyID string, nonce, ciphertext, aad []byte, version int) ([]byte, error) {
	if c == nil || c.provider == nil {
		return nil, ErrSecretKeyUnavailable
	}
	if version != secretEnvelopeVersion || strings.TrimSpace(keyID) == "" || len(nonce) == 0 || len(ciphertext) == 0 {
		return nil, fmt.Errorf("invalid secret envelope")
	}
	key, err := c.provider.Key(ctx, keyID)
	if err != nil {
		return nil, err
	}
	aead, err := secretAEAD(key)
	if err != nil {
		return nil, err
	}
	plaintext, err := aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("authenticate secret envelope: %w", err)
	}
	return plaintext, nil
}

func (c *SecretCodec) sealMemory(ctx context.Context, purpose string, record MemoryRecord) (sealedMemoryRecord, error) {
	if c == nil || c.provider == nil {
		return sealedMemoryRecord{}, ErrSecretKeyUnavailable
	}
	keyID, key, err := c.provider.CurrentKey(ctx)
	if err != nil {
		return sealedMemoryRecord{}, err
	}
	if len(key) != secretKeySize || strings.TrimSpace(keyID) == "" {
		return sealedMemoryRecord{}, fmt.Errorf("invalid current secret key")
	}
	plaintext, err := json.Marshal(sealedMemoryPayload{
		Title: record.Title, Content: record.Content, Source: record.Source, Metadata: record.Metadata,
	})
	if err != nil {
		return sealedMemoryRecord{}, fmt.Errorf("encode secret memory payload: %w", err)
	}
	aead, err := secretAEAD(key)
	if err != nil {
		return sealedMemoryRecord{}, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(c.random, nonce); err != nil {
		return sealedMemoryRecord{}, fmt.Errorf("generate secret nonce: %w", err)
	}
	ciphertext := aead.Seal(nil, nonce, plaintext, memorySecretAAD(purpose, record))
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(memoryContentHash(record.Title, record.Content)))
	return sealedMemoryRecord{
		payload: ciphertext, keyID: keyID, nonce: nonce, version: secretEnvelopeVersion,
		blindIndex: hex.EncodeToString(mac.Sum(nil)),
	}, nil
}

func (c *SecretCodec) openMemory(ctx context.Context, purpose string, record MemoryRecord) (MemoryRecord, error) {
	if record.Sensitivity != MemorySecret {
		return record, nil
	}
	if len(record.encryptedPayload) == 0 || record.encryptionVersion != secretEnvelopeVersion ||
		strings.TrimSpace(record.encryptionKeyID) == "" || len(record.encryptionNonce) == 0 {
		return MemoryRecord{}, fmt.Errorf("secret memory %q has no valid encrypted envelope", record.ID)
	}
	if c == nil || c.provider == nil {
		return MemoryRecord{}, ErrSecretKeyUnavailable
	}
	key, err := c.provider.Key(ctx, record.encryptionKeyID)
	if err != nil {
		return MemoryRecord{}, err
	}
	aead, err := secretAEAD(key)
	if err != nil {
		return MemoryRecord{}, err
	}
	plaintext, err := aead.Open(nil, record.encryptionNonce, record.encryptedPayload, memorySecretAAD(purpose, record))
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("authenticate secret memory %q: %w", record.ID, err)
	}
	var payload sealedMemoryPayload
	if err := json.Unmarshal(plaintext, &payload); err != nil {
		return MemoryRecord{}, fmt.Errorf("decode secret memory %q: %w", record.ID, err)
	}
	record.Title, record.Content, record.Source, record.Metadata = payload.Title, payload.Content, payload.Source, payload.Metadata
	record.contentHash = memoryContentHash(record.Title, record.Content)
	return record, nil
}

func secretAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != secretKeySize {
		return nil, fmt.Errorf("secret key must be %d bytes", secretKeySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize secret cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize secret GCM: %w", err)
	}
	return aead, nil
}

func memorySecretAAD(purpose string, record MemoryRecord) []byte {
	return []byte(strings.Join([]string{
		"daimon-memory-v1", purpose, record.ID, string(record.Kind), string(record.Scope),
		record.UserID, record.SessionID, string(record.Sensitivity),
	}, "\x00"))
}

type secretCodecContextKey struct{}

func withSecretCodec(ctx context.Context, codec *SecretCodec) context.Context {
	if codec == nil {
		return ctx
	}
	return context.WithValue(ctx, secretCodecContextKey{}, codec)
}

func secretCodecFromContext(ctx context.Context) *SecretCodec {
	codec, _ := ctx.Value(secretCodecContextKey{}).(*SecretCodec)
	return codec
}
