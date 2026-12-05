package recovery

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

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

func testGOP(dts int64, n int) []media.Unit {
	const step = media.ClockRate / 10
	units := make([]media.Unit, n)
	for i := range units {
		nalu := []byte{0x41, 0x9a, 0x00}
		if i == 0 {
			nalu = []byte{0x65, 0x88, 0x80}
		}
		d := dts + int64(i)*step
		arrival := time.Duration(d) * time.Second / media.ClockRate
		units[i] = media.Unit{
			Arrival:  arrival,
			PTS:      d,
			DTS:      d,
			NALUs:    [][]byte{nalu},
			Keyframe: i == 0,
		}
	}
	return units
}

func writeOpenSegment(t *testing.T, storageDir, camera string, start time.Time, fallback bool, gops int) segment.Info {
	t.Helper()
	var closed segment.Info
	w := &segment.Writer{
		Dir:      storageDir,
		Camera:   camera,
		Fallback: fallback,
		MaxLen:   time.Minute,
		Wall:     func(arrival time.Duration) time.Time { return start.Add(arrival) },
		OnClose:  func(info segment.Info) { closed = info },
	}
	params := testParams(t)
	for i := range gops {
		dts := int64(i) * media.ClockRate
		if err := w.WriteGOP(params, testGOP(dts, 10), 0, false); err != nil {
			t.Fatalf("WriteGOP(%d): %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if closed.Path == "" || closed.Record == nil {
		t.Fatal("expected closed segment info with record")
	}
	return closed
}

func setupTestEnv(t *testing.T) (*store.Store, string, string) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "wardreel.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	storageDir := filepath.Join(tmp, "recordings")
	marker, err := storage.InitMarker(storageDir)
	if err != nil {
		t.Fatalf("storage.InitMarker: %v", err)
	}
	if err := st.SetStorage(storageDir, marker); err != nil {
		t.Fatalf("st.SetStorage: %v", err)
	}
	if err := st.CreateCamera(store.Camera{ID: "cam1", Name: "Cam 1", Enabled: true}, nil); err != nil {
		t.Fatalf("st.CreateCamera: %v", err)
	}
	return st, storageDir, marker
}

func makeSegmentPath(t *testing.T, storageDir, camera string, ts time.Time, hexID string, fallback, isTemp bool) string {
	t.Helper()
	ts = ts.UTC()
	name := ts.Format("20060102T150405Z") + "-" + hexID
	if fallback {
		name += "-fb"
	}
	name += ".mp4"
	if isTemp {
		name += ".tmp"
	}
	p := filepath.Join(
		storageDir,
		camera,
		ts.Format("2006"),
		ts.Format("01"),
		ts.Format("02"),
		ts.Format("15"),
		name,
	)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	return p
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestReconcileDeletesTmpAndReconcilesDisc(t *testing.T) {
	st, storageDir, marker := setupTestEnv(t)
	base := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)

	// 1. Matching .mp4.tmp file on disc -> must be deleted.
	tmpFile := makeSegmentPath(t, storageDir, "cam1", base.Add(time.Minute), "aaaaaaaa", false, true)
	if err := os.WriteFile(tmpFile, []byte("partial rewrite"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Non-matching stray file -> must be ignored and untouched.
	strayFile := filepath.Join(storageDir, "cam1", "notes.txt")
	if err := os.WriteFile(strayFile, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. DB row whose file is missing on disc -> must be removed.
	missingPath := filepath.Join(storageDir, "cam1", "2026", "11", "29", "14", "20261129T140200Z-bbbbbbbb.mp4")
	if _, err := st.InsertSegment(store.Segment{
		CameraID:      "cam1",
		Path:          missingPath,
		Start:         base.Add(2 * time.Minute),
		Duration:      3 * time.Second,
		DurationKnown: true,
		Bytes:         1234,
		State:         segment.Closed,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Untracked valid open segment on disc with -fb in name -> inserted as open (Fallback=true) and finalised.
	untracked := writeOpenSegment(t, storageDir, "cam1", base.Add(3*time.Minute), true, 3)

	// 4. Existing closed segment row whose file exists -> NOT queued for reclassification.
	closedInfo := writeOpenSegment(t, storageDir, "cam1", base.Add(4*time.Minute), false, 2)
	if err := segment.Finalise(closedInfo.Path, closedInfo.Record); err != nil {
		t.Fatalf("Finalise closedInfo: %v", err)
	}
	closedStat, err := os.Stat(closedInfo.Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertSegment(store.Segment{
		CameraID:      "cam1",
		Path:          closedInfo.Path,
		Start:         closedInfo.Start,
		Duration:      closedInfo.Duration,
		DurationKnown: true,
		Bytes:         closedStat.Size(),
		State:         segment.Closed,
	}); err != nil {
		t.Fatal(err)
	}

	// 5. Existing damaged segment row whose file exists -> NOT queued for reclassification.
	existingDamagedPath := makeSegmentPath(t, storageDir, "cam1", base.Add(5*time.Minute), "11112222", false, false)
	if err := os.WriteFile(existingDamagedPath, []byte("previously damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertSegment(store.Segment{
		CameraID:      "cam1",
		Path:          existingDamagedPath,
		Start:         base.Add(5 * time.Minute),
		DurationKnown: false,
		Bytes:         int64(len("previously damaged")),
		State:         segment.Damaged,
	}); err != nil {
		t.Fatal(err)
	}

	// Verify missing marker returns storage.ErrMissing and changes nothing.
	if _, err := Reconcile(context.Background(), st, storageDir, "00000000000000000000000000000000", nil, nil, testLogger()); !errors.Is(err, storage.ErrMissing) {
		t.Fatalf("Reconcile with wrong marker err = %v, want storage.ErrMissing", err)
	}
	// A nil logger falls back to slog.Default (no panic).
	if _, err := Reconcile(context.Background(), st, storageDir, "00000000000000000000000000000000", nil, nil, nil); !errors.Is(err, storage.ErrMissing) {
		t.Fatalf("Reconcile with nil logger err = %v, want storage.ErrMissing", err)
	}
	if _, err := os.Stat(tmpFile); err != nil {
		t.Fatalf("tmpFile should still exist when marker check fails: %v", err)
	}
	if _, err := st.GetSegmentByPath(missingPath); err != nil {
		t.Fatalf("missingPath row should still exist when marker check fails: %v", err)
	}

	// Track which paths Classify is called on so we verify closedInfo is NOT queued.
	var classifiedMu sync.Mutex
	classified := make(map[string]int)
	leases := finalise.NewLeaseManager()
	q := finalise.New(finalise.Options{
		Store:  st,
		Leases: leases,
		Log:    testLogger(),
		Classify: func(path string) (segment.Classification, error) {
			classifiedMu.Lock()
			classified[filepath.Clean(path)]++
			classifiedMu.Unlock()
			return segment.Classify(path)
		},
	})
	defer q.Stop(5 * time.Second)

	summary, err := Reconcile(context.Background(), st, storageDir, marker, q, leases, testLogger())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if summary.TempDeleted != 1 {
		t.Fatalf("TempDeleted = %d, want 1", summary.TempDeleted)
	}
	if summary.MissingRowsRemoved != 1 {
		t.Fatalf("MissingRowsRemoved = %d, want 1", summary.MissingRowsRemoved)
	}
	if summary.UntrackedAdded != 1 {
		t.Fatalf("UntrackedAdded = %d, want 1", summary.UntrackedAdded)
	}
	if summary.RecoveryQueued != 1 {
		t.Fatalf("RecoveryQueued = %d, want 1", summary.RecoveryQueued)
	}

	// Verify .tmp deleted and stray file untouched.
	if _, err := os.Stat(tmpFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tmpFile still exists or unexpected err: %v", err)
	}
	if _, err := os.Stat(strayFile); err != nil {
		t.Fatalf("strayFile should be untouched: %v", err)
	}

	// Verify missing row removed.
	if _, err := st.GetSegmentByPath(missingPath); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missingPath row err = %v, want ErrNotFound", err)
	}

	// Wait for untracked segment to finish recovery and become closed.
	waitForCondition(t, 5*time.Second, "untracked segment finalised", func() bool {
		seg, err := st.GetSegmentByPath(filepath.Clean(untracked.Path))
		return err == nil && seg.State == segment.Closed && !leases.IsOnRecoveryList(untracked.Path)
	})

	got, err := st.GetSegmentByPath(filepath.Clean(untracked.Path))
	if err != nil {
		t.Fatalf("GetSegmentByPath(untracked): %v", err)
	}
	if !got.Fallback {
		t.Fatal("expected untracked -fb segment to have Fallback=true")
	}
	if !got.DurationKnown || got.Duration <= 0 {
		t.Fatalf("expected non-zero known duration, got known=%v dur=%v", got.DurationKnown, got.Duration)
	}

	// Verify existing closed and damaged segments were never classified.
	classifiedMu.Lock()
	closedCount := classified[filepath.Clean(closedInfo.Path)]
	damagedCount := classified[filepath.Clean(existingDamagedPath)]
	classifiedMu.Unlock()
	if closedCount != 0 {
		t.Fatalf("existing closed segment was classified %d times, want 0", closedCount)
	}
	if damagedCount != 0 {
		t.Fatalf("existing damaged segment was classified %d times, want 0", damagedCount)
	}
	if leases.IsOnRecoveryList(existingDamagedPath) {
		t.Fatal("existing damaged segment should not be marked on recovery list")
	}
}

func TestReconcileRepairsOpenAndInterrupted(t *testing.T) {
	st, storageDir, marker := setupTestEnv(t)
	base := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)

	// (a) Open segment with a cut-short trailing fragment (truncate 20 bytes off the last fragment).
	openInfo := writeOpenSegment(t, storageDir, "cam1", base, false, 4)
	if err := os.Truncate(openInfo.Path, openInfo.Bytes-20); err != nil {
		t.Fatalf("Truncate openInfo: %v", err)
	}
	// Insert open row with stale size to verify Reconcile updates bytes before queueing.
	if _, err := st.InsertSegment(store.Segment{
		CameraID: "cam1",
		Path:     openInfo.Path,
		Start:    openInfo.Start,
		Bytes:    1,
		State:    segment.Open,
	}); err != nil {
		t.Fatal(err)
	}

	// (b) Interrupted-finalise segment: write 1 (moov body in slot) + write 2 (mdat64 header),
	// crash before write 3 (finished ftyp + moov header).
	interInfo := writeOpenSegment(t, storageDir, "cam1", base.Add(time.Minute), false, 3)
	moov, err := segment.BuildIndex(interInfo.Record, 0)
	if err != nil {
		t.Fatalf("BuildIndex: %v", err)
	}
	if err := simulateInterruptedFinalise(interInfo.Path, interInfo.Record, moov); err != nil {
		t.Fatalf("simulateInterruptedFinalise: %v", err)
	}
	if _, err := st.InsertSegment(store.Segment{
		CameraID: "cam1",
		Path:     interInfo.Path,
		Start:    interInfo.Start,
		Bytes:    interInfo.Bytes,
		State:    segment.Unfinalised,
	}); err != nil {
		t.Fatal(err)
	}

	// (c) Creation stub (empty file).
	stubPath := makeSegmentPath(t, storageDir, "cam1", base.Add(2*time.Minute), "cccccccc", false, false)
	if err := os.WriteFile(stubPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertSegment(store.Segment{
		CameraID: "cam1",
		Path:     stubPath,
		Start:    base.Add(2 * time.Minute),
		Bytes:    0,
		State:    segment.Open,
	}); err != nil {
		t.Fatal(err)
	}

	leases := finalise.NewLeaseManager()
	q := finalise.New(finalise.Options{
		Store:  st,
		Leases: leases,
		Log:    testLogger(),
	})
	defer q.Stop(5 * time.Second)

	summary, err := Reconcile(context.Background(), st, storageDir, marker, q, leases, testLogger())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if summary.RecoveryQueued != 3 {
		t.Fatalf("RecoveryQueued = %d, want 3", summary.RecoveryQueued)
	}

	waitForCondition(t, 5*time.Second, "all 3 segments recovered", func() bool {
		return !leases.IsOnRecoveryList(openInfo.Path) &&
			!leases.IsOnRecoveryList(interInfo.Path) &&
			!leases.IsOnRecoveryList(stubPath)
	})

	// Stub file and row must be deleted.
	if _, err := os.Stat(stubPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stub file should be deleted, stat err = %v", err)
	}
	if _, err := st.GetSegmentByPath(stubPath); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stub row should be deleted, err = %v", err)
	}

	// Open and interrupted must be closed with valid durations and matching stat sizes.
	for _, tc := range []struct {
		name string
		path string
	}{
		{"open", openInfo.Path},
		{"interrupted", interInfo.Path},
	} {
		seg, err := st.GetSegmentByPath(tc.path)
		if err != nil {
			t.Fatalf("%s GetSegmentByPath: %v", tc.name, err)
		}
		if seg.State != segment.Closed {
			t.Fatalf("%s state = %s, want closed", tc.name, seg.State)
		}
		if !seg.DurationKnown || seg.Duration <= 0 {
			t.Fatalf("%s duration known=%v dur=%v, want > 0", tc.name, seg.DurationKnown, seg.Duration)
		}
		fi, err := os.Stat(tc.path)
		if err != nil {
			t.Fatalf("%s stat: %v", tc.name, err)
		}
		if seg.Bytes != fi.Size() {
			t.Fatalf("%s bytes = %d, stat = %d", tc.name, seg.Bytes, fi.Size())
		}
		// Verify repaired file classifies as ClassClosed.
		c, err := segment.Classify(tc.path)
		if err != nil || c.Class != segment.ClassClosed {
			t.Fatalf("%s Classify = %v, %v; want ClassClosed", tc.name, c.Class, err)
		}
	}
}

func simulateInterruptedFinalise(path string, r *segment.Record, moov []byte) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()

	// Write 1: moov body at F+8, plus free header if slot has room.
	m := int64(len(moov))
	first := append([]byte(nil), moov[8:]...)
	if m < r.SlotSize {
		var fh [8]byte
		binary.BigEndian.PutUint32(fh[0:4], uint32(r.SlotSize-m))
		copy(fh[4:8], "free")
		first = append(first, fh[:]...)
	}
	if _, err := f.WriteAt(first, r.FtypSize+8); err != nil {
		return err
	}

	// Write 2: 64-bit mdat header over the 16-byte free box at F+S.
	var mdat [16]byte
	binary.BigEndian.PutUint32(mdat[0:4], 1)
	copy(mdat[4:8], "mdat")
	binary.BigEndian.PutUint64(mdat[8:16], uint64(r.End-(r.FtypSize+r.SlotSize)))
	if _, err := f.WriteAt(mdat[:], r.FtypSize+r.SlotSize); err != nil {
		return err
	}
	return f.Sync()
}

func TestReconcileLeavesDamagedUntouched(t *testing.T) {
	st, storageDir, marker := setupTestEnv(t)
	base := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)

	dmgPath := makeSegmentPath(t, storageDir, "cam1", base, "dddddddd", false, false)
	origBytes := []byte("this is definitely not an MP4 file and must never be modified")
	if err := os.WriteFile(dmgPath, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	leases := finalise.NewLeaseManager()
	q := finalise.New(finalise.Options{
		Store:  st,
		Leases: leases,
		Log:    testLogger(),
	})
	defer q.Stop(5 * time.Second)

	summary, err := Reconcile(context.Background(), st, storageDir, marker, q, leases, testLogger())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if summary.UntrackedAdded != 1 || summary.RecoveryQueued != 1 {
		t.Fatalf("summary = %+v, want UntrackedAdded=1 RecoveryQueued=1", summary)
	}

	waitForCondition(t, 5*time.Second, "damaged segment classified", func() bool {
		seg, err := st.GetSegmentByPath(filepath.Clean(dmgPath))
		return err == nil && seg.State == segment.Damaged && !leases.IsOnRecoveryList(dmgPath)
	})

	seg, err := st.GetSegmentByPath(filepath.Clean(dmgPath))
	if err != nil {
		t.Fatal(err)
	}
	if seg.State != segment.Damaged {
		t.Fatalf("state = %s, want damaged", seg.State)
	}
	if seg.DurationKnown {
		t.Fatal("expected DurationKnown=false for damaged segment")
	}

	gotBytes, err := os.ReadFile(dmgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, origBytes) {
		t.Fatal("damaged file bytes were modified")
	}
}

func TestReconcileReadErrorMarksNotClassified(t *testing.T) {
	st, storageDir, marker := setupTestEnv(t)
	base := time.Date(2026, 11, 29, 17, 0, 0, 0, time.UTC)

	openInfo := writeOpenSegment(t, storageDir, "cam1", base, false, 2)
	origBytes, err := os.ReadFile(openInfo.Path)
	if err != nil {
		t.Fatal(err)
	}

	leases := finalise.NewLeaseManager()
	q := finalise.New(finalise.Options{
		Store:  st,
		Leases: leases,
		Log:    testLogger(),
		Classify: func(path string) (segment.Classification, error) {
			return segment.Classification{}, segment.ReadError{Err: errors.New("simulated EIO")}
		},
	})
	defer q.Stop(5 * time.Second)

	summary, err := Reconcile(context.Background(), st, storageDir, marker, q, leases, testLogger())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if summary.RecoveryQueued != 1 {
		t.Fatalf("RecoveryQueued = %d, want 1", summary.RecoveryQueued)
	}

	waitForCondition(t, 5*time.Second, "read error recorded", func() bool {
		seg, err := st.GetSegmentByPath(filepath.Clean(openInfo.Path))
		return err == nil && seg.State == segment.Unfinalised && !leases.IsOnRecoveryList(openInfo.Path)
	})

	seg, err := st.GetSegmentByPath(filepath.Clean(openInfo.Path))
	if err != nil {
		t.Fatal(err)
	}
	if seg.State != segment.Unfinalised {
		t.Fatalf("state = %s, want unfinalised", seg.State)
	}
	if !seg.NotClassified {
		t.Fatal("expected NotClassified=true")
	}
	if seg.DurationKnown {
		t.Fatal("expected DurationKnown=false")
	}

	gotBytes, err := os.ReadFile(openInfo.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, origBytes) {
		t.Fatal("file bytes were modified on read error")
	}
}

func TestReindexReclassifiesDamagedAndPreservesFallback(t *testing.T) {
	st, storageDir, marker := setupTestEnv(t)
	base := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)

	// Valid closed -fb.mp4 file on disc whose DB row was previously marked damaged.
	fbInfo := writeOpenSegment(t, storageDir, "cam1", base, true, 3)
	if err := segment.Finalise(fbInfo.Path, fbInfo.Record); err != nil {
		t.Fatalf("Finalise fbInfo: %v", err)
	}
	fbStat, err := os.Stat(fbInfo.Path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertSegment(store.Segment{
		CameraID:      "cam1",
		Path:          fbInfo.Path,
		Start:         fbInfo.Start,
		DurationKnown: false,
		Bytes:         fbStat.Size(),
		State:         segment.Damaged,
		Fallback:      true,
	}); err != nil {
		t.Fatal(err)
	}

	// Matching .tmp file -> deleted.
	tmpFile := makeSegmentPath(t, storageDir, "cam1", base.Add(time.Minute), "eeeeeeee", false, true)
	if err := os.WriteFile(tmpFile, []byte("leftover"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Missing-file DB row -> removed.
	missingPath := filepath.Join(storageDir, "cam1", "2026", "11", "29", "18", "20261129T180200Z-ffffffff.mp4")
	if _, err := st.InsertSegment(store.Segment{
		CameraID:      "cam1",
		Path:          missingPath,
		Start:         base.Add(2 * time.Minute),
		Duration:      time.Second,
		DurationKnown: true,
		Bytes:         999,
		State:         segment.Closed,
	}); err != nil {
		t.Fatal(err)
	}

	// Also place an untracked segment for a camera not yet in the DB -> placeholder camera created.
	newCamInfo := writeOpenSegment(t, storageDir, "cam_orphan", base.Add(3*time.Minute), true, 2)

	report, err := Reindex(context.Background(), st, storageDir, marker, nil, testLogger())
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}

	if report.TempDeleted != 1 {
		t.Fatalf("TempDeleted = %d, want 1", report.TempDeleted)
	}
	if report.MissingRowsRemoved != 1 {
		t.Fatalf("MissingRowsRemoved = %d, want 1", report.MissingRowsRemoved)
	}
	if report.Closed != 2 {
		t.Fatalf("Closed = %d, want 2", report.Closed)
	}

	if _, err := os.Stat(tmpFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tmpFile should be deleted, err = %v", err)
	}
	if _, err := st.GetSegmentByPath(missingPath); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missingPath row should be removed, err = %v", err)
	}

	gotFB, err := st.GetSegmentByPath(fbInfo.Path)
	if err != nil {
		t.Fatalf("GetSegmentByPath(fbInfo): %v", err)
	}
	if gotFB.State != segment.Closed {
		t.Fatalf("fbInfo state = %s, want closed", gotFB.State)
	}
	if !gotFB.Fallback {
		t.Fatal("expected fbInfo Fallback=true")
	}
	if !gotFB.DurationKnown || gotFB.Duration <= 0 {
		t.Fatalf("expected fbInfo known non-zero duration, got known=%v dur=%v", gotFB.DurationKnown, gotFB.Duration)
	}

	// Verify placeholder camera was created disabled and its untracked -fb segment was indexed & finalised.
	cam, _, err := st.GetCamera("cam_orphan")
	if err != nil {
		t.Fatalf("GetCamera(cam_orphan): %v", err)
	}
	if cam.Enabled {
		t.Fatal("expected placeholder camera cam_orphan to be disabled")
	}
	gotOrphan, err := st.GetSegmentByPath(filepath.Clean(newCamInfo.Path))
	if err != nil {
		t.Fatalf("GetSegmentByPath(newCamInfo): %v", err)
	}
	if gotOrphan.State != segment.Closed || !gotOrphan.Fallback || !gotOrphan.DurationKnown || gotOrphan.Duration <= 0 {
		t.Fatalf("unexpected orphan segment: %+v", gotOrphan)
	}
}

func writeBigOpenSegment(t *testing.T, storageDir, camera string, start time.Time) segment.Info {
	t.Helper()
	var closed segment.Info
	w := &segment.Writer{
		Dir:     storageDir,
		Camera:  camera,
		MaxLen:  time.Hour,
		Slot:    segment.MinSlot,
		Wall:    func(arrival time.Duration) time.Time { return start.Add(arrival) },
		OnClose: func(info segment.Info) { closed = info },
	}
	params := testParams(t)
	dts := int64(0)
	for i := range 20 {
		if err := w.WriteGOP(params, testGOP(dts, 900), 0, false); err != nil {
			t.Fatalf("WriteGOP(%d): %v", i, err)
		}
		dts += 900 * (media.ClockRate / 10)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return closed
}

func TestReindexDamagedStubRepairFailureAndMarker(t *testing.T) {
	st, storageDir, marker := setupTestEnv(t)
	base := time.Date(2026, 11, 29, 19, 0, 0, 0, time.UTC)

	// Damaged file on disc.
	dmgPath := makeSegmentPath(t, storageDir, "cam1", base, "11111111", false, false)
	dmgBytes := []byte("corrupt non-mp4 payload")
	if err := os.WriteFile(dmgPath, dmgBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Creation stub (empty file) on disc.
	stubPath := makeSegmentPath(t, storageDir, "cam1", base.Add(time.Minute), "22222222", false, false)
	if err := os.WriteFile(stubPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// Big open segment whose index exceeds MinSlot, forcing Rewrite (which checks free space).
	bigInfo := writeBigOpenSegment(t, storageDir, "cam1", base.Add(2*time.Minute))

	// Wrong marker must fail with storage.ErrMissing and touch nothing.
	if _, err := Reindex(context.Background(), st, storageDir, "00000000000000000000000000000000", nil, testLogger()); !errors.Is(err, storage.ErrMissing) {
		t.Fatalf("Reindex with wrong marker err = %v, want storage.ErrMissing", err)
	}
	// A nil logger falls back to slog.Default (no panic).
	if _, err := Reindex(context.Background(), st, storageDir, "00000000000000000000000000000000", nil, nil); !errors.Is(err, storage.ErrMissing) {
		t.Fatalf("Reindex with nil logger err = %v, want storage.ErrMissing", err)
	}
	if _, err := os.Stat(stubPath); err != nil {
		t.Fatalf("stubPath should remain untouched on marker failure: %v", err)
	}

	noSpace := func(string) (uint64, error) { return 0, nil }
	report, err := Reindex(context.Background(), st, storageDir, marker, noSpace, testLogger())
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if report.Damaged != 1 {
		t.Fatalf("Damaged = %d, want 1", report.Damaged)
	}
	if report.Deleted != 1 {
		t.Fatalf("Deleted = %d, want 1", report.Deleted)
	}
	if report.Unfinalised != 1 {
		t.Fatalf("Unfinalised = %d, want 1", report.Unfinalised)
	}

	// Damaged file untouched and marked damaged in DB.
	gotDmgBytes, err := os.ReadFile(dmgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotDmgBytes, dmgBytes) {
		t.Fatal("damaged file bytes were modified during Reindex")
	}
	dmgRow, err := st.GetSegmentByPath(filepath.Clean(dmgPath))
	if err != nil {
		t.Fatal(err)
	}
	if dmgRow.State != segment.Damaged || dmgRow.DurationKnown {
		t.Fatalf("unexpected damaged row: %+v", dmgRow)
	}

	// Stub file and row deleted.
	if _, err := os.Stat(stubPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stubPath should be deleted, err = %v", err)
	}
	if _, err := st.GetSegmentByPath(filepath.Clean(stubPath)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stub row should be deleted, err = %v", err)
	}

	// Big open segment failed rewrite due to no space -> unfinalised, NotClassified=false.
	bigRow, err := st.GetSegmentByPath(filepath.Clean(bigInfo.Path))
	if err != nil {
		t.Fatal(err)
	}
	if bigRow.State != segment.Unfinalised || bigRow.NotClassified {
		t.Fatalf("unexpected unfinalised row: %+v", bigRow)
	}
}

func TestReindexDeadlineExceededDuringRepair(t *testing.T) {
	st, storageDir, marker := setupTestEnv(t)
	base := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)

	bigInfo := writeBigOpenSegment(t, storageDir, "cam1", base)

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(750*time.Millisecond))
	defer cancel()

	// Wait for the deadline to expire inside Repair's free-space check so Rewrite
	// returns context.DeadlineExceeded.
	var waitCalled atomic.Bool
	waitForDeadline := func(string) (uint64, error) {
		waitCalled.Store(true)
		<-ctx.Done()
		return 1 << 40, nil
	}

	report, err := Reindex(ctx, st, storageDir, marker, waitForDeadline, testLogger())
	if !waitCalled.Load() {
		t.Fatal("deadline expired before Repair free-space check")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Reindex err = %v, want context.DeadlineExceeded", err)
	}
	if report.Unfinalised != 0 {
		t.Fatalf("Unfinalised = %d, want 0 on deadline exceeded", report.Unfinalised)
	}

	// Segment should remain Open (not marked Unfinalised) when interrupted by deadline.
	row, err := st.GetSegmentByPath(filepath.Clean(bigInfo.Path))
	if err != nil {
		t.Fatal(err)
	}
	if row.State != segment.Open {
		t.Fatalf("state = %s, want open", row.State)
	}
}
