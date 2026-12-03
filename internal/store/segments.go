package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ckir/wardreel/internal/segment"
)

// MaxRetryDelay is the maximum backoff delay between finalisation retries
// (spec section 6.8: up to one try an hour).
const MaxRetryDelay = time.Hour

// segmentTimeLayout is a fixed-width UTC RFC3339 timestamp layout with 9
// fractional digits so lexicographical ordering in SQLite always matches
// chronological order, even across sub-second timestamps.
const segmentTimeLayout = "2006-01-02T15:04:05.000000000Z"

// Segment mirrors a row in the segments table.
type Segment struct {
	ID            int64
	CameraID      string
	Path          string
	Start         time.Time
	Duration      time.Duration
	DurationKnown bool
	Bytes         int64
	State         segment.State
	Fallback      bool
	NotClassified bool
	RetryCount    int
	NextRetryAt   time.Time
	HasNextRetry  bool
	Version       int64
}

// NextRetryDelay computes the exponential backoff delay for a failed
// finalisation attempt (spec section 6.8). Each failure doubles the wait
// starting from baseInterval (defaulting to 1 minute if <= 0), capped at
// MaxRetryDelay (1 hour).
func NextRetryDelay(retryCount int, baseInterval time.Duration) time.Duration {
	if baseInterval <= 0 {
		baseInterval = time.Minute
	}
	if baseInterval >= MaxRetryDelay {
		return MaxRetryDelay
	}
	delay := baseInterval
	for i := 1; i < retryCount; i++ {
		if delay >= MaxRetryDelay/2 {
			return MaxRetryDelay
		}
		delay *= 2
	}
	return delay
}

const segmentSelectCols = `id, camera_id, path, start_utc, duration_ns, bytes, state, fallback, not_classified, retry_count, next_retry_at, version`

func formatSegmentTime(t time.Time) string {
	return t.UTC().Format(segmentTimeLayout)
}

func formatSegmentState(st segment.State) (string, error) {
	switch st {
	case segment.Open, segment.Closed, segment.Unfinalised, segment.Damaged:
		return st.String(), nil
	default:
		return "", fmt.Errorf("store: invalid segment state %d", int(st))
	}
}

func parseSegmentState(raw string) (segment.State, error) {
	switch raw {
	case "open":
		return segment.Open, nil
	case "closed":
		return segment.Closed, nil
	case "unfinalised":
		return segment.Unfinalised, nil
	case "damaged":
		return segment.Damaged, nil
	default:
		return 0, fmt.Errorf("store: unknown segment state %q", raw)
	}
}

func scanSegment(sc rowScanner) (Segment, error) {
	var (
		seg           Segment
		startRaw      string
		durationNS    sql.NullInt64
		stateRaw      string
		fallback      int
		notClassified int
		nextRetryRaw  sql.NullString
	)
	if err := sc.Scan(
		&seg.ID,
		&seg.CameraID,
		&seg.Path,
		&startRaw,
		&durationNS,
		&seg.Bytes,
		&stateRaw,
		&fallback,
		&notClassified,
		&seg.RetryCount,
		&nextRetryRaw,
		&seg.Version,
	); err != nil {
		return Segment{}, err
	}

	start, err := parseTime(startRaw)
	if err != nil {
		return Segment{}, fmt.Errorf("parse start_utc %q: %w", startRaw, err)
	}
	st, err := parseSegmentState(stateRaw)
	if err != nil {
		return Segment{}, err
	}

	seg.Start = start.UTC()
	if durationNS.Valid {
		seg.Duration = time.Duration(durationNS.Int64)
		seg.DurationKnown = true
	}
	seg.State = st
	seg.Fallback = fallback != 0
	seg.NotClassified = notClassified != 0
	if nextRetryRaw.Valid {
		nextRetry, err := parseTime(nextRetryRaw.String)
		if err != nil {
			return Segment{}, fmt.Errorf("parse next_retry_at %q: %w", nextRetryRaw.String, err)
		}
		seg.NextRetryAt = nextRetry.UTC()
		seg.HasNextRetry = true
	}
	return seg, nil
}

func scanSegmentRows(rows *sql.Rows) ([]Segment, error) {
	var segs []Segment
	for rows.Next() {
		seg, err := scanSegment(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan segment: %w", err)
		}
		segs = append(segs, seg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate segments: %w", err)
	}
	return segs, nil
}

// InsertSegment inserts a new segment row with version = 1 and returns its ID.
func (s *Store) InsertSegment(seg Segment) (int64, error) {
	stateStr, err := formatSegmentState(seg.State)
	if err != nil {
		return 0, err
	}

	var durNS sql.NullInt64
	if seg.DurationKnown {
		durNS = sql.NullInt64{Int64: int64(seg.Duration), Valid: true}
	}
	var nextRetry sql.NullString
	if seg.HasNextRetry {
		nextRetry = sql.NullString{String: formatSegmentTime(seg.NextRetryAt), Valid: true}
	}

	res, err := s.db.Exec(`
		INSERT INTO segments (
			camera_id, path, start_utc, duration_ns, bytes, state,
			fallback, not_classified, retry_count, next_retry_at, version
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
		seg.CameraID,
		seg.Path,
		formatSegmentTime(seg.Start),
		durNS,
		seg.Bytes,
		stateStr,
		boolToInt(seg.Fallback),
		boolToInt(seg.NotClassified),
		seg.RetryCount,
		nextRetry,
	)
	if err != nil {
		return 0, fmt.Errorf("store: insert segment %q: %w", seg.Path, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: insert segment last insert id: %w", err)
	}
	return id, nil
}

// GetSegmentByID returns the segment with the given id, or ErrNotFound.
func (s *Store) GetSegmentByID(id int64) (Segment, error) {
	seg, err := scanSegment(s.db.QueryRow(
		`SELECT `+segmentSelectCols+` FROM segments WHERE id = ?`, id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Segment{}, ErrNotFound
	}
	if err != nil {
		return Segment{}, fmt.Errorf("store: get segment id %d: %w", id, err)
	}
	return seg, nil
}

// GetSegmentByPath returns the segment with the given path, or ErrNotFound.
func (s *Store) GetSegmentByPath(path string) (Segment, error) {
	seg, err := scanSegment(s.db.QueryRow(
		`SELECT `+segmentSelectCols+` FROM segments WHERE path = ?`, path,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Segment{}, ErrNotFound
	}
	if err != nil {
		return Segment{}, fmt.Errorf("store: get segment %q: %w", path, err)
	}
	return seg, nil
}

// UpdateSegment updates a segment's state, duration, size, and classification
// flag, monotonically bumping version. Moving to Closed or Damaged also resets
// retry_count and clears next_retry_at. Returns ErrNotFound if no row matches.
func (s *Store) UpdateSegment(path string, state segment.State, duration time.Duration, durationKnown bool, bytes int64, notClassified bool) error {
	stateStr, err := formatSegmentState(state)
	if err != nil {
		return err
	}

	var durNS sql.NullInt64
	if durationKnown {
		durNS = sql.NullInt64{Int64: int64(duration), Valid: true}
	}

	var res sql.Result
	if state == segment.Closed || state == segment.Damaged {
		res, err = s.db.Exec(`
			UPDATE segments
			SET state = ?,
			    duration_ns = ?,
			    bytes = ?,
			    not_classified = ?,
			    retry_count = 0,
			    next_retry_at = NULL,
			    version = version + 1
			WHERE path = ?`,
			stateStr, durNS, bytes, boolToInt(notClassified), path,
		)
	} else {
		res, err = s.db.Exec(`
			UPDATE segments
			SET state = ?,
			    duration_ns = ?,
			    bytes = ?,
			    not_classified = ?,
			    version = version + 1
			WHERE path = ?`,
			stateStr, durNS, bytes, boolToInt(notClassified), path,
		)
	}
	if err != nil {
		return fmt.Errorf("store: update segment %q: %w", path, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update segment rows affected: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordFinaliseFailure marks a segment as unfinalised, increments retry_count,
// schedules next_retry_at using exponential backoff, and bumps version. When
// notClassified is true (file could not be read), duration_ns is cleared to
// NULL per spec section 6.8. Returns ErrNotFound if no row matches path.
func (s *Store) RecordFinaliseFailure(path string, bytes int64, notClassified bool, now time.Time, baseInterval time.Duration) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: record finalise failure begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var retryCount int
	err = tx.QueryRow(`SELECT retry_count FROM segments WHERE path = ?`, path).Scan(&retryCount)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: read retry_count for %q: %w", path, err)
	}

	nextCount := retryCount + 1
	nextRetry := formatSegmentTime(now.UTC().Add(NextRetryDelay(nextCount, baseInterval)))

	if notClassified {
		_, err = tx.Exec(`
			UPDATE segments
			SET state = 'unfinalised',
			    duration_ns = NULL,
			    bytes = ?,
			    not_classified = 1,
			    retry_count = ?,
			    next_retry_at = ?,
			    version = version + 1
			WHERE path = ?`,
			bytes, nextCount, nextRetry, path,
		)
	} else {
		_, err = tx.Exec(`
			UPDATE segments
			SET state = 'unfinalised',
			    bytes = ?,
			    not_classified = 0,
			    retry_count = ?,
			    next_retry_at = ?,
			    version = version + 1
			WHERE path = ?`,
			bytes, nextCount, nextRetry, path,
		)
	}
	if err != nil {
		return fmt.Errorf("store: update finalise failure for %q: %w", path, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: record finalise failure commit: %w", err)
	}
	return nil
}

// UpdateSegmentBytes updates a segment's byte size, bumping version only when
// the stored size actually changes. Returns ErrNotFound if no row matches path.
func (s *Store) UpdateSegmentBytes(path string, bytes int64) error {
	res, err := s.db.Exec(`
		UPDATE segments
		SET bytes = ?,
		    version = CASE WHEN bytes != ? THEN version + 1 ELSE version END
		WHERE path = ?`,
		bytes, bytes, path,
	)
	if err != nil {
		return fmt.Errorf("store: update segment bytes %q: %w", path, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update segment bytes rows affected: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteSegmentByPath deletes the segment row for path. It is idempotent and
// returns nil if the row is already absent.
func (s *Store) DeleteSegmentByPath(path string) error {
	if _, err := s.db.Exec(`DELETE FROM segments WHERE path = ?`, path); err != nil {
		return fmt.Errorf("store: delete segment %q: %w", path, err)
	}
	return nil
}

// ListSegmentsByCamera returns all segments for cameraID ordered by start_utc
// ascending, then id ascending.
func (s *Store) ListSegmentsByCamera(cameraID string) ([]Segment, error) {
	rows, err := s.db.Query(
		`SELECT `+segmentSelectCols+` FROM segments WHERE camera_id = ? ORDER BY start_utc ASC, id ASC`,
		cameraID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list segments by camera %q: %w", cameraID, err)
	}
	defer rows.Close()
	return scanSegmentRows(rows)
}

// ListAllSegments returns all segments ordered by start_utc ascending, then id
// ascending.
func (s *Store) ListAllSegments() ([]Segment, error) {
	rows, err := s.db.Query(
		`SELECT ` + segmentSelectCols + ` FROM segments ORDER BY start_utc ASC, id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list all segments: %w", err)
	}
	defer rows.Close()
	return scanSegmentRows(rows)
}

// ListSegmentsByStates returns all segments whose state is in states, ordered
// by start_utc ascending, then id ascending.
func (s *Store) ListSegmentsByStates(states ...segment.State) ([]Segment, error) {
	if len(states) == 0 {
		return nil, nil
	}

	placeholders := make([]string, len(states))
	args := make([]any, len(states))
	for i, st := range states {
		str, err := formatSegmentState(st)
		if err != nil {
			return nil, err
		}
		placeholders[i] = "?"
		args[i] = str
	}

	rows, err := s.db.Query(
		`SELECT `+segmentSelectCols+` FROM segments WHERE state IN (`+strings.Join(placeholders, ",")+`) ORDER BY start_utc ASC, id ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list segments by states: %w", err)
	}
	defer rows.Close()
	return scanSegmentRows(rows)
}

// ListDueRetries returns all unfinalised segments whose next_retry_at is NULL
// or at or before now, ordered by start_utc ascending, then id ascending.
func (s *Store) ListDueRetries(now time.Time) ([]Segment, error) {
	nowUTC := now.UTC()
	rows, err := s.db.Query(`
		SELECT `+segmentSelectCols+`
		FROM segments
		WHERE state = 'unfinalised'
		  AND (next_retry_at IS NULL OR next_retry_at <= ?)
		ORDER BY start_utc ASC, id ASC`,
		formatSegmentTime(nowUTC),
	)
	if err != nil {
		return nil, fmt.Errorf("store: list due retries: %w", err)
	}
	defer rows.Close()
	return scanSegmentRows(rows)
}

// ListSegmentsForRange returns segments for cameraID overlapping [from, to),
// ordered by start_utc ascending, then id ascending. When includeOpen is false,
// segments with state = 'open' are excluded. Segments with unknown duration are
// matched by their start time alone (spec section 6.8).
func (s *Store) ListSegmentsForRange(cameraID string, from, to time.Time, includeOpen bool) ([]Segment, error) {
	if cameraID == "" {
		return nil, errors.New("store: cameraID must not be empty")
	}
	fromUTC := from.UTC()
	toUTC := to.UTC()
	if !fromUTC.Before(toUTC) {
		return nil, nil
	}

	stateFilter := ""
	if !includeOpen {
		stateFilter = "\n\t\t  AND state != 'open'"
	}

	rows, err := s.db.Query(`
		SELECT `+segmentSelectCols+`
		FROM segments
		WHERE camera_id = ?`+stateFilter+`
		  AND start_utc < ?
		  AND (
		    start_utc >= ?
		    OR (duration_ns IS NOT NULL AND duration_ns > 0 AND unixepoch(start_utc) + (duration_ns / 1000000000) + 2 >= ?)
		  )
		ORDER BY start_utc ASC, id ASC`,
		cameraID,
		formatSegmentTime(toUTC),
		formatSegmentTime(fromUTC),
		fromUTC.Unix(),
	)
	if err != nil {
		return nil, fmt.Errorf("store: list segments for range %q: %w", cameraID, err)
	}
	defer rows.Close()

	var matched []Segment
	for rows.Next() {
		seg, err := scanSegment(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan segment: %w", err)
		}
		if !includeOpen && seg.State == segment.Open {
			continue
		}
		if seg.DurationKnown && seg.Duration > 0 {
			if seg.Start.Before(toUTC) && seg.Start.Add(seg.Duration).After(fromUTC) {
				matched = append(matched, seg)
			}
		} else {
			if !seg.Start.Before(fromUTC) && seg.Start.Before(toUTC) {
				matched = append(matched, seg)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate segments: %w", err)
	}
	return matched, nil
}

// SegmentCounts returns the number of unfinalised and damaged segments.
func (s *Store) SegmentCounts() (unfinalised, damaged int, err error) {
	err = s.db.QueryRow(`
		SELECT COALESCE(SUM(CASE WHEN state = 'unfinalised' THEN 1 ELSE 0 END), 0),
		       COALESCE(SUM(CASE WHEN state = 'damaged' THEN 1 ELSE 0 END), 0)
		FROM segments
		WHERE state IN ('unfinalised', 'damaged')`,
	).Scan(&unfinalised, &damaged)
	if err != nil {
		return 0, 0, fmt.Errorf("store: segment counts: %w", err)
	}
	return unfinalised, damaged, nil
}

func segmentFilterClause(cameraID string, fallbackOnly bool) (string, []any) {
	var conds []string
	var args []any
	if cameraID != "" {
		conds = append(conds, "camera_id = ?")
		args = append(args, cameraID)
	}
	if fallbackOnly {
		conds = append(conds, "fallback = 1")
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// TotalAllSegmentBytes returns the sum of bytes across all segments.
func (s *Store) TotalAllSegmentBytes() (int64, error) {
	return s.TotalSegmentBytes("", false)
}

// TotalSegmentBytes returns the sum of bytes across segments, optionally
// filtered to a single camera (when cameraID != "") and/or fallback segments
// only (when fallbackOnly is true).
func (s *Store) TotalSegmentBytes(cameraID string, fallbackOnly bool) (int64, error) {
	where, args := segmentFilterClause(cameraID, fallbackOnly)
	var total int64
	if err := s.db.QueryRow(
		`SELECT COALESCE(SUM(bytes), 0) FROM segments`+where,
		args...,
	).Scan(&total); err != nil {
		return 0, fmt.Errorf("store: total segment bytes: %w", err)
	}
	return total, nil
}

// ListOldestSegments returns segments ordered by start_utc ascending, then id
// ascending, optionally filtered to a single camera (when cameraID != "")
// and/or fallback segments only (when fallbackOnly is true). Open rows are
// included so the retention engine can decide which segments are eligible.
func (s *Store) ListOldestSegments(cameraID string, fallbackOnly bool) ([]Segment, error) {
	where, args := segmentFilterClause(cameraID, fallbackOnly)
	rows, err := s.db.Query(
		`SELECT `+segmentSelectCols+` FROM segments`+where+` ORDER BY start_utc ASC, id ASC`,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list oldest segments: %w", err)
	}
	defer rows.Close()
	return scanSegmentRows(rows)
}
