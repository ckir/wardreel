package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Settings mirrors the singleton settings row in SQLite.
type Settings struct {
	SchemaVersion int
	StorageDir    string
	StorageMarker string
	MinFreeBytes  int64
	SegmentLenSec int
	SlotBytes     int64
	AdminHash     string
	LogLevel      string // read-only here; written by SetLogLevel. "" = not set
}

// Camera mirrors a row in the cameras table.
type Camera struct {
	ID                   string
	Name                 string
	Enabled              bool
	Removed              bool
	RecordMode           string
	RetentionMaxAgeSec   int64
	RetentionMaxBytes    int64
	FallbackMode         string
	FallbackMaxAgeSec    int64
	MotionMode           string
	MotionPixelThreshold int
	MotionZonePercent    float64
	MotionStartDelayMs   int
	MotionStopQuietMs    int
	PreTriggerSec        int
	PostTriggerSec       int
	BufferSpanSec        int
	BufferBytes          int64
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// Stream mirrors a row in the streams table. RTSPURL never contains embedded
// credentials once persisted.
type Stream struct {
	CameraID  string
	Role      string // "main" or "sub"
	RTSPURL   string // clean URL without credentials
	Username  string
	Password  string
	Transport string // "tcp" or "udp"
}

// LogValue implements slog.LogValuer so logging a Stream never exposes its
// password.
func (st Stream) LogValue() slog.Value {
	pw := ""
	if st.Password != "" {
		pw = "***"
	}
	return slog.GroupValue(
		slog.String("camera_id", st.CameraID),
		slog.String("role", st.Role),
		slog.String("rtsp_url", st.RTSPURL),
		slog.String("username", st.Username),
		slog.String("password", pw),
		slog.String("transport", st.Transport),
	)
}

// Zone mirrors a row in the zones table.
type Zone struct {
	ID         int64
	CameraID   string
	Name       string
	PointsJSON string
	Mode       string // "include" or "exclude"
}

var (
	cameraIDPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	windowsDeviceName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)
)

// ValidCameraID validates that id is safe to use as a camera identifier and
// filesystem folder name across platforms (including Windows).
func ValidCameraID(id string) error {
	if !cameraIDPattern.MatchString(id) {
		return fmt.Errorf("store: camera id %q must be 1 to 64 letters, digits, '-' or '_'", id)
	}
	if windowsDeviceName.MatchString(id) {
		return fmt.Errorf("store: camera id %q is a reserved Windows device name", id)
	}
	return nil
}

// SplitRTSPCredentials parses raw as an rtsp:// or rtsps:// URL, strips any
// embedded userinfo, and returns the clean URL alongside the extracted username
// and password.
func SplitRTSPCredentials(raw string) (cleanURL, username, password string, err error) {
	if strings.TrimSpace(raw) == "" {
		return "", "", "", errors.New("store: empty RTSP URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			return "", "", "", fmt.Errorf("store: invalid RTSP URL: %w", ue.Err)
		}
		return "", "", "", errors.New("store: invalid RTSP URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "rtsp" && scheme != "rtsps" {
		return "", "", "", fmt.Errorf("store: unsupported RTSP URL scheme %q (must be rtsp or rtsps)", u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", "", "", errors.New("store: RTSP URL missing host")
	}
	if u.User != nil {
		username = u.User.Username()
		password, _ = u.User.Password()
		u.User = nil
	}
	return u.String(), username, password, nil
}

// BuildRTSPURL re-attaches username and password to a clean RTSP URL for
// dialing. If both username and password are empty, cleanURL is returned as-is.
func BuildRTSPURL(cleanURL, username, password string) string {
	if username == "" && password == "" {
		return cleanURL
	}
	u, err := url.Parse(cleanURL)
	if err != nil {
		return cleanURL
	}
	if password != "" {
		u.User = url.UserPassword(username, password)
	} else {
		u.User = url.User(username)
	}
	return u.String()
}

// GetSettings returns the singleton settings row.
func (s *Store) GetSettings() (Settings, error) {
	var cfg Settings
	err := s.db.QueryRow(`
		SELECT schema_version, storage_dir, storage_marker, min_free_bytes,
		       segment_len_sec, slot_bytes, admin_hash, log_level
		FROM settings
		WHERE id = 1`,
	).Scan(
		&cfg.SchemaVersion,
		&cfg.StorageDir,
		&cfg.StorageMarker,
		&cfg.MinFreeBytes,
		&cfg.SegmentLenSec,
		&cfg.SlotBytes,
		&cfg.AdminHash,
		&cfg.LogLevel,
	)
	if err != nil {
		return Settings{}, fmt.Errorf("store: get settings: %w", err)
	}
	return cfg, nil
}

// UpdateSettings updates all mutable columns on the singleton settings row
// except log_level (see SetLogLevel), without modifying schema_version.
func (s *Store) UpdateSettings(cfg Settings) error {
	_, err := s.db.Exec(`
		UPDATE settings
		SET storage_dir = ?,
		    storage_marker = ?,
		    min_free_bytes = ?,
		    segment_len_sec = ?,
		    slot_bytes = ?,
		    admin_hash = ?
		WHERE id = 1`,
		cfg.StorageDir,
		cfg.StorageMarker,
		cfg.MinFreeBytes,
		cfg.SegmentLenSec,
		cfg.SlotBytes,
		cfg.AdminHash,
	)
	if err != nil {
		return fmt.Errorf("store: update settings: %w", err)
	}
	return nil
}

// SetLogLevel stores the runtime log level ("" clears it). It is the only
// writer of log_level: UpdateSettings leaves the column alone, so a
// concurrent settings update cannot write back a stale level.
func (s *Store) SetLogLevel(level string) error {
	if _, err := s.db.Exec("UPDATE settings SET log_level = ? WHERE id = 1", level); err != nil {
		return fmt.Errorf("store: set log level: %w", err)
	}
	return nil
}

// SetStorage updates the configured storage directory and marker.
func (s *Store) SetStorage(dir, marker string) error {
	_, err := s.db.Exec(
		`UPDATE settings SET storage_dir = ?, storage_marker = ? WHERE id = 1`,
		dir, marker,
	)
	if err != nil {
		return fmt.Errorf("store: set storage: %w", err)
	}
	return nil
}

// ResetAdmin clears the admin password hash and invalidates all active
// sessions in a single transaction.
func (s *Store) ResetAdmin() error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: reset admin begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`UPDATE settings SET admin_hash = '' WHERE id = 1`); err != nil {
		return fmt.Errorf("store: reset admin hash: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM sessions`); err != nil {
		return fmt.Errorf("store: reset admin sessions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: reset admin commit: %w", err)
	}
	return nil
}

func applyCameraModeDefaults(cam *Camera) {
	if cam.Name == "" {
		cam.Name = cam.ID
	}
	if cam.RecordMode == "" {
		cam.RecordMode = "continuous"
	}
	if cam.FallbackMode == "" {
		cam.FallbackMode = "continuous"
	}
	if cam.MotionMode == "" {
		cam.MotionMode = "full"
	}
}

func applyCameraCreateDefaults(cam *Camera) {
	applyCameraModeDefaults(cam)
	if cam.FallbackMaxAgeSec == 0 {
		cam.FallbackMaxAgeSec = 86400
	}
	if cam.MotionPixelThreshold == 0 {
		cam.MotionPixelThreshold = 25
	}
	if cam.MotionZonePercent == 0 {
		cam.MotionZonePercent = 1.0
	}
	if cam.MotionStartDelayMs == 0 {
		cam.MotionStartDelayMs = 500
	}
	if cam.MotionStopQuietMs == 0 {
		cam.MotionStopQuietMs = 5000
	}
	if cam.PreTriggerSec == 0 {
		cam.PreTriggerSec = 5
	}
	if cam.PostTriggerSec == 0 {
		cam.PostTriggerSec = 10
	}
	if cam.BufferSpanSec == 0 {
		cam.BufferSpanSec = 15
	}
	if cam.BufferBytes == 0 {
		cam.BufferBytes = 64 << 20 // 67108864
	}
}

func prepareStreams(cameraID string, streams []Stream) ([]Stream, error) {
	out := make([]Stream, len(streams))
	for i, st := range streams {
		cleanURL, urlUser, urlPass, err := SplitRTSPCredentials(st.RTSPURL)
		if err != nil {
			return nil, fmt.Errorf("stream %q: %w", st.Role, err)
		}
		st.CameraID = cameraID
		st.RTSPURL = cleanURL
		if st.Username == "" && st.Password == "" {
			st.Username = urlUser
			st.Password = urlPass
		}
		if st.Transport == "" {
			st.Transport = "tcp"
		}
		out[i] = st
	}
	return out, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, raw)
}

// CreateCamera validates cam.ID, strips credentials from stream URLs, and
// inserts the camera and its streams atomically.
func (s *Store) CreateCamera(cam Camera, streams []Stream) error {
	if err := ValidCameraID(cam.ID); err != nil {
		return err
	}
	applyCameraCreateDefaults(&cam)
	cleanStreams, err := prepareStreams(cam.ID, streams)
	if err != nil {
		return fmt.Errorf("store: create camera %q: %w", cam.ID, err)
	}

	now := time.Now().UTC()
	if cam.CreatedAt.IsZero() {
		cam.CreatedAt = now
	}
	if cam.UpdatedAt.IsZero() {
		cam.UpdatedAt = now
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: create camera begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.Exec(`
		INSERT INTO cameras (
			id, name, enabled, removed, record_mode,
			retention_max_age_sec, retention_max_bytes,
			fallback_mode, fallback_max_age_sec,
			motion_mode, motion_pixel_threshold, motion_zone_percent,
			motion_start_delay_ms, motion_stop_quiet_ms,
			pre_trigger_sec, post_trigger_sec,
			buffer_span_sec, buffer_bytes,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		cam.ID, cam.Name, boolToInt(cam.Enabled), boolToInt(cam.Removed), cam.RecordMode,
		cam.RetentionMaxAgeSec, cam.RetentionMaxBytes,
		cam.FallbackMode, cam.FallbackMaxAgeSec,
		cam.MotionMode, cam.MotionPixelThreshold, cam.MotionZonePercent,
		cam.MotionStartDelayMs, cam.MotionStopQuietMs,
		cam.PreTriggerSec, cam.PostTriggerSec,
		cam.BufferSpanSec, cam.BufferBytes,
		formatTime(cam.CreatedAt), formatTime(cam.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("store: insert camera %q: %w", cam.ID, err)
	}

	if err := insertStreamsTx(tx, cleanStreams); err != nil {
		return fmt.Errorf("store: insert streams for %q: %w", cam.ID, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: create camera commit: %w", err)
	}
	return nil
}

// UpdateCamera updates an existing camera and replaces its streams atomically.
// Returns ErrNotFound if no camera with cam.ID exists.
func (s *Store) UpdateCamera(cam Camera, streams []Stream) error {
	if err := ValidCameraID(cam.ID); err != nil {
		return err
	}
	applyCameraModeDefaults(&cam)
	cleanStreams, err := prepareStreams(cam.ID, streams)
	if err != nil {
		return fmt.Errorf("store: update camera %q: %w", cam.ID, err)
	}

	cam.UpdatedAt = time.Now().UTC()

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: update camera begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`
		UPDATE cameras
		SET name = ?, enabled = ?, removed = ?, record_mode = ?,
		    retention_max_age_sec = ?, retention_max_bytes = ?,
		    fallback_mode = ?, fallback_max_age_sec = ?,
		    motion_mode = ?, motion_pixel_threshold = ?, motion_zone_percent = ?,
		    motion_start_delay_ms = ?, motion_stop_quiet_ms = ?,
		    pre_trigger_sec = ?, post_trigger_sec = ?,
		    buffer_span_sec = ?, buffer_bytes = ?,
		    updated_at = ?
		WHERE id = ?`,
		cam.Name, boolToInt(cam.Enabled), boolToInt(cam.Removed), cam.RecordMode,
		cam.RetentionMaxAgeSec, cam.RetentionMaxBytes,
		cam.FallbackMode, cam.FallbackMaxAgeSec,
		cam.MotionMode, cam.MotionPixelThreshold, cam.MotionZonePercent,
		cam.MotionStartDelayMs, cam.MotionStopQuietMs,
		cam.PreTriggerSec, cam.PostTriggerSec,
		cam.BufferSpanSec, cam.BufferBytes,
		formatTime(cam.UpdatedAt), cam.ID,
	)
	if err != nil {
		return fmt.Errorf("store: update camera %q: %w", cam.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update camera rows affected: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}

	if _, err := tx.Exec(`DELETE FROM streams WHERE camera_id = ?`, cam.ID); err != nil {
		return fmt.Errorf("store: clear streams for %q: %w", cam.ID, err)
	}
	if err := insertStreamsTx(tx, cleanStreams); err != nil {
		return fmt.Errorf("store: insert streams for %q: %w", cam.ID, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: update camera commit: %w", err)
	}
	return nil
}

func insertStreamsTx(tx *sql.Tx, streams []Stream) error {
	for _, st := range streams {
		_, err := tx.Exec(`
			INSERT INTO streams (camera_id, role, rtsp_url, username, password, transport)
			VALUES (?, ?, ?, ?, ?, ?)`,
			st.CameraID, st.Role, st.RTSPURL, st.Username, st.Password, st.Transport,
		)
		if err != nil {
			return err
		}
	}
	return nil
}

const cameraSelectCols = `
	id, name, enabled, removed, record_mode,
	retention_max_age_sec, retention_max_bytes,
	fallback_mode, fallback_max_age_sec,
	motion_mode, motion_pixel_threshold, motion_zone_percent,
	motion_start_delay_ms, motion_stop_quiet_ms,
	pre_trigger_sec, post_trigger_sec,
	buffer_span_sec, buffer_bytes,
	created_at, updated_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanCamera(sc rowScanner) (Camera, error) {
	var (
		cam        Camera
		enabled    int
		removed    int
		createdRaw string
		updatedRaw string
	)
	err := sc.Scan(
		&cam.ID, &cam.Name, &enabled, &removed, &cam.RecordMode,
		&cam.RetentionMaxAgeSec, &cam.RetentionMaxBytes,
		&cam.FallbackMode, &cam.FallbackMaxAgeSec,
		&cam.MotionMode, &cam.MotionPixelThreshold, &cam.MotionZonePercent,
		&cam.MotionStartDelayMs, &cam.MotionStopQuietMs,
		&cam.PreTriggerSec, &cam.PostTriggerSec,
		&cam.BufferSpanSec, &cam.BufferBytes,
		&createdRaw, &updatedRaw,
	)
	if err != nil {
		return Camera{}, err
	}
	cam.Enabled = enabled != 0
	cam.Removed = removed != 0
	if cam.CreatedAt, err = parseTime(createdRaw); err != nil {
		return Camera{}, fmt.Errorf("parse created_at %q: %w", createdRaw, err)
	}
	if cam.UpdatedAt, err = parseTime(updatedRaw); err != nil {
		return Camera{}, fmt.Errorf("parse updated_at %q: %w", updatedRaw, err)
	}
	return cam, nil
}

// GetCamera returns the camera and its configured streams, or ErrNotFound.
func (s *Store) GetCamera(id string) (Camera, []Stream, error) {
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Camera{}, nil, fmt.Errorf("store: get camera begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cam, err := scanCamera(tx.QueryRow(`SELECT `+cameraSelectCols+` FROM cameras WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Camera{}, nil, ErrNotFound
	}
	if err != nil {
		return Camera{}, nil, fmt.Errorf("store: get camera %q: %w", id, err)
	}

	rows, err := tx.Query(`
		SELECT camera_id, role, rtsp_url, username, password, transport
		FROM streams
		WHERE camera_id = ?
		ORDER BY role`, id)
	if err != nil {
		return Camera{}, nil, fmt.Errorf("store: get streams for %q: %w", id, err)
	}
	defer rows.Close()

	var streams []Stream
	for rows.Next() {
		var st Stream
		if err := rows.Scan(&st.CameraID, &st.Role, &st.RTSPURL, &st.Username, &st.Password, &st.Transport); err != nil {
			return Camera{}, nil, fmt.Errorf("store: scan stream: %w", err)
		}
		streams = append(streams, st)
	}
	if err := rows.Err(); err != nil {
		return Camera{}, nil, fmt.Errorf("store: iterate streams: %w", err)
	}
	return cam, streams, nil
}

// ListCameras returns all cameras ordered by id, optionally including
// soft-removed cameras, along with a map of camera ID to streams.
func (s *Store) ListCameras(includeRemoved bool) ([]Camera, map[string][]Stream, error) {
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("store: list cameras begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	query := `SELECT ` + cameraSelectCols + ` FROM cameras`
	if !includeRemoved {
		query += ` WHERE removed = 0`
	}
	query += ` ORDER BY id`

	rows, err := tx.Query(query)
	if err != nil {
		return nil, nil, fmt.Errorf("store: list cameras: %w", err)
	}
	defer rows.Close()

	var cams []Camera
	included := make(map[string]struct{})
	for rows.Next() {
		cam, err := scanCamera(rows)
		if err != nil {
			return nil, nil, fmt.Errorf("store: scan camera: %w", err)
		}
		cams = append(cams, cam)
		included[cam.ID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("store: iterate cameras: %w", err)
	}

	streamMap := make(map[string][]Stream, len(cams))
	sRows, err := tx.Query(`
		SELECT camera_id, role, rtsp_url, username, password, transport
		FROM streams
		ORDER BY camera_id, role`)
	if err != nil {
		return nil, nil, fmt.Errorf("store: list streams: %w", err)
	}
	defer sRows.Close()

	for sRows.Next() {
		var st Stream
		if err := sRows.Scan(&st.CameraID, &st.Role, &st.RTSPURL, &st.Username, &st.Password, &st.Transport); err != nil {
			return nil, nil, fmt.Errorf("store: scan stream: %w", err)
		}
		if _, ok := included[st.CameraID]; ok {
			streamMap[st.CameraID] = append(streamMap[st.CameraID], st)
		}
	}
	if err := sRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("store: iterate streams: %w", err)
	}

	return cams, streamMap, nil
}

// CreatePlaceholderCamera creates a disabled camera with no streams, used by
// reindex --new-database when recovering segments from disk.
func (s *Store) CreatePlaceholderCamera(id string) error {
	return s.CreateCamera(Camera{
		ID:      id,
		Name:    id,
		Enabled: false,
	}, nil)
}

// MarkCameraRemoved soft-removes a camera and disables it. Returns ErrNotFound
// if no camera with id exists.
func (s *Store) MarkCameraRemoved(id string) error {
	res, err := s.db.Exec(
		`UPDATE cameras SET removed = 1, enabled = 0, updated_at = ? WHERE id = ?`,
		formatTime(time.Now().UTC()), id,
	)
	if err != nil {
		return fmt.Errorf("store: mark camera removed %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: mark camera removed rows affected: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteCamera hard-deletes a camera (cascading to streams and zones). It fails
// if segments still reference the camera, and returns ErrNotFound if absent.
func (s *Store) DeleteCamera(id string) error {
	res, err := s.db.Exec(`DELETE FROM cameras WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete camera %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete camera rows affected: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// PurgeRemovedCameras deletes all soft-removed cameras that have no remaining
// segments (along with any orphaned events) and returns the number of cameras
// deleted.
func (s *Store) PurgeRemovedCameras() (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("store: purge removed cameras begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`
		DELETE FROM events
		WHERE camera_id IN (
			SELECT id FROM cameras
			WHERE removed = 1
			  AND NOT EXISTS (SELECT 1 FROM segments WHERE segments.camera_id = cameras.id)
		)`); err != nil {
		return 0, fmt.Errorf("store: purge removed camera events: %w", err)
	}

	res, err := tx.Exec(`
		DELETE FROM cameras
		WHERE removed = 1
		  AND NOT EXISTS (SELECT 1 FROM segments WHERE segments.camera_id = cameras.id)`)
	if err != nil {
		return 0, fmt.Errorf("store: purge removed cameras: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: purge removed cameras rows affected: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: purge removed cameras commit: %w", err)
	}
	return int(n), nil
}

// ReplaceZones replaces all motion zones for cameraID in a single transaction.
func (s *Store) ReplaceZones(cameraID string, zones []Zone) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: replace zones begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRow(`SELECT 1 FROM cameras WHERE id = ?`, cameraID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("store: replace zones check camera %q: %w", cameraID, err)
	}

	if _, err := tx.Exec(`DELETE FROM zones WHERE camera_id = ?`, cameraID); err != nil {
		return fmt.Errorf("store: delete zones for %q: %w", cameraID, err)
	}
	for _, z := range zones {
		if _, err := tx.Exec(
			`INSERT INTO zones (camera_id, name, points_json, mode) VALUES (?, ?, ?, ?)`,
			cameraID, z.Name, z.PointsJSON, z.Mode,
		); err != nil {
			return fmt.Errorf("store: insert zone %q for %q: %w", z.Name, cameraID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: replace zones commit: %w", err)
	}
	return nil
}

// ListZones returns all motion zones for cameraID ordered by id.
func (s *Store) ListZones(cameraID string) ([]Zone, error) {
	rows, err := s.db.Query(`
		SELECT id, camera_id, name, points_json, mode
		FROM zones
		WHERE camera_id = ?
		ORDER BY id`, cameraID)
	if err != nil {
		return nil, fmt.Errorf("store: list zones for %q: %w", cameraID, err)
	}
	defer rows.Close()

	var zones []Zone
	for rows.Next() {
		var z Zone
		if err := rows.Scan(&z.ID, &z.CameraID, &z.Name, &z.PointsJSON, &z.Mode); err != nil {
			return nil, fmt.Errorf("store: scan zone: %w", err)
		}
		zones = append(zones, z)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate zones: %w", err)
	}
	return zones, nil
}
