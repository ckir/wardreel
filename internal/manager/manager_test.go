package manager

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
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
