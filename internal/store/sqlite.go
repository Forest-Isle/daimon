package store

import (
	"database/sql"
	"embed"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

type DB struct {
	*sql.DB
}

func Open(path string) (*DB, error) {
	dir := filepath.Dir(path)
	_, statErr := os.Stat(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	// Only chmod a directory this call created. A configured path may point at an
	// existing shared parent such as /tmp; changing that directory would be an
	// unsafe global side effect. The database files themselves are always 0600.
	if os.IsNotExist(statErr) {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, fmt.Errorf("secure data dir: %w", err)
		}
	} else if statErr != nil {
		return nil, fmt.Errorf("inspect data dir: %w", statErr)
	}

	db, err := sql.Open("sqlite3", path+"?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	db.SetMaxOpenConns(1) // SQLite single-writer

	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := hardenSQLitePermissions(path); err != nil {
		_ = db.Close()
		return nil, err
	}

	slog.Info("database opened", "path", path)
	return &DB{db}, nil
}

func migrate(db *sql.DB) error {
	// Create migration tracking table to ensure each migration runs only once.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS _migrations (
		name TEXT PRIMARY KEY,
		applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
	)`); err != nil {
		return fmt.Errorf("create _migrations table: %w", err)
	}

	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	for _, e := range entries {
		// Skip already-applied migrations.
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM _migrations WHERE name = ?`, e.Name()).Scan(&count); err != nil {
			return fmt.Errorf("check migration %s: %w", e.Name(), err)
		}
		if count > 0 {
			continue
		}

		data, err := migrationsFS.ReadFile("migrations/" + e.Name())
		if err != nil {
			return fmt.Errorf("read migration %s: %w", e.Name(), err)
		}
		if err := applyMigration(db, e.Name(), data); err != nil {
			return err
		}
	}
	return nil
}

// applyMigration executes the schema change and records its version in one
// transaction. New migrations must be strictly atomic: a process crash or SQL
// error can never leave a partially-applied migration marked successful.
func applyMigration(db *sql.DB, name string, data []byte) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin migration %s: %w", name, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if _, err := tx.Exec(string(data)); err != nil {
		// Databases created before migration tracking existed may already contain a
		// legacy schema. Preserve the old compatibility behavior only through the
		// convergence migration; every newer migration is strict and transactional.
		if name <= "045_memory_v2.sql" && isAlreadyAppliedError(err) {
			_ = tx.Rollback()
			if _, recordErr := db.Exec(`INSERT OR IGNORE INTO _migrations (name) VALUES (?)`, name); recordErr != nil {
				return fmt.Errorf("record legacy migration %s: %w", name, recordErr)
			}
			slog.Info("legacy migration already applied (detected from schema)", "file", name)
			return nil
		}
		return fmt.Errorf("exec migration %s: %w", name, err)
	}
	if _, err := tx.Exec(`INSERT INTO _migrations (name) VALUES (?)`, name); err != nil {
		return fmt.Errorf("record migration %s: %w", name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %s: %w", name, err)
	}
	committed = true
	slog.Info("migration applied", "file", name)
	return nil
}

func hardenSQLitePermissions(path string) error {
	for _, candidate := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(candidate, 0o600); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("secure sqlite file %s: %w", candidate, err)
		}
	}
	return nil
}

// isAlreadyAppliedError returns true for errors indicating a migration was
// previously applied (e.g. duplicate column from ALTER TABLE, table already
// exists without IF NOT EXISTS).
func isAlreadyAppliedError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "duplicate column name") ||
		strings.Contains(msg, "table already exists") ||
		strings.Contains(msg, "already exists")
}
