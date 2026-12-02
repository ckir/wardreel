package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/lock"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/rtsptest"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
	"github.com/ckir/wardreel/internal/testclip"
)

func TestUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"no arguments":    {},
		"unknown command": {"serve"},
		"no address":      {"record", "--out", "x"},
		"no folder":       {"record", "--url", "rtsp://h/s"},
		"stray argument":  {"record", "--url", "rtsp://h/s", "--out", "x", "extra"},
		"unknown flag":    {"record", "--nope"},
	}
	for name, args := range cases {
		var stderr bytes.Buffer
		if code := run(context.Background(), args, &stderr); code != 2 {
			t.Errorf("%s: exit code %d, want 2", name, code)
		}
		if !strings.Contains(stderr.String(), "usage: wardreel record") {
			t.Errorf("%s: usage not printed", name)
		}
	}
}

func TestBadCameraNameFails(t *testing.T) {
	var stderr bytes.Buffer
	code := run(context.Background(), []string{"record", "--url", "rtsp://h/s", "--out", t.TempDir(), "--camera", "../x"}, &stderr)
	if code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "camera name") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

// Being told to stop is not a failure: the command exits with 0 even when the
// camera was never reached.
func TestStopRequestExitsCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	var stderr bytes.Buffer
	code := run(ctx, []string{"record", "--url", "rtsp://127.0.0.1:1/none", "--out", t.TempDir()}, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d, want 0; stderr: %s", code, stderr.String())
	}
}

func TestOptionsComeFromTheCommandLine(t *testing.T) {
	var stderr bytes.Buffer
	o, ok := options([]string{"record", "--url", "rtsp://h/s", "--out", "d", "--camera", "yard", "--segment", "90s", "--udp"}, &stderr)
	if !ok {
		t.Fatalf("not accepted: %s", stderr.String())
	}
	if o.URL != "rtsp://h/s" || o.Dir != "d" || o.Camera != "yard" || o.SegmentLen != 90*time.Second || !o.UDP {
		t.Fatalf("options = %+v", o)
	}
	o, ok = options([]string{"record", "--url", "rtsp://h/s", "--out", "d"}, &stderr)
	if !ok || o.Camera != "camera" || o.SegmentLen != time.Minute || o.UDP {
		t.Fatalf("defaults = %+v", o)
	}
}

func TestReportSaysWhatHappenedToASegment(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, nil))
	report(log, "yard", segment.Info{Path: "a.mp4", State: segment.Closed, Duration: 5 * time.Second, Bytes: 1234})
	good := out.String()
	for _, want := range []string{"level=INFO", "segment closed", "camera=yard", "path=a.mp4", "state=closed", "duration=5s", "bytes=1234"} {
		if !strings.Contains(good, want) {
			t.Errorf("good segment: %q not in %s", want, good)
		}
	}
	out.Reset()
	report(log, "yard", segment.Info{Path: "b.mp4", State: segment.Damaged, Duration: 3 * time.Second, Bytes: 99, Damaged: true, Err: errors.New("disc gone")})
	bad := out.String()
	for _, want := range []string{"level=ERROR", "camera=yard", "path=b.mp4", "state=damaged", "duration=3s", "bytes=99", "disc gone"} {
		if !strings.Contains(bad, want) {
			t.Errorf("damaged segment: %q not in %s", want, bad)
		}
	}
}

// The command tells the operator about every file it closes.
func TestRecordingLogsItsClosedSegments(t *testing.T) {
	clip := testclip.Make(t, media.H264)
	srv, err := rtsptest.Start(clip, media.H264, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	code := run(ctx, []string{"record", "--url", srv.URL(), "--out", t.TempDir(), "--camera", "yard"}, &stderr)
	if code != 0 {
		t.Fatalf("exit code %d; stderr: %s", code, stderr.String())
	}
	// The file open at the stop is finalised within the shutdown limit.
	if got := stderr.String(); !strings.Contains(got, "segment closed") || !strings.Contains(got, "camera=yard") ||
		!strings.Contains(got, ".mp4") || !strings.Contains(got, "state=closed") {
		t.Fatalf("no finalised segment in the log: %s", got)
	}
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

func testH264GOP(dts int64, n int) []media.Unit {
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

func writeTestOpenSegment(t *testing.T, storageDir, camera string, start time.Time, gops int) segment.Info {
	t.Helper()
	var closed segment.Info
	w := &segment.Writer{
		Dir:     storageDir,
		Camera:  camera,
		MaxLen:  time.Minute,
		Wall:    func(arrival time.Duration) time.Time { return start.Add(arrival) },
		OnClose: func(info segment.Info) { closed = info },
	}
	params := testH264Params(t)
	for i := range gops {
		dts := int64(i) * media.ClockRate
		if err := w.WriteGOP(params, testH264GOP(dts, 10), 0, false); err != nil {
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

func TestSubcommandUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"reindex no data":              {"reindex"},
		"reindex new-db no storage":    {"reindex", "--data", "d", "--new-database"},
		"reindex storage without flag": {"reindex", "--data", "d", "--storage", "s"},
		"reindex stray arg":            {"reindex", "--data", "d", "extra"},
		"reindex unknown flag":         {"reindex", "--nope"},
		"reset-admin no data":          {"reset-admin"},
		"reset-admin stray arg":        {"reset-admin", "--data", "d", "extra"},
		"reset-admin unknown flag":     {"reset-admin", "--nope"},
	}
	for name, args := range cases {
		var stderr bytes.Buffer
		if code := run(context.Background(), args, &stderr); code != 2 {
			t.Errorf("%s: exit code %d, want 2 (stderr: %s)", name, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "usage: wardreel record") {
			t.Errorf("%s: usage not printed: %s", name, stderr.String())
		}
	}
}

func TestCLIReindex(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	storageDir := filepath.Join(tmp, "recordings")

	marker, err := storage.InitMarker(storageDir)
	if err != nil {
		t.Fatalf("InitMarker: %v", err)
	}

	st, err := store.Open(filepath.Join(dataDir, "wardreel.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := st.SetStorage(storageDir, marker); err != nil {
		t.Fatalf("SetStorage: %v", err)
	}
	if err := st.CreateCamera(store.Camera{ID: "cam1", Name: "Cam 1", Enabled: true}, nil); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	baseTime := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// 1. Closed segment on disc + in DB.
	closedInfo := writeTestOpenSegment(t, storageDir, "cam1", baseTime, 2)
	if err := segment.Finalise(closedInfo.Path, closedInfo.Record); err != nil {
		t.Fatalf("Finalise closed segment: %v", err)
	}
	fiClosed, err := os.Stat(closedInfo.Path)
	if err != nil {
		t.Fatalf("stat closed: %v", err)
	}
	if _, err := st.InsertSegment(store.Segment{
		CameraID:      "cam1",
		Path:          filepath.Clean(closedInfo.Path),
		Start:         baseTime,
		Duration:      closedInfo.Duration,
		DurationKnown: true,
		Bytes:         fiClosed.Size(),
		State:         segment.Closed,
	}); err != nil {
		t.Fatalf("InsertSegment closed: %v", err)
	}

	// 2. Open (unfinalised) segment on disc + in DB.
	openStart := baseTime.Add(2 * time.Minute)
	openInfo := writeTestOpenSegment(t, storageDir, "cam1", openStart, 2)
	fiOpen, err := os.Stat(openInfo.Path)
	if err != nil {
		t.Fatalf("stat open: %v", err)
	}
	if _, err := st.InsertSegment(store.Segment{
		CameraID:      "cam1",
		Path:          filepath.Clean(openInfo.Path),
		Start:         openStart,
		DurationKnown: false,
		Bytes:         fiOpen.Size(),
		State:         segment.Open,
	}); err != nil {
		t.Fatalf("InsertSegment open: %v", err)
	}

	// 3. Creation-stub segment (empty .mp4 matching naming) on disc + in DB.
	stubStart := baseTime.Add(4 * time.Minute)
	stubPath := filepath.Join(
		storageDir, "cam1",
		stubStart.Format("2006"), stubStart.Format("01"), stubStart.Format("02"), stubStart.Format("15"),
		stubStart.Format("20060102T150405Z")+"-deadbeef.mp4",
	)
	if err := os.MkdirAll(filepath.Dir(stubPath), 0o755); err != nil {
		t.Fatalf("mkdir stub: %v", err)
	}
	if err := os.WriteFile(stubPath, nil, 0o644); err != nil {
		t.Fatalf("write stub: %v", err)
	}
	if _, err := st.InsertSegment(store.Segment{
		CameraID:      "cam1",
		Path:          filepath.Clean(stubPath),
		Start:         stubStart,
		DurationKnown: false,
		Bytes:         0,
		State:         segment.Open,
	}); err != nil {
		t.Fatalf("InsertSegment stub: %v", err)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	var stderr bytes.Buffer
	code := run(context.Background(), []string{"reindex", "--data", dataDir}, &stderr)
	if code != 0 {
		t.Fatalf("reindex exit code %d, want 0; stderr:\n%s", code, stderr.String())
	}

	// Stub file must be deleted from disc.
	if _, err := os.Stat(stubPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stub %s to be deleted, stat err = %v", stubPath, err)
	}

	// Verify DB rows match disc: 2 closed segments, no stub row.
	st2, err := store.Open(filepath.Join(dataDir, "wardreel.db"))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()

	rows, err := st2.ListAllSegments()
	if err != nil {
		t.Fatalf("ListAllSegments: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d segments, want 2: %+v", len(rows), rows)
	}
	for _, r := range rows {
		if r.State != segment.Closed {
			t.Errorf("segment %s state = %q, want %q", r.Path, r.State, segment.Closed)
		}
		if _, err := os.Stat(r.Path); err != nil {
			t.Errorf("segment %s missing on disc: %v", r.Path, err)
		}
	}
}

func TestCLIReindexNewDatabase(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	storageDir := filepath.Join(tmp, "recordings")

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}
	corruptContent := []byte("corrupt-db-bytes")
	dbPath := filepath.Join(dataDir, "wardreel.db")
	if err := os.WriteFile(dbPath, corruptContent, 0o600); err != nil {
		t.Fatalf("write corrupt db: %v", err)
	}

	marker, err := storage.InitMarker(storageDir)
	if err != nil {
		t.Fatalf("InitMarker: %v", err)
	}

	segStart := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	segInfo := writeTestOpenSegment(t, storageDir, "yard", segStart, 2)
	if err := segment.Finalise(segInfo.Path, segInfo.Record); err != nil {
		t.Fatalf("Finalise: %v", err)
	}

	var stderr bytes.Buffer
	code := run(context.Background(), []string{
		"reindex", "--data", dataDir, "--new-database", "--storage", storageDir,
	}, &stderr)
	if code != 0 {
		t.Fatalf("reindex --new-database exit code %d, want 0; stderr:\n%s", code, stderr.String())
	}

	// Old corrupt DB must have been moved aside to wardreel.db.bak-* with original bytes intact.
	backups, err := filepath.Glob(filepath.Join(dataDir, "wardreel.db.bak-*"))
	if err != nil {
		t.Fatalf("glob backups: %v", err)
	}
	if len(backups) != 1 {
		t.Fatalf("expected 1 backup file, got %v", backups)
	}
	bakBytes, err := os.ReadFile(backups[0])
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	if !bytes.Equal(bakBytes, corruptContent) {
		t.Fatalf("backup content = %q, want %q", bakBytes, corruptContent)
	}

	// Fresh DB must adopt the existing marker and storage folder, recreate camera as disabled placeholder, and index segment as closed.
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open fresh db: %v", err)
	}
	defer st.Close()

	settings, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if settings.StorageDir != storageDir || settings.StorageMarker != marker {
		t.Fatalf("settings storage = (%q, %q), want (%q, %q)", settings.StorageDir, settings.StorageMarker, storageDir, marker)
	}

	cam, _, err := st.GetCamera("yard")
	if err != nil {
		t.Fatalf("GetCamera(yard): %v", err)
	}
	if cam.Enabled {
		t.Errorf("placeholder camera Enabled = true, want false")
	}
	if cam.Name != "yard" {
		t.Errorf("placeholder camera Name = %q, want %q", cam.Name, "yard")
	}

	rows, err := st.ListAllSegments()
	if err != nil {
		t.Fatalf("ListAllSegments: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d segments, want 1", len(rows))
	}
	if rows[0].State != segment.Closed {
		t.Errorf("segment state = %q, want %q", rows[0].State, segment.Closed)
	}
	if filepath.Clean(rows[0].Path) != filepath.Clean(segInfo.Path) {
		t.Errorf("segment path = %q, want %q", rows[0].Path, segInfo.Path)
	}
}

func TestCLIReindexNewDatabaseInvalidStorageLeavesOldDBUntouched(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	emptyStorage := filepath.Join(tmp, "no-marker")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(emptyStorage, 0o755); err != nil {
		t.Fatal(err)
	}

	orig := []byte("original-db-bytes")
	dbPath := filepath.Join(dataDir, "wardreel.db")
	if err := os.WriteFile(dbPath, orig, 0o600); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	code := run(context.Background(), []string{
		"reindex", "--data", dataDir, "--new-database", "--storage", emptyStorage,
	}, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; stderr:\n%s", code, stderr.String())
	}

	got, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read db after failed new-database: %v", err)
	}
	if !bytes.Equal(got, orig) {
		t.Fatalf("db was modified: got %q, want %q", got, orig)
	}
}

func TestCLIResetAdmin(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "wardreel.db")

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cfg, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	cfg.AdminHash = "$argon2id$v=19$m=65536,t=1,p=4$salt$hash"
	if err := st.UpdateSettings(cfg); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	exp := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	if _, err := st.DB().Exec(`INSERT INTO sessions (token_hash, created_at, expires_at) VALUES (?, ?, ?)`, "tok1", now, exp); err != nil {
		t.Fatalf("insert session 1: %v", err)
	}
	if _, err := st.DB().Exec(`INSERT INTO sessions (token_hash, created_at, expires_at) VALUES (?, ?, ?)`, "tok2", now, exp); err != nil {
		t.Fatalf("insert session 2: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var stderr bytes.Buffer
	code := run(context.Background(), []string{"reset-admin", "--data", dataDir}, &stderr)
	if code != 0 {
		t.Fatalf("reset-admin exit code %d, want 0; stderr:\n%s", code, stderr.String())
	}

	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer st2.Close()

	cfg2, err := st2.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings after reset: %v", err)
	}
	if cfg2.AdminHash != "" {
		t.Errorf("AdminHash = %q, want empty", cfg2.AdminHash)
	}
	var sessionCount int
	if err := st2.DB().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessionCount); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if sessionCount != 0 {
		t.Errorf("sessions count = %d, want 0", sessionCount)
	}
}

func TestCLILockRefusesSecondInstance(t *testing.T) {
	dataDir := t.TempDir()
	// Create wardreel.db so missing-DB pre-checks pass and the lock check is reached.
	if err := os.WriteFile(filepath.Join(dataDir, "wardreel.db"), []byte("placeholder"), 0o600); err != nil {
		t.Fatalf("write placeholder db: %v", err)
	}
	lk, err := lock.Acquire(dataDir)
	if err != nil {
		t.Fatalf("lock.Acquire: %v", err)
	}
	defer lk.Release()

	for _, args := range [][]string{
		{"reindex", "--data", dataDir},
		{"reset-admin", "--data", dataDir},
	} {
		var stderr bytes.Buffer
		code := run(context.Background(), args, &stderr)
		if code != 1 {
			t.Errorf("%v: exit code = %d, want 1; stderr: %s", args, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "already in use") {
			t.Errorf("%v: expected lock error in stderr, got: %s", args, stderr.String())
		}
	}
}

func TestCLIMissingDataDirDoesNotCreateIt(t *testing.T) {
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")

	for _, args := range [][]string{
		{"reindex", "--data", missingDir},
		{"reset-admin", "--data", missingDir},
	} {
		var stderr bytes.Buffer
		code := run(context.Background(), args, &stderr)
		if code != 1 {
			t.Errorf("%v: exit code = %d, want 1; stderr: %s", args, code, stderr.String())
		}
		if _, err := os.Stat(missingDir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%v: missing data dir was created (stat err = %v)", args, err)
		}
	}
}

func TestBackupDatabaseFilesMovesSidecarsAndAvoidsCollisions(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "wardreel.db")

	writeSet := func(tag string) {
		t.Helper()
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := os.WriteFile(dbPath+suffix, []byte(tag+suffix), 0o600); err != nil {
				t.Fatalf("write %s: %v", suffix, err)
			}
		}
	}

	writeSet("first")
	if err := backupDatabaseFiles(dbPath); err != nil {
		t.Fatalf("first backupDatabaseFiles: %v", err)
	}

	// All three original files should be gone.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(dbPath + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be moved aside, stat err = %v", dbPath+suffix, err)
		}
	}

	// Exactly one backup base should exist, with matching -wal and -shm sidecars.
	allBackups, err := filepath.Glob(filepath.Join(dataDir, "wardreel.db.bak-*"))
	if err != nil {
		t.Fatalf("glob backups: %v", err)
	}
	if len(allBackups) != 3 {
		t.Fatalf("expected 3 backup files (db, -wal, -shm), got %v", allBackups)
	}
	var firstBase string
	for _, p := range allBackups {
		if !strings.HasSuffix(p, "-wal") && !strings.HasSuffix(p, "-shm") {
			firstBase = p
		}
	}
	if firstBase == "" {
		t.Fatalf("could not find main backup file in %v", allBackups)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		got, err := os.ReadFile(firstBase + suffix)
		if err != nil {
			t.Fatalf("read %s: %v", firstBase+suffix, err)
		}
		if string(got) != "first"+suffix {
			t.Errorf("backup %s = %q, want %q", suffix, got, "first"+suffix)
		}
	}

	// Second backup (even within the same second) must not overwrite the first.
	writeSet("second")
	if err := backupDatabaseFiles(dbPath); err != nil {
		t.Fatalf("second backupDatabaseFiles: %v", err)
	}
	allBackups2, err := filepath.Glob(filepath.Join(dataDir, "wardreel.db.bak-*"))
	if err != nil {
		t.Fatalf("glob backups 2: %v", err)
	}
	if len(allBackups2) != 6 {
		t.Fatalf("expected 6 backup files after second backup, got %v", allBackups2)
	}
	// First backup must remain intact.
	gotFirst, err := os.ReadFile(firstBase)
	if err != nil {
		t.Fatalf("read first backup after second: %v", err)
	}
	if string(gotFirst) != "first" {
		t.Errorf("first backup was overwritten: got %q, want %q", gotFirst, "first")
	}
}
