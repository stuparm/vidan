package journal

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"time"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// migrate applies, in file-name order, every migration not yet recorded in
// schema_migrations. A migration file is named NNNN_description.sql, where NNNN
// is its version. Migrations only move forward.
//
// When nothing is pending, migrate only reads, so opening the journal next to
// a running daemon does not take the write lock.
func migrate(ctx context.Context, db *sql.DB, now time.Time) error {
	files, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return fmt.Errorf("journal: list migrations: %w", err)
	}
	applied, err := appliedVersions(ctx, db)
	if err != nil {
		return err
	}

	type pending struct {
		name    string
		version int
	}
	var todo []pending
	for _, f := range files {
		version, err := migrationVersion(f.Name())
		if err != nil {
			return err
		}
		if !applied[version] {
			todo = append(todo, pending{f.Name(), version})
		}
	}
	if len(todo) == 0 {
		return nil
	}

	const createVersions = `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	) STRICT`
	if _, err := db.ExecContext(ctx, createVersions); err != nil {
		return fmt.Errorf("journal: create schema_migrations: %w", err)
	}
	for _, m := range todo {
		if err := applyMigration(ctx, db, m.name, m.version, now); err != nil {
			return err
		}
	}
	return nil
}

// appliedVersions reads the recorded migration versions. A missing
// schema_migrations table means a new database.
func appliedVersions(ctx context.Context, db *sql.DB) (map[int]bool, error) {
	var exists bool
	const tableExists = `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations')`
	if err := db.QueryRowContext(ctx, tableExists).Scan(&exists); err != nil {
		return nil, fmt.Errorf("journal: read schema_migrations: %w", err)
	}
	applied := make(map[int]bool)
	if !exists {
		return applied, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("journal: read schema_migrations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("journal: read schema_migrations: %w", err)
		}
		applied[v] = true
	}
	return applied, rows.Err()
}

func migrationVersion(name string) (int, error) {
	prefix, _, ok := strings.Cut(name, "_")
	version, err := strconv.Atoi(prefix)
	if !ok || err != nil || version < 1 {
		return 0, fmt.Errorf("journal: migration %q is not named NNNN_description.sql", name)
	}
	return version, nil
}

// applyMigration applies one migration in its own transaction. It checks again
// inside the transaction, because another process may have applied it since
// appliedVersions read the table.
func applyMigration(ctx context.Context, db *sql.DB, name string, version int, now time.Time) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("journal: migration %s: begin: %w", name, err)
	}
	defer tx.Rollback()

	var applied int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version = ?`, version).Scan(&applied); err != nil {
		return fmt.Errorf("journal: migration %s: %w", name, err)
	}
	if applied > 0 {
		return nil
	}

	script, err := migrationFiles.ReadFile("migrations/" + name)
	if err != nil {
		return fmt.Errorf("journal: migration %s: %w", name, err)
	}
	if _, err := tx.ExecContext(ctx, string(script)); err != nil {
		return fmt.Errorf("journal: migration %s: %w", name, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, version, now.UnixNano()); err != nil {
		return fmt.Errorf("journal: migration %s: record: %w", name, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("journal: migration %s: commit: %w", name, err)
	}
	return nil
}
