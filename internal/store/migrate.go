package store

import (
	"context"
	"database/sql"
	"fmt"
)

// SQLite cannot change a CHECK constraint in place, so the table is rebuilt.
// rowid is copied because conversations_fts refers to it.
const thinkingLevelsMigrationSQL = `
CREATE TABLE conversations_new (
	id TEXT PRIMARY KEY,
	owner TEXT NOT NULL,
	title TEXT NOT NULL,
	title_source TEXT NOT NULL CHECK (title_source IN ('auto', 'manual')),
	origin TEXT NOT NULL CHECK (origin IN ('web', 'api', 'voice_delegation', 'voice_live', 'bridge')),
	voice_satellite_id TEXT,
	agent_file_path TEXT,
	model_override TEXT,
	thinking_level TEXT NOT NULL DEFAULT 'medium' CHECK (thinking_level IN ('off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max')),
	group_reply_mode TEXT NOT NULL DEFAULT 'auto' CHECK (group_reply_mode IN ('auto', 'mentions_only')),
	archived_at TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

INSERT INTO conversations_new (
	rowid, id, owner, title, title_source, origin, voice_satellite_id, agent_file_path,
	model_override, thinking_level, group_reply_mode, archived_at, created_at, updated_at
)
SELECT
	rowid, id, owner, title, title_source, origin, voice_satellite_id, agent_file_path,
	model_override,
	CASE thinking_level WHEN 'quick' THEN 'low' WHEN 'normal' THEN 'medium' WHEN 'deep' THEN 'high' ELSE thinking_level END,
	group_reply_mode, archived_at, created_at, updated_at
FROM conversations;

DROP TABLE conversations;
ALTER TABLE conversations_new RENAME TO conversations;
`

func migrateThinkingLevels(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	var applied bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = 2)`).Scan(&applied); err != nil {
		return err
	}
	if applied {
		return nil
	}

	// With foreign keys on, dropping the old table would delete every message.
	// This setting has no effect inside a transaction, so change it first.
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, `PRAGMA foreign_keys = ON`)

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, thinkingLevelsMigrationSQL); err != nil {
		return err
	}
	// Dropping the old table also dropped its triggers. Create them again.
	if _, err := tx.ExecContext(ctx, initialSchemaSQL); err != nil {
		return err
	}
	var violations int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&violations); err != nil {
		return err
	}
	if violations > 0 {
		return fmt.Errorf("%d foreign key violations after rebuilding conversations", violations)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (2, ?)`, NowRFC3339()); err != nil {
		return err
	}
	return tx.Commit()
}
