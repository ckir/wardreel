package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/lock"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
)

func TestUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"no arguments":           {},
		"unknown command":        {"unknown"},
		"removed record command": {"record", "--url", "rtsp://h/s", "--out", "x"},
		"serve missing data":     {"serve"},
		"serve unknown flag":     {"serve", "--nope"},
		"serve stray arg":        {"serve", "--data", "d", "extra"},
		"serve empty listen":     {"serve", "--data", "d", "--listen", ""},
		"default unknown flag":   {"--nope"},
		"default missing data":   {"--listen", "127.0.0.1:0"},
	}
	for name, args := range cases {
		var stderr bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		code := run(ctx, args, &stderr)
		cancel()
		if code != 2 {
			t.Errorf("%s: exit code %d, want 2 (stderr: %s)", name, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "usage: wardreel") {
			t.Errorf("%s: usage not printed: %s", name, stderr.String())
		}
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
		"version stray arg":            {"version", "extra"},
		"-version stray arg":           {"-version", "extra"},
		"--version stray arg":          {"--version", "extra"},
	}
	for name, args := range cases {
		var stderr bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		code := run(ctx, args, &stderr)
		cancel()
		if code != 2 {
			t.Errorf("%s: exit code %d, want 2 (stderr: %s)", name, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "usage: wardreel") {
			t.Errorf("%s: usage not printed: %s", name, stderr.String())
		}
	}
}

func TestVersionCommand(t *testing.T) {
	for _, arg := range []string{"version", "-version", "--version"} {
		t.Run("default/"+arg, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runWithOutput(context.Background(), []string{arg}, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("exit code %d, want 0 (stderr: %s)", code, stderr.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("unexpected stderr: %s", stderr.String())
			}
			const want = "wardreel dev (none, unknown)\n"
			if stdout.String() != want {
				t.Fatalf("stdout = %q, want %q", stdout.String(), want)
			}
		})
	}

	t.Run("overridden metadata", func(t *testing.T) {
		origVersion, origCommit, origDate := version, commit, date
		defer func() {
			version, commit, date = origVersion, origCommit, origDate
		}()
		version = "0.1.0"
		commit = "abc1234"
		date = "2026-12-04T00:00:00Z"

		var stdout, stderr bytes.Buffer
		code := runWithOutput(context.Background(), []string{"version"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code %d, want 0 (stderr: %s)", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %s", stderr.String())
		}
		const want = "wardreel 0.1.0 (abc1234, 2026-12-04T00:00:00Z)\n"
		if stdout.String() != want {
			t.Fatalf("stdout = %q, want %q", stdout.String(), want)
		}
	})

	for _, args := range [][]string{
		{"version", "extra"},
		{"-version", "extra"},
		{"--version", "extra"},
	} {
		t.Run("extra/"+args[0], func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runWithOutput(context.Background(), args, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("exit code %d, want 2 (stderr: %s)", code, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("unexpected stdout: %s", stdout.String())
			}
			if !strings.Contains(stderr.String(), "usage: wardreel") {
				t.Fatalf("usage not printed: %s", stderr.String())
			}
		})
	}

	for _, arg := range []string{"-h", "--help"} {
		t.Run("help/"+arg, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runWithOutput(context.Background(), []string{arg}, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("exit code %d, want 2 (stderr: %s)", code, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("unexpected stdout: %s", stdout.String())
			}
			if !strings.Contains(stderr.String(), "usage: wardreel") {
				t.Fatalf("usage not printed: %s", stderr.String())
			}
		})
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

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var (
	listenAddrRe = regexp.MustCompile(`wardreel listening.*addr=([^\s"]+)`)
	setupCodeRe  = regexp.MustCompile(`One-time setup code:\s*([0-9a-fA-F]+)`)
)

func startServe(t *testing.T, args []string) (context.CancelFunc, <-chan int, *syncBuffer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stderr := &syncBuffer{}
	exitCh := make(chan int, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		exitCh <- run(ctx, args, stderr)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return cancel, exitCh, stderr
}

func waitForServeReady(t *testing.T, stderr *syncBuffer, exitCh <-chan int) (addr string, setupCode string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case code := <-exitCh:
			t.Fatalf("serve exited unexpectedly with code %d; stderr:\n%s", code, stderr.String())
		default:
		}
		out := stderr.String()
		if strings.Contains(out, "wardreel listening") {
			if m := listenAddrRe.FindStringSubmatch(out); len(m) == 2 {
				addr = m[1]
				if cm := setupCodeRe.FindStringSubmatch(out); len(cm) == 2 {
					setupCode = cm[1]
				}
				return addr, setupCode
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for wardreel listening log; stderr:\n%s", stderr.String())
	return "", ""
}

func stopServeAndWait(t *testing.T, cancel context.CancelFunc, exitCh <-chan int, stderr *syncBuffer) {
	t.Helper()
	stopServeWithin(t, cancel, exitCh, stderr, 15*time.Second)
}

func stopServeWithin(t *testing.T, cancel context.CancelFunc, exitCh <-chan int, stderr *syncBuffer, timeout time.Duration) {
	t.Helper()
	cancel()
	select {
	case code := <-exitCh:
		if code != 0 {
			t.Fatalf("serve exit code = %d, want 0; stderr:\n%s", code, stderr.String())
		}
	case <-time.After(timeout):
		t.Fatalf("timed out after %v waiting for serve shutdown; stderr:\n%s", timeout, stderr.String())
	}
}

func completeSetup(t *testing.T, client *http.Client, baseURL, setupCode string) *http.Cookie {
	t.Helper()
	setupBody, err := json.Marshal(map[string]string{
		"code":     setupCode,
		"password": "test-password-123",
	})
	if err != nil {
		t.Fatal(err)
	}
	setupResp, err := client.Post(baseURL+"/api/v1/auth/setup", "application/json", bytes.NewReader(setupBody))
	if err != nil {
		t.Fatalf("POST /api/v1/auth/setup: %v", err)
	}
	setupRespBody, _ := io.ReadAll(setupResp.Body)
	setupResp.Body.Close()
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/setup status = %d, want 200; body = %s", setupResp.StatusCode, setupRespBody)
	}
	for _, c := range setupResp.Cookies() {
		if c.Name == "wardreel_session" && c.Value != "" {
			return c
		}
	}
	t.Fatalf("expected wardreel_session cookie from setup response")
	return nil
}

func getAuthStatus(t *testing.T, client *http.Client, baseURL string) (setupRequired, authenticated bool) {
	t.Helper()
	resp, err := client.Get(baseURL + "/api/v1/auth/status")
	if err != nil {
		t.Fatalf("GET /api/v1/auth/status: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET /api/v1/auth/status status = %d, body = %s", resp.StatusCode, body)
	}
	var payload struct {
		SetupRequired bool `json:"setup_required"`
		Authenticated bool `json:"authenticated"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode auth status: %v", err)
	}
	return payload.SetupRequired, payload.Authenticated
}

func TestServeCommandLifecycleAndRemovedRecord(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	client := &http.Client{Timeout: 5 * time.Second}

	// 1. Start serve with default subcommand syntax (--data ... --listen 127.0.0.1:0).
	cancel1, exitCh1, stderr1 := startServe(t, []string{"--data", dataDir, "--listen", "127.0.0.1:0"})

	addr1, setupCode1 := waitForServeReady(t, stderr1, exitCh1)
	if setupCode1 == "" {
		t.Fatalf("expected one-time setup code on first run; stderr:\n%s", stderr1.String())
	}
	baseURL1 := "http://" + addr1

	setupReq, authed := getAuthStatus(t, client, baseURL1)
	if !setupReq || authed {
		t.Fatalf("auth status = (setup_required=%v, authenticated=%v), want (true, false)", setupReq, authed)
	}

	// Verify embedded Web UI is served at "/".
	uiResp, err := client.Get(baseURL1 + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	uiBody, _ := io.ReadAll(uiResp.Body)
	uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200; body = %s", uiResp.StatusCode, uiBody)
	}
	if ct := uiResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("GET / Content-Type = %q, want text/html...", ct)
	}

	// Complete first-run setup and verify authenticated /api/v1/system works.
	sessionCookie := completeSetup(t, client, baseURL1, setupCode1)

	sysReq, err := http.NewRequest(http.MethodGet, baseURL1+"/api/v1/system", nil)
	if err != nil {
		t.Fatal(err)
	}
	sysReq.AddCookie(sessionCookie)
	sysResp, err := client.Do(sysReq)
	if err != nil {
		t.Fatalf("GET /api/v1/system: %v", err)
	}
	sysBody, _ := io.ReadAll(sysResp.Body)
	sysResp.Body.Close()
	if sysResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/system status = %d, want 200; body = %s", sysResp.StatusCode, sysBody)
	}

	// Second instance against the same data directory must fail immediately.
	var stderrDup bytes.Buffer
	dupCode := run(context.Background(), []string{"serve", "--data", dataDir, "--listen", "127.0.0.1:0"}, &stderrDup)
	if dupCode != 1 {
		t.Fatalf("duplicate serve exit code = %d, want 1; stderr:\n%s", dupCode, stderrDup.String())
	}
	if !strings.Contains(stderrDup.String(), "already in use") {
		t.Fatalf("expected lock error in duplicate serve stderr, got:\n%s", stderrDup.String())
	}

	// Open an authenticated SSE stream and verify shutdown unblocks it promptly (<3s) without HTTP shutdown errors.
	sseClient := &http.Client{}
	sseReq, err := http.NewRequest(http.MethodGet, baseURL1+"/api/v1/events/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.AddCookie(sessionCookie)
	sseResp, err := sseClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/v1/events/stream: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(sseResp.Body)
		t.Fatalf("GET /api/v1/events/stream status = %d, want 200; body = %s", sseResp.StatusCode, body)
	}

	type sseReadResult struct {
		line string
		err  error
	}
	sseLineCh := make(chan sseReadResult, 8)
	go func() {
		r := bufio.NewReader(sseResp.Body)
		for {
			line, err := r.ReadString('\n')
			sseLineCh <- sseReadResult{line: line, err: err}
			if err != nil {
				return
			}
		}
	}()

	statusDeadline := time.After(5 * time.Second)
	for gotStatus := false; !gotStatus; {
		select {
		case res := <-sseLineCh:
			if res.err != nil {
				t.Fatalf("reading initial SSE event: %v (last line: %q)", res.err, res.line)
			}
			if strings.TrimSpace(res.line) == "event: status" {
				gotStatus = true
			}
		case <-statusDeadline:
			t.Fatalf("timed out waiting for initial SSE status event")
		}
	}

	// Shut down first instance cleanly and verify lock is released.
	stopServeWithin(t, cancel1, exitCh1, stderr1, 3*time.Second)

	eofDeadline := time.After(2 * time.Second)
	for reachedEOF := false; !reachedEOF; {
		select {
		case res := <-sseLineCh:
			if res.err == io.EOF {
				reachedEOF = true
			} else if res.err != nil {
				t.Fatalf("expected io.EOF from SSE stream after shutdown, got %v", res.err)
			}
		case <-eofDeadline:
			t.Fatalf("timed out waiting for SSE stream io.EOF after shutdown")
		}
	}
	if strings.Contains(stderr1.String(), "http shutdown failed") {
		t.Fatalf("unexpected http shutdown failure in stderr:\n%s", stderr1.String())
	}

	lk, err := lock.Acquire(dataDir)
	if err != nil {
		t.Fatalf("lock.Acquire after serve shutdown failed: %v", err)
	}
	if err := lk.Release(); err != nil {
		t.Fatalf("lock.Release failed: %v", err)
	}

	// 2. Restart with explicit "serve": no setup code should be printed.
	cancel2, exitCh2, stderr2 := startServe(t, []string{"serve", "--data", dataDir, "--listen", "127.0.0.1:0"})

	addr2, setupCode2 := waitForServeReady(t, stderr2, exitCh2)
	if setupCode2 != "" || strings.Contains(stderr2.String(), "setup code") {
		t.Fatalf("unexpected setup code printed after admin already exists; stderr:\n%s", stderr2.String())
	}
	setupReq2, _ := getAuthStatus(t, client, "http://"+addr2)
	if setupReq2 {
		t.Fatalf("setup_required = true after admin setup, want false")
	}
	stopServeAndWait(t, cancel2, exitCh2, stderr2)

	// 3. reset-admin clears admin so next serve prints a fresh setup code.
	var resetStderr bytes.Buffer
	if code := run(context.Background(), []string{"reset-admin", "--data", dataDir}, &resetStderr); code != 0 {
		t.Fatalf("reset-admin exit code = %d, want 0; stderr:\n%s", code, resetStderr.String())
	}

	cancel3, exitCh3, stderr3 := startServe(t, []string{"serve", "--data", dataDir, "--listen", "127.0.0.1:0"})

	addr3, setupCode3 := waitForServeReady(t, stderr3, exitCh3)
	if setupCode3 == "" {
		t.Fatalf("expected fresh one-time setup code after reset-admin; stderr:\n%s", stderr3.String())
	}
	setupReq3, _ := getAuthStatus(t, client, "http://"+addr3)
	if !setupReq3 {
		t.Fatalf("setup_required = false after reset-admin, want true")
	}
	stopServeAndWait(t, cancel3, exitCh3, stderr3)

	// 4. Removed record command exits 2 with usage text.
	var recStderr bytes.Buffer
	ctx4, cancel4 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel4()
	if code := run(ctx4, []string{"record", "--url", "rtsp://h/s", "--out", "x"}, &recStderr); code != 2 {
		t.Fatalf("removed record exit code = %d, want 2; stderr:\n%s", code, recStderr.String())
	}
	if !strings.Contains(recStderr.String(), "usage: wardreel") {
		t.Fatalf("expected usage text for removed record command, got:\n%s", recStderr.String())
	}
}

func TestServeCommandFFmpegAndBindFailure(t *testing.T) {
	t.Run("missing ffmpeg path and version", func(t *testing.T) {
		tmp := t.TempDir()
		dataDir := filepath.Join(tmp, "data")
		missingFFmpeg := filepath.Join(tmp, "missing-wardreel-ffmpeg")

		cancel, exitCh, stderr := startServe(t, []string{
			"serve", "--data", dataDir, "--listen", "127.0.0.1:0", "--ffmpeg", missingFFmpeg,
		})
		addr, setupCode := waitForServeReady(t, stderr, exitCh)
		if setupCode == "" {
			t.Fatalf("expected one-time setup code; stderr:\n%s", stderr.String())
		}
		baseURL := "http://" + addr

		client := &http.Client{Timeout: 5 * time.Second}
		sessionCookie := completeSetup(t, client, baseURL, setupCode)

		req, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/system", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(sessionCookie)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET /api/v1/system: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("GET /api/v1/system status = %d, want 200; body = %s", resp.StatusCode, body)
		}

		var sys struct {
			Version         string `json:"version"`
			FFmpegAvailable bool   `json:"ffmpeg_available"`
			FFmpegError     string `json:"ffmpeg_error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&sys); err != nil {
			t.Fatalf("decode /api/v1/system: %v", err)
		}
		if sys.Version != version {
			t.Errorf("version = %q, want %q", sys.Version, version)
		}
		if sys.FFmpegAvailable {
			t.Errorf("ffmpeg_available = true, want false")
		}
		if !strings.Contains(sys.FFmpegError, "probe ffmpeg version ("+missingFFmpeg+"):") {
			t.Errorf("ffmpeg_error = %q, want reference to failed probe of %q", sys.FFmpegError, missingFFmpeg)
		}

		stopServeAndWait(t, cancel, exitCh, stderr)
	})

	t.Run("bind failure releases lock", func(t *testing.T) {
		dataDir2 := filepath.Join(t.TempDir(), "data")
		var stderr bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		code := run(ctx, []string{"serve", "--data", dataDir2, "--listen", "127.0.0.1:99999"}, &stderr)
		if code != 1 {
			t.Fatalf("bind failure exit code = %d, want 1; stderr:\n%s", code, stderr.String())
		}

		lk, err := lock.Acquire(dataDir2)
		if err != nil {
			t.Fatalf("lock.Acquire after bind failure failed: %v", err)
		}
		if err := lk.Release(); err != nil {
			t.Fatalf("lock.Release failed: %v", err)
		}
	})
}
