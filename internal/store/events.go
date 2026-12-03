package store

import (
	"database/sql"
	"fmt"
	"time"
)

// Event mirrors a row in the events table.
type Event struct {
	ID        int64
	CameraID  string
	ZoneName  string
	Start     time.Time
	End       time.Time
	HasEnd    bool
	PeakScore float64
}

const eventSelectCols = `id, camera_id, zone_name, start_utc, end_utc, peak_score`

func scanEvent(sc rowScanner) (Event, error) {
	var (
		ev       Event
		startRaw string
		endRaw   sql.NullString
	)
	if err := sc.Scan(
		&ev.ID,
		&ev.CameraID,
		&ev.ZoneName,
		&startRaw,
		&endRaw,
		&ev.PeakScore,
	); err != nil {
		return Event{}, err
	}

	start, err := parseTime(startRaw)
	if err != nil {
		return Event{}, fmt.Errorf("parse start_utc %q: %w", startRaw, err)
	}
	ev.Start = start.UTC()

	if endRaw.Valid {
		end, err := parseTime(endRaw.String)
		if err != nil {
			return Event{}, fmt.Errorf("parse end_utc %q: %w", endRaw.String, err)
		}
		ev.End = end.UTC()
		ev.HasEnd = true
	}
	return ev, nil
}

// InsertEvent inserts a motion event and returns its generated ID.
func (s *Store) InsertEvent(ev Event) (int64, error) {
	var endUTC sql.NullString
	if ev.HasEnd {
		endUTC = sql.NullString{String: formatSegmentTime(ev.End), Valid: true}
	}

	res, err := s.db.Exec(`
		INSERT INTO events (camera_id, zone_name, start_utc, end_utc, peak_score)
		VALUES (?, ?, ?, ?, ?)`,
		ev.CameraID,
		ev.ZoneName,
		formatSegmentTime(ev.Start),
		endUTC,
		ev.PeakScore,
	)
	if err != nil {
		return 0, fmt.Errorf("store: insert event for camera %q: %w", ev.CameraID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: insert event last insert id: %w", err)
	}
	return id, nil
}

// FinishEvent sets end_utc on an event and updates peak_score to the maximum of
// its existing peak_score and peakScore. Returns ErrNotFound if no row matches id.
func (s *Store) FinishEvent(id int64, end time.Time, peakScore float64) error {
	res, err := s.db.Exec(`
		UPDATE events
		SET end_utc = ?,
		    peak_score = MAX(peak_score, ?)
		WHERE id = ?`,
		formatSegmentTime(end),
		peakScore,
		id,
	)
	if err != nil {
		return fmt.Errorf("store: finish event %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: finish event rows affected: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListEventsForRange returns motion events for cameraID overlapping [from, to),
// ordered by start_utc ascending, then id ascending.
func (s *Store) ListEventsForRange(cameraID string, from, to time.Time) ([]Event, error) {
	fromUTC := from.UTC()
	toUTC := to.UTC()
	if !fromUTC.Before(toUTC) {
		return nil, nil
	}

	rows, err := s.db.Query(`
		SELECT `+eventSelectCols+`
		FROM events
		WHERE camera_id = ?
		  AND start_utc < ?
		  AND (end_utc IS NULL OR end_utc >= ? OR start_utc >= ?)
		ORDER BY start_utc ASC, id ASC`,
		cameraID,
		formatSegmentTime(toUTC),
		formatSegmentTime(fromUTC),
		formatSegmentTime(fromUTC),
	)
	if err != nil {
		return nil, fmt.Errorf("store: list events for range %q: %w", cameraID, err)
	}
	defer rows.Close()

	var matched []Event
	for rows.Next() {
		ev, err := scanEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan event: %w", err)
		}
		if ev.HasEnd {
			if ev.End.After(ev.Start) {
				if ev.Start.Before(toUTC) && ev.End.After(fromUTC) {
					matched = append(matched, ev)
				}
			} else if !ev.Start.Before(fromUTC) && ev.Start.Before(toUTC) {
				matched = append(matched, ev)
			}
		} else if ev.Start.Before(toUTC) {
			matched = append(matched, ev)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate events: %w", err)
	}
	return matched, nil
}

// DeleteEventsBefore deletes motion events for cameraID whose end time (or
// start time if ongoing) is strictly before cutoff, returning the number of
// rows deleted.
func (s *Store) DeleteEventsBefore(cameraID string, cutoff time.Time) (int64, error) {
	res, err := s.db.Exec(`
		DELETE FROM events
		WHERE camera_id = ?
		  AND COALESCE(end_utc, start_utc) < ?`,
		cameraID,
		formatSegmentTime(cutoff),
	)
	if err != nil {
		return 0, fmt.Errorf("store: delete events before %s for camera %q: %w", formatSegmentTime(cutoff), cameraID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: delete events rows affected: %w", err)
	}
	return n, nil
}

// DeleteEventsByCamera deletes all motion events for cameraID, returning the
// number of rows deleted.
func (s *Store) DeleteEventsByCamera(cameraID string) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM events WHERE camera_id = ?`, cameraID)
	if err != nil {
		return 0, fmt.Errorf("store: delete events for camera %q: %w", cameraID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: delete events rows affected: %w", err)
	}
	return n, nil
}
