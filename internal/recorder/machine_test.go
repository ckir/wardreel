package recorder

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/segment"
)

var testEpoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func testParams(t *testing.T) media.Params {
	t.Helper()
	sps, err := hex.DecodeString("6764000bacb202833f3e022000000300200000030281e28549")
	if err != nil {
		t.Fatal(err)
	}
	pps, err := hex.DecodeString("68ebc3cb22c0")
	if err != nil {
		t.Fatal(err)
	}
	return media.Params{Codec: media.H264, SPS: sps, PPS: pps}
}

// pushGOPUnits pushes a 2-second GOP (10 frames at 5 fps) starting at startSec
// into buf and returns the pushed units.
func pushGOPUnits(buf *ringbuf.Buffer, p media.Params, startSec int) []media.Unit {
	const frames = 10
	const stepTicks = media.ClockRate / 5
	const stepDur = 200 * time.Millisecond

	startArrival := time.Duration(startSec) * time.Second
	startDTS := int64(startSec) * media.ClockRate

	units := make([]media.Unit, frames)
	for i := range frames {
		nalu := []byte{0x41, 0x9a, 0x00}
		if i == 0 {
			nalu = []byte{0x65, 0x88, 0x80}
		}
		u := media.Unit{
			Arrival:  startArrival + time.Duration(i)*stepDur,
			PTS:      startDTS + int64(i)*stepTicks,
			DTS:      startDTS + int64(i)*stepTicks,
			NALUs:    [][]byte{nalu},
			Keyframe: i == 0,
		}
		units[i] = u
		buf.Push(u)
	}
	return units
}

func makeGOP(p media.Params, startSec int) ringbuf.GOP {
	const frames = 10
	const stepTicks = media.ClockRate / 5
	const stepDur = 200 * time.Millisecond

	startArrival := time.Duration(startSec) * time.Second
	startDTS := int64(startSec) * media.ClockRate

	units := make([]media.Unit, frames)
	for i := range frames {
		nalu := []byte{0x41, 0x9a, 0x00}
		if i == 0 {
			nalu = []byte{0x65, 0x88, 0x80}
		}
		units[i] = media.Unit{
			Arrival:  startArrival + time.Duration(i)*stepDur,
			PTS:      startDTS + int64(i)*stepTicks,
			DTS:      startDTS + int64(i)*stepTicks,
			NALUs:    [][]byte{nalu},
			Keyframe: i == 0,
		}
	}
	return ringbuf.GOP{
		Params:  p,
		Units:   units,
		NextDTS: int64(startSec+2) * media.ClockRate,
		HasNext: true,
	}
}

func newTestWriter(t *testing.T) (*segment.Writer, *[]segment.Info) {
	t.Helper()
	var infos []segment.Info
	w := &segment.Writer{
		Dir:     t.TempDir(),
		Camera:  "cam1",
		MaxLen:  10 * time.Minute,
		Wall:    func(arrival time.Duration) time.Time { return testEpoch.Add(arrival) },
		OnClose: func(info segment.Info) { infos = append(infos, info) },
	}
	return w, &infos
}

// closedSegmentGOPStarts extracts the arrival start time of every GOP written to info.
func closedSegmentGOPStarts(t *testing.T, info segment.Info) []time.Duration {
	t.Helper()
	if info.Damaged {
		t.Fatalf("segment %s reported damaged: %v", info.Path, info.Err)
	}
	if info.Record == nil || len(info.Record.Tracks) == 0 {
		t.Fatalf("segment %s missing track record", info.Path)
	}
	firstArrival := info.Start.Sub(testEpoch)
	var starts []time.Duration
	for _, run := range info.Record.Tracks[0].Runs {
		offset := time.Duration(run.BaseTime/media.ClockRate)*time.Second +
			time.Duration(run.BaseTime%media.ClockRate)*time.Second/media.ClockRate
		starts = append(starts, firstArrival+offset)
	}
	return starts
}

func TestRecorderConfigValidation(t *testing.T) {
	w, _ := newTestWriter(t)

	if _, err := NewMachine(Config{}); err == nil {
		t.Fatal("expected error for nil Writer")
	}
	if _, err := NewMachine(Config{Mode: "bogus", Writer: w}); err == nil {
		t.Fatal("expected error for unrecognized Mode")
	}
	if _, err := NewMachine(Config{FallbackMode: "bogus", Writer: w}); err == nil {
		t.Fatal("expected error for unrecognized FallbackMode")
	}

	m, err := NewMachine(Config{Writer: w})
	if err != nil {
		t.Fatalf("NewMachine with defaults failed: %v", err)
	}
	st := m.Status()
	if st.Mode != ModeContinuous || st.FallbackMode != FallbackContinuous || st.RecordingState != StateRecording {
		t.Fatalf("unexpected default status: %+v", st)
	}
}

func TestRecorderMotionReachBackAndOverlap(t *testing.T) {
	p := testParams(t)
	w, infos := newTestWriter(t)
	m, err := NewMachine(Config{
		Mode:        ModeMotion,
		PreTrigger:  5 * time.Second,
		PostTrigger: 10 * time.Second,
		LagBound:    2 * time.Second,
		Writer:      w,
	})
	if err != nil {
		t.Fatalf("NewMachine failed: %v", err)
	}
	if st := m.Status(); st.RecordingState != StateIdle || !st.MotionAvailable {
		t.Fatalf("initial status = %+v, want idle with motion available", st)
	}
	if !m.IsRecordingNormally() {
		t.Fatal("IsRecordingNormally should be true in motion mode when motion is available")
	}

	buf := ringbuf.New(60*time.Second, 10<<20)
	buf.SetParams(p)

	// Stream GOPs 0s, 2s, 4s, 6s, 8s, 10s (so 0s..8s are closed in buf when 10s arrives).
	sub, cancel := buf.Subscribe(32)
	defer cancel()
	for sec := 0; sec <= 10; sec += 2 {
		pushGOPUnits(buf, p, sec)
	}
	// Drain closed GOPs 0..8s; before motion starts, OnGOP writes nothing.
	for i := 0; i < 5; i++ {
		g := <-sub
		if err := m.OnGOP(g); err != nil {
			t.Fatalf("OnGOP(%s) before motion: %v", g.Start(), err)
		}
	}
	if len(*infos) != 0 {
		t.Fatalf("expected 0 closed segments before motion, got %d", len(*infos))
	}
	if _, open := w.OpenPath(); open {
		t.Fatal("expected no open segment before motion")
	}

	// Trigger zoneA at 10s: target = 10s - 5s - 2s = 3s -> reach-back starts at keyframe 2s (writes 2s, 4s, 6s, 8s).
	if err := m.OnMotionStart("zoneA", 10*time.Second, buf); err != nil {
		t.Fatalf("OnMotionStart(zoneA): %v", err)
	}
	if st := m.Status(); st.RecordingState != StateRecording || !slices.Equal(st.ActiveZones, []string{"zoneA"}) {
		t.Fatalf("status after zoneA start = %+v", st)
	}

	// Push 12s and 14s into buf so 10s and 12s close, and feed 10s and 12s via OnGOP.
	pushGOPUnits(buf, p, 12)
	g10 := <-sub
	if err := m.OnGOP(g10); err != nil {
		t.Fatalf("OnGOP(10s): %v", err)
	}
	pushGOPUnits(buf, p, 14)
	g12 := <-sub
	if err := m.OnGOP(g12); err != nil {
		t.Fatalf("OnGOP(12s): %v", err)
	}

	// Overlapping zoneB starts at 12s; zoneA stops at 13s -> recording must continue!
	if err := m.OnMotionStart("zoneB", 12*time.Second, buf); err != nil {
		t.Fatalf("OnMotionStart(zoneB): %v", err)
	}
	if st := m.Status(); !slices.Equal(st.ActiveZones, []string{"zoneA", "zoneB"}) {
		t.Fatalf("ActiveZones = %v, want [zoneA zoneB]", st.ActiveZones)
	}
	m.OnMotionStop("zoneA", 13*time.Second)
	if st := m.Status(); st.RecordingState != StateRecording || !slices.Equal(st.ActiveZones, []string{"zoneB"}) {
		t.Fatalf("status after zoneA stop = %+v", st)
	}

	// Stop zoneB at 15s -> post-trigger runs to 25s.
	m.OnMotionStop("zoneB", 15*time.Second)
	if st := m.Status(); st.RecordingState != StateRecording || len(st.ActiveZones) != 0 {
		t.Fatalf("status during post-trigger = %+v", st)
	}

	// Push GOPs up to 28s so 14s..26s close in buf.
	for sec := 16; sec <= 28; sec += 2 {
		pushGOPUnits(buf, p, sec)
	}
	// Feed 14s, 16s, 18s, 20s, 22s, 24s -> all < 25s, all written to the same open segment.
	for sec := 14; sec <= 24; sec += 2 {
		g := <-sub
		if err := m.OnGOP(g); err != nil {
			t.Fatalf("OnGOP(%ds): %v", sec, err)
		}
	}
	if len(*infos) != 0 {
		t.Fatalf("segment closed too early during post-trigger: %d infos", len(*infos))
	}

	// Feed 26s (>= 25s): segment closes cleanly at the GOP boundary without writing 26s.
	g26 := <-sub
	if err := m.OnGOP(g26); err != nil {
		t.Fatalf("OnGOP(26s): %v", err)
	}
	if len(*infos) != 1 {
		t.Fatalf("closed segments = %d, want 1", len(*infos))
	}
	if st := m.Status(); st.RecordingState != StateIdle {
		t.Fatalf("status after post-trigger expiry = %+v, want idle", st)
	}

	wantFirst := []time.Duration{
		2 * time.Second, 4 * time.Second, 6 * time.Second, 8 * time.Second,
		10 * time.Second, 12 * time.Second, 14 * time.Second, 16 * time.Second,
		18 * time.Second, 20 * time.Second, 22 * time.Second, 24 * time.Second,
	}
	gotFirst := closedSegmentGOPStarts(t, (*infos)[0])
	if !slices.Equal(gotFirst, wantFirst) {
		t.Fatalf("first segment GOP starts = %v, want %v", gotFirst, wantFirst)
	}

	// Second motion event at 28s: target = 28s - 5s - 2s = 21s.
	// buf.Since(21s) returns 20s, 22s, 24s, 26s. 20s..24s were already written and MUST NOT be duplicated.
	if err := m.OnMotionStart("zoneA", 28*time.Second, buf); err != nil {
		t.Fatalf("second OnMotionStart: %v", err)
	}
	pushGOPUnits(buf, p, 30)
	g28 := <-sub
	if err := m.OnGOP(g28); err != nil {
		t.Fatalf("OnGOP(28s): %v", err)
	}
	m.OnMotionStop("zoneA", 28*time.Second) // post-trigger to 38s
	for sec := 32; sec <= 40; sec += 2 {
		pushGOPUnits(buf, p, sec)
	}
	for sec := 30; sec <= 36; sec += 2 {
		if err := m.OnGOP(<-sub); err != nil {
			t.Fatalf("OnGOP(%ds): %v", sec, err)
		}
	}
	if err := m.OnGOP(<-sub); err != nil { // 38s >= 38s closes segment
		t.Fatalf("OnGOP(38s): %v", err)
	}
	if len(*infos) != 2 {
		t.Fatalf("closed segments = %d, want 2", len(*infos))
	}
	wantSecond := []time.Duration{
		26 * time.Second, 28 * time.Second, 30 * time.Second,
		32 * time.Second, 34 * time.Second, 36 * time.Second,
	}
	gotSecond := closedSegmentGOPStarts(t, (*infos)[1])
	if !slices.Equal(gotSecond, wantSecond) {
		t.Fatalf("second segment GOP starts = %v, want %v", gotSecond, wantSecond)
	}
}

func TestRecorderContinuousMode(t *testing.T) {
	p := testParams(t)
	w, infos := newTestWriter(t)
	m, err := NewMachine(Config{
		Mode:   ModeContinuous,
		Writer: w,
	})
	if err != nil {
		t.Fatalf("NewMachine failed: %v", err)
	}
	if !m.IsRecordingNormally() {
		t.Fatal("IsRecordingNormally should be true in continuous mode")
	}

	buf := ringbuf.New(20*time.Second, 10<<20)
	buf.SetParams(p)
	for sec := 0; sec <= 6; sec += 2 {
		pushGOPUnits(buf, p, sec)
	}

	if err := m.OnGOP(makeGOP(p, 0)); err != nil {
		t.Fatalf("OnGOP(0): %v", err)
	}
	if err := m.OnGOP(makeGOP(p, 2)); err != nil {
		t.Fatalf("OnGOP(2): %v", err)
	}
	// Motion start/stop in continuous mode must not duplicate GOPs or split the segment.
	if err := m.OnMotionStart("zoneA", 4*time.Second, buf); err != nil {
		t.Fatalf("OnMotionStart in continuous mode: %v", err)
	}
	m.OnMotionStop("zoneA", 5*time.Second)
	if len(m.Status().ActiveZones) != 0 {
		t.Fatalf("unexpected active zones in continuous mode: %v", m.Status().ActiveZones)
	}
	if err := m.OnGOP(makeGOP(p, 4)); err != nil {
		t.Fatalf("OnGOP(4): %v", err)
	}
	openPath, ok := w.OpenPath()
	if !ok || !m.IsOpenSegment(openPath) {
		t.Fatalf("expected open segment to match IsOpenSegment(%q)", openPath)
	}

	// Storage pause closes the open segment and pauses writes.
	if err := m.SetStoragePaused(true); err != nil {
		t.Fatalf("SetStoragePaused(true): %v", err)
	}
	if st := m.Status(); st.RecordingState != StatePausedStorage || !st.StoragePaused {
		t.Fatalf("status while storage paused = %+v", st)
	}
	if len(*infos) != 1 {
		t.Fatalf("closed segments after storage pause = %d, want 1", len(*infos))
	}
	if (*infos)[0].Fallback {
		t.Fatal("continuous segment marked Fallback=true")
	}
	if err := m.OnGOP(makeGOP(p, 6)); err != nil {
		t.Fatalf("OnGOP(6) while storage paused: %v", err)
	}
	if _, open := w.OpenPath(); open {
		t.Fatal("expected no open segment while storage paused")
	}

	// Resume storage and write next GOP.
	if err := m.SetStoragePaused(false); err != nil {
		t.Fatalf("SetStoragePaused(false): %v", err)
	}
	if err := m.OnGOP(makeGOP(p, 8)); err != nil {
		t.Fatalf("OnGOP(8) after storage resume: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(*infos) != 2 {
		t.Fatalf("closed segments = %d, want 2", len(*infos))
	}
	if got := closedSegmentGOPStarts(t, (*infos)[0]); !slices.Equal(got, []time.Duration{0, 2 * time.Second, 4 * time.Second}) {
		t.Fatalf("first segment GOPs = %v", got)
	}
	if got := closedSegmentGOPStarts(t, (*infos)[1]); !slices.Equal(got, []time.Duration{8 * time.Second}) {
		t.Fatalf("second segment GOPs = %v", got)
	}
}

func TestRecorderFallbackContinuousAndReturn(t *testing.T) {
	p := testParams(t)
	now := testEpoch
	w, infos := newTestWriter(t)
	m, err := NewMachine(Config{
		Mode:         ModeMotion,
		FallbackMode: FallbackContinuous,
		Writer:       w,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewMachine failed: %v", err)
	}

	// Camera without an open file still gets paused by PauseFallbackAtFloor when in continuous fallback.
	if err := m.SetMotionAvailable(false, "ffmpeg missing"); err != nil {
		t.Fatalf("SetMotionAvailable(false): %v", err)
	}
	if !m.IsInContinuousFallback() || m.IsRecordingNormally() {
		t.Fatalf("expected continuous fallback state, got inFallback=%v normal=%v", m.IsInContinuousFallback(), m.IsRecordingNormally())
	}
	st := m.Status()
	if st.RecordingState != StateFallbackContinuous || st.MotionReason != "ffmpeg missing" || !st.FallbackStartedAt.Equal(now) {
		t.Fatalf("status after motion unavailable = %+v", st)
	}

	closedPath, paused, err := m.PauseFallbackAtFloor()
	if err != nil || !paused || closedPath != "" {
		t.Fatalf("PauseFallbackAtFloor with no open file = (%q, %v, %v), want (\"\", true, nil)", closedPath, paused, err)
	}
	if !m.IsFallbackPausedAtFloor() || m.IsInContinuousFallback() {
		t.Fatal("expected IsFallbackPausedAtFloor=true and IsInContinuousFallback=false")
	}
	if st := m.Status(); st.RecordingState != StateFallbackPausedFloor || !st.FloorPaused {
		t.Fatalf("status at floor pause = %+v", st)
	}
	if err := m.OnGOP(makeGOP(p, 0)); err != nil {
		t.Fatalf("OnGOP while floor paused: %v", err)
	}
	if _, open := w.OpenPath(); open {
		t.Fatal("expected no open file while paused at floor")
	}

	// Resume from floor and write fallback GOPs into a -fb.mp4 file.
	m.ResumeFallbackFromFloor()
	if !m.IsInContinuousFallback() || m.IsFallbackPausedAtFloor() {
		t.Fatal("expected resume from floor to restore continuous fallback")
	}
	if err := m.OnGOP(makeGOP(p, 2)); err != nil {
		t.Fatalf("OnGOP(2) in continuous fallback: %v", err)
	}
	fbPath1, open := w.OpenPath()
	if !open || !strings.HasSuffix(fbPath1, "-fb.mp4") {
		t.Fatalf("fallback open path = %q (open=%v), want -fb.mp4", fbPath1, open)
	}

	// Floor pause with an open fallback file uses CloseDiscard (does not fire OnClose) and returns path.
	closedPath, paused, err = m.PauseFallbackAtFloor()
	if err != nil || !paused || closedPath != fbPath1 {
		t.Fatalf("PauseFallbackAtFloor with open file = (%q, %v, %v), want (%q, true, nil)", closedPath, paused, err, fbPath1)
	}
	if len(*infos) != 0 {
		t.Fatalf("CloseDiscard must not invoke OnClose, got %d infos", len(*infos))
	}
	if _, open := w.OpenPath(); open {
		t.Fatal("expected writer to be closed after PauseFallbackAtFloor")
	}
	if err := os.Remove(closedPath); err != nil {
		t.Fatalf("cleanup discarded fallback file: %v", err)
	}

	// Resume from floor, write fallback GOP, then restore motion availability.
	m.ResumeFallbackFromFloor()
	if err := m.OnGOP(makeGOP(p, 4)); err != nil {
		t.Fatalf("OnGOP(4) after resume: %v", err)
	}
	fbPath2, open := w.OpenPath()
	if !open || !strings.HasSuffix(fbPath2, "-fb.mp4") {
		t.Fatalf("second fallback path = %q (open=%v), want -fb.mp4", fbPath2, open)
	}

	// Spec 6.6: restoring motion leaves the open -fb.mp4 open until the next keyframe (OnGOP).
	if err := m.SetMotionAvailable(true, ""); err != nil {
		t.Fatalf("SetMotionAvailable(true): %v", err)
	}
	if openPath, stillOpen := w.OpenPath(); !stillOpen || openPath != fbPath2 {
		t.Fatalf("SetMotionAvailable(true) should leave %q open until next GOP, got (%q, %v)", fbPath2, openPath, stillOpen)
	}
	if len(*infos) != 0 {
		t.Fatalf("fallback segment closed prematurely on SetMotionAvailable(true): %d infos", len(*infos))
	}

	// Next OnGOP closes the fallback segment at the keyframe boundary and returns cleanly to idle.
	if err := m.OnGOP(makeGOP(p, 6)); err != nil {
		t.Fatalf("OnGOP(6) on return from fallback: %v", err)
	}
	if _, open := w.OpenPath(); open {
		t.Fatal("expected fallback segment to close at next GOP when returning to idle")
	}
	if len(*infos) != 1 || !(*infos)[0].Fallback || (*infos)[0].Path != fbPath2 {
		t.Fatalf("closed fallback info = %+v, want 1 fallback segment at %q", *infos, fbPath2)
	}
	if st := m.Status(); st.RecordingState != StateIdle || !st.MotionAvailable || !st.FallbackStartedAt.IsZero() {
		t.Fatalf("status after return to motion = %+v", st)
	}
}

func TestRecorderFallbackPauseAndReturn(t *testing.T) {
	p := testParams(t)
	w, infos := newTestWriter(t)
	m, err := NewMachine(Config{
		Mode:         ModeMotion,
		FallbackMode: FallbackPause,
		Writer:       w,
	})
	if err != nil {
		t.Fatalf("NewMachine failed: %v", err)
	}

	buf := ringbuf.New(20*time.Second, 10<<20)
	buf.SetParams(p)

	// Start active motion recording and write a GOP.
	if err := m.OnMotionStart("zoneA", 2*time.Second, buf); err != nil {
		t.Fatalf("OnMotionStart: %v", err)
	}
	if err := m.OnGOP(makeGOP(p, 2)); err != nil {
		t.Fatalf("OnGOP(2): %v", err)
	}
	normPath, open := w.OpenPath()
	if !open || strings.HasSuffix(normPath, "-fb.mp4") {
		t.Fatalf("expected open normal segment, got (%q, %v)", normPath, open)
	}

	// Losing motion in FallbackPause closes the active normal segment immediately and ignores GOPs.
	if err := m.SetMotionAvailable(false, "watchdog"); err != nil {
		t.Fatalf("SetMotionAvailable(false): %v", err)
	}
	if len(*infos) != 1 || (*infos)[0].Fallback || (*infos)[0].Path != normPath {
		t.Fatalf("expected active normal segment %q to close, got %+v", normPath, *infos)
	}
	if st := m.Status(); st.RecordingState != StateFallbackPausedSetting || st.MotionAvailable || len(st.ActiveZones) != 0 || !st.FallbackStartedAt.IsZero() {
		t.Fatalf("status in FallbackPause = %+v", st)
	}
	// Stale/duplicate OnMotionStop after motion became unavailable must not arm postDeadline.
	m.OnMotionStop("zoneA", 3*time.Second)
	if st := m.Status(); st.RecordingState != StateFallbackPausedSetting {
		t.Fatalf("stale OnMotionStop changed state: %+v", st)
	}
	if m.IsInContinuousFallback() || m.IsFallbackPausedAtFloor() || m.IsRecordingNormally() {
		t.Fatal("unexpected helper flags in FallbackPause")
	}
	if _, paused, err := m.PauseFallbackAtFloor(); err != nil || paused {
		t.Fatalf("PauseFallbackAtFloor should not apply to FallbackPause: paused=%v err=%v", paused, err)
	}

	if err := m.OnGOP(makeGOP(p, 4)); err != nil {
		t.Fatalf("OnGOP(4) while paused by setting: %v", err)
	}
	if _, open := w.OpenPath(); open {
		t.Fatal("expected no open segment while paused by setting")
	}

	// Restoring motion returns immediately to motion mode (StateIdle) ready for the next OnMotionStart.
	if err := m.SetMotionAvailable(true, ""); err != nil {
		t.Fatalf("SetMotionAvailable(true): %v", err)
	}
	if st := m.Status(); st.RecordingState != StateIdle || !st.MotionAvailable {
		t.Fatalf("status after return from FallbackPause = %+v", st)
	}

	pushGOPUnits(buf, p, 4)
	pushGOPUnits(buf, p, 6)
	if err := m.OnMotionStart("zoneA", 6*time.Second, buf); err != nil {
		t.Fatalf("OnMotionStart after recovery: %v", err)
	}
	if err := m.OnGOP(makeGOP(p, 6)); err != nil {
		t.Fatalf("OnGOP(6) after recovery: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(*infos) != 2 || (*infos)[1].Fallback {
		t.Fatalf("expected second normal segment after recovery, got %+v", *infos)
	}
	if got := filepath.Base((*infos)[1].Path); strings.Contains(got, "-fb") {
		t.Fatalf("recovered segment should not be fallback: %s", got)
	}
}

func TestRecorderConcurrentAccess(t *testing.T) {
	p := testParams(t)
	w, _ := newTestWriter(t)
	m, err := NewMachine(Config{
		Mode:         ModeMotion,
		FallbackMode: FallbackContinuous,
		Writer:       w,
	})
	if err != nil {
		t.Fatalf("NewMachine failed: %v", err)
	}
	buf := ringbuf.New(20*time.Second, 10<<20)
	buf.SetParams(p)
	for sec := 0; sec <= 4; sec += 2 {
		pushGOPUnits(buf, p, sec)
	}

	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		for sec := 4; sec <= 20; sec += 2 {
			_ = m.OnGOP(makeGOP(p, sec))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_ = m.OnMotionStart("z1", time.Duration(i*2)*time.Second, buf)
			m.OnMotionStop("z1", time.Duration(i*2+1)*time.Second)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_ = m.SetMotionAvailable(i%2 == 0, "probe")
			_, _, _ = m.PauseFallbackAtFloor()
			m.ResumeFallbackFromFloor()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = m.Status()
			_ = m.IsInContinuousFallback()
			_ = m.IsFallbackPausedAtFloor()
			_ = m.IsRecordingNormally()
			_ = m.IsOpenSegment("nonexistent.mp4")
		}
	}()
	wg.Wait()
	_ = m.Close()
}

func TestRecorderBeforeCreateReentrancy(t *testing.T) {
	p := testParams(t)
	w, infos := newTestWriter(t)
	w.MaxLen = 2 * time.Second

	var m *Machine
	var beforeCalls int
	var pauseOnSecond bool
	w.BeforeCreate = func(path string, start time.Time, fallback bool) error {
		beforeCalls++
		st := m.Status()
		if st.RecordingState != StateFallbackContinuous {
			t.Errorf("BeforeCreate call %d state = %q, want %q", beforeCalls, st.RecordingState, StateFallbackContinuous)
		}
		if m.IsOpenSegment(path) {
			t.Errorf("IsOpenSegment(%q) = true inside BeforeCreate", path)
		}
		if m.IsRecordingNormally() {
			t.Error("IsRecordingNormally() = true inside fallback BeforeCreate")
		}
		if pauseOnSecond {
			closedPath, paused, perr := m.PauseFallbackAtFloor()
			if perr != nil || !paused || closedPath != "" {
				t.Errorf("PauseFallbackAtFloor inside BeforeCreate = (%q, %v, %v), want (\"\", true, nil)", closedPath, paused, perr)
			}
			return errors.New("at storage floor")
		}
		return nil
	}

	var err error
	m, err = NewMachine(Config{
		Mode:         ModeMotion,
		FallbackMode: FallbackContinuous,
		Writer:       w,
	})
	if err != nil {
		t.Fatalf("NewMachine failed: %v", err)
	}

	if err := m.SetMotionAvailable(false, "ffmpeg missing"); err != nil {
		t.Fatalf("SetMotionAvailable(false): %v", err)
	}
	// First GOP opens fallback segment (BeforeCreate runs without deadlocking).
	if err := m.OnGOP(makeGOP(p, 0)); err != nil {
		t.Fatalf("OnGOP(0): %v", err)
	}
	// Second GOP rotates at MaxLen (2s), closing first segment via OnClose and
	// re-entering BeforeCreate where PauseFallbackAtFloor() runs without deadlocking.
	pauseOnSecond = true
	err = m.OnGOP(makeGOP(p, 2))
	if err == nil {
		t.Fatal("expected error from BeforeCreate floor block on rotation")
	}
	if beforeCalls != 2 {
		t.Fatalf("BeforeCreate calls = %d, want 2", beforeCalls)
	}
	if len(*infos) != 1 || !(*infos)[0].Fallback {
		t.Fatalf("expected 1 closed fallback segment before floor block, got %+v", *infos)
	}
	if !m.IsFallbackPausedAtFloor() {
		t.Fatal("expected IsFallbackPausedAtFloor=true after BeforeCreate floor pause")
	}
	if _, open := w.OpenPath(); open {
		t.Fatal("expected no open segment after BeforeCreate rejected rotation")
	}

	// Directly invoking w.BeforeCreate while floor-paused must return
	// ErrFallbackPausedAtFloor without invoking origBeforeCreate.
	if err := w.BeforeCreate(filepath.Join(w.Dir, "skip-fb.mp4"), testEpoch, true); !errors.Is(err, ErrFallbackPausedAtFloor) {
		t.Fatalf("BeforeCreate while floor-paused = %v, want ErrFallbackPausedAtFloor", err)
	}
	if beforeCalls != 2 {
		t.Fatalf("origBeforeCreate should not run when floor-paused; calls = %d", beforeCalls)
	}
}

func TestRecorderFallbackContinuousWhileNormalOpen(t *testing.T) {
	p := testParams(t)
	w, infos := newTestWriter(t)
	m, err := NewMachine(Config{
		Mode:         ModeMotion,
		FallbackMode: FallbackContinuous,
		Writer:       w,
	})
	if err != nil {
		t.Fatalf("NewMachine failed: %v", err)
	}

	buf := ringbuf.New(20*time.Second, 10<<20)
	buf.SetParams(p)
	if err := m.OnMotionStart("zoneA", 2*time.Second, buf); err != nil {
		t.Fatalf("OnMotionStart: %v", err)
	}
	if err := m.OnGOP(makeGOP(p, 2)); err != nil {
		t.Fatalf("OnGOP(2): %v", err)
	}
	normPath, open := w.OpenPath()
	if !open || strings.HasSuffix(normPath, "-fb.mp4") || !m.IsOpenSegment(normPath) {
		t.Fatalf("expected open normal segment, got (%q, %v)", normPath, open)
	}

	// Losing motion while normal segment is open: PauseFallbackAtFloor before
	// the next OnGOP must NOT CloseDiscard the normal segment.
	if err := m.SetMotionAvailable(false, "ffmpeg missing"); err != nil {
		t.Fatalf("SetMotionAvailable(false): %v", err)
	}
	closedPath, paused, err := m.PauseFallbackAtFloor()
	if err != nil || !paused || closedPath != "" {
		t.Fatalf("PauseFallbackAtFloor with open normal segment = (%q, %v, %v), want (\"\", true, nil)", closedPath, paused, err)
	}
	if stillPath, stillOpen := w.OpenPath(); !stillOpen || stillPath != normPath {
		t.Fatalf("normal segment should still be open until next OnGOP, got (%q, %v)", stillPath, stillOpen)
	}

	// Resuming from floor and feeding next OnGOP must close the normal segment
	// cleanly (Fallback=false) before opening -fb.mp4.
	m.ResumeFallbackFromFloor()
	if err := m.OnGOP(makeGOP(p, 4)); err != nil {
		t.Fatalf("OnGOP(4): %v", err)
	}
	if len(*infos) != 1 || (*infos)[0].Fallback || (*infos)[0].Path != normPath {
		t.Fatalf("expected normal segment %q closed with Fallback=false, got %+v", normPath, *infos)
	}
	fbPath, open := w.OpenPath()
	if !open || !strings.HasSuffix(fbPath, "-fb.mp4") || !m.IsOpenSegment(fbPath) {
		t.Fatalf("expected open fallback segment -fb.mp4, got (%q, %v)", fbPath, open)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestRecorderReturnFromFloorPausedAndImmediateMotionStart(t *testing.T) {
	p := testParams(t)
	w, infos := newTestWriter(t)
	m, err := NewMachine(Config{
		Mode:         ModeMotion,
		FallbackMode: FallbackContinuous,
		Writer:       w,
	})
	if err != nil {
		t.Fatalf("NewMachine failed: %v", err)
	}

	// 1. SetMotionAvailable(true, "") directly from StateFallbackPausedFloor returns immediately to StateIdle.
	if err := m.SetMotionAvailable(false, "ffmpeg missing"); err != nil {
		t.Fatalf("SetMotionAvailable(false): %v", err)
	}
	if _, paused, err := m.PauseFallbackAtFloor(); err != nil || !paused {
		t.Fatalf("PauseFallbackAtFloor: paused=%v err=%v", paused, err)
	}
	if st := m.Status(); st.RecordingState != StateFallbackPausedFloor {
		t.Fatalf("status = %+v, want floor paused", st)
	}
	if err := m.SetMotionAvailable(true, ""); err != nil {
		t.Fatalf("SetMotionAvailable(true): %v", err)
	}
	if st := m.Status(); st.RecordingState != StateIdle || st.FloorPaused || !st.MotionAvailable {
		t.Fatalf("status after return from floor pause = %+v, want idle", st)
	}

	// 2. SetMotionAvailable(true, "") while -fb.mp4 is open, followed immediately by
	// OnMotionStart before next OnGOP, closes -fb.mp4 cleanly and starts normal recording.
	if err := m.SetMotionAvailable(false, "ffmpeg missing"); err != nil {
		t.Fatalf("SetMotionAvailable(false): %v", err)
	}
	if err := m.OnGOP(makeGOP(p, 2)); err != nil {
		t.Fatalf("OnGOP(2): %v", err)
	}
	fbPath, open := w.OpenPath()
	if !open || !strings.HasSuffix(fbPath, "-fb.mp4") {
		t.Fatalf("expected open -fb.mp4, got (%q, %v)", fbPath, open)
	}
	if err := m.SetMotionAvailable(true, ""); err != nil {
		t.Fatalf("SetMotionAvailable(true): %v", err)
	}

	buf := ringbuf.New(30*time.Second, 10<<20)
	buf.SetParams(p)
	pushGOPUnits(buf, p, 4)
	pushGOPUnits(buf, p, 6)
	if err := m.OnMotionStart("zoneA", 6*time.Second, buf); err != nil {
		t.Fatalf("OnMotionStart: %v", err)
	}
	if len(*infos) != 1 || !(*infos)[0].Fallback || (*infos)[0].Path != fbPath {
		t.Fatalf("expected -fb.mp4 %q closed cleanly on OnMotionStart, got %+v", fbPath, *infos)
	}
	normPath, open := w.OpenPath()
	if !open || strings.HasSuffix(normPath, "-fb.mp4") {
		t.Fatalf("expected open normal segment after OnMotionStart, got (%q, %v)", normPath, open)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(*infos) != 2 || (*infos)[1].Fallback {
		t.Fatalf("expected second normal segment, got %+v", *infos)
	}
}

func TestRecorderOnMotionStartRacesAheadOfOnGOP(t *testing.T) {
	p := testParams(t)
	buf := ringbuf.New(60*time.Second, 10<<20)
	buf.SetParams(p)
	for sec := 0; sec <= 8; sec += 2 {
		pushGOPUnits(buf, p, sec)
	}
	w, infos := newTestWriter(t)
	m, err := NewMachine(Config{
		Mode:        ModeMotion,
		PreTrigger:  2 * time.Second,
		PostTrigger: 5 * time.Second,
		LagBound:    1 * time.Second,
		Writer:      w,
	})
	if err != nil {
		t.Fatalf("NewMachine failed: %v", err)
	}
	if err := m.OnMotionStart("zoneA", 4*time.Second, buf); err != nil {
		t.Fatalf("OnMotionStart(event1): %v", err)
	}
	m.OnMotionStop("zoneA", 5*time.Second) // postDeadline = 10s; lastWrittenArrival = 6s.

	// Advance buf past the expired postDeadline (10s) without feeding OnGOP first.
	for sec := 10; sec <= 16; sec += 2 {
		pushGOPUnits(buf, p, sec)
	}
	// Event 2 starts at 15s (target = 15s - 2s - 1s = 12s -> unwritten GOPs 12s, 14s >= 10s).
	// OnMotionStart must close event 1's stale segment before writing event 2!
	if err := m.OnMotionStart("zoneA", 15*time.Second, buf); err != nil {
		t.Fatalf("OnMotionStart(event2): %v", err)
	}
	if len(*infos) != 1 {
		t.Fatalf("expected event 1 segment closed before event 2, got %d closed segments", len(*infos))
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(*infos) != 2 {
		t.Fatalf("expected 2 separate segments, got %d", len(*infos))
	}
	if got := closedSegmentGOPStarts(t, (*infos)[0]); !slices.Equal(got, []time.Duration{0, 2 * time.Second, 4 * time.Second, 6 * time.Second}) {
		t.Fatalf("event 1 GOPs = %v", got)
	}
	if got := closedSegmentGOPStarts(t, (*infos)[1]); !slices.Equal(got, []time.Duration{12 * time.Second, 14 * time.Second}) {
		t.Fatalf("event 2 GOPs = %v", got)
	}
}

func TestRecorderSetLagBoundAndWriteErrorRecovery(t *testing.T) {
	p := testParams(t)
	w, infos := newTestWriter(t)
	m, err := NewMachine(Config{
		Mode:        ModeMotion,
		PreTrigger:  2 * time.Second,
		PostTrigger: 5 * time.Second,
		LagBound:    1 * time.Second,
		Writer:      w,
	})
	if err != nil {
		t.Fatalf("NewMachine failed: %v", err)
	}

	// Non-positive lagBound is ignored; positive lagBound widens reach-back.
	m.SetLagBound(0)
	m.SetLagBound(-time.Second)
	m.SetLagBound(5 * time.Second)

	buf := ringbuf.New(30*time.Second, 10<<20)
	buf.SetParams(p)
	for sec := 0; sec <= 10; sec += 2 {
		pushGOPUnits(buf, p, sec)
	}
	// target = 10s - 2s - 5s = 3s -> starts at keyframe 2s.
	if err := m.OnMotionStart("zoneA", 10*time.Second, buf); err != nil {
		t.Fatalf("OnMotionStart: %v", err)
	}

	// Inject a write error via incomplete params on the next GOP.
	badGOP := makeGOP(media.Params{}, 10)
	if err := m.OnGOP(badGOP); err == nil {
		t.Fatal("expected error from WriteGOPWithAudio with incomplete params")
	}
	if _, open := w.OpenPath(); open {
		t.Fatal("expected writer to close cleanly on write error")
	}
	if len(*infos) != 1 {
		t.Fatalf("expected open segment to close on write error, got %d infos", len(*infos))
	}
	if got := closedSegmentGOPStarts(t, (*infos)[0]); !slices.Equal(got, []time.Duration{2 * time.Second, 4 * time.Second, 6 * time.Second, 8 * time.Second}) {
		t.Fatalf("written GOPs before error = %v", got)
	}
	if m.IsOpenSegment("") {
		t.Fatal("IsOpenSegment(\"\") should always be false")
	}
}

func TestRecorderOnMotionStartPreservesStaleDeadline(t *testing.T) {
	p := testParams(t)
	buf := ringbuf.New(60*time.Second, 10<<20)
	buf.SetParams(p)
	// Push 0..10s: 0..8s are closed in buf, 10s is open in buf.
	for sec := 0; sec <= 10; sec += 2 {
		pushGOPUnits(buf, p, sec)
	}
	w, infos := newTestWriter(t)
	m, err := NewMachine(Config{
		Mode:        ModeMotion,
		PreTrigger:  2 * time.Second,
		PostTrigger: 5 * time.Second,
		LagBound:    1 * time.Second,
		Writer:      w,
	})
	if err != nil {
		t.Fatalf("NewMachine failed: %v", err)
	}
	if m.IsOpenSegment("") {
		t.Fatal("IsOpenSegment(\"\") = true when closed")
	}

	// Event A writes 0s..8s and stops at 5s -> postDeadline = 10s.
	if err := m.OnMotionStart("zoneA", 4*time.Second, buf); err != nil {
		t.Fatalf("OnMotionStart(eventA): %v", err)
	}
	m.OnMotionStop("zoneA", 5*time.Second)

	// Event B triggers at 12s while GOP 10s is still open in buf.
	// buf.Since(9s) only returns closed GOP 8s (already written), so no
	// unwritten closed GOPs exist yet; Event A stays open with staleDeadline = 10s.
	if err := m.OnMotionStart("zoneA", 12*time.Second, buf); err != nil {
		t.Fatalf("OnMotionStart(eventB): %v", err)
	}
	if len(*infos) != 0 {
		t.Fatalf("expected Event A segment to remain open until next GOP, got %d closed", len(*infos))
	}

	// Now GOP 10s closes and arrives at OnGOP: 10s >= 10s splits Event A and Event B.
	if err := m.OnGOP(makeGOP(p, 10)); err != nil {
		t.Fatalf("OnGOP(10s): %v", err)
	}
	if len(*infos) != 1 {
		t.Fatalf("expected Event A segment closed at OnGOP(10s), got %d closed", len(*infos))
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(*infos) != 2 {
		t.Fatalf("expected 2 separate segments, got %d", len(*infos))
	}
	if got := closedSegmentGOPStarts(t, (*infos)[0]); !slices.Equal(got, []time.Duration{0, 2 * time.Second, 4 * time.Second, 6 * time.Second, 8 * time.Second}) {
		t.Fatalf("Event A GOPs = %v", got)
	}
	if got := closedSegmentGOPStarts(t, (*infos)[1]); !slices.Equal(got, []time.Duration{10 * time.Second}) {
		t.Fatalf("Event B GOPs = %v", got)
	}
}

func TestRecorderOpenSegmentWindowAndFloorDiscard(t *testing.T) {
	p := testParams(t)

	t.Run("open_state_tracks_before_create_and_create_aborted", func(t *testing.T) {
		w, _ := newTestWriter(t)
		var openDuringCreate bool
		var m *Machine
		w.BeforeCreate = func(path string, _ time.Time, _ bool) error {
			return nil
		}
		w.OnCreateAborted = func(_ string) {}
		w.OpenFile = func(path string) (segment.File, error) {
			openDuringCreate = m.IsOpenSegment(path)
			return nil, errors.New("injected open failure")
		}
		var err error
		m, err = NewMachine(Config{Mode: ModeContinuous, Writer: w})
		if err != nil {
			t.Fatalf("NewMachine: %v", err)
		}

		err = m.OnGOP(makeGOP(p, 0))
		if err == nil {
			t.Fatal("expected error from OpenFile")
		}
		if !openDuringCreate {
			t.Fatal("expected IsOpenSegment(path) == true inside OpenFile right after BeforeCreate")
		}
		if m.Status().RecordingState != StateRecording {
			t.Fatalf("unexpected state: %v", m.Status().RecordingState)
		}
		// After OnCreateAborted, openPath must be cleared.
		if m.openPath != "" || m.openFallback {
			t.Fatalf("openPath=%q openFallback=%v after OnCreateAborted, want empty/false", m.openPath, m.openFallback)
		}
	})

	t.Run("floor_discard_on_concurrent_pause", func(t *testing.T) {
		w, infos := newTestWriter(t)
		inOpenFile := make(chan struct{})
		releaseOpen := make(chan struct{})
		var createdPath string
		w.BeforeCreate = func(path string, _ time.Time, _ bool) error {
			createdPath = path
			return nil
		}
		w.OpenFile = func(path string) (segment.File, error) {
			close(inOpenFile)
			<-releaseOpen
			return os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
		}

		var discarded []string
		m, err := NewMachine(Config{
			Mode:         ModeMotion,
			FallbackMode: FallbackContinuous,
			Writer:       w,
			OnFloorDiscard: func(path string) {
				discarded = append(discarded, path)
				_ = os.Remove(path)
			},
		})
		if err != nil {
			t.Fatalf("NewMachine: %v", err)
		}
		_ = m.SetMotionAvailable(false, "no ffmpeg")

		onGOPDone := make(chan error, 1)
		go func() {
			onGOPDone <- m.OnGOP(makeGOP(p, 0))
		}()

		<-inOpenFile
		pauseDone := make(chan struct{})
		var pauseClosed string
		var paused bool
		go func() {
			defer close(pauseDone)
			pauseClosed, paused, _ = m.PauseFallbackAtFloor()
		}()

		// Wait until PauseFallbackAtFloor has set floorPaused while OnGOP is in OpenFile.
		for !m.IsFallbackPausedAtFloor() {
			time.Sleep(time.Millisecond)
		}
		close(releaseOpen)

		if err := <-onGOPDone; err != nil {
			t.Fatalf("OnGOP: %v", err)
		}
		<-pauseDone

		if !paused {
			t.Fatal("expected paused = true")
		}
		if len(*infos) != 0 {
			t.Fatalf("expected 0 OnClose calls (CloseDiscard instead of finalising), got %d", len(*infos))
		}
		if len(discarded) != 1 || discarded[0] != createdPath || pauseClosed != "" {
			t.Fatalf("discarded=%v (want [%q]), pauseClosed=%q", discarded, createdPath, pauseClosed)
		}
		if _, err := os.Stat(createdPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("discarded file %q still exists: err=%v", createdPath, err)
		}
	})
}
