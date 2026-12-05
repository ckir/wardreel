package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestMigrateV1ToV2AddsLogLevel builds a v0.1.0 (schema 1) database, then
// opens it with this build.
func TestMigrateV1ToV2AddsLogLevel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wardreel.db")
	dsn, err := buildDSN(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyMigration(raw, migrations[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("UPDATE settings SET storage_dir = 'D:/rec' WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cfg, err := s.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SchemaVersion != 2 || cfg.LogLevel != "" || cfg.StorageDir != "D:/rec" {
		t.Fatalf("after migration: %+v", cfg)
	}
}

func TestSettingsLogLevelRoundTrip(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "wardreel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetLogLevel("debug"); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LogLevel != "debug" {
		t.Fatalf("LogLevel = %q", cfg.LogLevel)
	}

	// UpdateSettings never writes log_level, even from a stale copy.
	cfg.LogLevel = "error"
	cfg.MinFreeBytes = 42
	if err := s.UpdateSettings(cfg); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	if got.LogLevel != "debug" || got.MinFreeBytes != 42 {
		t.Fatalf("after UpdateSettings: %+v", got)
	}
}
