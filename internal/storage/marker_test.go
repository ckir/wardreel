package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func isLowerHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func TestInitAndCheckMarker(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "recordings")

	id, err := InitMarker(dir)
	if err != nil {
		t.Fatalf("InitMarker(%q) unexpected error: %v", dir, err)
	}
	if !isLowerHex32(id) {
		t.Fatalf("InitMarker(%q) returned %q; want 32 lowercase hex chars", dir, id)
	}

	raw, err := os.ReadFile(filepath.Join(dir, MarkerFile))
	if err != nil {
		t.Fatalf("read marker file: %v", err)
	}
	if got := strings.TrimSpace(string(raw)); got != id {
		t.Fatalf("marker file content = %q; want %q", got, id)
	}

	readID, err := ReadMarker(dir)
	if err != nil {
		t.Fatalf("ReadMarker(%q) unexpected error: %v", dir, err)
	}
	if readID != id {
		t.Fatalf("ReadMarker(%q) = %q; want %q", dir, readID, id)
	}

	if err := CheckMarker(dir, id); err != nil {
		t.Fatalf("CheckMarker(%q, %q) unexpected error: %v", dir, id, err)
	}

	// Second InitMarker must fail without clobbering the existing marker.
	if _, err := InitMarker(dir); err == nil {
		t.Fatalf("second InitMarker(%q) succeeded; want error", dir)
	}
	afterID, err := ReadMarker(dir)
	if err != nil {
		t.Fatalf("ReadMarker(%q) after second InitMarker failed: %v", dir, err)
	}
	if afterID != id {
		t.Fatalf("existing marker was clobbered: got %q, want %q", afterID, id)
	}

	// Empty directory path is rejected.
	if _, err := InitMarker(""); err == nil {
		t.Fatalf("InitMarker(\"\") succeeded; want error")
	}
}

func TestCheckMarkerRejectsMissingOrMismatched(t *testing.T) {
	validToken := strings.Repeat("a", 32)
	otherToken := strings.Repeat("b", 32)

	t.Run("non-existent directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "does-not-exist")
		err := CheckMarker(dir, validToken)
		if !errors.Is(err, ErrMissing) {
			t.Fatalf("CheckMarker error = %v; want errors.Is(_, ErrMissing)", err)
		}
	})

	t.Run("empty directory without marker", func(t *testing.T) {
		dir := t.TempDir()
		err := CheckMarker(dir, validToken)
		if !errors.Is(err, ErrMissing) {
			t.Fatalf("CheckMarker error = %v; want errors.Is(_, ErrMissing)", err)
		}
	})

	t.Run("different valid token", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, MarkerFile), []byte(otherToken+"\n"), 0o644); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		err := CheckMarker(dir, validToken)
		if !errors.Is(err, ErrMissing) {
			t.Fatalf("CheckMarker error = %v; want errors.Is(_, ErrMissing)", err)
		}
	})

	t.Run("empty or garbage content", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
		}{
			{name: "empty", content: ""},
			{name: "whitespace", content: "   \r\n\t "},
			{name: "too short", content: "deadbeef"},
			{name: "too long", content: strings.Repeat("a", 33)},
			{name: "uppercase hex", content: strings.Repeat("A", 32)},
			{name: "non-hex", content: strings.Repeat("g", 32)},
			{name: "oversized", content: strings.Repeat("a", 1024)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, MarkerFile), []byte(tc.content), 0o644); err != nil {
					t.Fatalf("write marker: %v", err)
				}
				if _, err := ReadMarker(dir); !errors.Is(err, ErrMissing) {
					t.Fatalf("ReadMarker error = %v; want errors.Is(_, ErrMissing)", err)
				}
				if err := CheckMarker(dir, validToken); !errors.Is(err, ErrMissing) {
					t.Fatalf("CheckMarker error = %v; want errors.Is(_, ErrMissing)", err)
				}
			})
		}
	})

	t.Run("empty expected token", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := InitMarker(dir); err != nil {
			t.Fatalf("InitMarker: %v", err)
		}
		err := CheckMarker(dir, "")
		if !errors.Is(err, ErrMissing) {
			t.Fatalf("CheckMarker error = %v; want errors.Is(_, ErrMissing)", err)
		}
	})

	t.Run("empty dir", func(t *testing.T) {
		if _, err := ReadMarker(""); !errors.Is(err, ErrMissing) {
			t.Fatalf("ReadMarker(\"\") error = %v; want errors.Is(_, ErrMissing)", err)
		}
		if err := CheckMarker("", validToken); !errors.Is(err, ErrMissing) {
			t.Fatalf("CheckMarker(\"\", validToken) error = %v; want errors.Is(_, ErrMissing)", err)
		}
	})
}
