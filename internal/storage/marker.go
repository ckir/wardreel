package storage

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// MarkerFile is the filename written inside the storage root directory to bind
// a database to its recordings folder.
const MarkerFile = ".wardreel-storage-id"

const (
	markerEntropyBytes = 16
	markerHexLen       = markerEntropyBytes * 2
	maxMarkerFileBytes = 256
)

// ErrMissing is returned when the storage directory or its marker file is
// absent, unreadable as a valid marker, or does not match the expected token.
var ErrMissing = errors.New("storage: storage folder or marker is missing or does not match")

// InitMarker creates dir if needed and writes a new 32-character lowercase hex
// marker token to <dir>/.wardreel-storage-id. It fails without modifying the
// existing file if a marker already exists.
func InitMarker(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("storage: storage directory path is empty")
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("storage: create storage dir %q: %w", dir, err)
	}

	var raw [markerEntropyBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("storage: generate marker token: %w", err)
	}
	id := hex.EncodeToString(raw[:])

	path := filepath.Join(dir, MarkerFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", fmt.Errorf("storage: create marker %q: %w", path, err)
	}

	if _, err := io.WriteString(f, id+"\n"); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("storage: write marker %q: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("storage: sync marker %q: %w", path, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("storage: close marker %q: %w", path, err)
	}

	return id, nil
}

// ReadMarker reads and validates the marker token from <dir>/.wardreel-storage-id.
func ReadMarker(dir string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("%w: storage directory path is empty", ErrMissing)
	}

	path := filepath.Join(dir, MarkerFile)
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: %v", ErrMissing, err)
		}
		return "", fmt.Errorf("storage: open marker %q: %w", path, err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxMarkerFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("storage: read marker %q: %w", path, err)
	}
	if len(data) > maxMarkerFileBytes {
		return "", fmt.Errorf("%w: invalid marker content", ErrMissing)
	}

	id := strings.TrimSpace(string(data))
	if !isValidMarkerID(id) {
		return "", fmt.Errorf("%w: invalid marker content", ErrMissing)
	}
	return id, nil
}

// CheckMarker verifies that <dir>/.wardreel-storage-id exists, is valid, and
// matches expected.
func CheckMarker(dir, expected string) error {
	if expected == "" {
		return fmt.Errorf("%w: no expected marker configured", ErrMissing)
	}

	got, err := ReadMarker(dir)
	if err != nil {
		return err
	}
	if got != expected {
		return fmt.Errorf("%w: marker mismatch", ErrMissing)
	}
	return nil
}

func isValidMarkerID(s string) bool {
	if len(s) != markerHexLen {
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
