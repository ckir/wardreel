package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

const (
	sqliteCorrupt = 11 // SQLITE_CORRUPT
	sqliteNotADB  = 26 // SQLITE_NOTADB
)

// ErrDamaged is returned when opening a database that fails SQLite's
// integrity check or is not a valid SQLite database file.
var ErrDamaged = errors.New("store: database is damaged")

// ErrFutureSchema is returned when the database schema version is newer than
// CurrentSchemaVersion.
var ErrFutureSchema = errors.New("store: database schema version is newer than this version of wardreel supports")

// ErrNotFound is returned when a requested record does not exist.
var ErrNotFound = errors.New("store: not found")

// Store wraps the SQLite database used by wardreel for configuration,
// segments, motion events, and sessions.
type Store struct {
	db   *sql.DB
	path string
}

// Open opens (or creates) the SQLite database at path in WAL mode with a
// single serialized writer, checks its integrity before modifying it, and
// applies any pending forward-only schema migrations.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("store: create parent directory: %w", err)
	}

	dsn, err := buildDSN(path)
	if err != nil {
		return nil, fmt.Errorf("store: build dsn: %w", err)
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}

	// Single serialized writer to avoid SQLITE_BUSY contention inside the process.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := configureAndCheck(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Store{db: db, path: path}, nil
}

// buildDSN builds a SQLite file: URI carrying per-connection PRAGMAs so they
// are reapplied automatically if database/sql ever replaces the pooled
// connection. journal_mode=WAL is intentionally omitted here so that
// PRAGMA quick_check(1) runs before any write to a potentially damaged file.
func buildDSN(path string) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	slashed := filepath.ToSlash(absPath)

	u := url.URL{
		Scheme:   "file",
		RawQuery: "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(1)",
	}
	if strings.HasPrefix(slashed, "//") {
		// Windows UNC path: //server/share/path -> file://server/share/path
		rest := strings.TrimPrefix(slashed, "//")
		host, sharePath, _ := strings.Cut(rest, "/")
		u.Host = host
		u.Path = "/" + sharePath
	} else {
		if !strings.HasPrefix(slashed, "/") {
			slashed = "/" + slashed
		}
		u.Path = slashed
	}
	return u.String(), nil
}

func configureAndCheck(db *sql.DB) error {
	// Run integrity check before enabling WAL mode so a damaged file is never
	// modified or deleted.
	var checkResult string
	if err := db.QueryRow("PRAGMA quick_check(1)").Scan(&checkResult); err != nil {
		if isSQLiteDamage(err) {
			return damagedError(err)
		}
		return fmt.Errorf("store: quick_check: %w", err)
	}
	if checkResult != "ok" {
		return fmt.Errorf(
			"%w: quick_check reported %q; recover with: wardreel reindex --data <folder> --new-database --storage <folder>",
			ErrDamaged,
			checkResult,
		)
	}

	var journalMode string
	if err := db.QueryRow("PRAGMA journal_mode = WAL").Scan(&journalMode); err != nil {
		return fmt.Errorf("store: enable WAL mode: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		return fmt.Errorf("store: expected WAL journal mode, got %q", journalMode)
	}

	return nil
}

func damagedError(cause error) error {
	return fmt.Errorf(
		"%w: %v; recover with: wardreel reindex --data <folder> --new-database --storage <folder>",
		ErrDamaged,
		cause,
	)
}

func isSQLiteDamage(err error) bool {
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		base := coded.Code() & 0xff
		return base == sqliteCorrupt || base == sqliteNotADB
	}
	return false
}

// Close closes the underlying SQLite database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB returns the underlying *sql.DB handle.
func (s *Store) DB() *sql.DB {
	return s.db
}
