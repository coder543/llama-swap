package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"strings"

	"github.com/pressly/goose/v3"
)

// The private migration ledger is separate so future upstream migrations
// can continue to use sequential versions without reusing a private number.
//
//go:embed private_migrations/*.sql
var privateMigrationFS embed.FS

func runPrivateMigrations(ctx context.Context, db *sql.DB) error {
	migrations, err := fs.Sub(privateMigrationFS, "private_migrations")
	if err != nil {
		return err
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, migrations,
		goose.WithTableName("private_db_version"),
		goose.WithGoMigrations(goose.NewGoMigration(1, &goose.GoFunc{RunTx: migrateReasoningTokens}, nil)))
	if err != nil {
		return err
	}
	_, err = provider.Up(ctx)
	return err
}

func activityColumns(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT name FROM pragma_table_info('activity')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		columns[name] = true
	}
	return columns, rows.Err()
}

// Versions 2, 4 and 5 have been used independently by this fork and
// upstream. Repair the upstream steps Goose would skip before running any
// dependent migrations (in particular, 9 indexes peer_id). Each repair is
// atomic and an interrupted startup can safely retry it.
func reconcileActivityHistory(ctx context.Context, db *sql.DB, version int64) error {
	if version < 2 || version > 8 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	columns, err := activityColumns(ctx, tx)
	if err != nil {
		return err
	}
	if !columns["generated_tokens"] || columns["task"] || columns["legacy_reasoning_tokens"] {
		return nil
	}
	if !columns["reasoning_tokens"] || !columns["output_tokens"] {
		return fmt.Errorf("incomplete private reasoning schema")
	}

	// Reuse the original source, endpoint backfill and capture SQL. The
	// private schema already owns reasoning_tokens and its historical values.
	apply := func(name string) error {
		data, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		up, _, ok := strings.Cut(string(data), "-- +goose Down")
		if !ok {
			return fmt.Errorf("missing down marker in %s", name)
		}
		up = strings.Replace(up, "ALTER TABLE activity ADD COLUMN reasoning_tokens INTEGER NOT NULL DEFAULT -1;", "", 1)
		_, err = tx.ExecContext(ctx, up)
		return err
	}
	if !columns["src"] {
		if err := apply("00002_add_activity_source.sql"); err != nil {
			return err
		}
	}
	if version < 4 {
		// The earliest private layout predates task/route. Make room for
		// the upstream migration to run normally, then restore the counts.
		if _, err := tx.ExecContext(ctx, "ALTER TABLE activity RENAME COLUMN reasoning_tokens TO legacy_reasoning_tokens"); err != nil {
			return err
		}
	} else if err := apply("00004_add_activity_task_route.sql"); err != nil {
		return err
	}
	if version >= 5 && !columns["capture_id"] {
		if err := apply("00005_add_activity_capture_id.sql"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func migrateReasoningTokens(ctx context.Context, tx *sql.Tx) error {
	columns, err := activityColumns(ctx, tx)
	if err != nil {
		return err
	}
	switch {
	case columns["legacy_reasoning_tokens"]:
		_, err = tx.ExecContext(ctx, `
			UPDATE activity SET reasoning_tokens = legacy_reasoning_tokens;
			ALTER TABLE activity DROP COLUMN legacy_reasoning_tokens;
		`)
	case !columns["generated_tokens"]:
		// Upstream output includes reasoning. Keep the original total and
		// expose visible output separately, preserving unknown counts (-1).
		_, err = tx.ExecContext(ctx, `
			ALTER TABLE activity ADD COLUMN generated_tokens INTEGER NOT NULL DEFAULT 0;
			UPDATE activity SET generated_tokens = output_tokens,
				output_tokens = CASE WHEN output_tokens < 0 THEN output_tokens
				ELSE MAX(0, output_tokens - MAX(0, reasoning_tokens)) END;
		`)
	}
	return err
}
