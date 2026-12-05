package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// CurrentSchemaVersion is the latest database schema version supported by this
// build of wardreel.
const CurrentSchemaVersion = 2

type migration struct {
	version    int
	statements []string
}

var migrations = []migration{
	{
		version: 1,
		statements: []string{
			`CREATE TABLE settings (
				id INTEGER PRIMARY KEY CHECK (id = 1),
				schema_version INTEGER NOT NULL,
				storage_dir TEXT NOT NULL DEFAULT '',
				storage_marker TEXT NOT NULL DEFAULT '',
				min_free_bytes INTEGER NOT NULL DEFAULT 0,
				segment_len_sec INTEGER NOT NULL DEFAULT 60,
				slot_bytes INTEGER NOT NULL DEFAULT 0,
				admin_hash TEXT NOT NULL DEFAULT ''
			);`,
			`INSERT INTO settings (id, schema_version) VALUES (1, 1);`,
			`CREATE TABLE sessions (
				token_hash TEXT PRIMARY KEY,
				created_at TEXT NOT NULL,
				expires_at TEXT NOT NULL
			);`,
			`CREATE TABLE cameras (
				id TEXT PRIMARY KEY,
				name TEXT NOT NULL,
				enabled INTEGER NOT NULL DEFAULT 1,
				removed INTEGER NOT NULL DEFAULT 0,
				record_mode TEXT NOT NULL DEFAULT 'continuous',
				retention_max_age_sec INTEGER NOT NULL DEFAULT 0,
				retention_max_bytes INTEGER NOT NULL DEFAULT 0,
				fallback_mode TEXT NOT NULL DEFAULT 'continuous',
				fallback_max_age_sec INTEGER NOT NULL DEFAULT 86400,
				motion_mode TEXT NOT NULL DEFAULT 'full',
				motion_pixel_threshold INTEGER NOT NULL DEFAULT 25,
				motion_zone_percent REAL NOT NULL DEFAULT 1.0,
				motion_start_delay_ms INTEGER NOT NULL DEFAULT 500,
				motion_stop_quiet_ms INTEGER NOT NULL DEFAULT 5000,
				pre_trigger_sec INTEGER NOT NULL DEFAULT 5,
				post_trigger_sec INTEGER NOT NULL DEFAULT 10,
				buffer_span_sec INTEGER NOT NULL DEFAULT 15,
				buffer_bytes INTEGER NOT NULL DEFAULT 67108864,
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL
			);`,
			`CREATE TABLE streams (
				camera_id TEXT NOT NULL REFERENCES cameras(id) ON DELETE CASCADE,
				role TEXT NOT NULL CHECK (role IN ('main','sub')),
				rtsp_url TEXT NOT NULL,
				username TEXT NOT NULL DEFAULT '',
				password TEXT NOT NULL DEFAULT '',
				transport TEXT NOT NULL DEFAULT 'tcp' CHECK (transport IN ('tcp','udp')),
				PRIMARY KEY (camera_id, role)
			);`,
			`CREATE TABLE zones (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				camera_id TEXT NOT NULL REFERENCES cameras(id) ON DELETE CASCADE,
				name TEXT NOT NULL,
				points_json TEXT NOT NULL,
				mode TEXT NOT NULL CHECK (mode IN ('include','exclude'))
			);`,
			`CREATE TABLE segments (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				camera_id TEXT NOT NULL REFERENCES cameras(id),
				path TEXT NOT NULL UNIQUE,
				start_utc TEXT NOT NULL,
				duration_ns INTEGER,
				bytes INTEGER NOT NULL DEFAULT 0,
				state TEXT NOT NULL CHECK (state IN ('open','closed','unfinalised','damaged')),
				fallback INTEGER NOT NULL DEFAULT 0,
				not_classified INTEGER NOT NULL DEFAULT 0,
				retry_count INTEGER NOT NULL DEFAULT 0,
				next_retry_at TEXT,
				version INTEGER NOT NULL DEFAULT 1
			);`,
			`CREATE TABLE events (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				camera_id TEXT NOT NULL,
				zone_name TEXT NOT NULL,
				start_utc TEXT NOT NULL,
				end_utc TEXT,
				peak_score REAL NOT NULL DEFAULT 0
			);`,
			`CREATE INDEX idx_segments_camera_start ON segments(camera_id, start_utc);`,
			`CREATE INDEX idx_segments_state ON segments(state);`,
			`CREATE INDEX idx_events_camera_start ON events(camera_id, start_utc);`,
		},
	},
	{
		// 2: runtime log level set from the web UI; '' = not set.
		version: 2,
		statements: []string{
			`ALTER TABLE settings ADD COLUMN log_level TEXT NOT NULL DEFAULT '';`,
		},
	},
}

func migrate(db *sql.DB) error {
	version, err := readSchemaVersion(db)
	if err != nil {
		return err
	}
	if version > CurrentSchemaVersion {
		return fmt.Errorf("%w (got %d, max %d)", ErrFutureSchema, version, CurrentSchemaVersion)
	}

	for _, m := range migrations {
		if m.version <= version {
			continue
		}
		if err := applyMigration(db, m); err != nil {
			return fmt.Errorf("store: apply migration %d: %w", m.version, err)
		}
	}
	return nil
}

func readSchemaVersion(db *sql.DB) (int, error) {
	var tableName string
	err := db.QueryRow(
		"SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'settings'",
	).Scan(&tableName)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: check settings table: %w", err)
	}

	var version int
	if err := db.QueryRow("SELECT schema_version FROM settings WHERE id = 1").Scan(&version); err != nil {
		return 0, fmt.Errorf("store: read schema_version: %w", err)
	}
	if version < 1 {
		return 0, fmt.Errorf("store: invalid schema_version %d", version)
	}
	return version, nil
}

func applyMigration(db *sql.DB, m migration) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for i, stmt := range m.statements {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("statement %d: %w", i, err)
		}
	}

	if _, err := tx.Exec("UPDATE settings SET schema_version = ? WHERE id = 1", m.version); err != nil {
		return fmt.Errorf("update schema_version: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}
