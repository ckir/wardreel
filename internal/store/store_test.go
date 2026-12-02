package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreOpensInWALModeAndMigrates(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data dir #1", "wardreel.db")

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// Verify WAL mode.
	var journalMode string
	if err := s.DB().QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("journal_mode = %q, want %q", journalMode, "wal")
	}

	// Verify per-connection PRAGMAs applied via DSN.
	var busyTimeout int
	if err := s.DB().QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("busy_timeout = %d, want 5000", busyTimeout)
	}

	var foreignKeys int
	if err := s.DB().QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}

	var synchronous int
	if err := s.DB().QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatalf("PRAGMA synchronous: %v", err)
	}
	if synchronous != 1 {
		t.Fatalf("synchronous = %d, want 1 (NORMAL)", synchronous)
	}

	// Verify schema_version.
	var schemaVersion int
	if err := s.DB().QueryRow("SELECT schema_version FROM settings WHERE id = 1").Scan(&schemaVersion); err != nil {
		t.Fatalf("SELECT schema_version: %v", err)
	}
	if schemaVersion != CurrentSchemaVersion {
		t.Fatalf("schema_version = %d, want %d", schemaVersion, CurrentSchemaVersion)
	}

	// Verify all 7 tables exist.
	wantTables := []string{
		"settings",
		"sessions",
		"cameras",
		"streams",
		"zones",
		"segments",
		"events",
	}
	for _, tbl := range wantTables {
		var name string
		err := s.DB().QueryRow(
			"SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?",
			tbl,
		).Scan(&name)
		if err != nil {
			t.Errorf("expected table %q to exist: %v", tbl, err)
		}
	}

	// Verify all 3 indexes exist.
	wantIndexes := []string{
		"idx_segments_camera_start",
		"idx_segments_state",
		"idx_events_camera_start",
	}
	for _, idx := range wantIndexes {
		var name string
		err := s.DB().QueryRow(
			"SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?",
			idx,
		).Scan(&name)
		if err != nil {
			t.Errorf("expected index %q to exist: %v", idx, err)
		}
	}

	// Mutate settings to verify persistence across reopen.
	if _, err := s.DB().Exec("UPDATE settings SET storage_dir = ? WHERE id = 1", "/recordings"); err != nil {
		t.Fatalf("UPDATE settings: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen idempotently.
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen Open(%q) failed: %v", dbPath, err)
	}
	t.Cleanup(func() { _ = s2.Close() })

	var gotDir string
	if err := s2.DB().QueryRow("SELECT schema_version, storage_dir FROM settings WHERE id = 1").Scan(&schemaVersion, &gotDir); err != nil {
		t.Fatalf("SELECT settings after reopen: %v", err)
	}
	if schemaVersion != CurrentSchemaVersion {
		t.Fatalf("after reopen schema_version = %d, want %d", schemaVersion, CurrentSchemaVersion)
	}
	if gotDir != "/recordings" {
		t.Fatalf("after reopen storage_dir = %q, want %q", gotDir, "/recordings")
	}
}

func TestStoreRefusesDamagedDatabaseWithoutDeleting(t *testing.T) {
	t.Run("non_sqlite_garbage", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "wardreel.db")
		garbage := []byte("not a sqlite database at all\x00\x01\x02\x03")
		if err := os.WriteFile(dbPath, garbage, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		s, err := Open(dbPath)
		if err == nil {
			_ = s.Close()
			t.Fatalf("Open succeeded on garbage file, want ErrDamaged")
		}
		if !errors.Is(err, ErrDamaged) {
			t.Fatalf("Open error = %v, want errors.Is(err, ErrDamaged)", err)
		}
		if !strings.Contains(err.Error(), "wardreel reindex --data <folder> --new-database --storage <folder>") {
			t.Errorf("error %q does not mention recovery command", err.Error())
		}

		got, readErr := os.ReadFile(dbPath)
		if readErr != nil {
			t.Fatalf("damaged file was deleted or unreadable: %v", readErr)
		}
		if !bytes.Equal(got, garbage) {
			t.Fatalf("damaged file was modified: got %q, want %q", got, garbage)
		}
	})

	t.Run("corrupted_page", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "wardreel.db")
		s, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })

		if _, err := s.DB().Exec(
			"INSERT INTO cameras (id, name, created_at, updated_at) VALUES (?, ?, ?, ?)",
			"cam1", "Front Door", "2026-12-02T00:00:00Z", "2026-12-02T00:00:00Z",
		); err != nil {
			t.Fatalf("INSERT camera: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		raw, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		const pageSize = 4096
		if len(raw) < 2*pageSize {
			t.Fatalf("expected DB file >= %d bytes, got %d", 2*pageSize, len(raw))
		}

		// Corrupt page 2 (invalid B-tree page header and payload).
		corrupted := append([]byte(nil), raw...)
		for i := pageSize; i < pageSize+64; i++ {
			corrupted[i] = 0xFF
		}
		if err := os.WriteFile(dbPath, corrupted, 0o600); err != nil {
			t.Fatalf("WriteFile corrupted: %v", err)
		}

		s2, err := Open(dbPath)
		if err == nil {
			_ = s2.Close()
			t.Fatalf("Open succeeded on corrupted DB, want ErrDamaged")
		}
		if !errors.Is(err, ErrDamaged) {
			t.Fatalf("Open error = %v, want errors.Is(err, ErrDamaged)", err)
		}
		if !strings.Contains(err.Error(), "wardreel reindex --data <folder> --new-database --storage <folder>") {
			t.Errorf("error %q does not mention recovery command", err.Error())
		}

		after, readErr := os.ReadFile(dbPath)
		if readErr != nil {
			t.Fatalf("corrupted file was deleted or unreadable: %v", readErr)
		}
		if !bytes.Equal(after, corrupted) {
			t.Fatalf("corrupted file was modified by Open")
		}
	})
}

func TestStoreOpenDirectoryIsNotErrDamaged(t *testing.T) {
	dirPath := t.TempDir()

	s, err := Open(dirPath)
	if err == nil {
		_ = s.Close()
		t.Fatalf("Open(%q) succeeded on directory path, want error", dirPath)
	}
	if errors.Is(err, ErrDamaged) {
		t.Fatalf("Open(%q) returned ErrDamaged (%v), want non-damage open error", dirPath, err)
	}
}

func TestStoreRefusesFutureSchemaVersion(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "wardreel.db")

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if _, err := s.DB().Exec("UPDATE settings SET schema_version = ? WHERE id = 1", CurrentSchemaVersion+1); err != nil {
		t.Fatalf("UPDATE schema_version: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := Open(dbPath)
	if err == nil {
		_ = s2.Close()
		t.Fatalf("Open succeeded on future schema version, want ErrFutureSchema")
	}
	if !errors.Is(err, ErrFutureSchema) {
		t.Fatalf("Open error = %v, want errors.Is(err, ErrFutureSchema)", err)
	}
}
