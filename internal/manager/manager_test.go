package manager

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/framesource"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/recorder"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
	"github.com/ckir/wardreel/internal/testclip"
)

func openTestEnv(t *testing.T, withMarker bool) (*store.Store, string, string) {
	t.Helper()
	root := t.TempDir()
	storageDir := filepath.Join(root, "storage")
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		t.Fatalf("mkdir storage: %v", err)
	}

	var marker string
	if withMarker {
		var err error
		marker, err = storage.InitMarker(storageDir)
		if err != nil {
			t.Fatalf("InitMarker: %v", err)
		}
	} else {
		marker = "0123456789abcdef0123456789abcdef"
	}

	st, err := store.Open(filepath.Join(root, "wardreel.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	cfg.StorageDir = storageDir
	cfg.StorageMarker = marker
	cfg.SegmentLenSec = 2
	if err := st.UpdateSettings(cfg); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	return st, storageDir, marker
}

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, desc)
}

func closedSegments(t *testing.T, st *store.Store, camID string) []store.Segment {
	t.Helper()
	segs, err := st.ListSegmentsByCamera(camID)
	if err != nil {
		t.Fatalf("ListSegmentsByCamera(%q): %v", camID, err)
	}
	var out []store.Segment
	for _, s := range segs {
		if s.State == segment.Closed {
			out = append(out, s)
		}
	}
	return out
}

func listMP4Files(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".mp4") {
			files = append(files, filepath.Clean(path))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(%q): %v", dir, err)
	}
	return files
}

func TestManagerRecordsMultipleCameras(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv1, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest 1: %v", err)
	}
	defer srv1.Close()

	srv2, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest 2: %v", err)
	}
	defer srv2.Close()

	const secretPass = "SuperSecretCamPass99!"
	st, storageDir, _ := openTestEnv(t, true)
	for _, tc := range []struct {
		id   string
		url  string
		user string
		pass string
	}{
		{"cam1", srv1.URL(), "admin", secretPass},
		{"cam2", srv2.URL(), "", ""},
	} {
		if err := st.CreateCamera(store.Camera{ID: tc.id, Name: tc.id, Enabled: true}, []store.Stream{
			{Role: "main", RTSPURL: tc.url, Username: tc.user, Password: tc.pass, Transport: "tcp"},
		}); err != nil {
			t.Fatalf("CreateCamera(%q): %v", tc.id, err)
		}
	}

	var logBuf safeBuffer
	mgr, err := New(Options{
		Store:               st,
		Log:                 slog.New(slog.NewTextHandler(&logBuf, nil)),
		StoragePollInterval: 50 * time.Millisecond,
		RetryMin:            100 * time.Millisecond,
		RetryMax:            500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitFor(t, 20*time.Second, "both cameras to produce >= 1 closed segment", func() bool {
		return len(closedSegments(t, st, "cam1")) >= 1 && len(closedSegments(t, st, "cam2")) >= 1
	})

	mgr.log.Info("redaction check", "secret", secretPass)
	mgr.Stop()
	// Stop must be idempotent.
	mgr.Stop()

	if strings.Contains(logBuf.String(), secretPass) {
		t.Fatalf("camera password leaked into manager logs")
	}

	status, err := mgr.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !status.StorageAvailable || status.StorageError != "" {
		t.Fatalf("Status = %+v, want StorageAvailable=true, StorageError=\"\"", status)
	}

	files := listMP4Files(t, storageDir)
	if len(files) < 2 {
		t.Fatalf("mp4 files on disc = %d, want >= 2", len(files))
	}

	allRows, err := st.ListAllSegments()
	if err != nil {
		t.Fatalf("ListAllSegments: %v", err)
	}
	byPath := make(map[string]store.Segment, len(allRows))
	for _, r := range allRows {
		byPath[filepath.Clean(r.Path)] = r
	}

	camClosed := map[string]int{}
	for _, p := range files {
		row, ok := byPath[p]
		if !ok {
			t.Errorf("file %q on disc has no SQLite row", p)
			continue
		}
		if row.State != segment.Closed {
			t.Errorf("file %q state = %s, want closed", p, row.State)
		}
		if !row.DurationKnown || row.Duration <= 0 {
			t.Errorf("file %q duration = %s (known=%v), want > 0", p, row.Duration, row.DurationKnown)
		}
		fi, err := os.Stat(p)
		if err != nil {
			t.Errorf("stat %q: %v", p, err)
			continue
		}
		if row.Bytes != fi.Size() {
			t.Errorf("file %q row.Bytes = %d, want file size %d", p, row.Bytes, fi.Size())
		}
		c, err := segment.Classify(p)
		if err != nil || c.Class != segment.ClassClosed {
			t.Errorf("Classify(%q) = %+v, %v; want ClassClosed", p, c, err)
		}
		camClosed[row.CameraID]++
	}
	if camClosed["cam1"] < 1 || camClosed["cam2"] < 1 {
		t.Fatalf("closed files per camera = %v, want >= 1 each", camClosed)
	}
}

func TestManagerStartsPausedWhenStorageMissing(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest: %v", err)
	}
	defer srv.Close()

	st, storageDir, _ := openTestEnv(t, false)
	if err := st.CreateCamera(store.Camera{ID: "cam1", Name: "cam1", Enabled: true}, []store.Stream{
		{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
	}); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	mgr, err := New(Options{
		Store:               st,
		Log:                 discardLogger(),
		StoragePollInterval: 50 * time.Millisecond,
		RetryMin:            100 * time.Millisecond,
		RetryMax:            500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start with missing marker returned error: %v (want nil)", err)
	}
	defer mgr.Stop()

	status, err := mgr.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.StorageAvailable {
		t.Fatalf("StorageAvailable = true, want false")
	}
	if status.StorageError == "" {
		t.Fatalf("StorageError is empty, want non-empty")
	}

	// Let camera stream for > 1 GOP so writer would have tried to open a segment if not paused.
	time.Sleep(1500 * time.Millisecond)

	entries, err := os.ReadDir(storageDir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", storageDir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("storageDir has %d entries while storage is missing, want 0", len(entries))
	}
	segs, err := st.ListAllSegments()
	if err != nil {
		t.Fatalf("ListAllSegments: %v", err)
	}
	if len(segs) != 0 {
		t.Fatalf("segments in DB = %d while storage is missing, want 0", len(segs))
	}
}

func TestManagerPausesOnMidRunStorageLossAndResumes(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest: %v", err)
	}
	defer srv.Close()

	st, storageDir, marker := openTestEnv(t, true)
	if err := st.CreateCamera(store.Camera{ID: "cam1", Name: "cam1", Enabled: true}, []store.Stream{
		{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
	}); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	mgr, err := New(Options{
		Store:               st,
		Log:                 discardLogger(),
		StoragePollInterval: 50 * time.Millisecond,
		RetryMin:            100 * time.Millisecond,
		RetryMax:            500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Stop()

	// Wait for first closed segment.
	waitFor(t, 15*time.Second, "initial closed segment", func() bool {
		return len(closedSegments(t, st, "cam1")) >= 1
	})

	// Delete the marker file mid-run.
	markerPath := filepath.Join(storageDir, storage.MarkerFile)
	if err := os.Remove(markerPath); err != nil {
		t.Fatalf("Remove marker: %v", err)
	}

	// Manager should detect missing storage within one segment (2s + margin).
	waitFor(t, 10*time.Second, "StorageAvailable == false after marker removal", func() bool {
		s, err := mgr.Status()
		return err == nil && !s.StorageAvailable && s.StorageError != ""
	})

	countWhilePaused := len(closedSegments(t, st, "cam1"))

	// Restore marker with the same token.
	if err := os.WriteFile(markerPath, []byte(marker+"\n"), 0o644); err != nil {
		t.Fatalf("restore marker: %v", err)
	}

	// Within a short poll interval, reconciliation runs and recording resumes.
	waitFor(t, 5*time.Second, "StorageAvailable == true after marker restore", func() bool {
		s, err := mgr.Status()
		return err == nil && s.StorageAvailable && s.StorageError == ""
	})

	// New closed segments must be recorded after storage returns.
	waitFor(t, 15*time.Second, "new closed segment after storage returns", func() bool {
		return len(closedSegments(t, st, "cam1")) > countWhilePaused
	})
}

func TestManagerEditRestartsCamera(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srvA, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest A: %v", err)
	}
	srvAClosed := false
	defer func() {
		if !srvAClosed {
			srvA.Close()
		}
	}()

	srvB, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest B: %v", err)
	}
	defer srvB.Close()

	st, _, _ := openTestEnv(t, true)
	cam := store.Camera{ID: "cam1", Name: "Cam A", Enabled: true}
	if err := st.CreateCamera(cam, []store.Stream{
		{Role: "main", RTSPURL: srvA.URL(), Transport: "tcp"},
	}); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	mgr, err := New(Options{
		Store:               st,
		Log:                 discardLogger(),
		StoragePollInterval: 50 * time.Millisecond,
		RetryMin:            100 * time.Millisecond,
		RetryMax:            500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Stop()

	waitFor(t, 15*time.Second, "first segment from server A", func() bool {
		return len(closedSegments(t, st, "cam1")) >= 1
	})

	// Edit camera to point at server B and shut down server A to prove new
	// segments come from server B.
	cam.Name = "Cam B"
	if err := mgr.EditCamera(context.Background(), cam, []store.Stream{
		{Role: "main", RTSPURL: srvB.URL(), Transport: "tcp"},
	}); err != nil {
		t.Fatalf("EditCamera: %v", err)
	}
	srvA.Close()
	srvAClosed = true

	afterEdit := len(closedSegments(t, st, "cam1"))

	waitFor(t, 15*time.Second, "new closed segment from server B", func() bool {
		return len(closedSegments(t, st, "cam1")) > afterEdit
	})
}

func TestManagerRemoveCameraKeepOrDelete(t *testing.T) {
	clip := testclip.Make(t, media.H264)

	t.Run("keep_recordings", func(t *testing.T) {
		srv, err := rtsptest.Start(clip, media.H264, 10)
		if err != nil {
			t.Fatalf("rtsptest: %v", err)
		}
		defer srv.Close()

		st, storageDir, _ := openTestEnv(t, true)
		if err := st.CreateCamera(store.Camera{ID: "cam1", Name: "cam1", Enabled: true}, []store.Stream{
			{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
		}); err != nil {
			t.Fatalf("CreateCamera: %v", err)
		}

		mgr, err := New(Options{
			Store:               st,
			Log:                 discardLogger(),
			StoragePollInterval: 50 * time.Millisecond,
			RetryMin:            100 * time.Millisecond,
			RetryMax:            500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer mgr.Stop()

		waitFor(t, 15*time.Second, "closed segment before remove", func() bool {
			return len(closedSegments(t, st, "cam1")) >= 1
		})

		if err := mgr.RemoveCamera(context.Background(), "cam1", false); err != nil {
			t.Fatalf("RemoveCamera(keep): %v", err)
		}

		cam, _, err := st.GetCamera("cam1")
		if err != nil {
			t.Fatalf("GetCamera after keep-remove: %v", err)
		}
		if !cam.Removed || cam.Enabled {
			t.Fatalf("camera after keep-remove = {Removed:%v Enabled:%v}, want Removed=true Enabled=false", cam.Removed, cam.Enabled)
		}

		segs, err := st.ListSegmentsByCamera("cam1")
		if err != nil {
			t.Fatalf("ListSegmentsByCamera: %v", err)
		}
		if len(segs) == 0 {
			t.Fatalf("expected segments to be kept, got 0")
		}
		files := listMP4Files(t, storageDir)
		if len(files) == 0 {
			t.Fatalf("expected mp4 files to be kept on disc, got 0")
		}

		// Ensure no new segments are created after removal.
		countAfter := len(segs)
		time.Sleep(1500 * time.Millisecond)
		segsLater, err := st.ListSegmentsByCamera("cam1")
		if err != nil {
			t.Fatalf("ListSegmentsByCamera later: %v", err)
		}
		if len(segsLater) != countAfter {
			t.Fatalf("segments grew from %d to %d after removal", countAfter, len(segsLater))
		}
	})

	t.Run("delete_recordings", func(t *testing.T) {
		srv, err := rtsptest.Start(clip, media.H264, 10)
		if err != nil {
			t.Fatalf("rtsptest: %v", err)
		}
		defer srv.Close()

		st, storageDir, _ := openTestEnv(t, true)
		if err := st.CreateCamera(store.Camera{ID: "cam1", Name: "cam1", Enabled: true}, []store.Stream{
			{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
		}); err != nil {
			t.Fatalf("CreateCamera: %v", err)
		}

		mgr, err := New(Options{
			Store:               st,
			Log:                 discardLogger(),
			StoragePollInterval: 50 * time.Millisecond,
			RetryMin:            100 * time.Millisecond,
			RetryMax:            500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer mgr.Stop()

		waitFor(t, 15*time.Second, "closed segment before delete-remove", func() bool {
			return len(closedSegments(t, st, "cam1")) >= 1
		})

		if err := mgr.RemoveCamera(context.Background(), "cam1", true); err != nil {
			t.Fatalf("RemoveCamera(delete): %v", err)
		}

		if _, _, err := st.GetCamera("cam1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("GetCamera after delete-remove = %v, want store.ErrNotFound", err)
		}
		segs, err := st.ListSegmentsByCamera("cam1")
		if err != nil {
			t.Fatalf("ListSegmentsByCamera: %v", err)
		}
		if len(segs) != 0 {
			t.Fatalf("segments in DB = %d after delete-remove, want 0", len(segs))
		}
		files := listMP4Files(t, storageDir)
		if len(files) != 0 {
			t.Fatalf("mp4 files on disc = %d after delete-remove, want 0 (%v)", len(files), files)
		}
	})

	t.Run("delete_recordings_refused_when_storage_missing", func(t *testing.T) {
		srv, err := rtsptest.Start(clip, media.H264, 10)
		if err != nil {
			t.Fatalf("rtsptest: %v", err)
		}
		defer srv.Close()

		st, storageDir, _ := openTestEnv(t, true)
		if err := st.CreateCamera(store.Camera{ID: "cam1", Name: "cam1", Enabled: true}, []store.Stream{
			{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
		}); err != nil {
			t.Fatalf("CreateCamera: %v", err)
		}

		mgr, err := New(Options{
			Store:               st,
			Log:                 discardLogger(),
			StoragePollInterval: 50 * time.Millisecond,
			RetryMin:            100 * time.Millisecond,
			RetryMax:            500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer mgr.Stop()

		waitFor(t, 15*time.Second, "closed segment before missing-storage remove", func() bool {
			return len(closedSegments(t, st, "cam1")) >= 1
		})

		if err := os.Remove(filepath.Join(storageDir, storage.MarkerFile)); err != nil {
			t.Fatalf("Remove marker: %v", err)
		}

		err = mgr.RemoveCamera(context.Background(), "cam1", true)
		if !errors.Is(err, storage.ErrMissing) {
			t.Fatalf("RemoveCamera(delete) with missing storage = %v, want storage.ErrMissing", err)
		}

		if _, _, err := st.GetCamera("cam1"); err != nil {
			t.Fatalf("GetCamera after refused delete-remove: %v (want camera preserved)", err)
		}
		segs, err := st.ListSegmentsByCamera("cam1")
		if err != nil {
			t.Fatalf("ListSegmentsByCamera: %v", err)
		}
		if len(segs) == 0 {
			t.Fatalf("expected segment rows to remain intact when delete is refused, got 0")
		}
		files := listMP4Files(t, storageDir)
		if len(files) == 0 {
			t.Fatalf("expected mp4 files to remain intact when delete is refused, got 0")
		}
	})
}

func makeMotionClip(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found; skipping")
	}
	out := filepath.Join(t.TempDir(), "motion_clip.h264")
	args := []string{
		"-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=#202020:s=320x180:r=10:d=12",
		"-f", "lavfi", "-i", "color=c=white:s=80x80:r=10:d=12",
		"-filter_complex", "[0:v][1:v]overlay=x='20+80*(t-5)':y=50:enable='between(t,5,7)':shortest=1",
		"-c:v", "libx264", "-g", "10", "-keyint_min", "10", "-bf", "0",
		"-pix_fmt", "yuv420p", "-bsf:v", "h264_metadata=aud=insert", "-f", "h264", out,
	}
	if b, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg makeMotionClip: %v\n%s", err, b)
	}
	return out
}

func TestManagerMotionTriggeredRecordingEndToEnd(t *testing.T) {
	clip := makeMotionClip(t)
	st, storageDir, _ := openTestEnv(t, true)
	cfg, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	cfg.SegmentLenSec = 10
	if err := st.UpdateSettings(cfg); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	mainSrv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest main: %v", err)
	}
	defer mainSrv.Close()

	subSrv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest sub: %v", err)
	}
	defer subSrv.Close()
	clipStart := time.Now()

	cam := store.Camera{
		ID:                   "cam1",
		Name:                 "Motion Cam",
		Enabled:              true,
		RecordMode:           "motion",
		FallbackMode:         "continuous",
		MotionMode:           "full",
		MotionPixelThreshold: 25,
		MotionZonePercent:    1.0,
		MotionStartDelayMs:   300,
		MotionStopQuietMs:    1000,
		PreTriggerSec:        2,
		PostTriggerSec:       2,
		BufferSpanSec:        10,
	}
	if err := st.CreateCamera(cam, []store.Stream{
		{Role: "main", RTSPURL: mainSrv.URL(), Transport: "tcp"},
		{Role: "sub", RTSPURL: subSrv.URL(), Transport: "tcp"},
	}); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	if err := st.ReplaceZones("cam1", []store.Zone{
		{
			CameraID:   "cam1",
			Name:       "center",
			PointsJSON: `[[0.05,0.1],[0.95,0.1],[0.95,0.9],[0.05,0.9]]`,
			Mode:       "include",
		},
	}); err != nil {
		t.Fatalf("ReplaceZones: %v", err)
	}

	mgr, err := New(Options{
		Store:               st,
		DataDir:             t.TempDir(),
		Log:                 discardLogger(),
		StoragePollInterval: 50 * time.Millisecond,
		RetryMin:            100 * time.Millisecond,
		RetryMax:            500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Stop()

	// Verify status reports FFmpegAvailable and connected H.264 camera.
	waitFor(t, 10*time.Second, "FFmpegAvailable and cam1 connected", func() bool {
		s, err := mgr.Status()
		if err != nil || !s.FFmpegAvailable {
			return false
		}
		cs, ok := s.Cameras["cam1"]
		return ok && cs.Connected && cs.Codec == "h264"
	})

	// Verify JPEG snapshot succeeds once keyframe is buffered.
	var jpg []byte
	waitFor(t, 10*time.Second, "Snapshot returns valid JPEG", func() bool {
		b, serr := mgr.Snapshot(context.Background(), "cam1")
		if serr != nil {
			return false
		}
		jpg = b
		return true
	})
	img, err := jpeg.Decode(bytes.NewReader(jpg))
	if err != nil {
		t.Fatalf("jpeg.Decode snapshot: %v", err)
	}
	if img.Bounds().Dx() != 320 || img.Bounds().Dy() != 180 {
		t.Fatalf("snapshot dimensions = %dx%d, want 320x180", img.Bounds().Dx(), img.Bounds().Dy())
	}

	// Wait for motion event to start and finish (HasEnd == true) and segment to close.
	var finishedEv store.Event
	waitFor(t, 30*time.Second, "finished motion event", func() bool {
		evs, err := st.ListEventsForRange("cam1", clipStart.Add(-time.Second), time.Now().Add(time.Minute))
		if err != nil {
			return false
		}
		for _, ev := range evs {
			if ev.HasEnd && ev.ZoneName == "center" {
				finishedEv = ev
				return true
			}
		}
		return false
	})

	var closedSegs []store.Segment
	waitFor(t, 20*time.Second, "closed motion-triggered segments covering post-trigger", func() bool {
		closedSegs = closedSegments(t, st, "cam1")
		if len(closedSegs) == 0 {
			return false
		}
		last := closedSegs[len(closedSegs)-1]
		return last.Start.Add(last.Duration).After(finishedEv.End)
	})

	// Verify event start timestamp is within the 2s motion lag bound of when the
	// moving box appeared (~5s into the 12s looping clip).
	const (
		boxOffset = 5 * time.Second
		clipLen   = 12 * time.Second
	)
	pass := int(math.Max(0, math.Round(float64(finishedEv.Start.Sub(clipStart)-boxOffset)/float64(clipLen))))
	boxAppear := clipStart.Add(boxOffset + time.Duration(pass)*clipLen)
	lag := finishedEv.Start.Sub(boxAppear)
	if lag < -750*time.Millisecond || lag > 2*time.Second {
		t.Fatalf("motion event start lag = %s (event=%s, boxAppear=%s, pass=%d), want within [-750ms, 2s]", lag, finishedEv.Start, boxAppear, pass)
	}

	// Verify pre-trigger footage was included and segments are normal (non-fallback) finalised MP4s.
	for _, s := range closedSegs {
		if s.Fallback {
			t.Fatalf("expected normal recording segment, got fallback: %+v", s)
		}
		if _, err := os.Stat(s.Path); err != nil {
			t.Fatalf("stat closed segment %q: %v", s.Path, err)
		}
	}
	firstSeg := closedSegs[0]
	preCaptured := finishedEv.Start.Sub(firstSeg.Start)
	if preCaptured < 1500*time.Millisecond {
		t.Fatalf("first segment start %s did not capture pre-trigger before event start %s (diff=%s)", firstSeg.Start, finishedEv.Start, preCaptured)
	}
	lastSeg := closedSegs[len(closedSegs)-1]
	if !lastSeg.Start.Add(lastSeg.Duration).After(finishedEv.End) {
		t.Fatalf("last segment [%s, +%s] did not cover post-trigger past event end %s", lastSeg.Start, lastSeg.Duration, finishedEv.End)
	}
	if files := listMP4Files(t, storageDir); len(files) < 1 {
		t.Fatalf("expected >= 1 mp4 file in storageDir, got 0")
	}

	sysStatus, err := mgr.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !sysStatus.FFmpegAvailable || sysStatus.FFmpegError != "" {
		t.Fatalf("SystemStatus FFmpeg = (%v, %q), want (true, \"\")", sysStatus.FFmpegAvailable, sysStatus.FFmpegError)
	}
	cs, ok := sysStatus.Cameras["cam1"]
	if !ok {
		t.Fatalf("missing cam1 in Status().Cameras")
	}
	if cs.MotionState != "quiet" && cs.MotionState != "active" {
		t.Fatalf("cam1 MotionState = %q, want quiet or active", cs.MotionState)
	}
}

func TestManagerFallbackAndFloorEndToEnd(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srvMotion, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest motion: %v", err)
	}
	defer srvMotion.Close()

	srvNormal, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest normal: %v", err)
	}
	defer srvNormal.Close()

	st, storageDir, _ := openTestEnv(t, true)
	const (
		floorBytes   uint64 = 500 << 20 // 500 MiB
		resumeMargin uint64 = 100 << 20 // 100 MiB
	)
	cfg, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	cfg.SegmentLenSec = 2
	cfg.MinFreeBytes = int64(floorBytes)
	if err := st.UpdateSettings(cfg); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	if err := st.CreateCamera(store.Camera{
		ID:           "cam-motion",
		Name:         "Motion Fallback Cam",
		Enabled:      true,
		RecordMode:   "motion",
		FallbackMode: "continuous",
		MotionMode:   "full",
	}, []store.Stream{
		{Role: "main", RTSPURL: srvMotion.URL(), Transport: "tcp"},
	}); err != nil {
		t.Fatalf("CreateCamera cam-motion: %v", err)
	}
	if err := st.CreateCamera(store.Camera{
		ID:         "cam-normal",
		Name:       "Normal Cam",
		Enabled:    true,
		RecordMode: "continuous",
	}, []store.Stream{
		{Role: "main", RTSPURL: srvNormal.URL(), Transport: "tcp"},
	}); err != nil {
		t.Fatalf("CreateCamera cam-normal: %v", err)
	}

	var freeBytes atomic.Uint64
	freeBytes.Store(10 << 30) // 10 GiB

	mgr, err := New(Options{
		Store:   st,
		DataDir: t.TempDir(),
		Log:     discardLogger(),
		ProbeFFmpeg: func(_ context.Context, _ string) (framesource.FFmpegInfo, error) {
			return framesource.FFmpegInfo{}, errors.New("ffmpeg unavailable in test")
		},
		FreeSpace: func(_ string) (uint64, error) {
			return freeBytes.Load(), nil
		},
		StoragePollInterval: 50 * time.Millisecond,
		RetentionInterval:   300 * time.Millisecond,
		FloorCheckInterval:  100 * time.Millisecond,
		ResumeMargin:        resumeMargin,
		RetryMin:            100 * time.Millisecond,
		RetryMax:            500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Stop()

	// Snapshot must return an error when FFmpeg is unavailable.
	if _, err := mgr.Snapshot(context.Background(), "cam-normal"); err == nil {
		t.Fatalf("Snapshot with unavailable FFmpeg succeeded, want error")
	}

	// Wait for both cameras to produce closed segments (-fb.mp4 for cam-motion).
	waitFor(t, 15*time.Second, "fallback and normal closed segments", func() bool {
		return len(closedSegments(t, st, "cam-motion")) >= 1 && len(closedSegments(t, st, "cam-normal")) >= 1
	})

	fbSegs := closedSegments(t, st, "cam-motion")
	for _, s := range fbSegs {
		if !s.Fallback || !strings.HasSuffix(s.Path, "-fb.mp4") {
			t.Fatalf("expected -fb.mp4 fallback segment, got %+v", s)
		}
	}

	status, err := mgr.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.FFmpegAvailable || status.FFmpegError == "" {
		t.Fatalf("FFmpeg status = (%v, %q), want (false, non-empty)", status.FFmpegAvailable, status.FFmpegError)
	}
	cm, ok := status.Cameras["cam-motion"]
	if !ok {
		t.Fatalf("missing cam-motion status")
	}
	if cm.MotionState != "unavailable" {
		t.Fatalf("cam-motion MotionState = %q, want unavailable", cm.MotionState)
	}
	if cm.RecordingState != recorder.StateFallbackContinuous {
		t.Fatalf("cam-motion RecordingState = %q, want %q", cm.RecordingState, recorder.StateFallbackContinuous)
	}
	if cm.FallbackStartedAt.IsZero() {
		t.Fatalf("cam-motion FallbackStartedAt is zero, want set")
	}
	if cm.FallbackBytes <= 0 {
		t.Fatalf("cam-motion FallbackBytes = %d, want > 0", cm.FallbackBytes)
	}
	if !slices.Contains(cm.Warnings, "fallback in effect") {
		t.Fatalf("cam-motion Warnings = %v, want to contain \"fallback in effect\"", cm.Warnings)
	}

	// Drop mocked free space to floor: closed fallback segments must be deleted
	// and cam-motion must transition to fallback paused at the floor.
	freeBytes.Store(floorBytes)

	waitFor(t, 10*time.Second, "cam-motion paused at floor and fallback segments deleted", func() bool {
		s, err := mgr.Status()
		if err != nil {
			return false
		}
		if !s.FloorPaused {
			return false
		}
		cs := s.Cameras["cam-motion"]
		if cs.RecordingState != recorder.StateFallbackPausedFloor {
			return false
		}
		segs, err := st.ListSegmentsByCamera("cam-motion")
		return err == nil && len(segs) == 0
	})

	// Raise slightly above floor (below floor + ResumeMargin) to model Step 5
	// freeing the open fallback segment: cam-motion must remain paused (hysteresis)
	// while cam-normal continues recording and preserves its closed segments.
	countBefore := len(closedSegments(t, st, "cam-normal"))
	freeBytes.Store(floorBytes + resumeMargin/2)
	waitFor(t, 15*time.Second, "cam-normal records new closed segment during hysteresis", func() bool {
		return len(closedSegments(t, st, "cam-normal")) > countBefore
	})

	sMid, err := mgr.Status()
	if err != nil {
		t.Fatalf("Status mid-hysteresis: %v", err)
	}
	if !sMid.FloorPaused {
		t.Fatalf("SystemStatus.FloorPaused = false during hysteresis band, want true")
	}
	if sMid.Cameras["cam-motion"].RecordingState != recorder.StateFallbackPausedFloor {
		t.Fatalf("cam-motion exited floor pause prematurely below resume margin: %q", sMid.Cameras["cam-motion"].RecordingState)
	}
	if sMid.Cameras["cam-normal"].RecordingState != recorder.StateRecording {
		t.Fatalf("cam-normal RecordingState = %q, want %q", sMid.Cameras["cam-normal"].RecordingState, recorder.StateRecording)
	}
	if segs, err := st.ListSegmentsByCamera("cam-motion"); err != nil || len(segs) != 0 {
		t.Fatalf("cam-motion created fallback segments while floor paused: len=%d err=%v", len(segs), err)
	}

	// Raise free space above floor + ResumeMargin: cam-motion must resume continuous fallback.
	freeBytes.Store(floorBytes + resumeMargin + (50 << 20))

	waitFor(t, 10*time.Second, "cam-motion resumes continuous fallback", func() bool {
		s, err := mgr.Status()
		if err != nil {
			return false
		}
		cs := s.Cameras["cam-motion"]
		return !s.FloorPaused && cs.RecordingState == recorder.StateFallbackContinuous
	})

	waitFor(t, 15*time.Second, "cam-motion writes new closed -fb.mp4 after resume", func() bool {
		return len(closedSegments(t, st, "cam-motion")) >= 1
	})

	// Verify -fb.mp4 exists on disk for cam-motion.
	var hasFBFile bool
	for _, f := range listMP4Files(t, storageDir) {
		if strings.HasSuffix(f, "-fb.mp4") {
			hasFBFile = true
			break
		}
	}
	if !hasFBFile {
		t.Fatalf("expected at least one -fb.mp4 file on disk after fallback resume")
	}
}

type mockFrameSource struct {
	frames   chan framesource.Frame
	onStatus func(framesource.Status)
	once     sync.Once

	mu     sync.Mutex
	closed bool
	status framesource.Status
}

func newMockFrameSource(onStatus func(framesource.Status)) *mockFrameSource {
	return &mockFrameSource{
		frames:   make(chan framesource.Frame, 16),
		onStatus: onStatus,
		status:   framesource.Status{Available: true},
	}
}

func (m *mockFrameSource) Frames() <-chan framesource.Frame { return m.frames }

func (m *mockFrameSource) Status() framesource.Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *mockFrameSource) Close() error {
	m.once.Do(func() {
		m.mu.Lock()
		m.closed = true
		m.mu.Unlock()
		close(m.frames)
	})
	return nil
}

func (m *mockFrameSource) pushFrame(f framesource.Frame) {
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if !closed {
		m.frames <- f
	}
}

func (m *mockFrameSource) setStatus(st framesource.Status) {
	m.mu.Lock()
	m.status = st
	m.mu.Unlock()
	if m.onStatus != nil {
		m.onStatus(st)
	}
}

func makeGrayFrame(w, h int, bg, box byte, at time.Time) framesource.Frame {
	gray := make([]byte, w*h)
	for i := range gray {
		gray[i] = bg
	}
	if box != bg {
		for y := h / 4; y < 3*h/4; y++ {
			for x := w / 4; x < 3*w/4; x++ {
				gray[y*w+x] = box
			}
		}
	}
	return framesource.Frame{Width: w, Height: h, Gray: gray, Arrival: at}
}

func TestManagerKeyframeModeAndWarnings(t *testing.T) {
	clip := makeMotionClip(t)
	st, _, _ := openTestEnv(t, true)
	cfg, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	cfg.SegmentLenSec = 4
	if err := st.UpdateSettings(cfg); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest: %v", err)
	}
	defer srv.Close()

	// BufferSpanSec (2s) < PreTriggerSec (2s) + (kf 1s + 1s = 2s) once KeyframeInterval is measured.
	if err := st.CreateCamera(store.Camera{
		ID:                   "cam1",
		Name:                 "Keyframe Cam",
		Enabled:              true,
		RecordMode:           "motion",
		FallbackMode:         "continuous",
		MotionMode:           "keyframe",
		MotionPixelThreshold: 25,
		MotionZonePercent:    1.0,
		MotionStopQuietMs:    1000,
		PreTriggerSec:        2,
		PostTriggerSec:       1,
		BufferSpanSec:        2,
	}, []store.Stream{
		{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
	}); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	mgr, err := New(Options{
		Store:               st,
		DataDir:             t.TempDir(),
		Log:                 discardLogger(),
		StoragePollInterval: 50 * time.Millisecond,
		RetryMin:            100 * time.Millisecond,
		RetryMax:            500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Stop()

	waitFor(t, 15*time.Second, "pre-trigger cannot be met warning in keyframe mode", func() bool {
		s, err := mgr.Status()
		if err != nil {
			return false
		}
		cs, ok := s.Cameras["cam1"]
		return ok && slices.Contains(cs.Warnings, "pre-trigger cannot be met")
	})

	waitFor(t, 25*time.Second, "keyframe-mode motion closed segment", func() bool {
		for _, seg := range closedSegments(t, st, "cam1") {
			if !seg.Fallback {
				return true
			}
		}
		return false
	})
}

func TestManagerMotionRecoveryFromUnavailable(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest: %v", err)
	}
	defer srv.Close()

	st, _, _ := openTestEnv(t, true)
	if err := st.CreateCamera(store.Camera{
		ID:                   "cam1",
		Name:                 "Recovery Cam",
		Enabled:              true,
		RecordMode:           "motion",
		FallbackMode:         "continuous",
		MotionMode:           "full",
		MotionPixelThreshold: 25,
		MotionZonePercent:    1.0,
		MotionStartDelayMs:   100,
		MotionStopQuietMs:    500,
		PreTriggerSec:        1,
		PostTriggerSec:       1,
		BufferSpanSec:        10,
	}, []store.Stream{
		{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
	}); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	var (
		srcMu sync.Mutex
		src   *mockFrameSource
	)
	mgr, err := New(Options{
		Store:   st,
		DataDir: t.TempDir(),
		Log:     discardLogger(),
		ProbeFFmpeg: func(_ context.Context, _ string) (framesource.FFmpegInfo, error) {
			return framesource.FFmpegInfo{Path: "ffmpeg", HasH264: true}, nil
		},
		FrameSourceFactory: func(_ store.Camera, _ *ringbuf.Buffer, _ framesource.FFmpegInfo, _ error, _ func() bool, onStatus func(framesource.Status)) (framesource.Source, error) {
			s := newMockFrameSource(onStatus)
			srcMu.Lock()
			src = s
			srcMu.Unlock()
			return s, nil
		},
		StoragePollInterval: 50 * time.Millisecond,
		RetryMin:            100 * time.Millisecond,
		RetryMax:            500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Stop()

	waitFor(t, 10*time.Second, "cam1 connected and mock frame source ready", func() bool {
		s, err := mgr.Status()
		if err != nil {
			return false
		}
		srcMu.Lock()
		ready := src != nil
		srcMu.Unlock()
		return ready && s.Cameras["cam1"].Connected
	})

	// Wait a bit so mainBuf accumulates pre-trigger GOPs.
	time.Sleep(1500 * time.Millisecond)

	t0 := time.Now()
	src.pushFrame(makeGrayFrame(32, 32, 20, 20, t0))
	src.pushFrame(makeGrayFrame(32, 32, 20, 20, t0.Add(50*time.Millisecond)))
	src.pushFrame(makeGrayFrame(32, 32, 20, 240, t0.Add(100*time.Millisecond)))
	src.pushFrame(makeGrayFrame(32, 32, 20, 240, t0.Add(250*time.Millisecond)))

	// Verify open event exists and MotionState is active.
	waitFor(t, 5*time.Second, "open motion event and active state", func() bool {
		s, err := mgr.Status()
		if err != nil || s.Cameras["cam1"].MotionState != "active" {
			return false
		}
		evs, err := st.ListEventsForRange("cam1", t0.Add(-time.Second), time.Now().Add(time.Minute))
		return err == nil && len(evs) == 1 && !evs[0].HasEnd
	})

	// Transition motion unavailable: active detector + DB event must flush immediately
	// and fallback recording must start.
	src.setStatus(framesource.Status{Available: false, Reason: "decoder crashed"})

	waitFor(t, 10*time.Second, "open event flushed and fallback segment closed", func() bool {
		s, err := mgr.Status()
		if err != nil {
			return false
		}
		cs := s.Cameras["cam1"]
		if cs.MotionState != "unavailable" || cs.RecordingState != recorder.StateFallbackContinuous {
			return false
		}
		evs, err := st.ListEventsForRange("cam1", t0.Add(-time.Second), time.Now().Add(time.Minute))
		if err != nil || len(evs) != 1 || !evs[0].HasEnd {
			return false
		}
		for _, seg := range closedSegments(t, st, "cam1") {
			if seg.Fallback {
				return true
			}
		}
		return false
	})

	// Recover motion detection: fallback must stop and new motion event triggers normal segment.
	src.setStatus(framesource.Status{Available: true})
	waitFor(t, 5*time.Second, "motion state returns to quiet", func() bool {
		s, err := mgr.Status()
		return err == nil && s.Cameras["cam1"].MotionState == "quiet"
	})

	t1 := time.Now()
	src.pushFrame(makeGrayFrame(32, 32, 20, 20, t1))
	src.pushFrame(makeGrayFrame(32, 32, 20, 20, t1.Add(50*time.Millisecond)))
	src.pushFrame(makeGrayFrame(32, 32, 20, 240, t1.Add(100*time.Millisecond)))
	src.pushFrame(makeGrayFrame(32, 32, 20, 240, t1.Add(250*time.Millisecond)))
	// Feed enough static frames so running-average bg decays back within
	// PixelThreshold and MotionStopQuietMs (500ms) elapses cleanly.
	for i := 0; i < 25; i++ {
		src.pushFrame(makeGrayFrame(32, 32, 20, 20, t1.Add(time.Duration(350+i*50)*time.Millisecond)))
	}

	waitFor(t, 15*time.Second, "second finished motion event and normal segment after recovery", func() bool {
		evs, err := st.ListEventsForRange("cam1", t0.Add(-time.Second), time.Now().Add(time.Minute))
		if err != nil || len(evs) < 2 || !evs[1].HasEnd {
			return false
		}
		for _, seg := range closedSegments(t, st, "cam1") {
			if !seg.Fallback {
				return true
			}
		}
		return false
	})
}

func TestManagerMotionModesAndSubStreamFallback(t *testing.T) {
	t.Run("main_only_motion", func(t *testing.T) {
		clip := makeMotionClip(t)
		st, _, _ := openTestEnv(t, true)
		cfg, _ := st.GetSettings()
		cfg.SegmentLenSec = 8
		if err := st.UpdateSettings(cfg); err != nil {
			t.Fatalf("UpdateSettings: %v", err)
		}

		srv, err := rtsptest.Start(clip, media.H264, 10)
		if err != nil {
			t.Fatalf("rtsptest: %v", err)
		}
		defer srv.Close()

		start := time.Now()
		if err := st.CreateCamera(store.Camera{
			ID:                   "cam1",
			Enabled:              true,
			RecordMode:           "motion",
			MotionMode:           "full",
			MotionPixelThreshold: 25,
			MotionZonePercent:    1.0,
			MotionStartDelayMs:   200,
			MotionStopQuietMs:    500,
			PreTriggerSec:        1,
			PostTriggerSec:       1,
			BufferSpanSec:        10,
		}, []store.Stream{
			{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
		}); err != nil {
			t.Fatalf("CreateCamera: %v", err)
		}

		mgr, err := New(Options{
			Store:               st,
			DataDir:             t.TempDir(),
			Log:                 discardLogger(),
			StoragePollInterval: 50 * time.Millisecond,
			RetryMin:            100 * time.Millisecond,
			RetryMax:            500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer mgr.Stop()

		waitFor(t, 25*time.Second, "main-only motion event and closed normal segment", func() bool {
			evs, err := st.ListEventsForRange("cam1", start.Add(-time.Second), time.Now().Add(time.Minute))
			if err != nil || len(evs) == 0 || !evs[0].HasEnd {
				return false
			}
			for _, seg := range closedSegments(t, st, "cam1") {
				if !seg.Fallback {
					return true
				}
			}
			return false
		})
	})

	t.Run("motion_disabled_and_fallback_pause", func(t *testing.T) {
		clip := testclip.Make(t, media.H264)
		srv1, err := rtsptest.Start(clip, media.H264, 10)
		if err != nil {
			t.Fatalf("rtsptest 1: %v", err)
		}
		defer srv1.Close()
		srv2, err := rtsptest.Start(clip, media.H264, 10)
		if err != nil {
			t.Fatalf("rtsptest 2: %v", err)
		}
		defer srv2.Close()

		st, _, _ := openTestEnv(t, true)
		if err := st.CreateCamera(store.Camera{
			ID:           "cam-pause",
			Enabled:      true,
			RecordMode:   "motion",
			FallbackMode: "pause",
			MotionMode:   "disabled",
		}, []store.Stream{
			{Role: "main", RTSPURL: srv1.URL(), Transport: "tcp"},
		}); err != nil {
			t.Fatalf("CreateCamera cam-pause: %v", err)
		}
		if err := st.CreateCamera(store.Camera{
			ID:           "cam-fb",
			Enabled:      true,
			RecordMode:   "motion",
			FallbackMode: "continuous",
			MotionMode:   "disabled",
		}, []store.Stream{
			{Role: "main", RTSPURL: srv2.URL(), Transport: "tcp"},
		}); err != nil {
			t.Fatalf("CreateCamera cam-fb: %v", err)
		}

		mgr, err := New(Options{
			Store:               st,
			DataDir:             t.TempDir(),
			Log:                 discardLogger(),
			StoragePollInterval: 50 * time.Millisecond,
			RetryMin:            100 * time.Millisecond,
			RetryMax:            500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer mgr.Stop()

		waitFor(t, 15*time.Second, "cam-fb writes closed -fb.mp4 and cam-pause stays paused", func() bool {
			return len(closedSegments(t, st, "cam-fb")) >= 1
		})

		s, err := mgr.Status()
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		cp := s.Cameras["cam-pause"]
		if cp.MotionState != "disabled" || cp.RecordingState != recorder.StateFallbackPausedSetting {
			t.Fatalf("cam-pause = (%q, %q), want (disabled, %q)", cp.MotionState, cp.RecordingState, recorder.StateFallbackPausedSetting)
		}
		if !slices.Contains(cp.Warnings, "fallback in effect") {
			t.Fatalf("cam-pause Warnings = %v, want fallback in effect", cp.Warnings)
		}
		if segs, err := st.ListSegmentsByCamera("cam-pause"); err != nil || len(segs) != 0 {
			t.Fatalf("cam-pause segments = %d (err=%v), want 0", len(segs), err)
		}

		cf := s.Cameras["cam-fb"]
		if cf.MotionState != "disabled" || cf.RecordingState != recorder.StateFallbackContinuous {
			t.Fatalf("cam-fb = (%q, %q), want (disabled, %q)", cf.MotionState, cf.RecordingState, recorder.StateFallbackContinuous)
		}
		if !slices.Contains(cf.Warnings, "fallback in effect") {
			t.Fatalf("cam-fb Warnings = %v, want fallback in effect", cf.Warnings)
		}
	})

	t.Run("continuous_with_motion_events", func(t *testing.T) {
		clip := makeMotionClip(t)
		srv, err := rtsptest.Start(clip, media.H264, 10)
		if err != nil {
			t.Fatalf("rtsptest: %v", err)
		}
		defer srv.Close()

		st, _, _ := openTestEnv(t, true)
		start := time.Now()
		if err := st.CreateCamera(store.Camera{
			ID:                   "cam1",
			Enabled:              true,
			RecordMode:           "continuous",
			MotionMode:           "full",
			MotionPixelThreshold: 25,
			MotionZonePercent:    1.0,
			MotionStartDelayMs:   200,
			MotionStopQuietMs:    500,
		}, []store.Stream{
			{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
		}); err != nil {
			t.Fatalf("CreateCamera: %v", err)
		}

		mgr, err := New(Options{
			Store:               st,
			DataDir:             t.TempDir(),
			Log:                 discardLogger(),
			StoragePollInterval: 50 * time.Millisecond,
			RetryMin:            100 * time.Millisecond,
			RetryMax:            500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer mgr.Stop()

		waitFor(t, 25*time.Second, "continuous closed segment and indexed motion event", func() bool {
			if len(closedSegments(t, st, "cam1")) < 1 {
				return false
			}
			evs, err := st.ListEventsForRange("cam1", start.Add(-time.Second), time.Now().Add(time.Minute))
			return err == nil && len(evs) >= 1 && evs[0].HasEnd
		})
	})

	t.Run("dead_sub_stream_live_main_fallback", func(t *testing.T) {
		clip := testclip.Make(t, media.H264)
		mainSrv, err := rtsptest.Start(clip, media.H264, 10)
		if err != nil {
			t.Fatalf("rtsptest main: %v", err)
		}
		defer mainSrv.Close()

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		subAddr := ln.Addr().String()
		_ = ln.Close()

		st, _, _ := openTestEnv(t, true)
		if err := st.CreateCamera(store.Camera{
			ID:           "cam1",
			Enabled:      true,
			RecordMode:   "motion",
			FallbackMode: "continuous",
			MotionMode:   "full",
		}, []store.Stream{
			{Role: "main", RTSPURL: mainSrv.URL(), Transport: "tcp"},
			{Role: "sub", RTSPURL: "rtsp://" + subAddr + "/stream", Transport: "tcp"},
		}); err != nil {
			t.Fatalf("CreateCamera: %v", err)
		}

		mgr, err := New(Options{
			Store:               st,
			DataDir:             t.TempDir(),
			Log:                 discardLogger(),
			StoragePollInterval: 50 * time.Millisecond,
			SubStreamWatchdog:   250 * time.Millisecond,
			SubStreamReturnHold: 250 * time.Millisecond,
			RetryMin:            50 * time.Millisecond,
			RetryMax:            150 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer mgr.Stop()

		waitFor(t, 15*time.Second, "dead sub-stream triggers fallback while main connected", func() bool {
			s, err := mgr.Status()
			if err != nil {
				return false
			}
			cs := s.Cameras["cam1"]
			if !cs.Connected || cs.MotionState != "unavailable" || cs.RecordingState != recorder.StateFallbackContinuous {
				return false
			}
			hasSubWarn := false
			for _, w := range cs.Warnings {
				if strings.HasPrefix(w, "sub-stream unavailable") {
					hasSubWarn = true
				}
			}
			return hasSubWarn && slices.Contains(cs.Warnings, "fallback in effect") &&
				strings.HasPrefix(cs.LastError, "sub-stream:") &&
				len(closedSegments(t, st, "cam1")) >= 1
		})

		// Bring up sub-stream on subAddr and verify recovery out of fallback.
		subSrv, err := rtsptest.StartOn(subAddr, clip, media.H264, 10)
		if err != nil {
			t.Fatalf("rtsptest StartOn sub: %v", err)
		}
		defer subSrv.Close()

		waitFor(t, 15*time.Second, "sub-stream recovers and motion exits unavailable", func() bool {
			s, err := mgr.Status()
			if err != nil {
				return false
			}
			cs := s.Cameras["cam1"]
			if cs.MotionState != "quiet" && cs.MotionState != "active" {
				return false
			}
			for _, w := range cs.Warnings {
				if strings.HasPrefix(w, "sub-stream unavailable") || w == "fallback in effect" {
					return false
				}
			}
			return cs.LastError == ""
		})
	})
}

func TestManagerPeriodicRetentionAndRemoveCameraEvents(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest: %v", err)
	}
	defer srv.Close()

	st, storageDir, _ := openTestEnv(t, true)
	if err := st.CreateCamera(store.Camera{
		ID:                 "cam1",
		Name:               "Retention Cam",
		Enabled:            true,
		RecordMode:         "continuous",
		MotionMode:         "disabled",
		RetentionMaxAgeSec: 60,
	}, []store.Stream{
		{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
	}); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// Seed an expired closed segment (matching segment.ParsePath grammar) and an expired event.
	oldTime := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	oldPath := filepath.Join(
		storageDir,
		"cam1",
		oldTime.Format("2006"),
		oldTime.Format("01"),
		oldTime.Format("02"),
		oldTime.Format("15"),
		oldTime.Format("20060102T150405Z")+"-00112233.mp4",
	)
	if err := os.MkdirAll(filepath.Dir(oldPath), 0o755); err != nil {
		t.Fatalf("mkdir cam1: %v", err)
	}
	if err := os.WriteFile(oldPath, []byte("expired-segment"), 0o644); err != nil {
		t.Fatalf("write expired segment: %v", err)
	}
	if _, err := st.InsertSegment(store.Segment{
		CameraID:      "cam1",
		Path:          oldPath,
		Start:         oldTime,
		Duration:      2 * time.Second,
		DurationKnown: true,
		Bytes:         15,
		State:         segment.Closed,
	}); err != nil {
		t.Fatalf("InsertSegment expired: %v", err)
	}
	if _, err := st.InsertEvent(store.Event{
		CameraID:  "cam1",
		ZoneName:  "all",
		Start:     oldTime,
		End:       oldTime.Add(2 * time.Second),
		HasEnd:    true,
		PeakScore: 5.0,
	}); err != nil {
		t.Fatalf("InsertEvent expired: %v", err)
	}

	mgr, err := New(Options{
		Store:               st,
		DataDir:             t.TempDir(),
		Log:                 discardLogger(),
		StoragePollInterval: 50 * time.Millisecond,
		RetentionInterval:   100 * time.Millisecond,
		FloorCheckInterval:  500 * time.Millisecond,
		RetryMin:            100 * time.Millisecond,
		RetryMax:            500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Stop()

	waitFor(t, 10*time.Second, "periodic retention prunes expired segment and event", func() bool {
		if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if _, err := st.GetSegmentByPath(oldPath); !errors.Is(err, store.ErrNotFound) {
			return false
		}
		evs, err := st.ListEventsForRange("cam1", oldTime.Add(-time.Minute), time.Now().Add(time.Minute))
		return err == nil && len(evs) == 0
	})

	// Wait for at least one live closed segment, insert a fresh event, hold a brief
	// BeginDelete lease (ErrBusy) to exercise RemoveCamera retry, and delete camera.
	var closed []store.Segment
	waitFor(t, 15*time.Second, "live closed segment for cam1", func() bool {
		closed = closedSegments(t, st, "cam1")
		return len(closed) >= 1
	})
	if _, err := st.InsertEvent(store.Event{
		CameraID:  "cam1",
		ZoneName:  "all",
		Start:     time.Now().UTC(),
		End:       time.Now().UTC().Add(time.Second),
		HasEnd:    true,
		PeakScore: 4.0,
	}); err != nil {
		t.Fatalf("InsertEvent fresh: %v", err)
	}

	release, err := mgr.Leases().BeginDelete(context.Background(), closed[0].Path)
	if err != nil {
		t.Fatalf("BeginDelete: %v", err)
	}
	var leaseWG sync.WaitGroup
	leaseWG.Add(1)
	go func() {
		defer leaseWG.Done()
		time.Sleep(250 * time.Millisecond)
		release()
	}()

	err = mgr.RemoveCamera(context.Background(), "cam1", true)
	leaseWG.Wait()
	if err != nil {
		t.Fatalf("RemoveCamera(delete): %v", err)
	}
	if _, _, err := st.GetCamera("cam1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetCamera after RemoveCamera = %v, want ErrNotFound", err)
	}
	if segs, err := st.ListSegmentsByCamera("cam1"); err != nil || len(segs) != 0 {
		t.Fatalf("segments after RemoveCamera = %d (err=%v), want 0", len(segs), err)
	}
	if evs, err := st.ListEventsForRange("cam1", oldTime.Add(-time.Hour), time.Now().Add(time.Hour)); err != nil || len(evs) != 0 {
		t.Fatalf("events after RemoveCamera = %d (err=%v), want 0", len(evs), err)
	}
}

func TestManagerStatusRedactsCredentials(t *testing.T) {
	// Hold accepted RTSP connections open so ingest.RunOnce blocks in RTSP handshake
	// instead of immediately failing TCP dial and overwriting setLastError/setSubError.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	var connsMu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		connsMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connsMu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connsMu.Lock()
			conns = append(conns, c)
			connsMu.Unlock()
		}
	}()
	addr := ln.Addr().String()

	st, _, _ := openTestEnv(t, true)
	if err := st.CreateCamera(store.Camera{
		ID:           "cam1",
		Name:         "Secret Cam",
		Enabled:      true,
		RecordMode:   "motion",
		FallbackMode: "continuous",
		MotionMode:   "full",
	}, []store.Stream{
		{
			Role:      "main",
			RTSPURL:   "rtsp://" + addr + "/main",
			Username:  "mainuser",
			Password:  "MainSecretPass123",
			Transport: "tcp",
		},
		{
			Role:      "sub",
			RTSPURL:   "rtsp://" + addr + "/sub",
			Username:  "subuser",
			Password:  "SubSecretPass456",
			Transport: "tcp",
		},
	}); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	mgr, err := New(Options{
		Store:               st,
		DataDir:             t.TempDir(),
		Log:                 discardLogger(),
		StoragePollInterval: 50 * time.Millisecond,
		RetryMin:            time.Hour,
		RetryMax:            time.Hour,
		FrameSourceFactory: func(_ store.Camera, _ *ringbuf.Buffer, _ framesource.FFmpegInfo, _ error, _ func() bool, _ func(framesource.Status)) (framesource.Source, error) {
			return nil, errors.New("ffmpeg open rtsp://ffuser:FFmpegSecret789@" + addr + "/live failed: MainSecretPass123")
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Stop()

	waitFor(t, 5*time.Second, "camera runner motion unavailability recorded", func() bool {
		s, err := mgr.Status()
		if err != nil {
			return false
		}
		cs, ok := s.Cameras["cam1"]
		return ok && cs.MotionState == "unavailable" && cs.MotionReason != ""
	})

	mgr.mu.Lock()
	r := mgr.runners["cam1"]
	mgr.mu.Unlock()

	r.setSubError("dial rtsp://subuser:SubSecretPass456@" + addr + "/sub: MainSecretPass123")
	r.setLastError("dial RTSPS://mainuser:MainSecretPass123@" + addr + "/main: SubSecretPass456")

	status, err := mgr.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	cs, ok := status.Cameras["cam1"]
	if !ok {
		t.Fatalf("missing cam1 in status: %+v", status.Cameras)
	}

	combined := strings.Join(append([]string{cs.LastError, cs.MotionReason}, cs.Warnings...), "\n")
	for _, secret := range []string{
		"mainuser", "MainSecretPass123",
		"subuser", "SubSecretPass456",
		"ffuser", "FFmpegSecret789",
	} {
		if strings.Contains(combined, secret) {
			t.Fatalf("CameraStatus leaked secret %q:\nLastError=%q\nMotionReason=%q\nWarnings=%v",
				secret, cs.LastError, cs.MotionReason, cs.Warnings)
		}
	}
	if !strings.Contains(cs.LastError, "RTSPS://***@"+addr+"/main") {
		t.Errorf("LastError = %q, want redacted RTSPS URL", cs.LastError)
	}
	if !strings.Contains(cs.MotionReason, "rtsp://***@"+addr+"/live") {
		t.Errorf("MotionReason = %q, want redacted rtsp URL", cs.MotionReason)
	}
	if len(cs.Warnings) == 0 || !strings.Contains(strings.Join(cs.Warnings, "\n"), "rtsp://***@"+addr+"/sub") {
		t.Errorf("Warnings = %v, want redacted sub-stream URL warning", cs.Warnings)
	}
}

func TestManagerLiveAPIZonesSettingsAndTestRTSP(t *testing.T) {
	t.Run("main_buffer_sps_bitrate_audio_and_motion_scores", func(t *testing.T) {
		clip := makeMotionClip(t)
		srv, err := rtsptest.StartWith(rtsptest.Options{
			Addr:       "127.0.0.1:0",
			Path:       clip,
			Codec:      media.H264,
			FPS:        10,
			AudioCodec: media.Opus,
		})
		if err != nil {
			t.Fatalf("rtsptest: %v", err)
		}
		defer srv.Close()

		st, _, _ := openTestEnv(t, true)
		if err := st.CreateCamera(store.Camera{
			ID:         "cam1",
			Name:       "Live Cam",
			Enabled:    true,
			RecordMode: "continuous",
			MotionMode: "full",
		}, []store.Stream{
			{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
		}); err != nil {
			t.Fatalf("CreateCamera: %v", err)
		}
		if err := st.ReplaceZones("cam1", []store.Zone{
			{
				CameraID:   "cam1",
				Name:       "roi",
				PointsJSON: `[[0.1,0.1],[0.9,0.1],[0.9,0.9],[0.1,0.9]]`,
				Mode:       "include",
			},
		}); err != nil {
			t.Fatalf("ReplaceZones: %v", err)
		}

		mgr, err := New(Options{
			Store:               st,
			DataDir:             t.TempDir(),
			Log:                 discardLogger(),
			StoragePollInterval: 50 * time.Millisecond,
			RetryMin:            100 * time.Millisecond,
			RetryMax:            500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer mgr.Stop()

		buf, ok := mgr.MainBuffer("cam1")
		if !ok || buf == nil {
			t.Fatalf("MainBuffer(cam1) = (%v, %v), want non-nil, true", buf, ok)
		}
		if nilBuf, nilOK := mgr.MainBuffer("nonexistent"); nilOK || nilBuf != nil {
			t.Fatalf("MainBuffer(nonexistent) = (%v, %v), want nil, false", nilBuf, nilOK)
		}

		waitFor(t, 15*time.Second, "cam1 SPS dimensions, bitrate, audio codec, and motion score", func() bool {
			s, err := mgr.Status()
			if err != nil {
				return false
			}
			cs, ok := s.Cameras["cam1"]
			if !ok || !cs.Connected {
				return false
			}
			_, hasROI := cs.MotionScores["roi"]
			return cs.Codec == "h264" &&
				cs.Width == 320 && cs.Height == 180 &&
				cs.BitrateBps > 0 &&
				cs.AudioCodec == "opus" &&
				!cs.HasBFrames &&
				!slices.Contains(cs.Warnings, "live view unsupported") &&
				hasROI
		})
	})

	t.Run("bframes_warning_and_flag", func(t *testing.T) {
		c := testclip.MakeCoded(t, media.H264, testclip.CodedOptions{Seconds: 2, FPS: 10, BFrames: 2})
		pts := make([]int64, len(c.Times))
		for i, x := range c.Times {
			pts[i] = x.PTS
		}
		srv, err := rtsptest.StartWith(rtsptest.Options{
			Addr:  "127.0.0.1:0",
			Path:  c.Path,
			Codec: media.H264,
			FPS:   10,
			PTS:   pts,
		})
		if err != nil {
			t.Fatalf("rtsptest: %v", err)
		}
		defer srv.Close()

		st, _, _ := openTestEnv(t, true)
		if err := st.CreateCamera(store.Camera{
			ID:         "cam-bf",
			Name:       "BFrame Cam",
			Enabled:    true,
			RecordMode: "continuous",
			MotionMode: "disabled",
		}, []store.Stream{
			{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
		}); err != nil {
			t.Fatalf("CreateCamera: %v", err)
		}

		mgr, err := New(Options{
			Store:               st,
			DataDir:             t.TempDir(),
			Log:                 discardLogger(),
			StoragePollInterval: 50 * time.Millisecond,
			RetryMin:            100 * time.Millisecond,
			RetryMax:            500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer mgr.Stop()

		waitFor(t, 15*time.Second, "cam-bf HasBFrames and live view unsupported warning", func() bool {
			s, err := mgr.Status()
			if err != nil {
				return false
			}
			cs, ok := s.Cameras["cam-bf"]
			return ok && cs.Connected && cs.HasBFrames && slices.Contains(cs.Warnings, "live view unsupported")
		})
	})

	t.Run("add_camera_replace_zones_update_settings_and_sse", func(t *testing.T) {
		clip := makeMotionClip(t)
		srv, err := rtsptest.Start(clip, media.H264, 10)
		if err != nil {
			t.Fatalf("rtsptest: %v", err)
		}
		defer srv.Close()

		st, _, _ := openTestEnv(t, true)
		const savedHash = "$argon2id$v=19$m=65536,t=1,p=4$c2FsdA$aGFzaA"
		okHash, err := st.SetAdminHashIfEmpty(savedHash)
		if err != nil || !okHash {
			t.Fatalf("SetAdminHashIfEmpty: ok=%v err=%v", okHash, err)
		}

		mgr, err := New(Options{
			Store:               st,
			DataDir:             t.TempDir(),
			Log:                 discardLogger(),
			StoragePollInterval: 50 * time.Millisecond,
			RetryMin:            100 * time.Millisecond,
			RetryMax:            500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer mgr.Stop()

		evCh, evCancel := mgr.SubscribeStatus()
		defer evCancel()
		slowCh, slowCancel := mgr.SubscribeStatus()
		defer slowCancel()

		// Reject camera missing main stream.
		if err := mgr.AddCamera(context.Background(), store.Camera{ID: "bad1", Enabled: true}, []store.Stream{
			{Role: "sub", RTSPURL: srv.URL()},
		}); err == nil {
			t.Fatal("AddCamera without main stream succeeded, want error")
		}

		// Reject camera breaking ValidateBufferSpan for full motion mode.
		if err := mgr.AddCamera(context.Background(), store.Camera{
			ID:            "bad2",
			Enabled:       true,
			RecordMode:    "motion",
			MotionMode:    "full",
			PreTriggerSec: 5,
			BufferSpanSec: 4,
		}, []store.Stream{
			{Role: "main", RTSPURL: srv.URL()},
		}); err == nil {
			t.Fatal("AddCamera with BufferSpanSec < PreTrigger+StartDelay+LagBound succeeded, want error")
		}

		// Add valid camera and verify it starts running.
		if err := mgr.AddCamera(context.Background(), store.Camera{
			ID:         "cam-dyn",
			Name:       "Dynamic Cam",
			Enabled:    true,
			RecordMode: "continuous",
			MotionMode: "full",
		}, []store.Stream{
			{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
		}); err != nil {
			t.Fatalf("AddCamera valid: %v", err)
		}

		waitFor(t, 15*time.Second, "dynamically added cam-dyn connects", func() bool {
			s, err := mgr.Status()
			if err != nil {
				return false
			}
			cs, ok := s.Cameras["cam-dyn"]
			return ok && cs.Connected
		})

		// Seed valid initial zone.
		initZones := []store.Zone{
			{Name: "initial", PointsJSON: `[[0.0,0.0],[0.5,0.0],[0.5,0.5],[0.0,0.5]]`, Mode: "include"},
		}
		if err := mgr.ReplaceZones(context.Background(), "cam-dyn", initZones); err != nil {
			t.Fatalf("ReplaceZones initial: %v", err)
		}

		// Reject invalid zones without overwriting existing ones.
		for _, badZones := range [][]store.Zone{
			{{Name: "", PointsJSON: `[[0,0],[1,0],[1,1]]`, Mode: "include"}},
			{{Name: "z1", PointsJSON: `[[0,0],[1,0],[1,1]]`, Mode: "bogus"}},
			{{Name: "z1", PointsJSON: `[[0,0],[1,1]]`, Mode: "include"}},
			{
				{Name: "dup", PointsJSON: `[[0,0],[1,0],[1,1]]`, Mode: "include"},
				{Name: "dup", PointsJSON: `[[0,0],[0,1],[1,1]]`, Mode: "include"},
			},
		} {
			if err := mgr.ReplaceZones(context.Background(), "cam-dyn", badZones); err == nil {
				t.Fatalf("ReplaceZones accepted invalid zone set %+v", badZones)
			}
		}
		if err := mgr.ReplaceZones(context.Background(), "missing-cam", initZones); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("ReplaceZones(missing-cam) = %v, want store.ErrNotFound", err)
		}
		kept, err := st.ListZones("cam-dyn")
		if err != nil || len(kept) != 1 || kept[0].Name != "initial" {
			t.Fatalf("zones after rejected ReplaceZones = %+v (err=%v), want [initial]", kept, err)
		}

		// Hot-reload valid replacement zones and verify live MotionScores updates.
		newZones := []store.Zone{
			{Name: "driveway", PointsJSON: `[[0.1,0.1],[0.9,0.1],[0.9,0.9],[0.1,0.9]]`, Mode: "include"},
			{Name: "tree", PointsJSON: `[[0.7,0.7],[0.9,0.7],[0.9,0.9]]`, Mode: "exclude"},
		}
		if err := mgr.ReplaceZones(context.Background(), "cam-dyn", newZones); err != nil {
			t.Fatalf("ReplaceZones valid: %v", err)
		}
		waitFor(t, 10*time.Second, "live MotionScores reflects reloaded zone driveway", func() bool {
			s, err := mgr.Status()
			if err != nil {
				return false
			}
			_, hasDriveway := s.Cameras["cam-dyn"].MotionScores["driveway"]
			_, hasInitial := s.Cameras["cam-dyn"].MotionScores["initial"]
			return hasDriveway && !hasInitial
		})

		// UpdateSettings validation.
		newStorage := filepath.Join(t.TempDir(), "new-storage")
		if err := mgr.UpdateSettings(context.Background(), newStorage, 0, 5, 0); err == nil {
			t.Fatal("UpdateSettings accepted segmentLenSec < 10")
		}
		if err := mgr.UpdateSettings(context.Background(), newStorage, 0, 3601, 0); err == nil {
			t.Fatal("UpdateSettings accepted segmentLenSec > 3600")
		}
		if err := mgr.UpdateSettings(context.Background(), newStorage, -1, 30, 0); err == nil {
			t.Fatal("UpdateSettings accepted minFreeBytes < 0")
		}
		if err := mgr.UpdateSettings(context.Background(), newStorage, 0, 30, segment.MinSlot-1); err == nil {
			t.Fatal("UpdateSettings accepted slotBytes < MinSlot")
		}

		if err := mgr.UpdateSettings(context.Background(), newStorage, 64<<20, 30, segment.MinSlot); err != nil {
			t.Fatalf("UpdateSettings valid: %v", err)
		}
		gotCfg, err := st.GetSettings()
		if err != nil {
			t.Fatalf("GetSettings: %v", err)
		}
		if gotCfg.AdminHash != savedHash {
			t.Fatalf("AdminHash = %q, want %q preserved", gotCfg.AdminHash, savedHash)
		}
		if gotCfg.StorageDir != newStorage || gotCfg.StorageMarker == "" ||
			gotCfg.MinFreeBytes != 64<<20 || gotCfg.SegmentLenSec != 30 || gotCfg.SlotBytes != segment.MinSlot {
			t.Fatalf("updated settings mismatch: %+v", gotCfg)
		}
		if err := storage.CheckMarker(gotCfg.StorageDir, gotCfg.StorageMarker); err != nil {
			t.Fatalf("CheckMarker after UpdateSettings: %v", err)
		}

		// Verify EditCamera validation and disabling stops runner.
		if err := mgr.EditCamera(context.Background(), store.Camera{
			ID:                "cam-dyn",
			Enabled:           true,
			MotionZonePercent: 150,
		}, []store.Stream{{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"}}); err == nil {
			t.Fatal("EditCamera accepted MotionZonePercent > 100")
		}
		if err := mgr.EditCamera(context.Background(), store.Camera{
			ID:                "cam-dyn",
			Enabled:           true,
			MotionZonePercent: math.NaN(),
		}, []store.Stream{{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"}}); err == nil {
			t.Fatal("EditCamera accepted NaN MotionZonePercent")
		}
		if err := mgr.EditCamera(context.Background(), store.Camera{
			ID:                   "cam-dyn",
			Enabled:              true,
			MotionPixelThreshold: -1,
		}, []store.Stream{{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"}}); err == nil {
			t.Fatal("EditCamera accepted negative MotionPixelThreshold")
		}
		if err := mgr.EditCamera(context.Background(), store.Camera{
			ID:      "cam-dyn",
			Enabled: false,
		}, []store.Stream{{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"}}); err != nil {
			t.Fatalf("EditCamera disable: %v", err)
		}
		if buf, ok := mgr.MainBuffer("cam-dyn"); ok || buf != nil {
			t.Fatalf("MainBuffer after EditCamera disable = (%v, %v), want (nil, false)", buf, ok)
		}

		// Verify SSE status events arrived cleanly even with >64 overflow on unread slowCh.
		for i := 0; i < 80; i++ {
			mgr.emitSystemStatus()
		}
		var sawCamStatus, sawSystemStatus bool
		deadline := time.After(2 * time.Second)
		for !(sawCamStatus && sawSystemStatus) {
			select {
			case ev := <-evCh:
				if ev.Type == "camera_status" && ev.CameraID == "cam-dyn" && ev.Status != nil {
					sawCamStatus = true
				}
				if ev.Type == "system_status" {
					sawSystemStatus = true
				}
			case <-deadline:
				t.Fatalf("timed out waiting for SSE events (cam=%v sys=%v)", sawCamStatus, sawSystemStatus)
			}
		}
		if len(slowCh) != cap(slowCh) {
			t.Fatalf("slowCh len = %d, want full buffer %d after overflow", len(slowCh), cap(slowCh))
		}
		evCancel()
		evCancel() // idempotent
	})

	t.Run("update_settings_switch_storage_dir_and_remove_camera_sse", func(t *testing.T) {
		clip := testclip.Make(t, media.H264)
		srv, err := rtsptest.Start(clip, media.H264, 10)
		if err != nil {
			t.Fatalf("rtsptest: %v", err)
		}
		defer srv.Close()

		// Start with missing storage marker in prevDir.
		st, prevDir, _ := openTestEnv(t, false)
		for _, id := range []string{"cam-soft", "cam-hard"} {
			if err := st.CreateCamera(store.Camera{
				ID:         id,
				Name:       id,
				Enabled:    true,
				RecordMode: "continuous",
				MotionMode: "disabled",
			}, []store.Stream{
				{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
			}); err != nil {
				t.Fatalf("CreateCamera(%q): %v", id, err)
			}
		}

		mgr, err := New(Options{
			Store:               st,
			DataDir:             t.TempDir(),
			Log:                 discardLogger(),
			StoragePollInterval: 50 * time.Millisecond,
			RetryMin:            100 * time.Millisecond,
			RetryMax:            500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer mgr.Stop()

		waitFor(t, 10*time.Second, "cameras connected while storage unavailable", func() bool {
			s, err := mgr.Status()
			return err == nil && !s.StorageAvailable && s.Cameras["cam-soft"].Connected && s.Cameras["cam-hard"].Connected
		})

		newDir := filepath.Join(t.TempDir(), "healthy-storage")
		if err := mgr.UpdateSettings(context.Background(), newDir, 0, 10, 0); err != nil {
			t.Fatalf("UpdateSettings switch storage dir: %v", err)
		}

		waitFor(t, 20*time.Second, "newDir healthy and both cameras record closed segments in newDir", func() bool {
			s, err := mgr.Status()
			if err != nil || !s.StorageAvailable {
				return false
			}
			return len(closedSegments(t, st, "cam-soft")) >= 1 && len(closedSegments(t, st, "cam-hard")) >= 1
		})

		if prevMP4s := listMP4Files(t, prevDir); len(prevMP4s) != 0 {
			t.Fatalf("unexpected mp4 files written to prevDir %q after switch: %v", prevDir, prevMP4s)
		}
		for _, id := range []string{"cam-soft", "cam-hard"} {
			for _, seg := range closedSegments(t, st, id) {
				rel, rerr := filepath.Rel(newDir, seg.Path)
				if rerr != nil || strings.HasPrefix(rel, "..") {
					t.Fatalf("segment %q for %s not inside newDir %q", seg.Path, id, newDir)
				}
			}
		}

		// Subscribe fresh before RemoveCamera calls and verify each emits system_status.
		waitSystemStatus := func(evCh <-chan StatusEvent, op string) {
			t.Helper()
			deadline := time.After(2 * time.Second)
			for {
				select {
				case ev := <-evCh:
					if ev.Type == "system_status" {
						return
					}
				case <-deadline:
					t.Fatalf("timed out waiting for system_status event after %s", op)
				}
			}
		}

		evCh, evCancel := mgr.SubscribeStatus()
		defer evCancel()

		if err := mgr.RemoveCamera(context.Background(), "cam-soft", false); err != nil {
			t.Fatalf("RemoveCamera(soft): %v", err)
		}
		waitSystemStatus(evCh, "soft RemoveCamera")

		if err := mgr.RemoveCamera(context.Background(), "cam-hard", true); err != nil {
			t.Fatalf("RemoveCamera(hard): %v", err)
		}
		waitSystemStatus(evCh, "hard RemoveCamera")
	})

	t.Run("test_rtsp_success_bframes_scheme_redaction_busy_and_timeout", func(t *testing.T) {
		clip := makeMotionClip(t)
		srv, err := rtsptest.StartWith(rtsptest.Options{
			Addr:       "127.0.0.1:0",
			Path:       clip,
			Codec:      media.H264,
			FPS:        10,
			AudioCodec: media.Opus,
		})
		if err != nil {
			t.Fatalf("rtsptest: %v", err)
		}
		defer srv.Close()

		bfClip := testclip.MakeCoded(t, media.H264, testclip.CodedOptions{Seconds: 2, FPS: 10, BFrames: 2})
		pts := make([]int64, len(bfClip.Times))
		for i, x := range bfClip.Times {
			pts[i] = x.PTS
		}
		bfSrv, err := rtsptest.StartWith(rtsptest.Options{
			Addr:  "127.0.0.1:0",
			Path:  bfClip.Path,
			Codec: media.H264,
			FPS:   10,
			PTS:   pts,
		})
		if err != nil {
			t.Fatalf("rtsptest bf: %v", err)
		}
		defer bfSrv.Close()

		st, _, _ := openTestEnv(t, true)
		mgr, err := New(Options{
			Store:           st,
			DataDir:         t.TempDir(),
			Log:             discardLogger(),
			RTSPTestTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		// 1. Success.
		res, err := mgr.TestRTSP(context.Background(), srv.URL(), "tcp")
		if err != nil {
			t.Fatalf("TestRTSP success: %v", err)
		}
		if res.Codec != "h264" || res.Width != 320 || res.Height != 180 || res.AudioCodec != "opus" || res.HasBFrames {
			t.Fatalf("TestRTSP result = %+v, want h264 320x180 opus HasBFrames=false", res)
		}

		// 2. B-frames detection.
		bfRes, err := mgr.TestRTSP(context.Background(), bfSrv.URL(), "")
		if err != nil {
			t.Fatalf("TestRTSP bframes: %v", err)
		}
		if !bfRes.HasBFrames || !slices.Contains(bfRes.Warnings, "live view unsupported") {
			t.Fatalf("TestRTSP bframes = %+v, want HasBFrames=true and live view unsupported warning", bfRes)
		}

		// 3. Non-RTSP scheme rejected & credentials redacted.
		const secret1 = "SchemeSecretPass99!"
		_, err = mgr.TestRTSP(context.Background(), "http://admin:"+secret1+"@127.0.0.1:8080/live", "tcp")
		if err == nil {
			t.Fatal("TestRTSP accepted http:// scheme")
		}
		if strings.Contains(err.Error(), secret1) {
			t.Fatalf("TestRTSP scheme error leaked password: %v", err)
		}

		// 4. Invalid transport rejected.
		if _, err := mgr.TestRTSP(context.Background(), srv.URL(), "sctp"); err == nil {
			t.Fatal("TestRTSP accepted invalid transport")
		}

		// 5. Dial error redacts embedded password.
		lnClosed, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		closedAddr := lnClosed.Addr().String()
		_ = lnClosed.Close()

		const secret2 = "DialSecretPass88!"
		_, err = mgr.TestRTSP(context.Background(), "rtsp://camuser:"+secret2+"@"+closedAddr+"/stream", "tcp")
		if err == nil {
			t.Fatal("TestRTSP against closed port succeeded")
		}
		if strings.Contains(err.Error(), secret2) {
			t.Fatalf("TestRTSP dial error leaked password: %v", err)
		}

		// 6. Single-flight ErrTestBusy and timeout on silent server.
		timeoutMgr, err := New(Options{
			Store:           st,
			DataDir:         t.TempDir(),
			Log:             discardLogger(),
			RTSPTestTimeout: 350 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New timeoutMgr: %v", err)
		}

		silentLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("silent listen: %v", err)
		}
		defer silentLn.Close()
		var (
			connsMu sync.Mutex
			conns   []net.Conn
		)
		t.Cleanup(func() {
			connsMu.Lock()
			for _, c := range conns {
				_ = c.Close()
			}
			connsMu.Unlock()
		})
		accepted := make(chan net.Conn, 8)
		go func() {
			for {
				c, aerr := silentLn.Accept()
				if aerr != nil {
					return
				}
				connsMu.Lock()
				conns = append(conns, c)
				connsMu.Unlock()
				select {
				case accepted <- c:
				default:
				}
			}
		}()

		errCh := make(chan error, 1)
		start := time.Now()
		go func() {
			_, terr := timeoutMgr.TestRTSP(context.Background(), "rtsp://"+silentLn.Addr().String()+"/hung", "tcp")
			errCh <- terr
		}()

		select {
		case <-accepted:
		case <-time.After(2 * time.Second):
			t.Fatal("silent listener did not accept TestRTSP connection")
		}

		if _, busyErr := timeoutMgr.TestRTSP(context.Background(), srv.URL(), "tcp"); !errors.Is(busyErr, ErrTestBusy) {
			t.Fatalf("concurrent TestRTSP = %v, want ErrTestBusy", busyErr)
		}

		timeoutErr := <-errCh
		elapsed := time.Since(start)
		if timeoutErr == nil {
			t.Fatal("TestRTSP against silent server succeeded, want timeout error")
		}
		if elapsed > 3*time.Second {
			t.Fatalf("TestRTSP timeout took %s, expected ~350ms", elapsed)
		}

		// 7. Caller cancellation: pre-cancelled and mid-connection, releasing lock cleanly.
		preCtx, preCancel := context.WithCancel(context.Background())
		preCancel()
		if _, err := mgr.TestRTSP(preCtx, srv.URL(), "tcp"); !errors.Is(err, context.Canceled) {
			t.Fatalf("TestRTSP with pre-cancelled ctx = %v, want context.Canceled", err)
		}

		midCtx, midCancel := context.WithCancel(context.Background())
		midErrCh := make(chan error, 1)
		go func() {
			_, terr := mgr.TestRTSP(midCtx, "rtsp://"+silentLn.Addr().String()+"/cancel", "tcp")
			midErrCh <- terr
		}()
		select {
		case <-accepted:
		case <-time.After(2 * time.Second):
			t.Fatal("silent listener did not accept mid-cancel TestRTSP connection")
		}
		midCancel()
		select {
		case midErr := <-midErrCh:
			if !errors.Is(midErr, context.Canceled) {
				t.Fatalf("TestRTSP mid-cancelled = %v, want context.Canceled", midErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("TestRTSP did not return promptly on caller cancellation")
		}

		// Subsequent TestRTSP succeeds (single-flight lock released cleanly).
		afterRes, err := mgr.TestRTSP(context.Background(), srv.URL(), "tcp")
		if err != nil {
			t.Fatalf("TestRTSP after caller cancellations: %v", err)
		}
		if afterRes.Codec != "h264" || afterRes.Width != 320 || afterRes.Height != 180 {
			t.Fatalf("TestRTSP after cancellation = %+v, want h264 320x180", afterRes)
		}
	})
}

func TestManagerSetOnCameraStopped(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest: %v", err)
	}
	defer srv.Close()

	st, storageDir, _ := openTestEnv(t, true)
	cfg, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	cfg.SegmentLenSec = 10
	if err := st.UpdateSettings(cfg); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	for _, id := range []string{"cam1", "cam2"} {
		if err := st.CreateCamera(store.Camera{
			ID:         id,
			Name:       id,
			Enabled:    true,
			RecordMode: "continuous",
			MotionMode: "disabled",
		}, []store.Stream{
			{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
		}); err != nil {
			t.Fatalf("CreateCamera(%q): %v", id, err)
		}
	}

	mgr, err := New(Options{
		Store:               st,
		DataDir:             t.TempDir(),
		Log:                 discardLogger(),
		StoragePollInterval: 50 * time.Millisecond,
		RetryMin:            50 * time.Millisecond,
		RetryMax:            250 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Stop()

	waitFor(t, 10*time.Second, "cam1 and cam2 runners running", func() bool {
		_, ok1 := mgr.MainBuffer("cam1")
		_, ok2 := mgr.MainBuffer("cam2")
		return ok1 && ok2
	})

	var (
		mu      sync.Mutex
		stopped []string
	)
	mgr.SetOnCameraStopped(func(cameraID string) {
		mu.Lock()
		stopped = append(stopped, cameraID)
		mu.Unlock()
	})

	// Changing only minFreeBytes does not restart runners, so callback must not fire.
	if err := mgr.UpdateSettings(context.Background(), storageDir, 4096, 10, 0); err != nil {
		t.Fatalf("UpdateSettings minFreeBytes only: %v", err)
	}
	mu.Lock()
	gotAfterMinFree := slices.Clone(stopped)
	mu.Unlock()
	if len(gotAfterMinFree) != 0 {
		t.Fatalf("onCameraStopped fired on minFreeBytes-only update: %v, want empty", gotAfterMinFree)
	}

	// Changing segmentLenSec restarts runners, so callback must fire for both running cameras.
	if err := mgr.UpdateSettings(context.Background(), storageDir, 4096, 20, 0); err != nil {
		t.Fatalf("UpdateSettings segmentLenSec=20: %v", err)
	}
	mu.Lock()
	gotAfterSegLen := slices.Clone(stopped)
	mu.Unlock()
	slices.Sort(gotAfterSegLen)
	if !slices.Equal(gotAfterSegLen, []string{"cam1", "cam2"}) {
		t.Fatalf("onCameraStopped after segmentLenSec change = %v, want [cam1 cam2]", gotAfterSegLen)
	}

	waitFor(t, 10*time.Second, "cam1 and cam2 runners restarted", func() bool {
		_, ok1 := mgr.MainBuffer("cam1")
		_, ok2 := mgr.MainBuffer("cam2")
		return ok1 && ok2
	})

	// Clearing with nil safely prevents further invocations.
	mgr.SetOnCameraStopped(nil)
	if err := mgr.UpdateSettings(context.Background(), storageDir, 4096, 30, 0); err != nil {
		t.Fatalf("UpdateSettings segmentLenSec=30 after clearing callback: %v", err)
	}
	mu.Lock()
	gotAfterNil := slices.Clone(stopped)
	mu.Unlock()
	if len(gotAfterNil) != 2 {
		t.Fatalf("onCameraStopped fired after SetOnCameraStopped(nil): %v (len=%d), want len 2", gotAfterNil, len(gotAfterNil))
	}
}

func TestManagerRemoveCameraMissingStoragePreservesRunner(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatalf("rtsptest: %v", err)
	}
	defer srv.Close()

	st, storageDir, _ := openTestEnv(t, true)
	cfg, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	cfg.SegmentLenSec = 1
	if err := st.UpdateSettings(cfg); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	if err := st.CreateCamera(store.Camera{
		ID:         "cam1",
		Name:       "cam1",
		Enabled:    true,
		RecordMode: "continuous",
		MotionMode: "disabled",
	}, []store.Stream{
		{Role: "main", RTSPURL: srv.URL(), Transport: "tcp"},
	}); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	mgr, err := New(Options{
		Store:               st,
		DataDir:             t.TempDir(),
		Log:                 discardLogger(),
		StoragePollInterval: 50 * time.Millisecond,
		RetryMin:            50 * time.Millisecond,
		RetryMax:            250 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer mgr.Stop()

	var (
		mu      sync.Mutex
		stopped []string
	)
	mgr.SetOnCameraStopped(func(cameraID string) {
		mu.Lock()
		stopped = append(stopped, cameraID)
		mu.Unlock()
	})

	waitFor(t, 10*time.Second, "cam1 runner running and recorded segment present", func() bool {
		if _, ok := mgr.MainBuffer("cam1"); !ok {
			return false
		}
		segs, serr := st.ListSegmentsByCamera("cam1")
		return serr == nil && len(segs) > 0
	})

	markerPath := filepath.Join(storageDir, storage.MarkerFile)
	origMarker, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read storage marker: %v", err)
	}
	writeMarker := func(data []byte) {
		t.Helper()
		var werr error
		for i := 0; i < 20; i++ {
			werr = os.WriteFile(markerPath, data, 0o644)
			if werr == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("write storage marker: %v", werr)
	}

	writeMarker([]byte("00000000000000000000000000000000\n"))
	err = mgr.RemoveCamera(context.Background(), "cam1", true)
	if !errors.Is(err, storage.ErrMissing) {
		t.Fatalf("RemoveCamera with corrupted marker = %v, want storage.ErrMissing", err)
	}

	mu.Lock()
	gotStopped := slices.Clone(stopped)
	mu.Unlock()
	if len(gotStopped) != 0 {
		t.Fatalf("onCameraStopped called on failed RemoveCamera: %v, want empty", gotStopped)
	}
	if _, ok := mgr.MainBuffer("cam1"); !ok {
		t.Fatalf("MainBuffer(\"cam1\") missing after failed RemoveCamera, want still running")
	}

	writeMarker(origMarker)
	if err := mgr.RemoveCamera(context.Background(), "cam1", true); err != nil {
		t.Fatalf("RemoveCamera after restoring marker: %v", err)
	}

	mu.Lock()
	gotAfterRestore := slices.Clone(stopped)
	mu.Unlock()
	if !slices.Equal(gotAfterRestore, []string{"cam1"}) {
		t.Fatalf("onCameraStopped after successful RemoveCamera = %v, want [cam1]", gotAfterRestore)
	}
	if _, ok := mgr.MainBuffer("cam1"); ok {
		t.Fatalf("MainBuffer(\"cam1\") still present after successful RemoveCamera")
	}
}
