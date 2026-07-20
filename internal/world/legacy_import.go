package world

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type LegacyImportFailure struct {
	Path string
	Err  error
}

type LegacyImportReport struct {
	Imported int
	Skipped  int
	Failed   []LegacyImportFailure
}

// ImportLegacyDirectory imports the former Markdown memory store into canonical
// World memories. It is content-hash idempotent and never removes source files.
func (s *Store) ImportLegacyDirectory(ctx context.Context, baseDir string) (LegacyImportReport, error) {
	var report LegacyImportReport
	if err := s.ensure(); err != nil {
		return report, err
	}
	if err := requirePartitionMaintenance(ctx); err != nil {
		return report, err
	}
	ctx = s.withSecretCodec(ctx)
	baseDir = strings.TrimSpace(baseDir)
	if baseDir == "" {
		return report, nil
	}
	info, err := os.Stat(baseDir)
	if os.IsNotExist(err) {
		return report, nil
	}
	if err != nil {
		return report, fmt.Errorf("inspect legacy memory directory: %w", err)
	}
	if !info.IsDir() {
		return report, fmt.Errorf("legacy memory path %q is not a directory", baseDir)
	}

	err = filepath.WalkDir(baseDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			report.Failed = append(report.Failed, LegacyImportFailure{Path: path, Err: walkErr})
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if !strings.EqualFold(filepath.Ext(entry.Name()), ".md") {
			return nil
		}
		rel, relErr := filepath.Rel(baseDir, path)
		if relErr != nil {
			report.Failed = append(report.Failed, LegacyImportFailure{Path: path, Err: relErr})
			return nil
		}
		imported, importErr := s.importLegacyFile(ctx, filepath.ToSlash(rel), path)
		if importErr != nil {
			report.Failed = append(report.Failed, LegacyImportFailure{Path: path, Err: importErr})
		} else if imported {
			report.Imported++
		} else {
			report.Skipped++
		}
		return nil
	})
	if err != nil {
		return report, fmt.Errorf("walk legacy memory directory: %w", err)
	}
	return report, nil
}

type legacyMemoryFile struct {
	ID           string            `yaml:"id"`
	Scope        string            `yaml:"scope"`
	UserID       string            `yaml:"user_id"`
	SessionID    string            `yaml:"session_id"`
	CreatedAt    time.Time         `yaml:"created_at"`
	UpdatedAt    time.Time         `yaml:"updated_at"`
	Type         string            `yaml:"type"`
	Importance   int               `yaml:"importance"`
	Sensitivity  string            `yaml:"sensitivity"`
	RelatedTo    string            `yaml:"related_to"`
	PromotedFrom string            `yaml:"promoted_from"`
	ValidFrom    *time.Time        `yaml:"valid_from"`
	ValidTo      *time.Time        `yaml:"valid_to"`
	Metadata     map[string]string `yaml:"metadata"`
	Content      string            `yaml:"-"`
}

func (s *Store) importLegacyFile(ctx context.Context, relativePath, absolutePath string) (bool, error) {
	data, err := os.ReadFile(absolutePath)
	if err != nil {
		return false, err
	}
	sum := sha256.Sum256(data)
	fileHash := hex.EncodeToString(sum[:])

	legacy, err := parseLegacyMemoryFile(data)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(legacy.Content) == "" {
		return false, fmt.Errorf("legacy memory has empty content")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin legacy memory import: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var priorHash, priorID string
	markerErr := tx.QueryRowContext(ctx, `
		SELECT content_hash, memory_id FROM memory_legacy_imports WHERE source_path = ?`, relativePath).Scan(&priorHash, &priorID)
	if markerErr == nil && priorHash == fileHash {
		_ = tx.Rollback()
		return false, nil
	}
	if markerErr != nil && !errorsIsNoRows(markerErr) {
		return false, fmt.Errorf("read legacy import marker: %w", markerErr)
	}

	record := legacyRecord(relativePath, fileHash, legacy)
	if legacy.ID != "" {
		var indexedKind, indexedSensitivity string
		var indexedValidFrom, indexedValidTo sql.NullTime
		indexErr := tx.QueryRowContext(ctx, `
			SELECT memory_type, sensitivity, valid_from, valid_to
			FROM memory_index WHERE memory_id = ?`, legacy.ID).Scan(
			&indexedKind, &indexedSensitivity, &indexedValidFrom, &indexedValidTo)
		if indexErr == nil {
			if kind := MemoryKind(indexedKind); validMemoryKind(kind) {
				record.Kind = kind
			}
			if sensitivity := MemorySensitivity(indexedSensitivity); validMemorySensitivity(sensitivity) {
				record.Sensitivity = sensitivity
			}
			if indexedValidFrom.Valid {
				record.ValidFrom = indexedValidFrom.Time.UTC().Format(time.RFC3339Nano)
			}
			if indexedValidTo.Valid {
				record.Status = MemorySuperseded
				record.ValidTo = indexedValidTo.Time.UTC().Format(time.RFC3339Nano)
			}
		} else if !errorsIsNoRows(indexErr) {
			return false, fmt.Errorf("read legacy memory index: %w", indexErr)
		}
	}
	record.ID, err = availableLegacyRecordID(ctx, tx, relativePath, fileHash, priorID, record.ID)
	if err != nil {
		return false, err
	}
	if markerErr == nil && priorID != "" {
		retired, retireErr := retireLegacyImportMemory(ctx, tx, relativePath, priorID)
		if retireErr != nil {
			return false, retireErr
		}
		if retired {
			record.SupersedesID = priorID
			prior, readErr := memoryOwnerByID(ctx, tx, priorID)
			if readErr != nil {
				return false, readErr
			}
			if err := appendWorldChange(ctx, tx, WorldChange{
				AggregateKind: "memory", AggregateID: priorID, Owner: ownerFromMemory(prior),
				ChangeKind: "legacy_version_superseded", Revision: prior.Revision,
			}); err != nil {
				return false, err
			}
		}
	}
	write := MemoryWriteContext{
		Actor: ActorImporter, EvidenceType: EvidenceImportedLegacy,
		EvidenceRef: relativePath,
	}
	result, err := applyMemoryWrite(ctx, tx, record, write)
	if err != nil {
		return false, err
	}
	id := result.MemoryID
	if id == "" {
		return false, fmt.Errorf("legacy import did not produce canonical memory")
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO memory_legacy_imports(source_path, content_hash, memory_id)
		VALUES (?, ?, ?)
		ON CONFLICT(source_path) DO UPDATE SET
			content_hash = excluded.content_hash,
			memory_id = excluded.memory_id,
			imported_at = datetime('now')`, relativePath, fileHash, id); err != nil {
		return false, fmt.Errorf("write legacy import marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit legacy memory import: %w", err)
	}
	committed = true
	return true, nil
}

// availableLegacyRecordID preserves append-only history when a file returns to
// an earlier byte-identical version. The base id is path+hash deterministic, so
// that earlier historical row still exists; derive a deterministic chain id
// instead of trying to reuse or overwrite it.
func availableLegacyRecordID(ctx context.Context, tx *sql.Tx, path, hash, priorID, baseID string) (string, error) {
	candidate := baseID
	for ordinal := 0; ; ordinal++ {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM memories WHERE id = ?`, candidate).Scan(&count); err != nil {
			return "", fmt.Errorf("check legacy memory id: %w", err)
		}
		if count == 0 {
			return candidate, nil
		}
		candidate = legacyImportID(path, hash+"\x00"+priorID+"\x00"+strconv.Itoa(ordinal+1))
	}
}

// retireLegacyImportMemory invalidates a prior file version only when the
// canonical row came from legacy import and no other source file still points
// at it. Exact content deduplication can legitimately make several import
// markers (or an importer and a native memory) share one row.
func retireLegacyImportMemory(ctx context.Context, tx *sql.Tx, path, memoryID string) (bool, error) {
	var source string
	err := tx.QueryRowContext(ctx, `SELECT source FROM memories WHERE id = ?`, memoryID).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read prior legacy memory: %w", err)
	}
	if source != "legacy_markdown" {
		return false, nil
	}
	var references int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM memory_legacy_imports
		WHERE memory_id = ? AND source_path != ?`, memoryID, path).Scan(&references); err != nil {
		return false, fmt.Errorf("count legacy memory references: %w", err)
	}
	if references > 0 {
		return false, nil
	}
	if err := forgetMemory(ctx, tx, memoryID, MemorySuperseded); err != nil {
		return false, fmt.Errorf("supersede changed legacy memory: %w", err)
	}
	return true, nil
}

func parseLegacyMemoryFile(data []byte) (legacyMemoryFile, error) {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return legacyMemoryFile{}, fmt.Errorf("legacy memory missing YAML frontmatter")
	}
	rest := strings.TrimPrefix(text, "---\n")
	end := strings.Index(rest, "\n---\n")
	if end < 0 {
		return legacyMemoryFile{}, fmt.Errorf("legacy memory has unterminated YAML frontmatter")
	}
	var result legacyMemoryFile
	if err := yaml.Unmarshal([]byte(rest[:end]), &result); err != nil {
		return legacyMemoryFile{}, fmt.Errorf("decode legacy memory frontmatter: %w", err)
	}
	result.Content = strings.TrimSpace(rest[end+len("\n---\n"):])
	return result, nil
}

func legacyRecord(relativePath, fileHash string, legacy legacyMemoryFile) MemoryRecord {
	kind := MemoryKind(strings.ToLower(strings.TrimSpace(legacy.Type)))
	switch kind {
	case MemorySemantic, MemoryEpisodic, MemoryProcedural, MemoryProfile, MemoryAutobiographical:
	default:
		kind = MemorySemantic
	}
	scope := MemoryScope(strings.ToLower(strings.TrimSpace(legacy.Scope)))
	switch scope {
	case MemoryScopeSession, MemoryScopeUser, MemoryScopeGlobal:
	default:
		scope = legacyScopeFromPath(relativePath)
	}
	metadata := make(map[string]string, len(legacy.Metadata)+5)
	for key, value := range legacy.Metadata {
		metadata[key] = value
	}
	metadata["legacy_path"] = relativePath
	metadata["legacy_id"] = legacy.ID
	if legacy.RelatedTo != "" {
		metadata["related_to"] = legacy.RelatedTo
	}
	if legacy.PromotedFrom != "" {
		metadata["promoted_from"] = legacy.PromotedFrom
	}
	if scope == MemoryScopeSession && strings.TrimSpace(legacy.SessionID) == "" {
		metadata["legacy_scope"] = string(scope)
		scope = MemoryScopeUser
	}
	if scope == MemoryScopeUser && strings.TrimSpace(legacy.UserID) == "" {
		metadata["legacy_scope"] = string(scope)
		scope = MemoryScopeGlobal
	}
	importance := legacy.Importance
	if importance == 0 {
		if raw, ok := metadata["importance"]; ok {
			importance, _ = strconv.Atoi(raw)
		}
	}
	if importance <= 0 || importance > 10 {
		importance = 5
	}
	sensitivity := MemorySensitivity(strings.ToLower(strings.TrimSpace(legacy.Sensitivity)))
	switch sensitivity {
	case MemoryPublic, MemoryPrivate, MemorySecret:
	default:
		sensitivity = MemoryPublic
	}
	status := MemoryActive
	validTo := ""
	if legacy.ValidTo != nil {
		status = MemorySuperseded
		validTo = legacy.ValidTo.UTC().Format(time.RFC3339Nano)
	} else if strings.SplitN(filepath.ToSlash(relativePath), "/", 2)[0] == "archived" {
		status = MemoryForgotten
		switch {
		case !legacy.UpdatedAt.IsZero():
			validTo = legacy.UpdatedAt.UTC().Format(time.RFC3339Nano)
		case !legacy.CreatedAt.IsZero():
			validTo = legacy.CreatedAt.UTC().Format(time.RFC3339Nano)
		}
	}
	validFrom := ""
	if legacy.ValidFrom != nil {
		validFrom = legacy.ValidFrom.UTC().Format(time.RFC3339Nano)
	} else if !legacy.CreatedAt.IsZero() {
		validFrom = legacy.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	created := ""
	if !legacy.CreatedAt.IsZero() {
		created = legacy.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	updated := ""
	if !legacy.UpdatedAt.IsZero() {
		updated = legacy.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	return MemoryRecord{
		ID:          legacyImportID(relativePath, fileHash),
		Kind:        kind,
		Scope:       scope,
		UserID:      legacy.UserID,
		SessionID:   legacy.SessionID,
		Content:     legacy.Content,
		Status:      status,
		Sensitivity: sensitivity,
		Importance:  importance,
		Confidence:  1,
		Source:      "legacy_markdown",
		ValidFrom:   validFrom,
		ValidTo:     validTo,
		Metadata:    metadata,
		CreatedAt:   created,
		UpdatedAt:   updated,
	}
}

func legacyScopeFromPath(path string) MemoryScope {
	first := strings.SplitN(filepath.ToSlash(path), "/", 2)[0]
	switch first {
	case "session":
		return MemoryScopeSession
	case "global":
		return MemoryScopeGlobal
	default:
		return MemoryScopeUser
	}
}

func legacyImportID(path, hash string) string {
	sum := sha256.Sum256([]byte(path + "\x00" + hash))
	return "memory_legacy_" + hex.EncodeToString(sum[:12])
}

func validMemoryKind(kind MemoryKind) bool {
	switch kind {
	case MemorySemantic, MemoryEpisodic, MemoryProcedural, MemoryProfile, MemoryAutobiographical:
		return true
	default:
		return false
	}
}

func validMemorySensitivity(sensitivity MemorySensitivity) bool {
	switch sensitivity {
	case MemoryPublic, MemoryPrivate, MemorySecret:
		return true
	default:
		return false
	}
}

func errorsIsNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }
