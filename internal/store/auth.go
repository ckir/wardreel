package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Session mirrors a row in the sessions table.
type Session struct {
	TokenHash string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// HasAdmin reports whether an administrator password hash is configured.
func (s *Store) HasAdmin() (bool, error) {
	var has bool
	if err := s.db.QueryRow(`SELECT admin_hash != '' FROM settings WHERE id = 1`).Scan(&has); err != nil {
		return false, fmt.Errorf("store: check admin: %w", err)
	}
	return has, nil
}

// GetAdminHash returns the stored administrator password hash, or "" if unset.
func (s *Store) GetAdminHash() (string, error) {
	var hash string
	if err := s.db.QueryRow(`SELECT admin_hash FROM settings WHERE id = 1`).Scan(&hash); err != nil {
		return "", fmt.Errorf("store: get admin hash: %w", err)
	}
	return hash, nil
}

// SetAdminHashIfEmpty atomically sets admin_hash when no administrator is
// configured yet. It rejects an empty hash and returns true only if this call
// claimed the one-time setup.
func (s *Store) SetAdminHashIfEmpty(hash string) (bool, error) {
	if hash == "" {
		return false, errors.New("store: admin hash must not be empty")
	}
	res, err := s.db.Exec(
		`UPDATE settings SET admin_hash = ? WHERE id = 1 AND admin_hash = ''`,
		hash,
	)
	if err != nil {
		return false, fmt.Errorf("store: set admin hash: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: set admin hash rows affected: %w", err)
	}
	return n == 1, nil
}

// CreateSession stores a new session indexed by its SHA-256 token hash.
func (s *Store) CreateSession(tokenHash string, createdAt, expiresAt time.Time) error {
	if tokenHash == "" {
		return errors.New("store: session token hash must not be empty")
	}
	if _, err := s.db.Exec(
		`INSERT INTO sessions (token_hash, created_at, expires_at) VALUES (?, ?, ?)`,
		tokenHash,
		formatSegmentTime(createdAt),
		formatSegmentTime(expiresAt),
	); err != nil {
		return fmt.Errorf("store: create session: %w", err)
	}
	return nil
}

// GetSession returns the session matching tokenHash if it exists and expires
// strictly after now. Otherwise it returns ErrNotFound.
func (s *Store) GetSession(tokenHash string, now time.Time) (Session, error) {
	if tokenHash == "" {
		return Session{}, ErrNotFound
	}
	nowUTC := now.UTC()
	var (
		sess       Session
		createdRaw string
		expiresRaw string
	)
	err := s.db.QueryRow(
		`SELECT token_hash, created_at, expires_at
		 FROM sessions
		 WHERE token_hash = ? AND expires_at > ?`,
		tokenHash,
		formatSegmentTime(nowUTC),
	).Scan(&sess.TokenHash, &createdRaw, &expiresRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("store: get session: %w", err)
	}

	createdAt, err := parseTime(createdRaw)
	if err != nil {
		return Session{}, fmt.Errorf("store: parse session created_at %q: %w", createdRaw, err)
	}
	expiresAt, err := parseTime(expiresRaw)
	if err != nil {
		return Session{}, fmt.Errorf("store: parse session expires_at %q: %w", expiresRaw, err)
	}
	sess.CreatedAt = createdAt.UTC()
	sess.ExpiresAt = expiresAt.UTC()
	if !sess.ExpiresAt.After(nowUTC) {
		return Session{}, ErrNotFound
	}
	return sess, nil
}

// DeleteSession revokes the session with tokenHash. It is idempotent.
func (s *Store) DeleteSession(tokenHash string) error {
	if _, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, tokenHash); err != nil {
		return fmt.Errorf("store: delete session: %w", err)
	}
	return nil
}

// DeleteExpiredSessions removes all sessions whose expires_at is at or before
// now, returning the number of deleted rows.
func (s *Store) DeleteExpiredSessions(now time.Time) (int64, error) {
	res, err := s.db.Exec(
		`DELETE FROM sessions WHERE expires_at <= ?`,
		formatSegmentTime(now),
	)
	if err != nil {
		return 0, fmt.Errorf("store: delete expired sessions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: delete expired sessions rows affected: %w", err)
	}
	return n, nil
}
