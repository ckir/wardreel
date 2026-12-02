package retention

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/recorder"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
)

func openTestStore(t *testing.T, storageDir string, minFree int64) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "wardreel.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	cfg.StorageDir = storageDir
	cfg.MinFreeBytes = minFree
	if err := st.UpdateSettings(cfg); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	return st
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func createSegFile(t *testing.T, st *store.Store, dir, camID, name string, start time.Time, size int64, state segment.State, fb bool) store.Segment {
	t.Helper()
	camDir := filepath.Join(dir, camID)
	if err := os.MkdirAll(camDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", camDir, err)
	}
	p := filepath.Join(camDir, name)
	if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", p, err)
	}
	seg := store.Segment{
		CameraID:      camID,
		Path:          p,
		Start:         start.UTC(),
		Duration:      10 * time.Second,
		DurationKnown: true,
		Bytes:         size,
		State:         state,
		Fallback:      fb,
	}
	id, err := st.InsertSegment(seg)
	if err != nil {
		t.Fatalf("InsertSegment(%s): %v", p, err)
	}
	seg.ID = id
	return seg
}

func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

type mockCameras struct {
	mu              sync.Mutex
	openPaths       map[string]bool
	closedPaths     []string
	pausedCount     int
	paused          bool
	recordingNormal bool
	events          *[]string
	onPause         func()
}

func (m *mockCameras) IsOpenSegment(path string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.openPaths[filepath.Clean(path)]
}

func (m *mockCameras) PauseAllContinuousFallback() ([]string, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.events != nil {
		*m.events = append(*m.events, "PAUSE_ALL_FB")
	}
	m.paused = true
	for _, p := range m.closedPaths {
		delete(m.openPaths, filepath.Clean(p))
	}
	if m.onPause != nil {
		m.onPause()
	}
	out := append([]string(nil), m.closedPaths...)
	m.closedPaths = nil
	return out, m.pausedCount
}

func (m *mockCameras) ResumePausedFallback() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.events != nil {
		*m.events = append(*m.events, "RESUME_FB")
	}
	m.paused = false
}

func (m *mockCameras) HasPausedFallback() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.paused
}

func (m *mockCameras) AnyRecordingNormally() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recordingNormal
}

func TestRetentionSixStepOrder(t *testing.T) {
	storageDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := openTestStore(t, storageDir, 1000)

	// cam_fb: tests Step 1 fallback age (>24h) and 25% size cap (100 of 400).
	if err := st.CreateCamera(store.Camera{
		ID:                 "cam_fb",
		Name:               "Cam FB",
		Enabled:            true,
		RetentionMaxAgeSec: 7200,
		RetentionMaxBytes:  400,
	}, nil); err != nil {
		t.Fatalf("CreateCamera cam_fb: %v", err)
	}
	// cam_age: tests Step 2 max age (3600s).
	if err := st.CreateCamera(store.Camera{
		ID:                 "cam_age",
		Name:               "Cam Age",
		Enabled:            true,
		RetentionMaxAgeSec: 3600,
	}, nil); err != nil {
		t.Fatalf("CreateCamera cam_age: %v", err)
	}
	// cam_rem: soft-removed camera with an expired segment; purged in Step 9.
	if err := st.CreateCamera(store.Camera{
		ID:                 "cam_rem",
		Name:               "Cam Removed",
		Enabled:            true,
		RetentionMaxAgeSec: 3600,
	}, nil); err != nil {
		t.Fatalf("CreateCamera cam_rem: %v", err)
	}
	if err := st.MarkCameraRemoved("cam_rem"); err != nil {
		t.Fatalf("MarkCameraRemoved: %v", err)
	}
	// cam_size: tests Step 3 max total bytes (100).
	if err := st.CreateCamera(store.Camera{
		ID:                "cam_size",
		Name:              "Cam Size",
		Enabled:           true,
		RetentionMaxBytes: 100,
	}, nil); err != nil {
		t.Fatalf("CreateCamera cam_size: %v", err)
	}
	// cam_cfb1 (open fallback), cam_cfb2 (idle/reconnecting continuous fallback, no open file), cam_norm (normal recording).
	for _, id := range []string{"cam_cfb1", "cam_cfb2", "cam_norm"} {
		if err := st.CreateCamera(store.Camera{ID: id, Name: id, Enabled: true}, nil); err != nil {
			t.Fatalf("CreateCamera %s: %v", id, err)
		}
	}

	// Step 1 segments on cam_fb:
	fbOldAge := createSegFile(t, st, storageDir, "cam_fb", "fb_old_age.mp4", now.Add(-25*time.Hour), 50, segment.Closed, true)
	fbCap1 := createSegFile(t, st, storageDir, "cam_fb", "fb_cap_1.mp4", now.Add(-90*time.Minute), 80, segment.Closed, true)
	fbCap2 := createSegFile(t, st, storageDir, "cam_fb", "fb_cap_2.mp4", now.Add(-60*time.Minute), 80, segment.Closed, true)

	// Step 2 segments on cam_age and cam_rem:
	ageExpired := createSegFile(t, st, storageDir, "cam_age", "age_expired.mp4", now.Add(-2*time.Hour), 50, segment.Closed, false)
	ageKept := createSegFile(t, st, storageDir, "cam_age", "age_kept.mp4", now.Add(-4*time.Minute), 50, segment.Closed, false)
	remSeg := createSegFile(t, st, storageDir, "cam_rem", "rem_expired.mp4", now.Add(-2*time.Hour), 50, segment.Closed, false)

	// Step 3 segments on cam_size:
	sizeOver := createSegFile(t, st, storageDir, "cam_size", "size_over.mp4", now.Add(-50*time.Minute), 80, segment.Closed, false)
	sizeKept := createSegFile(t, st, storageDir, "cam_size", "size_kept.mp4", now.Add(-5*time.Minute), 80, segment.Closed, false)

	// Step 4 extra closed fallback segment on cam_cfb2 (newer than fbCap2):
	fbOther := createSegFile(t, st, storageDir, "cam_cfb2", "fb_other.mp4", now.Add(-30*time.Minute), 100, segment.Closed, true)

	// Step 5 open fallback segment on cam_cfb1 (cam_cfb2 has no open file):
	fbOpen := createSegFile(t, st, storageDir, "cam_cfb1", "fb_open.mp4", now.Add(-5*time.Minute), 150, segment.Open, true)

	// Step 6 normal segments on cam_norm:
	norm1 := createSegFile(t, st, storageDir, "cam_norm", "norm_1.mp4", now.Add(-35*time.Minute), 200, segment.Closed, false)
	norm2 := createSegFile(t, st, storageDir, "cam_norm", "norm_2.mp4", now.Add(-20*time.Minute), 200, segment.Closed, false)
	norm3 := createSegFile(t, st, storageDir, "cam_norm", "norm_3.mp4", now.Add(-10*time.Minute), 200, segment.Closed, false)

	var (
		mu       sync.Mutex
		events   []string
		diskFree uint64 = 200
	)
	sizeByPath := map[string]uint64{
		fbOldAge.Path:   50,
		fbCap1.Path:     80,
		ageExpired.Path: 50,
		remSeg.Path:     50,
		sizeOver.Path:   80,
		fbCap2.Path:     80,
		fbOther.Path:    100,
		fbOpen.Path:     150,
		norm1.Path:      200,
		norm2.Path:      200,
		norm3.Path:      200,
	}

	cams := &mockCameras{
		openPaths:       map[string]bool{filepath.Clean(fbOpen.Path): true},
		closedPaths:     []string{fbOpen.Path},
		pausedCount:     2, // cam_cfb1 (open) + cam_cfb2 (idle/reconnecting)
		recordingNormal: true,
		events:          &events,
	}

	runner, err := NewRunner(Options{
		Store:        st,
		Leases:       finalise.NewLeaseManager(),
		Cameras:      cams,
		ResumeMargin: 500, // floor + margin = 1500
		FreeSpace: func(string) (uint64, error) {
			mu.Lock()
			defer mu.Unlock()
			return diskFree, nil
		},
		RemoveFile: func(path string) error {
			err := os.Remove(path)
			if err == nil {
				mu.Lock()
				events = append(events, "del:"+filepath.Base(path))
				diskFree += sizeByPath[path]
				mu.Unlock()
			}
			return err
		},
		Now: func() time.Time { return now },
		Log: discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	if err := runner.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	// Steps 1-3 free 310 -> 510 <= 1000.
	// Step 4 deletes fb_cap_2 (80 -> 590) then fb_other (100 -> 690) <= 1000.
	// Step 5 pauses all continuous fallback cameras and deletes fb_open (150 -> 840) <= 1000.
	// Step 6 deletes norm_1 (200 -> 1040 > 1000) and stops immediately (never freeing to 1500).
	wantEvents := []string{
		"del:fb_old_age.mp4",
		"del:fb_cap_1.mp4",
		"del:age_expired.mp4",
		"del:rem_expired.mp4",
		"del:size_over.mp4",
		"del:fb_cap_2.mp4",
		"del:fb_other.mp4",
		"PAUSE_ALL_FB",
		"del:fb_open.mp4",
		"del:norm_1.mp4",
	}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("event order mismatch:\n got: %v\nwant: %v", events, wantEvents)
	}

	if !cams.HasPausedFallback() {
		t.Fatalf("expected fallback to remain paused when free (1040) < floor+margin (1500)")
	}

	// Kept segments must still exist in DB and on disk.
	for _, kept := range []store.Segment{ageKept, sizeKept, norm2, norm3} {
		if _, err := st.GetSegmentByPath(kept.Path); err != nil {
			t.Fatalf("expected kept segment %s in DB: %v", kept.Path, err)
		}
		if _, err := os.Stat(kept.Path); err != nil {
			t.Fatalf("expected kept segment %s on disk: %v", kept.Path, err)
		}
	}

	// Soft-removed camera cam_rem had 0 remaining segments and must be purged.
	if _, _, err := st.GetCamera("cam_rem"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetCamera(cam_rem) = %v, want ErrNotFound after purge", err)
	}

	// Verify Step 6 is skipped when !AnyRecordingNormally() and CheckFloor returns ErrFloorReached.
	mu.Lock()
	diskFree = 500
	events = nil
	mu.Unlock()
	cams.mu.Lock()
	cams.recordingNormal = false
	cams.mu.Unlock()

	err = runner.CheckFloor(context.Background())
	if !errors.Is(err, ErrFloorReached) {
		t.Fatalf("CheckFloor when !AnyRecordingNormally = %v, want ErrFloorReached", err)
	}
	for _, kept := range []store.Segment{norm2, norm3} {
		if _, err := st.GetSegmentByPath(kept.Path); err != nil {
			t.Fatalf("normal segment %s should not be deleted when !AnyRecordingNormally: %v", kept.Path, err)
		}
	}
}

func TestRetentionFallbackWaitingOrRewritingAtFloor(t *testing.T) {
	storageDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := openTestStore(t, storageDir, 500)

	if err := st.CreateCamera(store.Camera{ID: "cam1", Name: "Cam 1", Enabled: true}, nil); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	fbRewriting := createSegFile(t, st, storageDir, "cam1", "fb_rewriting.mp4", now.Add(-30*time.Minute), 300, segment.Open, true)
	fbWaiting := createSegFile(t, st, storageDir, "cam1", "fb_waiting.mp4", now.Add(-20*time.Minute), 300, segment.Open, true)
	normWaiting := createSegFile(t, st, storageDir, "cam1", "norm_waiting.mp4", now.Add(-15*time.Minute), 300, segment.Open, false)
	normClosed := createSegFile(t, st, storageDir, "cam1", "norm_closed.mp4", now.Add(-10*time.Minute), 300, segment.Closed, false)

	// Create active .tmp file for fbRewriting.
	tmpPath := fbRewriting.Path + segment.TmpSuffix
	if err := os.WriteFile(tmpPath, make([]byte, 50), 0o644); err != nil {
		t.Fatalf("WriteFile tmp: %v", err)
	}

	leases := finalise.NewLeaseManager()
	rewriteStarted := make(chan struct{})
	rewriteCancelled := make(chan struct{})

	q := finalise.New(finalise.Options{
		Store:  st,
		Leases: leases,
		Limit:  10,
		FinaliseFresh: func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error {
			if path == fbRewriting.Path {
				close(rewriteStarted)
				<-ctx.Done()
				_ = os.Remove(path + segment.TmpSuffix)
				close(rewriteCancelled)
				return ctx.Err()
			}
			return nil
		},
		Now: func() time.Time { return now },
		Log: discardLogger(),
	})
	defer q.Stop(2 * time.Second)

	dummyRec := &segment.Record{FtypSize: 24, SlotSize: 1024, End: 100}
	q.AddFresh(segment.Info{Path: fbRewriting.Path, Bytes: 300, Duration: 10 * time.Second, State: segment.Open, Record: dummyRec})
	<-rewriteStarted
	q.AddFresh(segment.Info{Path: fbWaiting.Path, Bytes: 300, Duration: 10 * time.Second, State: segment.Open, Record: dummyRec})
	q.AddFresh(segment.Info{Path: normWaiting.Path, Bytes: 300, Duration: 10 * time.Second, State: segment.Open, Record: dummyRec})

	waitFor(t, time.Second, "fbRewriting active and fbWaiting/normWaiting pending", func() bool {
		ap, ok := q.ActiveFinalisePath()
		return ok && ap == fbRewriting.Path && leases.IsFinalising(fbRewriting.Path) && q.IsPending(fbWaiting.Path) && q.IsPending(normWaiting.Path)
	})

	var (
		mu       sync.Mutex
		diskFree uint64 = 100 // + 50 tmp = 150 <= 500
		deleted  []string
	)
	runner, err := NewRunner(Options{
		Store:  st,
		Leases: leases,
		Queue:  q,
		FreeSpace: func(string) (uint64, error) {
			mu.Lock()
			defer mu.Unlock()
			return diskFree, nil
		},
		RemoveFile: func(path string) error {
			err := os.Remove(path)
			if err == nil {
				mu.Lock()
				deleted = append(deleted, filepath.Base(path))
				diskFree += 300
				mu.Unlock()
			}
			return err
		},
		Now: func() time.Time { return now },
		Log: discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	if err := runner.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	select {
	case <-rewriteCancelled:
	case <-time.After(time.Second):
		t.Fatalf("expected running fallback rewrite to be cancelled")
	}

	// Deleting fbRewriting (+300 => 400) and fbWaiting (+300 => 700 > 500) lifts free space above floor,
	// so Step 6 must not touch any normal segment (and normWaiting/normClosed remain intact).
	wantDeleted := []string{"fb_rewriting.mp4", "fb_waiting.mp4"}
	if !reflect.DeepEqual(deleted, wantDeleted) {
		t.Fatalf("deleted = %v, want %v", deleted, wantDeleted)
	}

	for _, fb := range []store.Segment{fbRewriting, fbWaiting} {
		if _, err := st.GetSegmentByPath(fb.Path); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected %s DB row deleted, got %v", fb.Path, err)
		}
		if _, err := os.Stat(fb.Path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s file removed, got %v", fb.Path, err)
		}
	}
	for _, norm := range []store.Segment{normWaiting, normClosed} {
		if _, err := st.GetSegmentByPath(norm.Path); err != nil {
			t.Fatalf("expected normal segment %s preserved in DB: %v", norm.Path, err)
		}
		if _, err := os.Stat(norm.Path); err != nil {
			t.Fatalf("expected normal segment %s preserved on disk: %v", norm.Path, err)
		}
	}
}

func TestRetentionResumeMarginPreventsCycling(t *testing.T) {
	storageDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := openTestStore(t, storageDir, 1000)

	if err := st.CreateCamera(store.Camera{ID: "cam1", Name: "Cam 1", Enabled: true}, nil); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	fbOpen := createSegFile(t, st, storageDir, "cam1", "fb_open.mp4", now.Add(-5*time.Minute), 200, segment.Open, true)

	var (
		mu       sync.Mutex
		diskFree uint64 = 900
	)
	cams := &mockCameras{
		openPaths:       map[string]bool{filepath.Clean(fbOpen.Path): true},
		closedPaths:     []string{fbOpen.Path},
		pausedCount:     1,
		recordingNormal: false,
	}

	runner, err := NewRunner(Options{
		Store:        st,
		Leases:       finalise.NewLeaseManager(),
		Cameras:      cams,
		ResumeMargin: 500, // floor = 1000, resume at >= 1500
		FreeSpace: func(string) (uint64, error) {
			mu.Lock()
			defer mu.Unlock()
			return diskFree, nil
		},
		RemoveFile: func(path string) error {
			err := os.Remove(path)
			if err == nil {
				mu.Lock()
				diskFree += 200
				mu.Unlock()
			}
			return err
		},
		Now: func() time.Time { return now },
		Log: discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// At floor (900 <= 1000), Step 5 pauses continuous fallback and deletes fb_open (+200 => 1100).
	if err := runner.CheckFloor(context.Background()); err != nil {
		t.Fatalf("CheckFloor at floor: %v", err)
	}
	if !cams.HasPausedFallback() {
		t.Fatalf("expected continuous fallback to be paused")
	}

	// Free = 1200 (> floor, < floor+margin): must stay paused.
	mu.Lock()
	diskFree = 1200
	mu.Unlock()
	if err := runner.CheckFloor(context.Background()); err != nil {
		t.Fatalf("CheckFloor at 1200: %v", err)
	}
	if !cams.HasPausedFallback() {
		t.Fatalf("expected fallback to stay paused at 1200")
	}

	// Free = 1499 (1 byte below resume threshold): must stay paused.
	mu.Lock()
	diskFree = 1499
	mu.Unlock()
	if err := runner.CheckFloor(context.Background()); err != nil {
		t.Fatalf("CheckFloor at 1499: %v", err)
	}
	if !cams.HasPausedFallback() {
		t.Fatalf("expected fallback to stay paused at 1499")
	}

	// Free = 1500 (== floor+margin): must resume.
	mu.Lock()
	diskFree = 1500
	mu.Unlock()
	if err := runner.CheckFloor(context.Background()); err != nil {
		t.Fatalf("CheckFloor at 1500: %v", err)
	}
	if cams.HasPausedFallback() {
		t.Fatalf("expected fallback to resume once effective free >= floor+margin")
	}
}

func TestRetentionCountsTempAsFreeAndPrunesEvents(t *testing.T) {
	storageDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := openTestStore(t, storageDir, 1000)

	if err := st.CreateCamera(store.Camera{
		ID:                 "cam1",
		Name:               "Cam 1",
		Enabled:            true,
		RetentionMaxAgeSec: 3600, // 1h
	}, nil); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	activeSeg := createSegFile(t, st, storageDir, "cam1", "active.mp4", now.Add(-5*time.Minute), 400, segment.Open, false)
	keptNorm := createSegFile(t, st, storageDir, "cam1", "kept.mp4", now.Add(-10*time.Minute), 400, segment.Closed, false)
	retrySeg := createSegFile(t, st, storageDir, "cam1", "retry.mp4", now.Add(-20*time.Minute), 300, segment.Unfinalised, false)
	if err := st.RecordFinaliseFailure(retrySeg.Path, 300, false, now.Add(-2*time.Minute), time.Minute); err != nil {
		t.Fatalf("RecordFinaliseFailure: %v", err)
	}

	// Events: one finished 2h ago (pruned), one finished 30m ago (kept), one ongoing started 10m ago (kept).
	if _, err := st.InsertEvent(store.Event{
		CameraID:  "cam1",
		ZoneName:  "yard",
		Start:     now.Add(-130 * time.Minute),
		End:       now.Add(-120 * time.Minute),
		HasEnd:    true,
		PeakScore: 0.8,
	}); err != nil {
		t.Fatalf("InsertEvent old: %v", err)
	}
	recentID, err := st.InsertEvent(store.Event{
		CameraID:  "cam1",
		ZoneName:  "yard",
		Start:     now.Add(-35 * time.Minute),
		End:       now.Add(-30 * time.Minute),
		HasEnd:    true,
		PeakScore: 0.7,
	})
	if err != nil {
		t.Fatalf("InsertEvent recent: %v", err)
	}
	ongoingID, err := st.InsertEvent(store.Event{
		CameraID:  "cam1",
		ZoneName:  "yard",
		Start:     now.Add(-10 * time.Minute),
		HasEnd:    false,
		PeakScore: 0.6,
	})
	if err != nil {
		t.Fatalf("InsertEvent ongoing: %v", err)
	}

	// Write a 600-byte .tmp file for active.mp4 while FinaliseFresh blocks.
	tmpPath := activeSeg.Path + segment.TmpSuffix
	if err := os.WriteFile(tmpPath, make([]byte, 600), 0o644); err != nil {
		t.Fatalf("WriteFile tmp: %v", err)
	}

	leases := finalise.NewLeaseManager()
	activeStarted := make(chan struct{})
	releaseActive := make(chan struct{})
	var retried atomic.Bool

	q := finalise.New(finalise.Options{
		Store:  st,
		Leases: leases,
		FinaliseFresh: func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error {
			close(activeStarted)
			<-releaseActive
			return nil
		},
		Classify: func(path string) (segment.Classification, error) {
			return segment.Classification{Class: segment.ClassClosed, Duration: 10 * time.Second, DurationKnown: true}, nil
		},
		Repair: func(ctx context.Context, path string, c segment.Classification, free segment.FreeSpace) (segment.Outcome, error) {
			if path == retrySeg.Path {
				retried.Store(true)
			}
			return segment.Untouched, nil
		},
		Now: func() time.Time { return now },
		Log: discardLogger(),
	})
	defer q.Stop(2 * time.Second)

	q.AddFresh(segment.Info{
		Path:     activeSeg.Path,
		Bytes:    400,
		Duration: 10 * time.Second,
		State:    segment.Open,
		Record:   &segment.Record{FtypSize: 24, SlotSize: 1024, End: 400},
	})
	<-activeStarted

	runner, err := NewRunner(Options{
		Store:  st,
		Leases: leases,
		Queue:  q,
		FreeSpace: func(string) (uint64, error) {
			return 500, nil // 500 + 600 (.tmp) = 1100 > 1000 floor
		},
		Now: func() time.Time { return now },
		Log: discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// CheckFloor must count the 600-byte .tmp file as free (500 + 600 = 1100 > 1000) and NOT trigger floor deletion.
	if err := runner.CheckFloor(context.Background()); err != nil {
		t.Fatalf("CheckFloor with tmp credit: %v", err)
	}
	if _, err := st.GetSegmentByPath(keptNorm.Path); err != nil {
		t.Fatalf("keptNorm should not be deleted when tmp credit lifts free above floor: %v", err)
	}

	// RunOnce prunes old event, keeps recent & ongoing events, and triggers finalise retries.
	if err := runner.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	close(releaseActive)

	evs, err := st.ListEventsForRange("cam1", now.Add(-24*time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("ListEventsForRange: %v", err)
	}
	if len(evs) != 2 || evs[0].ID != recentID || evs[1].ID != ongoingID {
		t.Fatalf("unexpected remaining events: %+v (want IDs %d, %d)", evs, recentID, ongoingID)
	}

	waitFor(t, time.Second, "TriggerRetries to process due retry segment", func() bool {
		return retried.Load()
	})
}

func TestRetentionSkipsInUseFile(t *testing.T) {
	storageDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := openTestStore(t, storageDir, 0)

	if err := st.CreateCamera(store.Camera{
		ID:                 "cam1",
		Name:               "Cam 1",
		Enabled:            true,
		RetentionMaxAgeSec: 3600,
	}, nil); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	seg1 := createSegFile(t, st, storageDir, "cam1", "seg1_inuse.mp4", now.Add(-3*time.Hour), 200, segment.Closed, false)
	seg2 := createSegFile(t, st, storageDir, "cam1", "seg2_ok.mp4", now.Add(-2*time.Hour), 200, segment.Closed, false)

	var inUse atomic.Bool
	inUse.Store(true)

	runner, err := NewRunner(Options{
		Store:  st,
		Leases: finalise.NewLeaseManager(),
		RemoveFile: func(path string) error {
			// File must ALWAYS be removed before the DB row.
			if _, err := st.GetSegmentByPath(path); err != nil {
				t.Fatalf("DB row for %s already missing before RemoveFile: %v", path, err)
			}
			if path == seg1.Path && inUse.Load() {
				return errors.New("file in use")
			}
			return os.Remove(path)
		},
		Now: func() time.Time { return now },
		Log: discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	if err := runner.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce #1: %v", err)
	}

	// seg1 failed RemoveFile so its file and DB row must be preserved; seg2 succeeded.
	if _, err := st.GetSegmentByPath(seg1.Path); err != nil {
		t.Fatalf("expected seg1 DB row preserved on RemoveFile failure: %v", err)
	}
	if _, err := os.Stat(seg1.Path); err != nil {
		t.Fatalf("expected seg1 file preserved on RemoveFile failure: %v", err)
	}
	if _, err := st.GetSegmentByPath(seg2.Path); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected seg2 DB row deleted, got %v", err)
	}
	if _, err := os.Stat(seg2.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected seg2 file deleted, got %v", err)
	}

	// Next run when file is no longer in use deletes seg1 cleanly.
	inUse.Store(false)
	if err := runner.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce #2: %v", err)
	}
	if _, err := st.GetSegmentByPath(seg1.Path); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected seg1 DB row deleted on retry, got %v", err)
	}
	if _, err := os.Stat(seg1.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected seg1 file deleted on retry, got %v", err)
	}
}

func TestRetentionCancelledWhileWaitingInPlaceDoesNotEscalate(t *testing.T) {
	storageDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := openTestStore(t, storageDir, 1000)

	if err := st.CreateCamera(store.Camera{ID: "cam1", Name: "Cam 1", Enabled: true}, nil); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	fbInPlace := createSegFile(t, st, storageDir, "cam1", "fb_inplace.mp4", now.Add(-30*time.Minute), 200, segment.Unfinalised, true)
	fbOther := createSegFile(t, st, storageDir, "cam1", "fb_other.mp4", now.Add(-20*time.Minute), 200, segment.Closed, true)
	fbOpen := createSegFile(t, st, storageDir, "cam1", "fb_open.mp4", now.Add(-5*time.Minute), 200, segment.Open, true)
	normSeg := createSegFile(t, st, storageDir, "cam1", "norm_1.mp4", now.Add(-10*time.Minute), 200, segment.Closed, false)

	leases := finalise.NewLeaseManager()
	setMode, relFin, ok := leases.TryBeginFinalise(fbInPlace.Path)
	if !ok {
		t.Fatalf("TryBeginFinalise failed")
	}
	defer relFin()
	setMode(true, nil) // in-place finalise: BeginDelete waits for relFin or ctx cancellation

	var (
		mu             sync.Mutex
		events         []string
		checkingInPlac = make(chan struct{})
		once           sync.Once
	)
	cams := &mockCameras{
		openPaths:       map[string]bool{filepath.Clean(fbOpen.Path): true},
		closedPaths:     []string{fbOpen.Path},
		pausedCount:     1,
		recordingNormal: true,
		events:          &events,
	}

	// Wrap mockCameras so we observe the exact moment Step 4 inspects fbInPlace.Path.
	wrappedCams := &openCheckHookCameras{
		mockCameras: cams,
		onIsOpen: func(path string) {
			if filepath.Clean(path) == filepath.Clean(fbInPlace.Path) {
				once.Do(func() { close(checkingInPlac) })
			}
		},
	}

	runner, err := NewRunner(Options{
		Store:   st,
		Leases:  leases,
		Cameras: wrappedCams,
		FreeSpace: func(string) (uint64, error) {
			return 200, nil // below floor (1000)
		},
		RemoveFile: func(path string) error {
			err := os.Remove(path)
			if err == nil {
				mu.Lock()
				events = append(events, "del:"+filepath.Base(path))
				mu.Unlock()
			}
			return err
		},
		Now: func() time.Time { return now },
		Log: discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		<-checkingInPlac
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	err = runner.RunOnce(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunOnce(ctx) = %v, want context.Canceled", err)
	}

	if cams.HasPausedFallback() {
		t.Fatalf("Step 5 PauseAllContinuousFallback must not run after context cancellation")
	}
	mu.Lock()
	gotEvents := append([]string(nil), events...)
	mu.Unlock()
	if len(gotEvents) != 0 {
		t.Fatalf("expected no deletions or Step 5 pause after cancellation, got %v", gotEvents)
	}

	for _, seg := range []store.Segment{fbInPlace, fbOther, fbOpen, normSeg} {
		if _, err := st.GetSegmentByPath(seg.Path); err != nil {
			t.Fatalf("expected segment %s preserved in DB after cancellation: %v", seg.Path, err)
		}
		if _, err := os.Stat(seg.Path); err != nil {
			t.Fatalf("expected segment %s preserved on disk after cancellation: %v", seg.Path, err)
		}
	}
}

type openCheckHookCameras struct {
	*mockCameras
	onIsOpen func(path string)
}

func (c *openCheckHookCameras) IsOpenSegment(path string) bool {
	if c.onIsOpen != nil {
		c.onIsOpen(path)
	}
	return c.mockCameras.IsOpenSegment(path)
}

type machineController struct {
	m *recorder.Machine
}

func (c *machineController) IsOpenSegment(path string) bool {
	return c.m.IsOpenSegment(path)
}

func (c *machineController) PauseAllContinuousFallback() ([]string, int) {
	closedPath, paused, err := c.m.PauseFallbackAtFloor()
	if err != nil {
		return nil, 0
	}
	var paths []string
	if closedPath != "" {
		paths = append(paths, closedPath)
	}
	if paused {
		return paths, 1
	}
	return paths, 0
}

func (c *machineController) ResumePausedFallback() {
	c.m.ResumeFallbackFromFloor()
}

func (c *machineController) HasPausedFallback() bool {
	return c.m.IsFallbackPausedAtFloor()
}

func (c *machineController) AnyRecordingNormally() bool {
	return c.m.IsRecordingNormally()
}

func testH264Params(t *testing.T) media.Params {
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

func makeTestGOP(p media.Params, startSec int) ringbuf.GOP {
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

func TestRetentionMachineRotateConcurrentStep5NoDeadlock(t *testing.T) {
	storageDir := t.TempDir()
	epoch := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := openTestStore(t, storageDir, 1000)

	if err := st.CreateCamera(store.Camera{ID: "cam1", Name: "Cam 1", Enabled: true}, nil); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	p := testH264Params(t)
	var m *recorder.Machine
	var runner *Runner
	var diskFree atomic.Uint64
	diskFree.Store(200) // at floor (<= 1000)

	w := &segment.Writer{
		Dir:    storageDir,
		Camera: "cam1",
		MaxLen: 2 * time.Second,
		Wall:   func(arrival time.Duration) time.Time { return epoch.Add(arrival) },
		BeforeCreate: func(path string, segStart time.Time, fallback bool) error {
			err := runner.CheckFloor(context.Background())
			if err != nil && !errors.Is(err, ErrFloorReached) {
				return err
			}
			if fallback && m.IsFallbackPausedAtFloor() {
				return recorder.ErrFallbackPausedAtFloor
			}
			_, insErr := st.InsertSegment(store.Segment{
				CameraID: "cam1",
				Path:     path,
				Start:    segStart,
				State:    segment.Open,
				Fallback: fallback,
			})
			return insErr
		},
		OnClose: func(info segment.Info) {
			_ = st.UpdateSegment(info.Path, segment.Closed, info.Duration, true, info.Bytes, false)
		},
	}

	var err error
	m, err = recorder.NewMachine(recorder.Config{
		Mode:         recorder.ModeMotion,
		FallbackMode: recorder.FallbackContinuous,
		Writer:       w,
		Now:          func() time.Time { return epoch },
	})
	if err != nil {
		t.Fatalf("NewMachine: %v", err)
	}
	defer func() { _ = m.Close() }()

	runner, err = NewRunner(Options{
		Store:   st,
		Leases:  finalise.NewLeaseManager(),
		Cameras: &machineController{m: m},
		FreeSpace: func(string) (uint64, error) {
			return diskFree.Load(), nil
		},
		Now: func() time.Time { return epoch },
		Log: discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	if err := m.SetMotionAvailable(false, "motion lost"); err != nil {
		t.Fatalf("SetMotionAvailable: %v", err)
	}

	// Deterministic interleaving: hold Machine.writeMu inside OnGOP rotation while
	// RunOnce Step 5 concurrently invokes PauseFallbackAtFloor() (blocking on writeMu),
	// then proceed to BeforeCreate -> CheckFloor (which must abort via ErrFallbackPausedAtFloor
	// without touching Runner.runMu).
	const rounds = 20
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := range rounds {
				m.ResumeFallbackFromFloor()
				_ = m.OnGOP(makeTestGOP(p, i*2))
				_ = m.OnGOP(makeTestGOP(p, i*2+2))
			}
		}()
		go func() {
			defer wg.Done()
			for range rounds {
				_ = runner.RunOnce(context.Background())
			}
		}()
		wg.Wait()
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock detected between Machine.writeMu and Runner.runMu")
	}

	// Final Step 5 pause must succeed and leave no open fallback segment behind.
	if err := runner.RunOnce(context.Background()); err != nil {
		t.Fatalf("final RunOnce: %v", err)
	}
	if !m.IsFallbackPausedAtFloor() {
		t.Fatalf("expected machine to be paused at floor after final RunOnce")
	}
	if openPath, open := w.OpenPath(); open {
		t.Fatalf("expected no open fallback segment after floor pause, got %s", openPath)
	}
}

func TestRetentionSkipsPendingFinalisingRecoveryAndDeleteLease(t *testing.T) {
	storageDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := openTestStore(t, storageDir, 0)

	if err := st.CreateCamera(store.Camera{
		ID:                 "cam1",
		Name:               "Cam 1",
		Enabled:            true,
		RetentionMaxAgeSec: 3600,
	}, nil); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	expired := now.Add(-2 * time.Hour)
	segBgPending := createSegFile(t, st, storageDir, "cam1", "bg_pending.mp4", expired, 100, segment.Unfinalised, false)
	segFinalising := createSegFile(t, st, storageDir, "cam1", "finalising.mp4", expired.Add(time.Minute), 100, segment.Unfinalised, false)
	segRecovery := createSegFile(t, st, storageDir, "cam1", "recovery.mp4", expired.Add(2*time.Minute), 100, segment.Unfinalised, false)
	segDeleting := createSegFile(t, st, storageDir, "cam1", "deleting.mp4", expired.Add(3*time.Minute), 100, segment.Unfinalised, false)
	segIdleUnfin := createSegFile(t, st, storageDir, "cam1", "idle_unfin.mp4", expired.Add(4*time.Minute), 100, segment.Unfinalised, false)
	segDamaged := createSegFile(t, st, storageDir, "cam1", "damaged.mp4", expired.Add(5*time.Minute), 100, segment.Damaged, false)

	leases := finalise.NewLeaseManager()
	blockQueue := make(chan struct{})
	queueBlocked := make(chan struct{})
	q := finalise.New(finalise.Options{
		Store:  st,
		Leases: leases,
		Limit:  10,
		FinaliseFresh: func(ctx context.Context, path string, r *segment.Record, free segment.FreeSpace) error {
			close(queueBlocked)
			<-blockQueue
			return nil
		},
		Now: func() time.Time { return now },
		Log: discardLogger(),
	})
	defer func() {
		close(blockQueue)
		q.Stop(2 * time.Second)
	}()

	// Block the single queue worker with a dummy fresh segment so segBgPending stays in q.background.
	blocker := createSegFile(t, st, storageDir, "cam1", "blocker.mp4", now.Add(-time.Minute), 100, segment.Open, false)
	q.AddFresh(segment.Info{Path: blocker.Path, Bytes: 100, Duration: time.Second, State: segment.Open, Record: &segment.Record{}})
	<-queueBlocked
	q.EnqueueRecovery([]string{segBgPending.Path})

	_, relFin, ok := leases.TryBeginFinalise(segFinalising.Path)
	if !ok {
		t.Fatalf("TryBeginFinalise failed")
	}
	defer relFin()

	leases.MarkRecovery(segRecovery.Path)
	defer leases.ClearRecovery(segRecovery.Path)

	relDel, err := leases.BeginDelete(context.Background(), segDeleting.Path)
	if err != nil {
		t.Fatalf("BeginDelete failed: %v", err)
	}
	defer relDel()

	runner, err := NewRunner(Options{
		Store:  st,
		Leases: leases,
		Queue:  q,
		Now:    func() time.Time { return now },
		Log:    discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	if err := runner.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	// Protected segments must remain in DB and on disk.
	for _, kept := range []store.Segment{segBgPending, segFinalising, segRecovery, segDeleting} {
		if _, err := st.GetSegmentByPath(kept.Path); err != nil {
			t.Fatalf("expected protected segment %s in DB: %v", kept.Path, err)
		}
		if _, err := os.Stat(kept.Path); err != nil {
			t.Fatalf("expected protected segment %s on disk: %v", kept.Path, err)
		}
	}

	// Idle unfinalised and damaged segments must be deleted.
	for _, gone := range []store.Segment{segIdleUnfin, segDamaged} {
		if _, err := st.GetSegmentByPath(gone.Path); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected %s deleted from DB, got %v", gone.Path, err)
		}
		if _, err := os.Stat(gone.Path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s deleted from disk, got %v", gone.Path, err)
		}
	}
}

func TestRetentionRunnerRunPeriodicAndFloorTicks(t *testing.T) {
	storageDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := openTestStore(t, storageDir, 1000)

	if err := st.CreateCamera(store.Camera{
		ID:                 "cam1",
		Name:               "Cam 1",
		Enabled:            true,
		RetentionMaxAgeSec: 3600,
	}, nil); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	expiredSeg := createSegFile(t, st, storageDir, "cam1", "expired.mp4", now.Add(-2*time.Hour), 100, segment.Closed, false)
	var freeChecks atomic.Int32

	runner, err := NewRunner(Options{
		Store:              st,
		Leases:             finalise.NewLeaseManager(),
		RetentionInterval:  15 * time.Millisecond,
		FloorCheckInterval: 10 * time.Millisecond,
		FreeSpace: func(string) (uint64, error) {
			freeChecks.Add(1)
			return 5000, nil
		},
		Now: func() time.Time { return now },
		Log: discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		runner.Run(ctx)
	}()

	waitFor(t, time.Second, "periodic retention deletes expired segment and floor check ticks", func() bool {
		_, err := st.GetSegmentByPath(expiredSeg.Path)
		return errors.Is(err, store.ErrNotFound) && freeChecks.Load() >= 2
	})

	cancel()
	select {
	case <-runDone:
	case <-time.After(time.Second):
		t.Fatal("Runner.Run did not exit promptly after context cancellation")
	}
}

func TestRetentionCheckStorageErrorsAbort(t *testing.T) {
	storageDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := openTestStore(t, storageDir, 1000)

	if err := st.CreateCamera(store.Camera{
		ID:                 "cam1",
		Name:               "Cam 1",
		Enabled:            true,
		RetentionMaxAgeSec: 3600,
	}, nil); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	expiredSeg := createSegFile(t, st, storageDir, "cam1", "expired.mp4", now.Add(-2*time.Hour), 100, segment.Closed, false)

	errStorage := errors.New("storage marker missing")
	runner, err := NewRunner(Options{
		Store:        st,
		CheckStorage: func() error { return errStorage },
		FreeSpace:    func(string) (uint64, error) { return 100, nil },
		Now:          func() time.Time { return now },
		Log:          discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	if err := runner.RunOnce(context.Background()); !errors.Is(err, errStorage) {
		t.Fatalf("RunOnce = %v, want %v", err, errStorage)
	}
	if err := runner.CheckFloor(context.Background()); !errors.Is(err, errStorage) {
		t.Fatalf("CheckFloor = %v, want %v", err, errStorage)
	}
	if _, err := st.GetSegmentByPath(expiredSeg.Path); err != nil {
		t.Fatalf("expected zero deletions when CheckStorage fails: %v", err)
	}
}

func TestRetentionEdgeCases(t *testing.T) {
	t.Run("custom FallbackMaxAgeSec, preserved events when RetentionMaxAgeSec<=0, unpurged removed cam, MinFreeBytes<=0 resume", func(t *testing.T) {
		storageDir := t.TempDir()
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		st := openTestStore(t, storageDir, 0) // MinFreeBytes <= 0

		// cam_custom_fb: custom FallbackMaxAgeSec = 60s, RetentionMaxAgeSec = 0.
		if err := st.CreateCamera(store.Camera{
			ID:                "cam_custom_fb",
			Name:              "Cam Custom FB",
			Enabled:           true,
			FallbackMaxAgeSec: 60,
		}, nil); err != nil {
			t.Fatalf("CreateCamera cam_custom_fb: %v", err)
		}
		// cam_rem_keep: soft-removed with a non-expired segment -> must NOT be purged yet.
		if err := st.CreateCamera(store.Camera{
			ID:                 "cam_rem_keep",
			Name:               "Cam Rem Keep",
			Enabled:            true,
			RetentionMaxAgeSec: 3600,
		}, nil); err != nil {
			t.Fatalf("CreateCamera cam_rem_keep: %v", err)
		}
		if err := st.MarkCameraRemoved("cam_rem_keep"); err != nil {
			t.Fatalf("MarkCameraRemoved: %v", err)
		}

		fbOld := createSegFile(t, st, storageDir, "cam_custom_fb", "fb_old.mp4", now.Add(-2*time.Minute), 100, segment.Closed, true)
		fbFresh := createSegFile(t, st, storageDir, "cam_custom_fb", "fb_fresh.mp4", now.Add(-30*time.Second), 100, segment.Closed, true)
		remFresh := createSegFile(t, st, storageDir, "cam_rem_keep", "rem_fresh.mp4", now.Add(-10*time.Minute), 100, segment.Closed, false)

		evID, err := st.InsertEvent(store.Event{
			CameraID:  "cam_custom_fb",
			ZoneName:  "yard",
			Start:     now.Add(-48 * time.Hour),
			End:       now.Add(-47 * time.Hour),
			HasEnd:    true,
			PeakScore: 0.9,
		})
		if err != nil {
			t.Fatalf("InsertEvent: %v", err)
		}

		cams := &mockCameras{paused: true}
		runner, err := NewRunner(Options{
			Store:   st,
			Leases:  finalise.NewLeaseManager(),
			Cameras: cams,
			Now:     func() time.Time { return now },
			Log:     discardLogger(),
		})
		if err != nil {
			t.Fatalf("NewRunner: %v", err)
		}

		// CheckFloor with MinFreeBytes <= 0 must resume paused fallback.
		if err := runner.CheckFloor(context.Background()); err != nil {
			t.Fatalf("CheckFloor: %v", err)
		}
		if cams.HasPausedFallback() {
			t.Fatalf("expected CheckFloor with MinFreeBytes<=0 to resume paused fallback")
		}

		// Also verify RunOnce with MinFreeBytes <= 0 resumes paused fallback.
		cams.mu.Lock()
		cams.paused = true
		cams.mu.Unlock()
		if err := runner.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		if cams.HasPausedFallback() {
			t.Fatalf("expected RunOnce with MinFreeBytes<=0 to resume paused fallback")
		}

		if _, err := st.GetSegmentByPath(fbOld.Path); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected fbOld deleted by custom 60s FallbackMaxAgeSec, got %v", err)
		}
		if _, err := st.GetSegmentByPath(fbFresh.Path); err != nil {
			t.Fatalf("expected fbFresh preserved, got %v", err)
		}
		if _, err := st.GetSegmentByPath(remFresh.Path); err != nil {
			t.Fatalf("expected remFresh preserved, got %v", err)
		}
		if _, _, err := st.GetCamera("cam_rem_keep"); err != nil {
			t.Fatalf("soft-removed camera with remaining segments must not be purged: %v", err)
		}
		evs, err := st.ListEventsForRange("cam_custom_fb", now.Add(-72*time.Hour), now)
		if err != nil {
			t.Fatalf("ListEventsForRange: %v", err)
		}
		if len(evs) != 1 || evs[0].ID != evID {
			t.Fatalf("expected event preserved when RetentionMaxAgeSec<=0, got %+v", evs)
		}
	})

	t.Run("huge age seconds do not overflow time.Duration and tmp credit protects RunOnce", func(t *testing.T) {
		storageDir := t.TempDir()
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		st := openTestStore(t, storageDir, 1000)

		if err := st.CreateCamera(store.Camera{
			ID:                 "cam_huge",
			Name:               "Cam Huge",
			Enabled:            true,
			FallbackMaxAgeSec:  math.MaxInt64,
			RetentionMaxAgeSec: math.MaxInt64,
		}, nil); err != nil {
			t.Fatalf("CreateCamera: %v", err)
		}

		fbSeg := createSegFile(t, st, storageDir, "cam_huge", "fb.mp4", now.Add(-1*time.Hour), 200, segment.Closed, true)
		normSeg := createSegFile(t, st, storageDir, "cam_huge", "norm.mp4", now.Add(-1*time.Hour), 200, segment.Closed, false)

		runner, err := NewRunner(Options{
			Store:  st,
			Leases: finalise.NewLeaseManager(),
			FreeSpace: func(string) (uint64, error) {
				return 500, nil // 500 + 600 active temp = 1100 > 1000 floor
			},
			ActiveTempBytes: func() uint64 { return 600 },
			Now:             func() time.Time { return now },
			Log:             discardLogger(),
		})
		if err != nil {
			t.Fatalf("NewRunner: %v", err)
		}

		if err := runner.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		for _, seg := range []store.Segment{fbSeg, normSeg} {
			if _, err := st.GetSegmentByPath(seg.Path); err != nil {
				t.Fatalf("expected segment %s preserved (no duration overflow & tmp credit > floor): %v", seg.Path, err)
			}
		}
	})
}
