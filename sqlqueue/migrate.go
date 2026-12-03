package sqlqueue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// SchemaVersion is the schema version this package writes and reads.
const SchemaVersion = 1

var migrations = []string{
	`CREATE TABLE carrier_queue (
	id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	domain text NOT NULL,
	mail_from text NOT NULL,
	recipients text[] NOT NULL,
	raw bytea NOT NULL,
	force boolean NOT NULL DEFAULT false,
	state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'sending')),
	claims bigint NOT NULL DEFAULT 0,
	attempts integer NOT NULL DEFAULT 0,
	next_attempt_at timestamptz NOT NULL,
	last_reason text,
	last_error text,
	created_at timestamptz NOT NULL
);
CREATE INDEX carrier_queue_due ON carrier_queue (next_attempt_at, id);
CREATE INDEX carrier_queue_sending ON carrier_queue (domain) WHERE state = 'sending'`,
}

// ErrSchemaVersion is returned by Migrate when the database holds a newer
// schema than this package knows.
var ErrSchemaVersion = errors.New("sqlqueue: the database schema is newer than this package")

// Migrate creates or upgrades the carrier_queue table in the connection's
// search_path, in one transaction under an advisory lock, so several
// processes may call it at start. A schema already at SchemaVersion is
// left as it is.
func Migrate(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlqueue: migrate: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	steps := []string{
		`SELECT pg_advisory_xact_lock(hashtext('carrier_queue_migrate'))`,
		`CREATE TABLE IF NOT EXISTS carrier_queue_version (version integer NOT NULL)`,
	}
	for _, s := range steps {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("sqlqueue: migrate: %w", err)
		}
	}
	var version int
	err = tx.QueryRowContext(ctx, `SELECT version FROM carrier_queue_version`).Scan(&version)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.ExecContext(ctx, `INSERT INTO carrier_queue_version (version) VALUES (0)`); err != nil {
			return fmt.Errorf("sqlqueue: migrate: %w", err)
		}
	case err != nil:
		return fmt.Errorf("sqlqueue: migrate: %w", err)
	}
	if version > len(migrations) {
		return fmt.Errorf("%w: version %d, known %d", ErrSchemaVersion, version, len(migrations))
	}
	for i := version; i < len(migrations); i++ {
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			return fmt.Errorf("sqlqueue: migrate to version %d: %w", i+1, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE carrier_queue_version SET version = $1`, len(migrations)); err != nil {
		return fmt.Errorf("sqlqueue: migrate: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlqueue: migrate: %w", err)
	}
	return nil
}
