package motion

import (
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/framesource"
	"github.com/ckir/wardreel/internal/store"
)

func makeGrayFrame(w, h int, fill byte, at time.Time) framesource.Frame {
	gray := make([]byte, w*h)
	for i := range gray {
		gray[i] = fill
	}
	return framesource.Frame{
		Width:   w,
		Height:  h,
		Gray:    gray,
		Arrival: at,
	}
}

func setRect(f framesource.Frame, x0, y0, x1, y1 int, val byte) {
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			f.Gray[y*f.Width+x] = val
		}
	}
}

func TestZoneMaskIncludeExcludeAndEmpty(t *testing.T) {
	t.Run("empty zones synthesizes all", func(t *testing.T) {
		compiled, err := CompileZones(10, 10, nil)
		if err != nil {
			t.Fatalf("CompileZones(nil) error: %v", err)
		}
		if len(compiled) != 1 {
			t.Fatalf("len(compiled) = %d, want 1", len(compiled))
		}
		if compiled[0].Name != "all" {
			t.Errorf("zone name = %q, want %q", compiled[0].Name, "all")
		}
		if len(compiled[0].Pixels) != 100 {
			t.Errorf("len(Pixels) = %d, want 100", len(compiled[0].Pixels))
		}
	})

	t.Run("exclude-only zones subtract from all", func(t *testing.T) {
		zones := []store.Zone{
			{
				Name:       "ignore_right",
				PointsJSON: "[[0.5,0],[1,0],[1,1],[0.5,1]]",
				Mode:       "exclude",
			},
		}
		compiled, err := CompileZones(10, 10, zones)
		if err != nil {
			t.Fatalf("CompileZones(exclude-only) error: %v", err)
		}
		if len(compiled) != 1 || compiled[0].Name != "all" {
			t.Fatalf("unexpected compiled zones: %+v", compiled)
		}
		if len(compiled[0].Pixels) != 50 {
			t.Fatalf("len(Pixels) = %d, want 50", len(compiled[0].Pixels))
		}
		for _, pix := range compiled[0].Pixels {
			if x := pix % 10; x >= 5 {
				t.Fatalf("pixel %d (x=%d) should have been excluded", pix, x)
			}
		}
	})

	t.Run("include minus overlapping exclude with fallback point objects", func(t *testing.T) {
		zones := []store.Zone{
			{
				Name:       "left",
				PointsJSON: `[{"x":0,"y":0},{"x":0.6,"y":0},{"x":0.6,"y":1},{"x":0,"y":1}]`,
				Mode:       "include",
			},
			{
				Name:       "cutout",
				PointsJSON: "[[0.4,0],[0.8,0],[0.8,1],[0.4,1]]",
				Mode:       "exclude",
			},
		}
		compiled, err := CompileZones(10, 10, zones)
		if err != nil {
			t.Fatalf("CompileZones error: %v", err)
		}
		if len(compiled) != 1 || compiled[0].Name != "left" {
			t.Fatalf("unexpected compiled zones: %+v", compiled)
		}
		if len(compiled[0].Pixels) != 40 {
			t.Fatalf("len(Pixels) = %d, want 40", len(compiled[0].Pixels))
		}
		for _, pix := range compiled[0].Pixels {
			if x := pix % 10; x >= 4 {
				t.Fatalf("pixel %d (x=%d) should have been excluded", pix, x)
			}
		}
	})

	t.Run("diagonal triangle and concave L-shape polygons", func(t *testing.T) {
		// Diagonal triangle: pixels where (x+0.5)/10 + (y+0.5)/10 < 1.0 (avoiding exact edge ambiguity via 0.95)
		// Actually with [[0.0,0.0],[0.95,0.0],[0.0,0.95]], pixel centers are inside iff px/0.95 + py/0.95 < 1, i.e., px + py < 0.95.
		triZones := []store.Zone{
			{Name: "tri", PointsJSON: "[[0,0],[0.95,0],[0,0.95]]", Mode: "include"},
		}
		compiledTri, err := CompileZones(10, 10, triZones)
		if err != nil {
			t.Fatalf("CompileZones(tri) error: %v", err)
		}
		wantTri := make(map[int]bool)
		for y := 0; y < 10; y++ {
			py := (float64(y) + 0.5) / 10.0
			for x := 0; x < 10; x++ {
				px := (float64(x) + 0.5) / 10.0
				if px+py < 0.95 {
					wantTri[y*10+x] = true
				}
			}
		}
		if len(compiledTri[0].Pixels) != len(wantTri) {
			t.Fatalf("tri len(Pixels) = %d, want %d", len(compiledTri[0].Pixels), len(wantTri))
		}
		for _, pix := range compiledTri[0].Pixels {
			if !wantTri[pix] {
				t.Fatalf("tri unexpectedly included pixel %d", pix)
			}
		}

		// Concave L-shape: top bar x in [0,0.8), y in [0,0.4) plus left leg x in [0,0.4), y in [0.4,0.8).
		lZones := []store.Zone{
			{Name: "lshape", PointsJSON: "[[0,0],[0.8,0],[0.8,0.4],[0.4,0.4],[0.4,0.8],[0,0.8]]", Mode: "include"},
		}
		compiledL, err := CompileZones(10, 10, lZones)
		if err != nil {
			t.Fatalf("CompileZones(lshape) error: %v", err)
		}
		wantL := make(map[int]bool)
		for y := 0; y < 10; y++ {
			for x := 0; x < 10; x++ {
				if (x < 8 && y < 4) || (x < 4 && y >= 4 && y < 8) {
					wantL[y*10+x] = true
				}
			}
		}
		if len(compiledL[0].Pixels) != len(wantL) {
			t.Fatalf("lshape len(Pixels) = %d, want %d", len(compiledL[0].Pixels), len(wantL))
		}
		for _, pix := range compiledL[0].Pixels {
			if !wantL[pix] {
				t.Fatalf("lshape unexpectedly included pixel %d (x=%d,y=%d)", pix, pix%10, pix/10)
			}
		}
	})

	t.Run("invalid dimensions modes names and polygons return error", func(t *testing.T) {
		if _, err := CompileZones(0, 10, nil); err == nil {
			t.Error("expected error for width=0")
		}
		if _, err := CompileZones(10, -5, nil); err == nil {
			t.Error("expected error for height=-5")
		}
		if _, err := CompileZones(math.MaxInt, 2, nil); err == nil {
			t.Error("expected error for integer overflow dimensions")
		}
		if _, err := CompileZones(10, 10, []store.Zone{
			{Name: "bad_mode", PointsJSON: "[[0,0],[1,0],[1,1]]", Mode: "ignore"},
		}); err == nil {
			t.Error("expected error for invalid zone mode")
		}
		if _, err := CompileZones(10, 10, []store.Zone{
			{Name: "", PointsJSON: "[[0,0],[1,0],[1,1]]", Mode: "include"},
		}); err == nil {
			t.Error("expected error for empty include zone name")
		}
		if _, err := CompileZones(10, 10, []store.Zone{
			{Name: "dup", PointsJSON: "[[0,0],[0.5,0],[0.5,0.5]]", Mode: "include"},
			{Name: "dup", PointsJSON: "[[0.5,0.5],[1,0.5],[1,1]]", Mode: "include"},
		}); err == nil {
			t.Error("expected error for duplicate include zone name")
		}

		badPolys := []string{
			"",
			"null",
			"{not json",
			"[[0,0],[1,0]]",
			"[[0,0],[1,0],[1,1,2]]",
			"[[0,0],[1,0],[1,null]]",
			`[{"x":0,"y":0},{"x":1,"y":0}]`,
			`[{"x":0,"y":0},{"x":1,"y":0},{"x":1}]`,
			`[{"x":0,"y":0},{"x":1,"y":0},{"x":1,"y":null}]`,
		}
		for _, raw := range badPolys {
			if _, err := ParsePolygon(raw); err == nil {
				t.Errorf("ParsePolygon(%q) unexpectedly succeeded", raw)
			}
			if _, err := CompileZones(10, 10, []store.Zone{
				{Name: "z", PointsJSON: raw, Mode: "include"},
			}); err == nil {
				t.Errorf("CompileZones(%q) unexpectedly succeeded", raw)
			}
		}
	})
}

func TestDetectorDebounceAndStartTimestamp(t *testing.T) {
	if EventStart.String() != "start" || EventStop.String() != "stop" || EventKind(99).String() != "unknown" {
		t.Fatalf("unexpected EventKind strings: %q %q %q", EventStart.String(), EventStop.String(), EventKind(99).String())
	}

	if _, err := NewDetector(Config{
		CameraID: "cam1",
		Zones:    []store.Zone{{Name: "bad", PointsJSON: "[[0,0]]", Mode: "include"}},
	}); err == nil {
		t.Fatal("NewDetector expected error for invalid zone")
	}

	det, err := NewDetector(Config{
		CameraID: "cam1",
	})
	if err != nil {
		t.Fatalf("NewDetector: %v", err)
	}

	// Invalid frames are ignored safely.
	if evs := det.Process(framesource.Frame{Width: 0, Height: 10}); len(evs) != 0 {
		t.Fatalf("expected no events for invalid frame, got %+v", evs)
	}
	if evs := det.Process(framesource.Frame{Width: 10, Height: 10, Gray: []byte{1, 2, 3}}); len(evs) != 0 {
		t.Fatalf("expected no events for truncated frame, got %+v", evs)
	}

	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	// Static baseline frames emit no events.
	for i := 0; i < 3; i++ {
		if evs := det.Process(makeGrayFrame(10, 10, 50, t0.Add(time.Duration(i)*200*time.Millisecond))); len(evs) != 0 {
			t.Fatalf("static frame %d emitted unexpected events: %+v", i, evs)
		}
	}

	// Transient spike shorter than StartDelay (500ms) emits no events.
	spike := makeGrayFrame(10, 10, 50, t0.Add(1*time.Second))
	setRect(spike, 0, 0, 5, 1, 100) // 5% changed (diff 50 > 25)
	if evs := det.Process(spike); len(evs) != 0 {
		t.Fatalf("transient spike emitted unexpected events: %+v", evs)
	}
	if evs := det.Process(makeGrayFrame(10, 10, 50, t0.Add(1200*time.Millisecond))); len(evs) != 0 {
		t.Fatalf("post-spike quiet emitted unexpected events: %+v", evs)
	}

	// Sustained motion >= StartDelay (500ms) emits EventStart stamped with first exceeding frame.
	tFirst := t0.Add(2 * time.Second)
	f1 := makeGrayFrame(10, 10, 50, tFirst)
	setRect(f1, 0, 0, 5, 1, 100) // 5%
	if evs := det.Process(f1); len(evs) != 0 {
		t.Fatalf("first exceeding frame should not emit immediately: %+v", evs)
	}

	f2 := makeGrayFrame(10, 10, 50, tFirst.Add(300*time.Millisecond))
	setRect(f2, 0, 0, 5, 2, 110) // 10%
	if evs := det.Process(f2); len(evs) != 0 {
		t.Fatalf("frame before StartDelay should not emit: %+v", evs)
	}

	f3 := makeGrayFrame(10, 10, 50, tFirst.Add(499*time.Millisecond))
	setRect(f3, 0, 0, 6, 1, 100) // 6%
	if evs := det.Process(f3); len(evs) != 0 {
		t.Fatalf("frame at 499ms should not emit: %+v", evs)
	}

	f4 := makeGrayFrame(10, 10, 50, tFirst.Add(500*time.Millisecond))
	setRect(f4, 0, 0, 6, 1, 100) // 6%
	evs := det.Process(f4)
	if len(evs) != 1 {
		t.Fatalf("expected 1 EventStart at StartDelay, got %+v", evs)
	}
	if evs[0].Kind != EventStart || evs[0].CameraID != "cam1" || evs[0].ZoneName != "all" {
		t.Errorf("unexpected EventStart fields: %+v", evs[0])
	}
	if !evs[0].Time.Equal(tFirst) {
		t.Errorf("EventStart.Time = %v, want first exceeding frame time %v", evs[0].Time, tFirst)
	}
	if evs[0].PeakScore != 10.0 {
		t.Errorf("EventStart.PeakScore = %v, want 10.0", evs[0].PeakScore)
	}

	// Brief quiet shorter than StopQuiet (5s) keeps event active.
	tBriefQuiet := tFirst.Add(1 * time.Second)
	if evs := det.Process(makeGrayFrame(10, 10, 50, tBriefQuiet)); len(evs) != 0 {
		t.Fatalf("brief quiet start emitted unexpected events: %+v", evs)
	}
	if evs := det.Process(makeGrayFrame(10, 10, 50, tBriefQuiet.Add(4*time.Second))); len(evs) != 0 {
		t.Fatalf("4s quiet (< 5s) emitted unexpected events: %+v", evs)
	}
	if got := det.ActiveZones(); !slices.Equal(got, []string{"all"}) {
		t.Fatalf("ActiveZones() = %v, want [all]", got)
	}

	// Resumed motion raises PeakScore and resets quiet timer.
	fResume := makeGrayFrame(10, 10, 50, tBriefQuiet.Add(4200*time.Millisecond))
	setRect(fResume, 0, 5, 10, 7, 110) // 20%
	if evs := det.Process(fResume); len(evs) != 0 {
		t.Fatalf("resumed motion emitted unexpected events: %+v", evs)
	}

	// Sustained quiet >= StopQuiet (5s) emits EventStop with highest PeakScore.
	tQuiet := tBriefQuiet.Add(5 * time.Second)
	if evs := det.Process(makeGrayFrame(10, 10, 50, tQuiet)); len(evs) != 0 {
		t.Fatalf("initial quiet frame emitted unexpected events: %+v", evs)
	}
	if evs := det.Process(makeGrayFrame(10, 10, 50, tQuiet.Add(4999*time.Millisecond))); len(evs) != 0 {
		t.Fatalf("4999ms quiet emitted unexpected events: %+v", evs)
	}

	tStop := tQuiet.Add(5 * time.Second)
	stopEvs := det.Process(makeGrayFrame(10, 10, 50, tStop))
	if len(stopEvs) != 1 {
		t.Fatalf("expected 1 EventStop at StopQuiet, got %+v", stopEvs)
	}
	if stopEvs[0].Kind != EventStop || stopEvs[0].CameraID != "cam1" || stopEvs[0].ZoneName != "all" {
		t.Errorf("unexpected EventStop fields: %+v", stopEvs[0])
	}
	if !stopEvs[0].Time.Equal(tStop) {
		t.Errorf("EventStop.Time = %v, want %v", stopEvs[0].Time, tStop)
	}
	if stopEvs[0].PeakScore < 20.0 {
		t.Errorf("EventStop.PeakScore = %v, want >= 20.0", stopEvs[0].PeakScore)
	}
	if got := det.ActiveZones(); len(got) != 0 {
		t.Errorf("ActiveZones() after stop = %v, want empty", got)
	}
}

func TestDetectorGlobalChangeReset(t *testing.T) {
	det, err := NewDetector(Config{
		CameraID: "cam_global",
		Zones: []store.Zone{
			{
				Name:       "roi",
				PointsJSON: "[[0,0],[0.5,0],[0.5,0.5],[0,0.5]]",
				Mode:       "include",
			},
		},
		StartDelay:         200 * time.Millisecond,
		GlobalResetPercent: 80.0,
	})
	if err != nil {
		t.Fatalf("NewDetector: %v", err)
	}

	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if evs := det.Process(makeGrayFrame(10, 10, 20, t0)); len(evs) != 0 {
		t.Fatalf("baseline emitted events: %+v", evs)
	}

	// Start a pending trigger inside roi before global reset to verify pending clears.
	prePending := makeGrayFrame(10, 10, 20, t0.Add(100*time.Millisecond))
	setRect(prePending, 0, 0, 2, 2, 180)
	if evs := det.Process(prePending); len(evs) != 0 {
		t.Fatalf("pending frame emitted events: %+v", evs)
	}

	// >80% of whole frame changes at once -> resets background, emits nothing.
	flash := makeGrayFrame(10, 10, 20, t0.Add(200*time.Millisecond))
	setRect(flash, 0, 0, 10, 9, 200) // 90% changed
	if evs := det.Process(flash); len(evs) != 0 {
		t.Fatalf("global change reset should emit nil, got %+v", evs)
	}

	// Subsequent frames matching the new brightness stay quiet.
	for i := 1; i <= 4; i++ {
		f := makeGrayFrame(10, 10, 20, t0.Add(time.Duration(200+i*150)*time.Millisecond))
		setRect(f, 0, 0, 10, 9, 200)
		if evs := det.Process(f); len(evs) != 0 {
			t.Fatalf("post-reset steady frame %d emitted events: %+v", i, evs)
		}
		if lvl := det.LastLevels()["roi"]; lvl != 0 {
			t.Fatalf("post-reset LastLevels[roi] = %v, want 0", lvl)
		}
	}

	// Verify pendingSince was cleared by global reset using a fresh detector:
	// prePending at t0+100ms, flash at t0+200ms, then local roi motion at t0+350ms,
	// t0+500ms (<200ms after t0+350ms), and t0+550ms (>=200ms after t0+350ms).
	det2, err := NewDetector(Config{
		CameraID: "cam_global_pending",
		Zones: []store.Zone{
			{
				Name:       "roi",
				PointsJSON: "[[0,0],[0.5,0],[0.5,0.5],[0,0.5]]",
				Mode:       "include",
			},
		},
		StartDelay:         200 * time.Millisecond,
		GlobalResetPercent: 80.0,
	})
	if err != nil {
		t.Fatalf("NewDetector(det2): %v", err)
	}
	det2.Process(makeGrayFrame(10, 10, 20, t0))
	pre2 := makeGrayFrame(10, 10, 20, t0.Add(100*time.Millisecond))
	setRect(pre2, 0, 0, 2, 2, 180)
	if evs := det2.Process(pre2); len(evs) != 0 {
		t.Fatalf("pre2 emitted events: %+v", evs)
	}
	flash2 := makeGrayFrame(10, 10, 20, t0.Add(200*time.Millisecond))
	setRect(flash2, 0, 0, 10, 9, 200) // 90% global reset
	if evs := det2.Process(flash2); len(evs) != 0 {
		t.Fatalf("flash2 emitted events: %+v", evs)
	}

	// Local roi motion relative to new background (200 -> 50 inside 2x2 of roi).
	// If pendingSince had NOT been cleared, t0+350ms would be 250ms >= StartDelay.
	tPost1 := t0.Add(350 * time.Millisecond)
	post1 := makeGrayFrame(10, 10, 20, tPost1)
	setRect(post1, 0, 0, 10, 9, 200)
	setRect(post1, 0, 0, 2, 2, 50)
	if evs := det2.Process(post1); len(evs) != 0 {
		t.Fatalf("post1 at 150ms after flash should not emit (pending must reset on flash), got %+v", evs)
	}

	post2 := makeGrayFrame(10, 10, 20, t0.Add(500*time.Millisecond))
	setRect(post2, 0, 0, 10, 9, 200)
	setRect(post2, 0, 0, 2, 2, 50)
	if evs := det2.Process(post2); len(evs) != 0 {
		t.Fatalf("post2 at 150ms into new pending window should not emit, got %+v", evs)
	}

	post3 := makeGrayFrame(10, 10, 20, t0.Add(550*time.Millisecond))
	setRect(post3, 0, 0, 10, 9, 200)
	setRect(post3, 0, 0, 2, 2, 50)
	evs := det2.Process(post3)
	if len(evs) != 1 || evs[0].Kind != EventStart || !evs[0].Time.Equal(tPost1) {
		t.Fatalf("expected EventStart stamped %v after full new StartDelay, got %+v", tPost1, evs)
	}
}

func TestDetectorKeyframeOnlyImmediateStart(t *testing.T) {
	det, err := NewDetector(Config{
		CameraID:     "cam_kf",
		KeyframeOnly: true,
		StartDelay:   10 * time.Second, // ignored in keyframe-only mode
		StopQuiet:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewDetector: %v", err)
	}

	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if evs := det.Process(makeGrayFrame(10, 10, 40, t0)); len(evs) != 0 {
		t.Fatalf("baseline emitted events: %+v", evs)
	}

	t1 := t0.Add(1 * time.Second)
	f1 := makeGrayFrame(10, 10, 40, t1)
	setRect(f1, 0, 0, 3, 2, 210) // 6%
	evs := det.Process(f1)
	if len(evs) != 1 || evs[0].Kind != EventStart {
		t.Fatalf("expected immediate EventStart, got %+v", evs)
	}
	if !evs[0].Time.Equal(t1) {
		t.Errorf("EventStart.Time = %v, want %v", evs[0].Time, t1)
	}

	tQuiet := t1.Add(1 * time.Second)
	if evs := det.Process(makeGrayFrame(10, 10, 40, tQuiet)); len(evs) != 0 {
		t.Fatalf("initial quiet emitted events: %+v", evs)
	}

	tStop := tQuiet.Add(5 * time.Second)
	stopEvs := det.Process(makeGrayFrame(10, 10, 40, tStop))
	if len(stopEvs) != 1 || stopEvs[0].Kind != EventStop || !stopEvs[0].Time.Equal(tStop) {
		t.Fatalf("expected EventStop at %v, got %+v", tStop, stopEvs)
	}
}

func TestDetectorMultiZone(t *testing.T) {
	det, err := NewDetector(Config{
		CameraID: "cam_multi",
		Zones: []store.Zone{
			{Name: "right", PointsJSON: "[[0.6,0],[1,0],[1,1],[0.6,1]]", Mode: "include"},
			{Name: "left", PointsJSON: "[[0,0],[0.4,0],[0.4,1],[0,1]]", Mode: "include"},
		},
		ZonePercent: 5.0,
		StartDelay:  200 * time.Millisecond,
		StopQuiet:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewDetector: %v", err)
	}

	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if evs := det.Process(makeGrayFrame(10, 10, 30, t0)); len(evs) != 0 {
		t.Fatalf("baseline emitted events: %+v", evs)
	}

	// Trigger motion only in "left" (x in [0..3], 40 pixels total).
	tLeft := t0.Add(500 * time.Millisecond)
	l1 := makeGrayFrame(10, 10, 30, tLeft)
	setRect(l1, 0, 0, 2, 5, 200) // 10 pixels = 25% of "left"
	if evs := det.Process(l1); len(evs) != 0 {
		t.Fatalf("first left frame should not emit: %+v", evs)
	}

	l2 := makeGrayFrame(10, 10, 30, tLeft.Add(200*time.Millisecond))
	setRect(l2, 0, 0, 2, 5, 200)
	evs := det.Process(l2)
	if len(evs) != 1 || evs[0].Kind != EventStart || evs[0].ZoneName != "left" || !evs[0].Time.Equal(tLeft) {
		t.Fatalf("expected EventStart for left at %v, got %+v", tLeft, evs)
	}
	if got := det.ActiveZones(); !slices.Equal(got, []string{"left"}) {
		t.Fatalf("ActiveZones() = %v, want [left]", got)
	}

	// Trigger overlapping motion in "right" (x in [6..9]).
	tRight := tLeft.Add(400 * time.Millisecond)
	r1 := makeGrayFrame(10, 10, 30, tRight)
	setRect(r1, 0, 0, 2, 5, 200)
	setRect(r1, 6, 0, 8, 5, 200)
	if evs := det.Process(r1); len(evs) != 0 {
		t.Fatalf("first right frame should not emit: %+v", evs)
	}

	r2 := makeGrayFrame(10, 10, 30, tRight.Add(200*time.Millisecond))
	setRect(r2, 0, 0, 2, 5, 200)
	setRect(r2, 6, 0, 8, 5, 200)
	evs = det.Process(r2)
	if len(evs) != 1 || evs[0].Kind != EventStart || evs[0].ZoneName != "right" || !evs[0].Time.Equal(tRight) {
		t.Fatalf("expected EventStart for right at %v, got %+v", tRight, evs)
	}

	if got := det.ActiveZones(); !slices.Equal(got, []string{"left", "right"}) {
		t.Fatalf("ActiveZones() = %v, want [left right]", got)
	}
	levels := det.LastLevels()
	if levels["left"] <= 0 || levels["right"] <= 0 {
		t.Errorf("expected positive LastLevels for both zones, got %+v", levels)
	}
	// Mutating returned LastLevels map must not affect internal state.
	levels["left"] = -999
	if det.LastLevels()["left"] <= 0 {
		t.Error("LastLevels returned non-defensive copy")
	}

	// Flush closes both active zones cleanly.
	tFlush := tRight.Add(1 * time.Second)
	flushed := det.Flush(tFlush)
	if len(flushed) != 2 {
		t.Fatalf("expected 2 flushed EventStop events, got %+v", flushed)
	}
	for _, ev := range flushed {
		if ev.Kind != EventStop || !ev.Time.Equal(tFlush) || ev.CameraID != "cam_multi" {
			t.Errorf("unexpected flushed event: %+v", ev)
		}
	}
	if got := det.ActiveZones(); len(got) != 0 {
		t.Errorf("ActiveZones() after Flush = %v, want empty", got)
	}
	flushedLevels := det.LastLevels()
	if flushedLevels["left"] != 0 || flushedLevels["right"] != 0 {
		t.Errorf("LastLevels() after Flush = %+v, want 0 for all zones", flushedLevels)
	}
	if again := det.Flush(tFlush.Add(time.Second)); len(again) != 0 {
		t.Errorf("second Flush = %+v, want nil", again)
	}

	// After Flush, the next frame re-initializes the background cleanly instead
	// of diffing against the stale pre-outage background.
	tPostFlush := tFlush.Add(2 * time.Second)
	shifted := makeGrayFrame(10, 10, 50, tPostFlush)
	setRect(shifted, 0, 0, 5, 10, 180) // covers "left" completely, would trigger if stale bg=50 remained
	if evs := det.Process(shifted); len(evs) != 0 {
		t.Fatalf("first frame after Flush emitted unexpected events against stale bg: %+v", evs)
	}
	if lvls := det.LastLevels(); lvls["left"] != 0 || lvls["right"] != 0 {
		t.Errorf("LastLevels after post-Flush baseline frame = %+v, want 0", lvls)
	}
	// Repeating the same shifted scene stays quiet (confirming new bg was initialized).
	shifted2 := makeGrayFrame(10, 10, 50, tPostFlush.Add(100*time.Millisecond))
	setRect(shifted2, 0, 0, 5, 10, 180)
	if evs := det.Process(shifted2); len(evs) != 0 {
		t.Fatalf("second steady shifted frame emitted unexpected events: %+v", evs)
	}
}

func TestDetectorDimensionChangeAndEmptyIncludeZone(t *testing.T) {
	det, err := NewDetector(Config{
		CameraID: "cam_dim",
		Zones: []store.Zone{
			{Name: "covered", PointsJSON: "[[0,0],[0.5,0],[0.5,1],[0,1]]", Mode: "include"},
			{Name: "mask", PointsJSON: "[[0,0],[0.5,0],[0.5,1],[0,1]]", Mode: "exclude"},
			{Name: "open", PointsJSON: "[[0.5,0],[1,0],[1,1],[0.5,1]]", Mode: "include"},
		},
		KeyframeOnly: true,
	})
	if err != nil {
		t.Fatalf("NewDetector: %v", err)
	}

	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	if evs := det.Process(makeGrayFrame(10, 10, 20, t0)); len(evs) != 0 {
		t.Fatalf("baseline emitted events: %+v", evs)
	}

	// Activate "open"; "covered" has 0 pixels so score stays 0.
	f1 := makeGrayFrame(10, 10, 20, t0.Add(time.Second))
	setRect(f1, 6, 0, 8, 5, 180)
	evs := det.Process(f1)
	if len(evs) != 1 || evs[0].Kind != EventStart || evs[0].ZoneName != "open" {
		t.Fatalf("expected EventStart for open, got %+v", evs)
	}
	if lvl := det.LastLevels()["covered"]; lvl != 0 {
		t.Errorf("covered LastLevels = %v, want 0", lvl)
	}

	// Dimension change flushes active zone and re-initializes baseline for new dimensions.
	tResize := t0.Add(2 * time.Second)
	resizeEvs := det.Process(makeGrayFrame(20, 20, 100, tResize))
	if len(resizeEvs) != 1 || resizeEvs[0].Kind != EventStop || resizeEvs[0].ZoneName != "open" || !resizeEvs[0].Time.Equal(tResize) {
		t.Fatalf("expected flushed EventStop on dimension change, got %+v", resizeEvs)
	}
	if got := det.ActiveZones(); len(got) != 0 {
		t.Errorf("ActiveZones after resize = %v, want empty", got)
	}
	// Next steady frame at new dimensions emits nothing.
	if evs := det.Process(makeGrayFrame(20, 20, 100, tResize.Add(time.Second))); len(evs) != 0 {
		t.Fatalf("steady frame after resize emitted events: %+v", evs)
	}
}

func TestDetectorConfigNaNInfAndBoundaries(t *testing.T) {
	// Duplicate and empty include zone names fail fast in NewDetector.
	if _, err := NewDetector(Config{
		CameraID: "cam_dup",
		Zones: []store.Zone{
			{Name: "a", PointsJSON: "[[0,0],[0.5,0],[0.5,0.5]]", Mode: "include"},
			{Name: "a", PointsJSON: "[[0.5,0.5],[1,0.5],[1,1]]", Mode: "include"},
		},
	}); err == nil {
		t.Fatal("NewDetector expected error for duplicate include zone name")
	}
	if _, err := NewDetector(Config{
		CameraID: "cam_empty_name",
		Zones: []store.Zone{
			{Name: " ", PointsJSON: "[[0,0],[0.5,0],[0.5,0.5]]", Mode: "include"},
		},
	}); err == nil {
		t.Fatal("NewDetector expected error for empty include zone name")
	}

	// NaN and Inf float fields fall back to sane defaults instead of disabling detection.
	detNaN, err := NewDetector(Config{
		CameraID:           "cam_nan",
		PixelThreshold:     25,
		ZonePercent:        math.NaN(),
		BGWeight:           math.NaN(),
		GlobalResetPercent: math.Inf(1),
		KeyframeOnly:       true,
	})
	if err != nil {
		t.Fatalf("NewDetector(NaN/Inf): %v", err)
	}
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	detNaN.Process(makeGrayFrame(10, 10, 50, t0))

	// Exact PixelThreshold boundary (diff == 25) must NOT trigger; diff == 26 MUST trigger.
	exactThresh := makeGrayFrame(10, 10, 50, t0.Add(100*time.Millisecond))
	setRect(exactThresh, 0, 0, 10, 2, 75) // 20% at diff == 25
	if evs := detNaN.Process(exactThresh); len(evs) != 0 {
		t.Fatalf("diff == PixelThreshold should not trigger, got %+v", evs)
	}
	overThresh := makeGrayFrame(10, 10, 50, t0.Add(200*time.Millisecond))
	setRect(overThresh, 0, 2, 10, 4, 76) // fresh region still at bg=50 -> diff == 26 > 25
	if evs := detNaN.Process(overThresh); len(evs) != 1 || evs[0].Kind != EventStart {
		t.Fatalf("diff == PixelThreshold+1 should trigger EventStart, got %+v", evs)
	}

	// GlobalResetPercent boundary: exact 80.0% does NOT reset (emits EventStart); 81.0% (>80.0%) resets.
	detBound, err := NewDetector(Config{
		CameraID:           "cam_bound",
		PixelThreshold:     25,
		ZonePercent:        1.0,
		BGWeight:           math.Inf(-1),
		GlobalResetPercent: 80.0,
		KeyframeOnly:       true,
	})
	if err != nil {
		t.Fatalf("NewDetector(boundary): %v", err)
	}
	detBound.Process(makeGrayFrame(10, 10, 30, t0))
	exactGlobal := makeGrayFrame(10, 10, 30, t0.Add(100*time.Millisecond))
	setRect(exactGlobal, 0, 0, 10, 8, 120) // 80/100 = 80.0%, NOT > 80.0
	if evs := detBound.Process(exactGlobal); len(evs) != 1 || evs[0].Kind != EventStart {
		t.Fatalf("exact 80.0%% should not trigger global reset, got %+v", evs)
	}
	detBound.Flush(t0.Add(200 * time.Millisecond))

	detOver, err := NewDetector(Config{
		CameraID:           "cam_over",
		PixelThreshold:     25,
		ZonePercent:        1.0,
		GlobalResetPercent: 80.0,
		KeyframeOnly:       true,
	})
	if err != nil {
		t.Fatalf("NewDetector(over): %v", err)
	}
	detOver.Process(makeGrayFrame(10, 10, 30, t0))
	overGlobal := makeGrayFrame(10, 10, 30, t0.Add(100*time.Millisecond))
	setRect(overGlobal, 0, 0, 10, 8, 120)
	overGlobal.Gray[80] = 120 // 81/100 = 81.0% > 80.0
	if evs := detOver.Process(overGlobal); len(evs) != 0 {
		t.Fatalf("81.0%% (>80.0%%) should trigger global reset with no events, got %+v", evs)
	}
}

func TestDetectorConcurrentRace(t *testing.T) {
	det, err := NewDetector(Config{
		CameraID: "cam_race",
		Zones: []store.Zone{
			{Name: "z1", PointsJSON: "[[0,0],[0.5,0],[0.5,1],[0,1]]", Mode: "include"},
			{Name: "z2", PointsJSON: "[[0.5,0],[1,0],[1,1],[0.5,1]]", Mode: "include"},
		},
		StartDelay: 50 * time.Millisecond,
		StopQuiet:  100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewDetector: %v", err)
	}

	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				ts := t0.Add(time.Duration(i*30) * time.Millisecond)
				f := makeGrayFrame(16, 16, 40, ts)
				if (i+id)%3 == 0 {
					setRect(f, 0, 0, 6, 8, 180)
				}
				det.Process(f)
				_ = det.ActiveZones()
				_ = det.LastLevels()
				if i%15 == 0 {
					det.Flush(ts)
				}
			}
		}(g)
	}
	wg.Wait()
}
