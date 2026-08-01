package world

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

const memoryFileSchemaVersion = 1

var (
	ErrMemoryFileConflict = errors.New("memory file changed since it was read")
	ErrUnsafeMemoryPath   = errors.New("unsafe memory file path")
)

// MemoryFileAbsentHash is the hash returned for a memory file that does not
// exist. Requiring this value for creates makes Put use the same CAS protocol as
// replacements instead of giving an empty expected hash ambiguous semantics.
var MemoryFileAbsentHash = hashMemoryFile(nil)

// MemoryFileEntry is one Markdown file and the hash of its complete on-disk
// representation. Hash is the optimistic-lock token accepted by Put and Delete.
type MemoryFileEntry struct {
	Path   string
	Hash   string
	Record MemoryRecord
}

// MemoryFileStore stores canonical memories in owner-partitioned local files.
// It intentionally has no persistent index: Scan and MEMORY.md can always be
// rebuilt from the topic files, including after a user edits them by hand.
type MemoryFileStore struct {
	root  string
	locks sync.Map // absolute path -> *sync.Mutex
}

// NewMemoryFileStore creates the private root used for canonical memory files.
func NewMemoryFileStore(root string) (*MemoryFileStore, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, fmt.Errorf("memory file root is required")
	}
	abs, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return nil, fmt.Errorf("resolve memory file root: %w", err)
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, fmt.Errorf("create memory file root: %w", err)
	}
	if info, err := os.Lstat(abs); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		if err != nil {
			return nil, fmt.Errorf("inspect memory file root: %w", err)
		}
		return nil, fmt.Errorf("%w: memory root must be a real directory", ErrUnsafeMemoryPath)
	}
	if err := os.Chmod(abs, 0o700); err != nil {
		return nil, fmt.Errorf("secure memory file root: %w", err)
	}
	return &MemoryFileStore{root: abs}, nil
}

func (s *MemoryFileStore) Root() string {
	if s == nil {
		return ""
	}
	return s.root
}

// PathFor returns the deterministic path for a record. IDs and owner values are
// hashed so caller-controlled identifiers can never become path components.
func (s *MemoryFileStore) PathFor(record MemoryRecord) (string, error) {
	if s == nil || s.root == "" {
		return "", fmt.Errorf("memory file store unavailable")
	}
	relative, err := memoryFileRelativePath(record)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.root, relative), nil
}

// memoryFileRelativePath is the single path derivation rule shared by the file
// store and the transactional outbox. It never uses caller-provided path text.
func memoryFileRelativePath(record MemoryRecord) (string, error) {
	if strings.TrimSpace(record.ID) == "" {
		return "", fmt.Errorf("memory id is required")
	}
	owner, err := (Owner{Scope: record.Scope, UserID: record.UserID, SessionID: record.SessionID}).Normalize()
	if err != nil {
		return "", err
	}
	var dir string
	switch owner.Scope {
	case MemoryScopeUser:
		dir = filepath.Join("users", stablePathKey(owner.UserID))
	case MemoryScopeSession:
		dir = filepath.Join("sessions", stablePathKey(owner.UserID+"\x00"+owner.SessionID))
	default:
		dir = "global"
	}
	ext := ".md"
	if record.Sensitivity == MemorySecret {
		ext = ".enc"
	}
	return filepath.Join(dir, "topics", stablePathKey(record.ID)+ext), nil
}

// CurrentHash returns the current CAS token for record's deterministic path.
func (s *MemoryFileStore) CurrentHash(record MemoryRecord) (string, error) {
	path, err := s.PathFor(record)
	if err != nil {
		return "", err
	}
	data, err := s.readRegularFile(path)
	if os.IsNotExist(err) {
		return MemoryFileAbsentHash, nil
	}
	if err != nil {
		return "", err
	}
	return hashMemoryFile(data), nil
}

// Put atomically creates or replaces one memory after comparing the complete
// current file hash with expectedHash. Secret records must already contain the
// encrypted envelope produced by prepareMemoryStorage; plaintext is never
// written to a .enc file.
func (s *MemoryFileStore) Put(ctx context.Context, record MemoryRecord, expectedHash string) (MemoryFileEntry, error) {
	if err := ctx.Err(); err != nil {
		return MemoryFileEntry{}, err
	}
	if !validMemoryFileHash(expectedHash) {
		return MemoryFileEntry{}, fmt.Errorf("memory file put requires a valid expected hash")
	}
	path, err := s.PathFor(record)
	if err != nil {
		return MemoryFileEntry{}, err
	}
	if err := s.ensureSafeParent(path); err != nil {
		return MemoryFileEntry{}, err
	}
	data, normalized, err := marshalMemoryFile(record)
	if err != nil {
		return MemoryFileEntry{}, err
	}
	mu := s.pathLock(path)
	mu.Lock()
	defer mu.Unlock()

	current, err := s.readRegularFile(path)
	if err != nil && !os.IsNotExist(err) {
		return MemoryFileEntry{}, err
	}
	currentHash := hashMemoryFile(current)
	desiredHash := hashMemoryFile(data)
	if currentHash == desiredHash {
		return MemoryFileEntry{Path: path, Hash: desiredHash, Record: normalized}, nil
	}
	if currentHash != expectedHash {
		return MemoryFileEntry{}, fmt.Errorf("%w: %s", ErrMemoryFileConflict, path)
	}
	if err := atomicWriteMemoryFile(path, data, normalized.Sensitivity == MemorySecret, expectedHash); err != nil {
		return MemoryFileEntry{}, err
	}
	return MemoryFileEntry{Path: path, Hash: desiredHash, Record: normalized}, nil
}

// Delete atomically removes one memory after a complete-file hash comparison.
func (s *MemoryFileStore) Delete(ctx context.Context, record MemoryRecord, expectedHash string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !validMemoryFileHash(expectedHash) {
		return fmt.Errorf("memory file delete requires a valid expected hash")
	}
	path, err := s.PathFor(record)
	if err != nil {
		return err
	}
	mu := s.pathLock(path)
	mu.Lock()
	defer mu.Unlock()
	current, err := s.readRegularFile(path)
	if os.IsNotExist(err) {
		if expectedHash == MemoryFileAbsentHash {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrMemoryFileConflict, path)
	}
	if err != nil {
		return err
	}
	if hashMemoryFile(current) != expectedHash {
		return fmt.Errorf("%w: %s", ErrMemoryFileConflict, path)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove memory file: %w", err)
	}
	return syncDirectory(filepath.Dir(path))
}

// Load parses one file below the configured root. Secret envelopes are opened
// with the SecretCodec carried by ctx.
func (s *MemoryFileStore) Load(ctx context.Context, path string) (MemoryFileEntry, error) {
	entry, err := s.LoadRaw(path)
	if err != nil {
		return MemoryFileEntry{}, err
	}
	if entry.Record.Sensitivity == MemorySecret {
		entry.Record, err = secretCodecFromContext(ctx).openMemory(ctx, "memory", entry.Record)
		if err != nil {
			return MemoryFileEntry{}, err
		}
	}
	return entry, nil
}

// LoadRaw validates and parses one canonical file without opening a secret
// envelope. It is used by status, verification, and crash recovery paths that
// must remain available when the decryption key is temporarily unavailable.
func (s *MemoryFileStore) LoadRaw(path string) (MemoryFileEntry, error) {
	clean, err := s.cleanDataPath(path)
	if err != nil {
		return MemoryFileEntry{}, err
	}
	data, err := s.readRegularFile(clean)
	if err != nil {
		return MemoryFileEntry{}, err
	}
	record, err := unmarshalMemoryFile(data, filepath.Ext(clean))
	if err != nil {
		return MemoryFileEntry{}, fmt.Errorf("parse memory file %s: %w", clean, err)
	}
	expected, err := s.PathFor(record)
	if err != nil {
		return MemoryFileEntry{}, err
	}
	if expected != clean {
		return MemoryFileEntry{}, fmt.Errorf("%w: file location does not match record owner/id", ErrUnsafeMemoryPath)
	}
	return MemoryFileEntry{Path: clean, Hash: hashMemoryFile(data), Record: record}, nil
}

// Scan loads all deterministic topic files in the requested exact owner
// partitions. A nil/empty owner list scans every partition below root.
func (s *MemoryFileStore) Scan(ctx context.Context, owners ...Owner) ([]MemoryFileEntry, error) {
	return s.scan(ctx, true, owners...)
}

// ScanRaw is Scan without secret decryption.
func (s *MemoryFileStore) ScanRaw(ctx context.Context, owners ...Owner) ([]MemoryFileEntry, error) {
	return s.scan(ctx, false, owners...)
}

func (s *MemoryFileStore) scan(ctx context.Context, decrypt bool, owners ...Owner) ([]MemoryFileEntry, error) {
	if s == nil || s.root == "" {
		return nil, fmt.Errorf("memory file store unavailable")
	}
	var paths []string
	if len(owners) == 0 {
		err := filepath.WalkDir(s.root, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return fmt.Errorf("%w: symlink %s", ErrUnsafeMemoryPath, path)
			}
			if entry.IsDir() || entry.Name() == "MEMORY.md" {
				return nil
			}
			if ext := filepath.Ext(path); ext == ".md" || ext == ".enc" {
				paths = append(paths, path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	} else {
		seen := make(map[string]bool, len(owners))
		for _, candidate := range owners {
			owner, err := candidate.Normalize()
			if err != nil {
				return nil, err
			}
			dir := filepath.Join(s.ownerDir(owner), "topics")
			if seen[dir] {
				continue
			}
			seen[dir] = true
			entries, err := os.ReadDir(dir)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				if entry.Type()&os.ModeSymlink != 0 {
					return nil, fmt.Errorf("%w: symlink %s", ErrUnsafeMemoryPath, filepath.Join(dir, entry.Name()))
				}
				if entry.IsDir() || (filepath.Ext(entry.Name()) != ".md" && filepath.Ext(entry.Name()) != ".enc") {
					continue
				}
				paths = append(paths, filepath.Join(dir, entry.Name()))
			}
		}
	}
	sort.Strings(paths)
	result := make([]MemoryFileEntry, 0, len(paths))
	ids := make(map[string]string, len(paths))
	for _, path := range paths {
		var entry MemoryFileEntry
		var err error
		if decrypt {
			entry, err = s.Load(ctx, path)
		} else {
			entry, err = s.LoadRaw(path)
		}
		if err != nil {
			return nil, err
		}
		if prior := ids[entry.Record.ID]; prior != "" {
			return nil, fmt.Errorf("duplicate memory id %q in %s and %s", entry.Record.ID, prior, path)
		}
		ids[entry.Record.ID] = path
		result = append(result, entry)
	}
	return result, nil
}

// RebuildManifest regenerates an owner's MEMORY.md from its topic files. The
// manifest is an index only; deleting it never loses canonical memory content.
func (s *MemoryFileStore) RebuildManifest(ctx context.Context, owner Owner) (string, error) {
	owner, err := owner.Normalize()
	if err != nil {
		return "", err
	}
	entries, err := s.ScanRaw(ctx, owner)
	if err != nil {
		return "", err
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Record.UpdatedAt != entries[j].Record.UpdatedAt {
			return entries[i].Record.UpdatedAt > entries[j].Record.UpdatedAt
		}
		return entries[i].Record.ID < entries[j].Record.ID
	})
	var out strings.Builder
	out.WriteString("# Memory\n\n")
	out.WriteString("Generated index. Topic files are the source of truth.\n")
	for _, entry := range entries {
		record := entry.Record
		title := compactLine(record.Title)
		if title == "" {
			title = record.ID
		}
		if record.Sensitivity == MemorySecret {
			title = "Encrypted memory"
		}
		rel, err := filepath.Rel(s.ownerDir(owner), entry.Path)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&out, "\n- [%s](%s) — %s, %s", escapeManifestText(title), filepath.ToSlash(rel), record.Kind, record.Status)
	}
	out.WriteByte('\n')
	path := filepath.Join(s.ownerDir(owner), "MEMORY.md")
	mu := s.pathLock(path)
	mu.Lock()
	defer mu.Unlock()
	if err := atomicWriteMemoryFile(path, []byte(out.String()), false, ""); err != nil {
		return "", err
	}
	return path, nil
}

type memoryFileFrontmatter struct {
	SchemaVersion     int               `yaml:"schema_version"`
	ID                string            `yaml:"id"`
	Kind              MemoryKind        `yaml:"kind"`
	Scope             MemoryScope       `yaml:"scope"`
	UserID            string            `yaml:"user_id,omitempty"`
	SessionID         string            `yaml:"session_id,omitempty"`
	Title             string            `yaml:"title,omitempty"`
	Status            MemoryStatus      `yaml:"status"`
	Sensitivity       MemorySensitivity `yaml:"sensitivity"`
	Importance        int               `yaml:"importance"`
	Confidence        float64           `yaml:"confidence"`
	Source            string            `yaml:"source,omitempty"`
	SourceEpisode     string            `yaml:"source_episode,omitempty"`
	ValidFrom         string            `yaml:"valid_from"`
	ValidTo           string            `yaml:"valid_to,omitempty"`
	SupersedesID      string            `yaml:"supersedes_id,omitempty"`
	Metadata          map[string]string `yaml:"metadata,omitempty"`
	Revision          int               `yaml:"revision"`
	ConfirmationState ConfirmationState `yaml:"confirmation_state"`
	TrustLevel        TrustLevel        `yaml:"trust_level"`
	ConflictState     ConflictState     `yaml:"conflict_state"`
	StorageTier       StorageTier       `yaml:"storage_tier"`
	ExpiresAt         string            `yaml:"expires_at,omitempty"`
	ActorType         ActorType         `yaml:"actor_type,omitempty"`
	CreatedAt         string            `yaml:"created_at"`
	UpdatedAt         string            `yaml:"updated_at"`
	ContentHash       string            `yaml:"content_hash"`
	EncryptedPayload  string            `yaml:"encrypted_payload,omitempty"`
	EncryptionKeyID   string            `yaml:"encryption_key_id,omitempty"`
	EncryptionNonce   string            `yaml:"encryption_nonce,omitempty"`
	EncryptionVersion int               `yaml:"encryption_version,omitempty"`
	BlindIndex        string            `yaml:"blind_index,omitempty"`
}

func marshalMemoryFile(record MemoryRecord) ([]byte, MemoryRecord, error) {
	var err error
	if record.Sensitivity == MemorySecret {
		if strings.TrimSpace(record.ID) == "" || len(record.encryptedPayload) == 0 ||
			strings.TrimSpace(record.encryptionKeyID) == "" || len(record.encryptionNonce) == 0 ||
			record.encryptionVersion <= 0 || strings.TrimSpace(record.blindIndex) == "" {
			return nil, MemoryRecord{}, fmt.Errorf("secret memory %q has no valid encrypted envelope", record.ID)
		}
		if record.Title != "" || record.Content != "" || record.Source != "" || len(record.Metadata) != 0 {
			return nil, MemoryRecord{}, fmt.Errorf("secret memory %q contains plaintext fields", record.ID)
		}
		_, err = (Owner{Scope: record.Scope, UserID: record.UserID, SessionID: record.SessionID}).Normalize()
	} else {
		record, err = NormalizeMemoryRecord(record)
	}
	if err != nil {
		return nil, MemoryRecord{}, err
	}
	fm := frontmatterFromRecord(record)
	encoded, err := yaml.Marshal(fm)
	if err != nil {
		return nil, MemoryRecord{}, fmt.Errorf("encode memory frontmatter: %w", err)
	}
	body := record.Content
	if record.Sensitivity == MemorySecret {
		body = ""
	}
	data := append([]byte("---\n"), encoded...)
	data = append(data, []byte("---\n")...)
	if body != "" {
		data = append(data, '\n')
		data = append(data, body...)
		data = append(data, '\n')
	}
	return data, record, nil
}

func unmarshalMemoryFile(data []byte, ext string) (MemoryRecord, error) {
	text := strings.ReplaceAll(strings.TrimPrefix(string(data), "\ufeff"), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return MemoryRecord{}, fmt.Errorf("missing YAML frontmatter")
	}
	end := strings.Index(text[4:], "\n---\n")
	if end < 0 {
		return MemoryRecord{}, fmt.Errorf("unterminated YAML frontmatter")
	}
	end += 4
	var fm memoryFileFrontmatter
	if err := yaml.Unmarshal([]byte(text[4:end]), &fm); err != nil {
		return MemoryRecord{}, err
	}
	if fm.SchemaVersion != memoryFileSchemaVersion {
		return MemoryRecord{}, fmt.Errorf("unsupported memory file schema %d", fm.SchemaVersion)
	}
	record, err := fm.record()
	if err != nil {
		return MemoryRecord{}, err
	}
	body := strings.TrimSpace(text[end+5:])
	if fm.Sensitivity == MemorySecret {
		if ext != ".enc" || body != "" {
			return MemoryRecord{}, fmt.Errorf("secret memory must use an empty-body .enc file")
		}
		return record, nil
	}
	if ext != ".md" {
		return MemoryRecord{}, fmt.Errorf("non-secret memory must use a .md file")
	}
	record.Content = body
	record, err = NormalizeMemoryRecord(record)
	if err != nil {
		return MemoryRecord{}, err
	}
	if fm.ContentHash != "" && fm.ContentHash != record.contentHash {
		// A hand edit is authoritative; a stale frontmatter hash must not hide it.
		record.contentHash = memoryContentHash(record.Title, record.Content)
	}
	return record, nil
}

func frontmatterFromRecord(record MemoryRecord) memoryFileFrontmatter {
	contentHash := record.contentHash
	if record.Sensitivity == MemorySecret {
		contentHash = record.blindIndex
	} else if contentHash == "" {
		contentHash = memoryContentHash(record.Title, record.Content)
	}
	return memoryFileFrontmatter{
		SchemaVersion: memoryFileSchemaVersion, ID: record.ID, Kind: record.Kind,
		Scope: record.Scope, UserID: record.UserID, SessionID: record.SessionID,
		Title: record.Title, Status: record.Status, Sensitivity: record.Sensitivity,
		Importance: record.Importance, Confidence: record.Confidence, Source: record.Source,
		SourceEpisode: record.SourceEpisode, ValidFrom: record.ValidFrom, ValidTo: record.ValidTo,
		SupersedesID: record.SupersedesID, Metadata: record.Metadata, Revision: record.Revision,
		ConfirmationState: record.ConfirmationState, TrustLevel: record.TrustLevel,
		ConflictState: record.ConflictState, StorageTier: record.StorageTier, ExpiresAt: record.ExpiresAt,
		ActorType: record.ActorType, CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
		ContentHash: contentHash, EncryptedPayload: base64.StdEncoding.EncodeToString(record.encryptedPayload),
		EncryptionKeyID: record.encryptionKeyID, EncryptionNonce: base64.StdEncoding.EncodeToString(record.encryptionNonce),
		EncryptionVersion: record.encryptionVersion, BlindIndex: record.blindIndex,
	}
}

func (fm memoryFileFrontmatter) record() (MemoryRecord, error) {
	payload, err := decodeOptionalBase64(fm.EncryptedPayload)
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("decode encrypted payload: %w", err)
	}
	nonce, err := decodeOptionalBase64(fm.EncryptionNonce)
	if err != nil {
		return MemoryRecord{}, fmt.Errorf("decode encryption nonce: %w", err)
	}
	record := MemoryRecord{
		ID: fm.ID, Kind: fm.Kind, Scope: fm.Scope, UserID: fm.UserID, SessionID: fm.SessionID,
		Title: fm.Title, Status: fm.Status, Sensitivity: fm.Sensitivity, Importance: fm.Importance,
		Confidence: fm.Confidence, Source: fm.Source, SourceEpisode: fm.SourceEpisode,
		ValidFrom: fm.ValidFrom, ValidTo: fm.ValidTo, SupersedesID: fm.SupersedesID,
		Metadata: fm.Metadata, Revision: fm.Revision, ConfirmationState: fm.ConfirmationState,
		TrustLevel: fm.TrustLevel, ConflictState: fm.ConflictState, StorageTier: fm.StorageTier,
		ExpiresAt: fm.ExpiresAt, ActorType: fm.ActorType, CreatedAt: fm.CreatedAt, UpdatedAt: fm.UpdatedAt,
		contentHash: fm.ContentHash, encryptedPayload: payload, encryptionKeyID: fm.EncryptionKeyID,
		encryptionNonce: nonce, encryptionVersion: fm.EncryptionVersion, blindIndex: fm.BlindIndex,
	}
	if strings.TrimSpace(record.ID) == "" {
		return MemoryRecord{}, fmt.Errorf("memory id is required")
	}
	if _, err := (Owner{Scope: record.Scope, UserID: record.UserID, SessionID: record.SessionID}).Normalize(); err != nil {
		return MemoryRecord{}, err
	}
	return record, nil
}

func (s *MemoryFileStore) ownerDir(owner Owner) string {
	switch owner.Scope {
	case MemoryScopeUser:
		return filepath.Join(s.root, "users", stablePathKey(owner.UserID))
	case MemoryScopeSession:
		return filepath.Join(s.root, "sessions", stablePathKey(owner.UserID+"\x00"+owner.SessionID))
	default:
		return filepath.Join(s.root, "global")
	}
}

func (s *MemoryFileStore) pathLock(path string) *sync.Mutex {
	value, _ := s.locks.LoadOrStore(path, &sync.Mutex{})
	return value.(*sync.Mutex)
}

func (s *MemoryFileStore) cleanDataPath(path string) (string, error) {
	if s == nil || s.root == "" {
		return "", fmt.Errorf("memory file store unavailable")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.root, path)
	}
	clean := filepath.Clean(path)
	rel, err := filepath.Rel(s.root, clean)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s", ErrUnsafeMemoryPath, path)
	}
	return clean, nil
}

func (s *MemoryFileStore) readRegularFile(path string) ([]byte, error) {
	clean, err := s.cleanDataPath(path)
	if err != nil {
		return nil, err
	}
	if err := s.ensureSafeParent(clean); err != nil {
		return nil, err
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrUnsafeMemoryPath, clean)
	}
	return os.ReadFile(clean)
}

// ensureSafeParent rejects symlinked or non-directory path components below
// the configured root. MkdirAll and rename otherwise follow a planted parent
// symlink and could move a canonical write outside the memory root.
func (s *MemoryFileStore) ensureSafeParent(path string) error {
	clean, err := s.cleanDataPath(path)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(s.root, filepath.Dir(clean))
	if err != nil {
		return err
	}
	current := s.root
	for _, component := range strings.Split(relative, string(filepath.Separator)) {
		if component == "" || component == "." {
			continue
		}
		current = filepath.Join(current, component)
		info, statErr := os.Lstat(current)
		if os.IsNotExist(statErr) {
			return nil
		}
		if statErr != nil {
			return statErr
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: unsafe parent %s", ErrUnsafeMemoryPath, current)
		}
	}
	return nil
}

func atomicWriteMemoryFile(path string, data []byte, secret bool, expectedHash string) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("create memory file directory: %w", err)
	}
	if info, err := os.Lstat(path); err == nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
		return fmt.Errorf("%w: %s is not a regular file", ErrUnsafeMemoryPath, path)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.CreateTemp(parent, ".daimon-memory-*")
	if err != nil {
		return fmt.Errorf("create memory temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	mode := os.FileMode(0o644)
	if secret {
		mode = 0o600
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write memory temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync memory temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close memory temp file: %w", err)
	}
	// Repeat the CAS check immediately before rename. Editors do not cooperate
	// with our in-process path lock, and rendering/fsyncing the temp file may take
	// long enough for a manual edit to land after Put's initial comparison.
	if expectedHash != "" {
		if info, err := os.Lstat(path); err == nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
			return fmt.Errorf("%w: %s is not a regular file", ErrUnsafeMemoryPath, path)
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
		current, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("recheck memory file before replace: %w", err)
		}
		currentHash := hashMemoryFile(current)
		if currentHash == hashMemoryFile(data) {
			return nil
		}
		if currentHash != expectedHash {
			return fmt.Errorf("%w: %s", ErrMemoryFileConflict, path)
		}
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace memory file: %w", err)
	}
	return syncDirectory(parent)
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open memory directory for sync: %w", err)
	}
	defer func() { _ = dir.Close() }()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync memory directory: %w", err)
	}
	return nil
}

func stablePathKey(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func hashMemoryFile(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validMemoryFileHash(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func decodeOptionalBase64(value string) ([]byte, error) {
	if value == "" {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(value)
}

func escapeManifestText(value string) string {
	return strings.NewReplacer("[", "\\[", "]", "\\]").Replace(compactLine(value))
}
