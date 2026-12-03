package store

import (
	"errors"
	"testing"
	"time"
)

func TestEventCRUDRangeAndAgePruning(t *testing.T) {
	st := openTestStore(t)

	base := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)

	// Insert an ongoing motion event (HasEnd = false).
	ongoingID, err := st.InsertEvent(Event{
		CameraID:  "front",
		ZoneName:  "driveway",
		Start:     base,
		HasEnd:    false,
		PeakScore: 2.5,
	})
	if err != nil {
		t.Fatalf("InsertEvent ongoing: %v", err)
	}
	if ongoingID <= 0 {
		t.Fatalf("InsertEvent returned id = %d, want > 0", ongoingID)
	}

	// Range covering ongoing event start returns it with HasEnd == false.
	got, err := st.ListEventsForRange("front", base.Add(-10*time.Second), base.Add(10*time.Second))
	if err != nil {
		t.Fatalf("ListEventsForRange ongoing: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("len(got) = %d, want 1 (%+v)", len(got), got)
	}
	if got[0].ID != ongoingID || got[0].CameraID != "front" || got[0].ZoneName != "driveway" {
		t.Errorf("got = %+v, unexpected metadata", got[0])
	}
	if !got[0].Start.Equal(base) || got[0].HasEnd || !got[0].End.IsZero() || got[0].PeakScore != 2.5 {
		t.Errorf("got = %+v, unexpected fields", got[0])
	}

	// Ongoing event is also active in a later range after its start.
	got, err = st.ListEventsForRange("front", base.Add(5*time.Minute), base.Add(6*time.Minute))
	if err != nil {
		t.Fatalf("ListEventsForRange ongoing later: %v", err)
	}
	if len(got) != 1 || got[0].ID != ongoingID {
		t.Fatalf("ongoing event in later range = %+v, want ID %d", got, ongoingID)
	}

	// Range strictly before ongoing event starts must not return it.
	got, err = st.ListEventsForRange("front", base.Add(-time.Minute), base)
	if err != nil {
		t.Fatalf("ListEventsForRange before ongoing: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("before ongoing = %+v, want empty", got)
	}

	// Finish the event with a higher peak score.
	endTime := base.Add(30 * time.Second)
	if err := st.FinishEvent(ongoingID, endTime, 4.75); err != nil {
		t.Fatalf("FinishEvent: %v", err)
	}
	got, err = st.ListEventsForRange("front", base, base.Add(time.Minute))
	if err != nil {
		t.Fatalf("ListEventsForRange after finish: %v", err)
	}
	if len(got) != 1 || !got[0].HasEnd || !got[0].End.Equal(endTime) || got[0].PeakScore != 4.75 {
		t.Fatalf("after FinishEvent = %+v, want HasEnd=true End=%v PeakScore=4.75", got, endTime)
	}

	// Finishing again with a lower peak score preserves the higher peak score.
	if err := st.FinishEvent(ongoingID, endTime.Add(5*time.Second), 1.25); err != nil {
		t.Fatalf("FinishEvent lower score: %v", err)
	}
	got, err = st.ListEventsForRange("front", base, base.Add(time.Minute))
	if err != nil {
		t.Fatalf("ListEventsForRange after 2nd finish: %v", err)
	}
	if len(got) != 1 || got[0].PeakScore != 4.75 || !got[0].End.Equal(endTime.Add(5*time.Second)) {
		t.Fatalf("after 2nd FinishEvent = %+v, want PeakScore=4.75 End=%v", got, endTime.Add(5*time.Second))
	}

	// FinishEvent on missing ID returns ErrNotFound.
	if err := st.FinishEvent(999999, endTime, 1.0); !errors.Is(err, ErrNotFound) {
		t.Errorf("FinishEvent missing id err = %v, want ErrNotFound", err)
	}

	// Insert additional events to test range boundaries, zero-duration, ongoing, other camera, and sub-second ordering.
	// 1) Ends exactly at from (10:00:20) -> must be excluded from [10:00:20, 10:01:00).
	if _, err := st.InsertEvent(Event{
		CameraID:  "front",
		ZoneName:  "ends_at_from",
		Start:     base.Add(-10 * time.Second),
		End:       base.Add(20 * time.Second),
		HasEnd:    true,
		PeakScore: 1.0,
	}); err != nil {
		t.Fatalf("InsertEvent ends_at_from: %v", err)
	}
	// 2) Starts exactly at to (10:01:00) -> must be excluded from [10:00:20, 10:01:00).
	if _, err := st.InsertEvent(Event{
		CameraID:  "front",
		ZoneName:  "starts_at_to",
		Start:     base.Add(60 * time.Second),
		End:       base.Add(70 * time.Second),
		HasEnd:    true,
		PeakScore: 1.0,
	}); err != nil {
		t.Fatalf("InsertEvent starts_at_to: %v", err)
	}
	// 3) Zero-duration event inside [from, to) -> must be included.
	if _, err := st.InsertEvent(Event{
		CameraID:  "front",
		ZoneName:  "instant",
		Start:     base.Add(40 * time.Second),
		End:       base.Add(40 * time.Second),
		HasEnd:    true,
		PeakScore: 3.0,
	}); err != nil {
		t.Fatalf("InsertEvent instant: %v", err)
	}
	// 4) Ongoing event starting inside [from, to) -> must be included.
	if _, err := st.InsertEvent(Event{
		CameraID:  "front",
		ZoneName:  "still_active",
		Start:     base.Add(50 * time.Second),
		HasEnd:    false,
		PeakScore: 2.0,
	}); err != nil {
		t.Fatalf("InsertEvent still_active: %v", err)
	}
	// 5) Other camera event in same window -> must be excluded.
	if _, err := st.InsertEvent(Event{
		CameraID:  "back",
		ZoneName:  "yard",
		Start:     base.Add(25 * time.Second),
		End:       base.Add(45 * time.Second),
		HasEnd:    true,
		PeakScore: 5.0,
	}); err != nil {
		t.Fatalf("InsertEvent back: %v", err)
	}

	// Query [10:00:20, 10:01:00): should match driveway (10:00:00..10:00:35), instant (10:00:40), still_active (10:00:50..).
	got, err = st.ListEventsForRange("front", base.Add(20*time.Second), base.Add(60*time.Second))
	if err != nil {
		t.Fatalf("ListEventsForRange window: %v", err)
	}
	wantZones := []string{"driveway", "instant", "still_active"}
	if len(got) != len(wantZones) {
		t.Fatalf("len(got) = %d, want %d (%+v)", len(got), len(wantZones), got)
	}
	for i, wz := range wantZones {
		if got[i].ZoneName != wz {
			t.Errorf("got[%d].ZoneName = %q, want %q", i, got[i].ZoneName, wz)
		}
	}

	// Empty or inverted ranges return empty without error.
	for _, r := range [][2]time.Time{
		{base, base},
		{base.Add(time.Minute), base},
	} {
		empty, err := st.ListEventsForRange("front", r[0], r[1])
		if err != nil || len(empty) != 0 {
			t.Errorf("ListEventsForRange(%v, %v) = (len %d, %v), want empty, nil", r[0], r[1], len(empty), err)
		}
	}

	// Sub-second ordering and boundary checks: .000Z sorts before .500Z.
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	tHalf := time.Date(2026, 5, 1, 12, 0, 0, 500_000_000, time.UTC)
	if _, err := st.InsertEvent(Event{
		CameraID: "subsec",
		ZoneName: "half",
		Start:    tHalf,
		End:      tHalf.Add(200 * time.Millisecond),
		HasEnd:   true,
	}); err != nil {
		t.Fatalf("InsertEvent half: %v", err)
	}
	if _, err := st.InsertEvent(Event{
		CameraID: "subsec",
		ZoneName: "zero",
		Start:    t0,
		End:      t0.Add(200 * time.Millisecond),
		HasEnd:   true,
	}); err != nil {
		t.Fatalf("InsertEvent zero: %v", err)
	}

	subAll, err := st.ListEventsForRange("subsec", t0, t0.Add(time.Second))
	if err != nil {
		t.Fatalf("ListEventsForRange subsec all: %v", err)
	}
	if len(subAll) != 2 || subAll[0].ZoneName != "zero" || subAll[1].ZoneName != "half" {
		t.Fatalf("subsec order = %+v, want [zero, half]", subAll)
	}
	subFirst, err := st.ListEventsForRange("subsec", t0, tHalf)
	if err != nil {
		t.Fatalf("ListEventsForRange subsec first: %v", err)
	}
	if len(subFirst) != 1 || subFirst[0].ZoneName != "zero" {
		t.Fatalf("subsec [t0, tHalf) = %+v, want only zero", subFirst)
	}

	// Age pruning: DeleteEventsBefore("front", cutoff = 10:00:45)
	// For "front", events are:
	// - ends_at_from: end = 10:00:20 (< cutoff) -> DELETE
	// - driveway: end = 10:00:35 (< cutoff) -> DELETE
	// - instant: end = 10:00:40 (< cutoff) -> DELETE
	// - still_active: start = 10:00:50, end = NULL (>= cutoff) -> KEEP
	// - starts_at_to: end = 10:01:10 (>= cutoff) -> KEEP
	// Also add an old ongoing event for "front" (start = 09:50:00, end = NULL) -> DELETE.
	if _, err := st.InsertEvent(Event{
		CameraID: "front",
		ZoneName: "stale_ongoing",
		Start:    base.Add(-10 * time.Minute),
		HasEnd:   false,
	}); err != nil {
		t.Fatalf("InsertEvent stale_ongoing: %v", err)
	}
	// And an event that started before cutoff but ended at cutoff -> KEEP.
	if _, err := st.InsertEvent(Event{
		CameraID: "front",
		ZoneName: "ends_at_cutoff",
		Start:    base.Add(10 * time.Second),
		End:      base.Add(45 * time.Second),
		HasEnd:   true,
	}); err != nil {
		t.Fatalf("InsertEvent ends_at_cutoff: %v", err)
	}

	cutoff := base.Add(45 * time.Second)
	deleted, err := st.DeleteEventsBefore("front", cutoff)
	if err != nil {
		t.Fatalf("DeleteEventsBefore: %v", err)
	}
	if deleted != 4 {
		t.Errorf("DeleteEventsBefore deleted = %d, want 4", deleted)
	}

	remaining, err := st.ListEventsForRange("front", base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil {
		t.Fatalf("ListEventsForRange remaining: %v", err)
	}
	wantRemaining := []string{"ends_at_cutoff", "still_active", "starts_at_to"}
	if len(remaining) != len(wantRemaining) {
		t.Fatalf("remaining = %+v, want %v", remaining, wantRemaining)
	}
	for i, wz := range wantRemaining {
		if remaining[i].ZoneName != wz {
			t.Errorf("remaining[%d].ZoneName = %q, want %q", i, remaining[i].ZoneName, wz)
		}
	}

	// Other camera ("back") events older than cutoff must remain untouched.
	backEvents, err := st.ListEventsForRange("back", base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil {
		t.Fatalf("ListEventsForRange back: %v", err)
	}
	if len(backEvents) != 1 || backEvents[0].ZoneName != "yard" {
		t.Fatalf("back events after front prune = %+v, want [yard]", backEvents)
	}

	// DeleteEventsByCamera deletes all events for "front" while preserving "back".
	n, err := st.DeleteEventsByCamera("front")
	if err != nil {
		t.Fatalf("DeleteEventsByCamera(front): %v", err)
	}
	if n != 3 {
		t.Fatalf("DeleteEventsByCamera(front) deleted = %d, want 3", n)
	}
	frontAfter, err := st.ListEventsForRange("front", base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil {
		t.Fatalf("ListEventsForRange front after delete: %v", err)
	}
	if len(frontAfter) != 0 {
		t.Fatalf("front events after DeleteEventsByCamera = %+v, want empty", frontAfter)
	}
	backAfter, err := st.ListEventsForRange("back", base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil {
		t.Fatalf("ListEventsForRange back after delete: %v", err)
	}
	if len(backAfter) != 1 || backAfter[0].ZoneName != "yard" {
		t.Fatalf("back events after DeleteEventsByCamera(front) = %+v, want [yard]", backAfter)
	}
}

func TestListEventsForRangeBackwardClockJump(t *testing.T) {
	st := openTestStore(t)

	from := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	to := from.Add(5 * time.Minute)

	// Event whose Start is inside [from, to) but End jumped backward before from.
	idInRange, err := st.InsertEvent(Event{
		CameraID:  "clock_cam",
		ZoneName:  "jump_in",
		Start:     from.Add(time.Minute),
		End:       from.Add(-10 * time.Minute),
		HasEnd:    true,
		PeakScore: 3.5,
	})
	if err != nil {
		t.Fatalf("InsertEvent jump_in: %v", err)
	}

	// Event whose Start is before from and End is also before from -> excluded.
	if _, err := st.InsertEvent(Event{
		CameraID:  "clock_cam",
		ZoneName:  "jump_before",
		Start:     from.Add(-time.Minute),
		End:       from.Add(-10 * time.Minute),
		HasEnd:    true,
		PeakScore: 2.0,
	}); err != nil {
		t.Fatalf("InsertEvent jump_before: %v", err)
	}

	got, err := st.ListEventsForRange("clock_cam", from, to)
	if err != nil {
		t.Fatalf("ListEventsForRange: %v", err)
	}
	if len(got) != 1 || got[0].ID != idInRange || got[0].ZoneName != "jump_in" {
		t.Fatalf("ListEventsForRange backward jump = %+v, want single event ID %d (jump_in)", got, idInRange)
	}
}
