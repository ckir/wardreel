package store

import (
	"errors"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/segment"
)

func mustCreateTestCamera(t *testing.T, st *Store, id string) {
	t.Helper()
	if err := st.CreateCamera(Camera{ID: id, Name: id, Enabled: true}, nil); err != nil {
		t.Fatalf("CreateCamera(%q): %v", id, err)
	}
}

func TestSegmentRowLifecycleAndVersionBump(t *testing.T) {
	st := openTestStore(t)
	mustCreateTestCamera(t, st, "front")

	// Empty table returns zero counts without error.
	unfin, dmg, err := st.SegmentCounts()
	if err != nil {
		t.Fatalf("SegmentCounts on empty table: %v", err)
	}
	if unfin != 0 || dmg != 0 {
		t.Errorf("SegmentCounts on empty table = (%d, %d), want (0, 0)", unfin, dmg)
	}

	start := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	path := "front/2026/05/01/10/20260501T100000Z-a1b2c3d4.mp4"

	id, err := st.InsertSegment(Segment{
		CameraID:      "front",
		Path:          path,
		Start:         start,
		DurationKnown: false,
		Bytes:         0,
		State:         segment.Open,
	})
	if err != nil {
		t.Fatalf("InsertSegment: %v", err)
	}
	if id <= 0 {
		t.Fatalf("InsertSegment returned id = %d, want > 0", id)
	}

	got, err := st.GetSegmentByPath(path)
	if err != nil {
		t.Fatalf("GetSegmentByPath after insert: %v", err)
	}
	if got.ID != id {
		t.Errorf("ID = %d, want %d", got.ID, id)
	}
	if got.Version != 1 {
		t.Errorf("Version after insert = %d, want 1", got.Version)
	}
	if got.DurationKnown {
		t.Errorf("DurationKnown after insert = true, want false")
	}
	if got.State != segment.Open {
		t.Errorf("State after insert = %v, want open", got.State)
	}
	if !got.Start.Equal(start) {
		t.Errorf("Start = %v, want %v", got.Start, start)
	}

	// Close the segment with known duration and bytes.
	if err := st.UpdateSegment(path, segment.Closed, 60*time.Second, true, 123456, false); err != nil {
		t.Fatalf("UpdateSegment (close): %v", err)
	}
	got, err = st.GetSegmentByPath(path)
	if err != nil {
		t.Fatalf("GetSegmentByPath after close: %v", err)
	}
	if got.Version != 2 {
		t.Errorf("Version after close = %d, want 2", got.Version)
	}
	if !got.DurationKnown || got.Duration != 60*time.Second {
		t.Errorf("Duration = (%v, known=%v), want (60s, true)", got.Duration, got.DurationKnown)
	}
	if got.Bytes != 123456 {
		t.Errorf("Bytes = %d, want 123456", got.Bytes)
	}
	if got.State != segment.Closed {
		t.Errorf("State = %v, want closed", got.State)
	}

	// Subsequent rewrite changing size bumps version again.
	if err := st.UpdateSegment(path, segment.Closed, 60*time.Second, true, 130000, false); err != nil {
		t.Fatalf("UpdateSegment (rewrite): %v", err)
	}
	got, err = st.GetSegmentByPath(path)
	if err != nil {
		t.Fatalf("GetSegmentByPath after rewrite: %v", err)
	}
	if got.Version != 3 {
		t.Errorf("Version after rewrite = %d, want 3", got.Version)
	}
	if got.Bytes != 130000 {
		t.Errorf("Bytes = %d, want 130000", got.Bytes)
	}

	// UpdateSegmentBytes bumps version only when bytes actually change.
	if err := st.UpdateSegmentBytes(path, 130000); err != nil {
		t.Fatalf("UpdateSegmentBytes (unchanged): %v", err)
	}
	got, err = st.GetSegmentByPath(path)
	if err != nil {
		t.Fatalf("GetSegmentByPath after unchanged UpdateSegmentBytes: %v", err)
	}
	if got.Version != 3 {
		t.Errorf("Version after unchanged UpdateSegmentBytes = %d, want 3", got.Version)
	}
	if err := st.UpdateSegmentBytes(path, 131072); err != nil {
		t.Fatalf("UpdateSegmentBytes (changed): %v", err)
	}
	got, err = st.GetSegmentByPath(path)
	if err != nil {
		t.Fatalf("GetSegmentByPath after changed UpdateSegmentBytes: %v", err)
	}
	if got.Version != 4 || got.Bytes != 131072 {
		t.Errorf("after changed UpdateSegmentBytes: version=%d bytes=%d, want 4, 131072", got.Version, got.Bytes)
	}

	// Insert unfinalised and damaged segments and verify SegmentCounts.
	if _, err := st.InsertSegment(Segment{
		CameraID: "front",
		Path:     "front/unfin1.mp4",
		Start:    start.Add(time.Minute),
		State:    segment.Unfinalised,
	}); err != nil {
		t.Fatalf("InsertSegment unfin1: %v", err)
	}
	if _, err := st.InsertSegment(Segment{
		CameraID: "front",
		Path:     "front/unfin2.mp4",
		Start:    start.Add(2 * time.Minute),
		State:    segment.Unfinalised,
	}); err != nil {
		t.Fatalf("InsertSegment unfin2: %v", err)
	}
	if _, err := st.InsertSegment(Segment{
		CameraID: "front",
		Path:     "front/dmg1.mp4",
		Start:    start.Add(3 * time.Minute),
		State:    segment.Damaged,
	}); err != nil {
		t.Fatalf("InsertSegment dmg1: %v", err)
	}

	unfin, dmg, err = st.SegmentCounts()
	if err != nil {
		t.Fatalf("SegmentCounts: %v", err)
	}
	if unfin != 2 || dmg != 1 {
		t.Errorf("SegmentCounts = (%d, %d), want (2, 1)", unfin, dmg)
	}

	// Missing path returns ErrNotFound for get/update/updateBytes; delete is idempotent.
	if _, err := st.GetSegmentByPath("front/missing.mp4"); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetSegmentByPath missing err = %v, want ErrNotFound", err)
	}
	if err := st.UpdateSegment("front/missing.mp4", segment.Closed, time.Second, true, 10, false); !errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateSegment missing err = %v, want ErrNotFound", err)
	}
	if err := st.UpdateSegmentBytes("front/missing.mp4", 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateSegmentBytes missing err = %v, want ErrNotFound", err)
	}
	if err := st.DeleteSegmentByPath("front/missing.mp4"); err != nil {
		t.Errorf("DeleteSegmentByPath missing err = %v, want nil", err)
	}
	if err := st.DeleteSegmentByPath("front/dmg1.mp4"); err != nil {
		t.Fatalf("DeleteSegmentByPath existing: %v", err)
	}
	unfin, dmg, err = st.SegmentCounts()
	if err != nil {
		t.Fatalf("SegmentCounts after delete: %v", err)
	}
	if unfin != 2 || dmg != 0 {
		t.Errorf("SegmentCounts after delete = (%d, %d), want (2, 0)", unfin, dmg)
	}
}

func TestListSegmentsForRangeIncludesUnknownDuration(t *testing.T) {
	st := openTestStore(t)
	mustCreateTestCamera(t, st, "front")
	mustCreateTestCamera(t, st, "back")

	base := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)

	// A: 10:00:00, 60s, closed (overlaps [10:00:20, 10:01:00))
	if _, err := st.InsertSegment(Segment{
		CameraID:      "front",
		Path:          "front/A.mp4",
		Start:         base,
		Duration:      60 * time.Second,
		DurationKnown: true,
		Bytes:         1000,
		State:         segment.Closed,
	}); err != nil {
		t.Fatalf("InsertSegment A: %v", err)
	}
	// B: 10:00:30, unknown duration, damaged (found by start time alone)
	if _, err := st.InsertSegment(Segment{
		CameraID:      "front",
		Path:          "front/B.mp4",
		Start:         base.Add(30 * time.Second),
		DurationKnown: false,
		Bytes:         500,
		State:         segment.Damaged,
	}); err != nil {
		t.Fatalf("InsertSegment B: %v", err)
	}
	// C: 10:02:00, 60s, closed (outside range)
	if _, err := st.InsertSegment(Segment{
		CameraID:      "front",
		Path:          "front/C.mp4",
		Start:         base.Add(2 * time.Minute),
		Duration:      60 * time.Second,
		DurationKnown: true,
		Bytes:         1000,
		State:         segment.Closed,
	}); err != nil {
		t.Fatalf("InsertSegment C: %v", err)
	}
	// Other camera segment in the same window must not be returned.
	if _, err := st.InsertSegment(Segment{
		CameraID:      "back",
		Path:          "back/other.mp4",
		Start:         base.Add(30 * time.Second),
		Duration:      60 * time.Second,
		DurationKnown: true,
		Bytes:         1000,
		State:         segment.Closed,
	}); err != nil {
		t.Fatalf("InsertSegment other: %v", err)
	}

	// Segment ending exactly at from (10:00:20) must be excluded from [10:00:20, 10:01:00).
	if _, err := st.InsertSegment(Segment{
		CameraID:      "front",
		Path:          "front/ends_at_from.mp4",
		Start:         base.Add(-40 * time.Second),
		Duration:      60 * time.Second,
		DurationKnown: true,
		Bytes:         1000,
		State:         segment.Closed,
	}); err != nil {
		t.Fatalf("InsertSegment ends_at_from: %v", err)
	}
	// Historical segment well before range must be filtered out by SQL.
	if _, err := st.InsertSegment(Segment{
		CameraID:      "front",
		Path:          "front/old.mp4",
		Start:         base.Add(-2 * time.Hour),
		Duration:      60 * time.Second,
		DurationKnown: true,
		Bytes:         1000,
		State:         segment.Closed,
	}); err != nil {
		t.Fatalf("InsertSegment old: %v", err)
	}

	got, err := st.ListSegmentsForRange("front", base.Add(20*time.Second), base.Add(60*time.Second), true)
	if err != nil {
		t.Fatalf("ListSegmentsForRange: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2 (got %+v)", len(got), got)
	}
	if got[0].Path != "front/A.mp4" || got[1].Path != "front/B.mp4" {
		t.Errorf("paths = [%q, %q], want [front/A.mp4, front/B.mp4]", got[0].Path, got[1].Path)
	}

	// Empty or inverted ranges (from >= to) return empty without error.
	for _, r := range [][2]time.Time{
		{base, base},
		{base.Add(time.Minute), base},
	} {
		empty, err := st.ListSegmentsForRange("front", r[0], r[1], true)
		if err != nil || len(empty) != 0 {
			t.Errorf("ListSegmentsForRange(%v, %v) = (len %d, %v), want empty, nil", r[0], r[1], len(empty), err)
		}
	}

	// Sub-second timestamp ordering and filtering: .000Z must sort before .500Z.
	mustCreateTestCamera(t, st, "subsec")
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	tHalf := time.Date(2026, 5, 1, 12, 0, 0, 500_000_000, time.UTC)
	if _, err := st.InsertSegment(Segment{
		CameraID:      "subsec",
		Path:          "subsec/half.mp4",
		Start:         tHalf,
		DurationKnown: false,
		State:         segment.Open,
	}); err != nil {
		t.Fatalf("InsertSegment half: %v", err)
	}
	if _, err := st.InsertSegment(Segment{
		CameraID:      "subsec",
		Path:          "subsec/zero.mp4",
		Start:         t0,
		DurationKnown: false,
		State:         segment.Open,
	}); err != nil {
		t.Fatalf("InsertSegment zero: %v", err)
	}

	byCam, err := st.ListSegmentsByCamera("subsec")
	if err != nil {
		t.Fatalf("ListSegmentsByCamera: %v", err)
	}
	if len(byCam) != 2 || byCam[0].Path != "subsec/zero.mp4" || byCam[1].Path != "subsec/half.mp4" {
		t.Fatalf("sub-second sort order = %+v, want [zero.mp4, half.mp4]", byCam)
	}

	// Range [12:00:00.000Z, 12:00:00.500Z) should include zero.mp4 and exclude half.mp4 when includeOpen=true.
	subGot, err := st.ListSegmentsForRange("subsec", t0, tHalf, true)
	if err != nil {
		t.Fatalf("ListSegmentsForRange sub-second: %v", err)
	}
	if len(subGot) != 1 || subGot[0].Path != "subsec/zero.mp4" {
		t.Fatalf("sub-second range = %+v, want only subsec/zero.mp4", subGot)
	}
}

func TestRetryBackoffDoublesUpToOneHour(t *testing.T) {
	baseInterval := 60 * time.Second
	want := []struct {
		retryCount int
		delay      time.Duration
	}{
		{0, time.Minute},
		{1, time.Minute},
		{2, 2 * time.Minute},
		{3, 4 * time.Minute},
		{4, 8 * time.Minute},
		{5, 16 * time.Minute},
		{6, 32 * time.Minute},
		{7, time.Hour},
		{8, time.Hour},
		{100, time.Hour},
	}
	for _, tc := range want {
		if got := NextRetryDelay(tc.retryCount, baseInterval); got != tc.delay {
			t.Errorf("NextRetryDelay(%d, %v) = %v, want %v", tc.retryCount, baseInterval, got, tc.delay)
		}
	}
	if got := NextRetryDelay(1, 0); got != time.Minute {
		t.Errorf("NextRetryDelay(1, 0) = %v, want 1m default", got)
	}
	if got := NextRetryDelay(1, 2*time.Hour); got != MaxRetryDelay {
		t.Errorf("NextRetryDelay(1, 2h) = %v, want %v", got, MaxRetryDelay)
	}

	st := openTestStore(t)
	mustCreateTestCamera(t, st, "front")

	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	if _, err := st.InsertSegment(Segment{
		CameraID:      "front",
		Path:          "front/retry.mp4",
		Start:         now.Add(-time.Minute),
		Duration:      60 * time.Second,
		DurationKnown: true,
		Bytes:         2048,
		State:         segment.Open,
	}); err != nil {
		t.Fatalf("InsertSegment retry: %v", err)
	}
	// An unfinalised segment with no next_retry_at is immediately due.
	if _, err := st.InsertSegment(Segment{
		CameraID: "front",
		Path:     "front/immediate.mp4",
		Start:    now.Add(-2 * time.Minute),
		State:    segment.Unfinalised,
	}); err != nil {
		t.Fatalf("InsertSegment immediate: %v", err)
	}
	// A closed segment must never appear in ListDueRetries.
	if _, err := st.InsertSegment(Segment{
		CameraID: "front",
		Path:     "front/closed.mp4",
		Start:    now.Add(-3 * time.Minute),
		State:    segment.Closed,
	}); err != nil {
		t.Fatalf("InsertSegment closed: %v", err)
	}

	// First failure: retry_count=1, next_retry_at=now+1m, version=2, keeps duration.
	if err := st.RecordFinaliseFailure("front/retry.mp4", 2048, false, now, baseInterval); err != nil {
		t.Fatalf("RecordFinaliseFailure 1: %v", err)
	}
	seg, err := st.GetSegmentByPath("front/retry.mp4")
	if err != nil {
		t.Fatalf("GetSegmentByPath: %v", err)
	}
	if seg.State != segment.Unfinalised || seg.RetryCount != 1 || seg.Version != 2 {
		t.Fatalf("after 1st failure: state=%v retry=%d version=%d, want unfinalised, 1, 2", seg.State, seg.RetryCount, seg.Version)
	}
	if !seg.HasNextRetry || !seg.NextRetryAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("NextRetryAt = (%v, has=%v), want (%v, true)", seg.NextRetryAt, seg.HasNextRetry, now.Add(time.Minute))
	}
	if !seg.DurationKnown || seg.Duration != 60*time.Second {
		t.Errorf("DurationKnown after classified failure = (%v, %v), want (true, 60s)", seg.DurationKnown, seg.Duration)
	}

	// At now+30s only immediate.mp4 is due.
	due, err := st.ListDueRetries(now.Add(30 * time.Second))
	if err != nil {
		t.Fatalf("ListDueRetries +30s: %v", err)
	}
	if len(due) != 1 || due[0].Path != "front/immediate.mp4" {
		t.Fatalf("ListDueRetries +30s = %+v, want only front/immediate.mp4", due)
	}

	// At now+1m both immediate.mp4 and retry.mp4 are due.
	due, err = st.ListDueRetries(now.Add(time.Minute))
	if err != nil {
		t.Fatalf("ListDueRetries +1m: %v", err)
	}
	if len(due) != 2 || due[0].Path != "front/immediate.mp4" || due[1].Path != "front/retry.mp4" {
		t.Fatalf("ListDueRetries +1m = %+v, want [immediate.mp4, retry.mp4]", due)
	}

	// Second failure with notClassified=true: retry_count=2, next_retry_at=(now+1m)+2m, duration becomes unknown.
	t2 := now.Add(time.Minute)
	if err := st.RecordFinaliseFailure("front/retry.mp4", 2048, true, t2, baseInterval); err != nil {
		t.Fatalf("RecordFinaliseFailure 2: %v", err)
	}
	seg, err = st.GetSegmentByPath("front/retry.mp4")
	if err != nil {
		t.Fatalf("GetSegmentByPath after 2nd failure: %v", err)
	}
	if seg.RetryCount != 2 || seg.Version != 3 || !seg.NotClassified || seg.DurationKnown {
		t.Fatalf("after 2nd failure: retry=%d version=%d notClassified=%v durKnown=%v", seg.RetryCount, seg.Version, seg.NotClassified, seg.DurationKnown)
	}
	if !seg.NextRetryAt.Equal(t2.Add(2 * time.Minute)) {
		t.Fatalf("NextRetryAt after 2nd failure = %v, want %v", seg.NextRetryAt, t2.Add(2*time.Minute))
	}

	// Closing resets retry_count and clears next_retry_at.
	if err := st.UpdateSegment("front/retry.mp4", segment.Closed, 60*time.Second, true, 2000, false); err != nil {
		t.Fatalf("UpdateSegment close after retry: %v", err)
	}
	seg, err = st.GetSegmentByPath("front/retry.mp4")
	if err != nil {
		t.Fatalf("GetSegmentByPath after close: %v", err)
	}
	if seg.RetryCount != 0 || seg.HasNextRetry || seg.NotClassified || seg.Version != 4 {
		t.Fatalf("after close: retry=%d hasNext=%v notClassified=%v version=%d", seg.RetryCount, seg.HasNextRetry, seg.NotClassified, seg.Version)
	}

	// ListSegmentsByStates and ListAllSegments sanity check.
	unfinSegs, err := st.ListSegmentsByStates(segment.Unfinalised)
	if err != nil {
		t.Fatalf("ListSegmentsByStates(Unfinalised): %v", err)
	}
	if len(unfinSegs) != 1 || unfinSegs[0].Path != "front/immediate.mp4" {
		t.Fatalf("ListSegmentsByStates(Unfinalised) = %+v", unfinSegs)
	}
	emptySegs, err := st.ListSegmentsByStates()
	if err != nil || len(emptySegs) != 0 {
		t.Fatalf("ListSegmentsByStates() = (%+v, %v), want empty, nil", emptySegs, err)
	}
	allSegs, err := st.ListAllSegments()
	if err != nil || len(allSegs) != 3 {
		t.Fatalf("ListAllSegments() = (len %d, %v), want 3, nil", len(allSegs), err)
	}
}

func TestSegmentRetentionQueries(t *testing.T) {
	st := openTestStore(t)
	mustCreateTestCamera(t, st, "front")
	mustCreateTestCamera(t, st, "back")

	// Empty table returns 0 bytes and empty lists.
	if b, err := st.TotalSegmentBytes("", false); err != nil || b != 0 {
		t.Fatalf("TotalSegmentBytes empty global = (%d, %v), want (0, nil)", b, err)
	}
	if b, err := st.TotalSegmentBytes("front", false); err != nil || b != 0 {
		t.Fatalf("TotalSegmentBytes empty camera = (%d, %v), want (0, nil)", b, err)
	}
	if b, err := st.TotalSegmentBytes("", true); err != nil || b != 0 {
		t.Fatalf("TotalSegmentBytes empty fallback = (%d, %v), want (0, nil)", b, err)
	}
	if segs, err := st.ListOldestSegments("", false); err != nil || len(segs) != 0 {
		t.Fatalf("ListOldestSegments empty = (%+v, %v), want empty, nil", segs, err)
	}

	base := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)

	// Insert out of chronological order, mixing cameras, states (including open), and fallback flag.
	fixtures := []Segment{
		{CameraID: "front", Path: "front/3.mp4", Start: base.Add(3 * time.Minute), Bytes: 300, State: segment.Open, Fallback: false},
		{CameraID: "back", Path: "back/2.mp4", Start: base.Add(2 * time.Minute), Bytes: 200, State: segment.Closed, Fallback: true},
		{CameraID: "front", Path: "front/1b.mp4", Start: base.Add(time.Minute), Bytes: 150, State: segment.Unfinalised, Fallback: true},
		{CameraID: "front", Path: "front/1a.mp4", Start: base.Add(time.Minute), Bytes: 100, State: segment.Closed, Fallback: false},
		{CameraID: "back", Path: "back/0.mp4", Start: base.Add(500 * time.Millisecond), Bytes: 50, State: segment.Damaged, Fallback: false},
		{CameraID: "front", Path: "front/0.mp4", Start: base, Bytes: 25, State: segment.Closed, Fallback: true},
	}
	for _, seg := range fixtures {
		if _, err := st.InsertSegment(seg); err != nil {
			t.Fatalf("InsertSegment(%q): %v", seg.Path, err)
		}
	}

	// Verify TotalSegmentBytes combinations:
	// front total: 300 + 150 + 100 + 25 = 575; front fallback: 150 + 25 = 175
	// back total: 200 + 50 = 250; back fallback: 200
	// global total: 825; global fallback: 375
	byteCases := []struct {
		cameraID     string
		fallbackOnly bool
		want         int64
	}{
		{"front", false, 575},
		{"front", true, 175},
		{"back", false, 250},
		{"back", true, 200},
		{"", false, 825},
		{"", true, 375},
		{"unknown", false, 0},
	}
	for _, tc := range byteCases {
		got, err := st.TotalSegmentBytes(tc.cameraID, tc.fallbackOnly)
		if err != nil {
			t.Fatalf("TotalSegmentBytes(%q, %v): %v", tc.cameraID, tc.fallbackOnly, err)
		}
		if got != tc.want {
			t.Errorf("TotalSegmentBytes(%q, %v) = %d, want %d", tc.cameraID, tc.fallbackOnly, got, tc.want)
		}
	}

	// Verify ListOldestSegments combinations (strict start_utc ASC, id ASC, including open segments).
	listCases := []struct {
		cameraID     string
		fallbackOnly bool
		wantPaths    []string
	}{
		{
			cameraID:     "front",
			fallbackOnly: false,
			// front/1b.mp4 was inserted before front/1a.mp4 at the exact same timestamp, so id tie-break puts 1b before 1a.
			wantPaths: []string{"front/0.mp4", "front/1b.mp4", "front/1a.mp4", "front/3.mp4"},
		},
		{
			cameraID:     "front",
			fallbackOnly: true,
			wantPaths:    []string{"front/0.mp4", "front/1b.mp4"},
		},
		{
			cameraID:     "",
			fallbackOnly: false,
			wantPaths:    []string{"front/0.mp4", "back/0.mp4", "front/1b.mp4", "front/1a.mp4", "back/2.mp4", "front/3.mp4"},
		},
		{
			cameraID:     "",
			fallbackOnly: true,
			wantPaths:    []string{"front/0.mp4", "front/1b.mp4", "back/2.mp4"},
		},
	}
	for _, tc := range listCases {
		got, err := st.ListOldestSegments(tc.cameraID, tc.fallbackOnly)
		if err != nil {
			t.Fatalf("ListOldestSegments(%q, %v): %v", tc.cameraID, tc.fallbackOnly, err)
		}
		if len(got) != len(tc.wantPaths) {
			t.Fatalf("ListOldestSegments(%q, %v) len = %d, want %d (%+v)", tc.cameraID, tc.fallbackOnly, len(got), len(tc.wantPaths), got)
		}
		for i, wp := range tc.wantPaths {
			if got[i].Path != wp {
				t.Errorf("ListOldestSegments(%q, %v)[%d].Path = %q, want %q", tc.cameraID, tc.fallbackOnly, i, got[i].Path, wp)
			}
		}
	}
}

func TestSegmentLookupRangeAndTotalBytes(t *testing.T) {
	st := openTestStore(t)
	mustCreateTestCamera(t, st, "cam1")
	mustCreateTestCamera(t, st, "cam2")

	// TotalAllSegmentBytes on empty DB.
	total, err := st.TotalAllSegmentBytes()
	if err != nil || total != 0 {
		t.Fatalf("TotalAllSegmentBytes empty = (%d, %v), want (0, nil)", total, err)
	}

	// GetSegmentByID missing returns ErrNotFound.
	if _, err := st.GetSegmentByID(99999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSegmentByID missing err = %v, want ErrNotFound", err)
	}

	// ListSegmentsForRange rejects empty cameraID even when range is empty.
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	if _, err := st.ListSegmentsForRange("", base, base.Add(time.Minute), false); err == nil {
		t.Fatal("ListSegmentsForRange empty cameraID expected error, got nil")
	}
	if _, err := st.ListSegmentsForRange("", base, base, false); err == nil {
		t.Fatal("ListSegmentsForRange empty cameraID inverted range expected error, got nil")
	}

	// Insert segments covering boundary, overlap, unknown duration, open state, and backward clock jump.
	insert := func(seg Segment) int64 {
		t.Helper()
		id, err := st.InsertSegment(seg)
		if err != nil {
			t.Fatalf("InsertSegment(%q): %v", seg.Path, err)
		}
		return id
	}

	// Ends exactly at from (10:01:00) -> excluded.
	insert(Segment{
		CameraID: "cam1", Path: "cam1/ends_at_from.mp4",
		Start: base, Duration: time.Minute, DurationKnown: true, Bytes: 100, State: segment.Closed,
	})
	// Starts before from (10:00:30), duration 60s -> ends 10:01:30 > from -> included.
	idOverlap := insert(Segment{
		CameraID: "cam1", Path: "cam1/overlap_before_from.mp4",
		Start: base.Add(30 * time.Second), Duration: time.Minute, DurationKnown: true, Bytes: 200, State: segment.Closed,
	})
	// Starts exactly at from (10:01:00), duration 30s -> included.
	insert(Segment{
		CameraID: "cam1", Path: "cam1/exact_from.mp4",
		Start: base.Add(time.Minute), Duration: 30 * time.Second, DurationKnown: true, Bytes: 300, State: segment.Closed,
	})
	// Unknown duration, non-open (unfinalised), starts inside [from, to) -> included.
	insert(Segment{
		CameraID: "cam1", Path: "cam1/unknown_unfin.mp4",
		Start: base.Add(90 * time.Second), DurationKnown: false, Bytes: 400, State: segment.Unfinalised,
	})
	// Unknown duration, non-open (damaged), starts before from -> excluded.
	insert(Segment{
		CameraID: "cam1", Path: "cam1/unknown_before.mp4",
		Start: base.Add(45 * time.Second), DurationKnown: false, Bytes: 500, State: segment.Damaged,
	})
	// Open segment inside range -> excluded when includeOpen=false, included when includeOpen=true.
	insert(Segment{
		CameraID: "cam1", Path: "cam1/open_in_range.mp4",
		Start: base.Add(2 * time.Minute), Duration: time.Minute, DurationKnown: true, Bytes: 600, State: segment.Open,
	})
	// Backward clock jump: inserted AFTER later segments, starts earlier (10:01:00) with later ID -> must not be dropped, sorts after exact_from by id ASC.
	insert(Segment{
		CameraID: "cam1", Path: "cam1/clock_jump_back.mp4",
		Start: base.Add(time.Minute), Duration: 45 * time.Second, DurationKnown: true, Bytes: 700, State: segment.Closed,
	})
	// Starts exactly at to (10:03:00) -> excluded.
	insert(Segment{
		CameraID: "cam1", Path: "cam1/exact_to.mp4",
		Start: base.Add(3 * time.Minute), Duration: time.Minute, DurationKnown: true, Bytes: 800, State: segment.Closed,
	})
	// Another camera -> excluded from cam1 range, included in TotalAllSegmentBytes.
	insert(Segment{
		CameraID: "cam2", Path: "cam2/other.mp4",
		Start: base.Add(time.Minute), Duration: time.Minute, DurationKnown: true, Bytes: 900, State: segment.Closed,
	})

	// Verify GetSegmentByID returns exact row.
	gotByID, err := st.GetSegmentByID(idOverlap)
	if err != nil {
		t.Fatalf("GetSegmentByID(%d): %v", idOverlap, err)
	}
	if gotByID.ID != idOverlap || gotByID.Path != "cam1/overlap_before_from.mp4" || gotByID.Bytes != 200 {
		t.Fatalf("GetSegmentByID = %+v", gotByID)
	}

	// Verify TotalAllSegmentBytes sums all rows across cameras and states: 100+200+300+400+500+600+700+800+900 = 4500.
	total, err = st.TotalAllSegmentBytes()
	if err != nil || total != 4500 {
		t.Fatalf("TotalAllSegmentBytes = (%d, %v), want (4500, nil)", total, err)
	}

	// Query [10:01:00, 10:03:00) using non-UTC offset to check UTC normalization.
	loc := time.FixedZone("UTC-4", -4*3600)
	from := base.Add(time.Minute).In(loc)
	to := base.Add(3 * time.Minute).In(loc)

	closedOnly, err := st.ListSegmentsForRange("cam1", from, to, false)
	if err != nil {
		t.Fatalf("ListSegmentsForRange(includeOpen=false): %v", err)
	}
	wantClosed := []string{
		"cam1/overlap_before_from.mp4",
		"cam1/exact_from.mp4",
		"cam1/clock_jump_back.mp4",
		"cam1/unknown_unfin.mp4",
	}
	if len(closedOnly) != len(wantClosed) {
		t.Fatalf("closedOnly len = %d, want %d (%+v)", len(closedOnly), len(wantClosed), closedOnly)
	}
	for i, wp := range wantClosed {
		if closedOnly[i].Path != wp {
			t.Errorf("closedOnly[%d].Path = %q, want %q", i, closedOnly[i].Path, wp)
		}
	}

	withOpen, err := st.ListSegmentsForRange("cam1", from, to, true)
	if err != nil {
		t.Fatalf("ListSegmentsForRange(includeOpen=true): %v", err)
	}
	wantWithOpen := []string{
		"cam1/overlap_before_from.mp4",
		"cam1/exact_from.mp4",
		"cam1/clock_jump_back.mp4",
		"cam1/unknown_unfin.mp4",
		"cam1/open_in_range.mp4",
	}
	if len(withOpen) != len(wantWithOpen) {
		t.Fatalf("withOpen len = %d, want %d (%+v)", len(withOpen), len(wantWithOpen), withOpen)
	}
	for i, wp := range wantWithOpen {
		if withOpen[i].Path != wp {
			t.Errorf("withOpen[%d].Path = %q, want %q", i, withOpen[i].Path, wp)
		}
	}
}
