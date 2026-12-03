package store

import (
	"bytes"
	"errors"
	"log/slog"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "wardreel.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestSplitRTSPCredentials(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		wantURL  string
		wantUser string
		wantPass string
	}{
		{
			name:     "embedded user and pass",
			raw:      "rtsp://admin:s3cr3t@192.168.1.10:554/stream1",
			wantURL:  "rtsp://192.168.1.10:554/stream1",
			wantUser: "admin",
			wantPass: "s3cr3t",
		},
		{
			name:     "rtsps uppercase scheme with encoded chars",
			raw:      "RTSPS://user%20name:p%40ss%2Fword@cam.local:322/h264?ch=1",
			wantURL:  "rtsps://cam.local:322/h264?ch=1",
			wantUser: "user name",
			wantPass: "p@ss/word",
		},
		{
			name:     "username only without password",
			raw:      "rtsp://viewer@10.0.0.5/live",
			wantURL:  "rtsp://10.0.0.5/live",
			wantUser: "viewer",
			wantPass: "",
		},
		{
			name:     "no credentials",
			raw:      "rtsp://10.0.0.5:554/main",
			wantURL:  "rtsp://10.0.0.5:554/main",
			wantUser: "",
			wantPass: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clean, user, pass, err := SplitRTSPCredentials(tc.raw)
			if err != nil {
				t.Fatalf("SplitRTSPCredentials(%q) unexpected error: %v", tc.raw, err)
			}
			if clean != tc.wantURL {
				t.Errorf("cleanURL = %q, want %q", clean, tc.wantURL)
			}
			if user != tc.wantUser {
				t.Errorf("username = %q, want %q", user, tc.wantUser)
			}
			if pass != tc.wantPass {
				t.Errorf("password = %q, want %q", pass, tc.wantPass)
			}

			rebuilt := BuildRTSPURL(clean, user, pass)
			c2, u2, p2, err := SplitRTSPCredentials(rebuilt)
			if err != nil {
				t.Fatalf("round-trip SplitRTSPCredentials(%q): %v", rebuilt, err)
			}
			if c2 != tc.wantURL || u2 != tc.wantUser || p2 != tc.wantPass {
				t.Errorf("round-trip mismatch: got (%q, %q, %q), want (%q, %q, %q)", c2, u2, p2, tc.wantURL, tc.wantUser, tc.wantPass)
			}
		})
	}
}

func TestSplitRTSPCredentialsRejectsOtherSchemes(t *testing.T) {
	invalid := []string{
		"http://192.168.1.10/stream",
		"https://admin:pass@192.168.1.10/stream",
		"file:///etc/passwd",
		"ftp://user:pass@host/file",
		"rtsp:///no-host",
		"rtsp://admin:pass@/no-host",
		"rtsp://:554/no-hostname",
		"",
		"://bad-url",
	}

	for _, raw := range invalid {
		if _, _, _, err := SplitRTSPCredentials(raw); err == nil {
			t.Errorf("SplitRTSPCredentials(%q) expected error, got nil", raw)
		}
	}

	// Ensure parse errors never echo embedded passwords.
	_, _, _, err := SplitRTSPCredentials("rtsp://admin:DontLeakThisPass@10.0.0.1:badport/stream\x7f")
	if err == nil {
		t.Fatal("expected parse error for malformed URL, got nil")
	}
	if strings.Contains(err.Error(), "DontLeakThisPass") {
		t.Errorf("SplitRTSPCredentials error leaked password: %v", err)
	}
}

func TestRedactHandlerRemovesCredentialsFromLogs(t *testing.T) {
	secrets := &SecretRegistry{}
	secrets.Set([]string{"SuperSecretPass!", "TokenValue99"})

	var buf bytes.Buffer
	inner := slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	h := NewRedactHandler(inner, secrets)
	logger := slog.New(h)

	// Log with embedded URL credentials and registered secrets across message,
	// string attr, error attr, WithAttrs, and slog.Group.
	loggerWith := logger.With(
		slog.String("with_url", "rtsp://camuser:campass@10.0.0.2:554/main"),
		slog.String("with_secret", "prefix-SuperSecretPass!-suffix"),
	)
	loggerWith.Error(
		"failed connecting to RTSPS://alice:hunter2@cam.local/live using TokenValue99",
		slog.String("stream", "rtsp://bob:p@ssword@10.0.0.3:554/sub"),
		slog.Any("err", errors.New("dial rtsp://eve_user:secret123@10.0.0.4/stream: SuperSecretPass!")),
		slog.Group("details",
			slog.String("nested_url", "rtsp://nested_user:pw@10.0.0.5/live"),
			slog.String("nested_secret", "TokenValue99"),
		),
	)

	// Also verify WithGroup preserves redaction.
	logger.WithGroup("grp").Info("group secret SuperSecretPass!", slog.String("u", "rtsp://u:p@10.0.0.6/s"))

	// Verify KindAny fallback (bytes, slices, maps, structs), typed-nil safety,
	// and Stream.LogValue() masking.
	var nilErr *url.Error
	var nilStringer *bytes.Buffer
	logger.Info("complex attrs",
		slog.Any("raw_bytes", []byte("rtsp://byteu:bytep@10.0.0.7/s SuperSecretPass!")),
		slog.Any("str_slice", []string{"ok", "rtsp://sliceu:slicep@10.0.0.8/s", "TokenValue99"}),
		slog.Any("meta_map", map[string]any{"k": "SuperSecretPass!"}),
		slog.Any("typed_nil_err", nilErr),
		slog.Any("typed_nil_str", nilStringer),
		slog.Any("stream_obj", Stream{
			CameraID:  "cam1",
			Role:      "main",
			RTSPURL:   "rtsp://stuser:stpass@10.0.0.9/main",
			Username:  "stuser",
			Password:  "StreamStructPass99",
			Transport: "tcp",
		}),
	)

	out := buf.String()
	forbidden := []string{
		"camuser", "campass",
		"SuperSecretPass!", "TokenValue99",
		"alice", "hunter2",
		"bob", "p@ssword",
		"eve_user", "secret123",
		"nested_user", "pw@",
		"u:p@",
		"byteu", "bytep",
		"sliceu", "slicep",
		"stpass", "StreamStructPass99",
	}
	for _, secret := range forbidden {
		if strings.Contains(out, secret) {
			t.Errorf("log output leaked %q:\n%s", secret, out)
		}
	}

	expected := []string{
		"rtsp://***@10.0.0.2:554/main",
		"RTSPS://***@cam.local/live",
		"rtsp://***@10.0.0.3:554/sub",
		"rtsp://***@10.0.0.4/stream",
		"rtsp://***@10.0.0.5/live",
		"rtsp://***@10.0.0.6/s",
		"rtsp://***@10.0.0.7/s",
		"rtsp://***@10.0.0.8/s",
		"rtsp://***@10.0.0.9/main",
		"prefix-***-suffix",
	}
	for _, want := range expected {
		if !strings.Contains(out, want) {
			t.Errorf("log output missing expected redacted string %q:\n%s", want, out)
		}
	}

	// Verify SecretRegistry.RedactString directly, including nil receiver safety.
	var nilReg *SecretRegistry
	if got := nilReg.RedactString("dial rtsp://u:p@10.0.0.1/live"); got != "dial rtsp://***@10.0.0.1/live" {
		t.Errorf("nil SecretRegistry.RedactString = %q, want %q", got, "dial rtsp://***@10.0.0.1/live")
	}
	if got := secrets.RedactString("RTSPS://u:p@cam.local/live SuperSecretPass!"); got != "RTSPS://***@cam.local/live ***" {
		t.Errorf("SecretRegistry.RedactString = %q, want %q", got, "RTSPS://***@cam.local/live ***")
	}
}

func TestCameraCRUDAndSoftRemovePurge(t *testing.T) {
	st := openTestStore(t)

	// Reject invalid camera IDs including Windows reserved device names.
	invalidIDs := []string{"", "has space", "bad/slash", "CON", "nul", "PrN", "COM1", "lpt9", strings.Repeat("a", 65)}
	for _, id := range invalidIDs {
		if err := ValidCameraID(id); err == nil {
			t.Errorf("ValidCameraID(%q) expected error, got nil", id)
		}
		if err := st.CreateCamera(Camera{ID: id, Name: "bad"}, nil); err == nil {
			t.Errorf("CreateCamera(%q) expected error, got nil", id)
		}
	}

	// Create camera with embedded RTSP credentials.
	cam := Camera{
		ID:      "front_door",
		Name:    "Front Door",
		Enabled: true,
	}
	streams := []Stream{
		{
			Role:    "main",
			RTSPURL: "rtsp://admin:mysecret@192.168.1.50:554/stream1",
		},
		{
			Role:      "sub",
			RTSPURL:   "rtsp://ignored:creds@192.168.1.50:554/stream2",
			Username:  "explicit_user",
			Password:  "explicit_pass",
			Transport: "udp",
		},
	}
	if err := st.CreateCamera(cam, streams); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	gotCam, gotStreams, err := st.GetCamera("front_door")
	if err != nil {
		t.Fatalf("GetCamera: %v", err)
	}
	if gotCam.Name != "Front Door" || !gotCam.Enabled || gotCam.Removed {
		t.Errorf("unexpected camera fields: %+v", gotCam)
	}
	if gotCam.RecordMode != "continuous" || gotCam.FallbackMode != "continuous" || gotCam.MotionMode != "full" {
		t.Errorf("defaults not applied: %+v", gotCam)
	}
	if gotCam.CreatedAt.IsZero() || gotCam.UpdatedAt.IsZero() {
		t.Errorf("timestamps not populated: %+v", gotCam)
	}
	if len(gotStreams) != 2 {
		t.Fatalf("len(streams) = %d, want 2", len(gotStreams))
	}
	byRole := map[string]Stream{}
	for _, s := range gotStreams {
		byRole[s.Role] = s
	}
	if mainSt := byRole["main"]; mainSt.RTSPURL != "rtsp://192.168.1.50:554/stream1" || mainSt.Username != "admin" || mainSt.Password != "mysecret" || mainSt.Transport != "tcp" {
		t.Errorf("main stream mismatch: %+v", mainSt)
	}
	if subSt := byRole["sub"]; subSt.RTSPURL != "rtsp://192.168.1.50:554/stream2" || subSt.Username != "explicit_user" || subSt.Password != "explicit_pass" || subSt.Transport != "udp" {
		t.Errorf("sub stream mismatch: %+v", subSt)
	}

	// Add and list zones.
	zones := []Zone{
		{Name: "driveway", PointsJSON: "[[0,0],[1,0],[1,1]]", Mode: "include"},
		{Name: "tree", PointsJSON: "[[0.2,0.2],[0.4,0.2],[0.4,0.4]]", Mode: "exclude"},
	}
	if err := st.ReplaceZones("front_door", zones); err != nil {
		t.Fatalf("ReplaceZones: %v", err)
	}
	gotZones, err := st.ListZones("front_door")
	if err != nil {
		t.Fatalf("ListZones: %v", err)
	}
	if len(gotZones) != 2 || gotZones[0].Name != "driveway" || gotZones[1].Mode != "exclude" {
		t.Errorf("unexpected zones: %+v", gotZones)
	}

	// Update camera & stream, verifying intentional 0 values are preserved and
	// explicit Username without Password does not inherit URL-embedded Password.
	gotCam.Name = "Front Porch"
	gotCam.RecordMode = "motion"
	gotCam.PreTriggerSec = 0
	gotCam.PostTriggerSec = 0
	gotCam.MotionStartDelayMs = 0
	gotCam.FallbackMaxAgeSec = 0
	if err := st.UpdateCamera(gotCam, []Stream{
		{Role: "main", RTSPURL: "rtsp://newu:newp@192.168.1.51:554/h264", Transport: "tcp"},
		{Role: "sub", RTSPURL: "rtsp://urluser:urlpass@192.168.1.51:554/sub", Username: "onlyuser", Transport: "tcp"},
	}); err != nil {
		t.Fatalf("UpdateCamera: %v", err)
	}
	updatedCam, updatedStreams, err := st.GetCamera("front_door")
	if err != nil {
		t.Fatalf("GetCamera after update: %v", err)
	}
	if updatedCam.Name != "Front Porch" || updatedCam.RecordMode != "motion" {
		t.Errorf("camera not updated: %+v", updatedCam)
	}
	if updatedCam.PreTriggerSec != 0 || updatedCam.PostTriggerSec != 0 || updatedCam.MotionStartDelayMs != 0 || updatedCam.FallbackMaxAgeSec != 0 {
		t.Errorf("UpdateCamera overwrote intentional 0 values: %+v", updatedCam)
	}
	if len(updatedStreams) != 2 || updatedStreams[0].RTSPURL != "rtsp://192.168.1.51:554/h264" || updatedStreams[0].Username != "newu" {
		t.Errorf("streams not updated: %+v", updatedStreams)
	}
	if updatedStreams[1].Username != "onlyuser" || updatedStreams[1].Password != "" {
		t.Errorf("sub stream mixed explicit username with URL password: %+v", updatedStreams[1])
	}

	// Placeholder camera.
	if err := st.CreatePlaceholderCamera("legacy_cam"); err != nil {
		t.Fatalf("CreatePlaceholderCamera: %v", err)
	}
	ph, phStreams, err := st.GetCamera("legacy_cam")
	if err != nil {
		t.Fatalf("GetCamera placeholder: %v", err)
	}
	if ph.Enabled || ph.Name != "legacy_cam" || len(phStreams) != 0 {
		t.Errorf("unexpected placeholder camera: %+v, streams=%+v", ph, phStreams)
	}

	// Insert a segment referencing front_door so purge must retain it.
	_, err = st.DB().Exec(
		`INSERT INTO segments (camera_id, path, start_utc, bytes, state) VALUES (?, ?, ?, ?, ?)`,
		"front_door", "front_door/2026-01-01/seg001.mp4", time.Now().UTC().Format(time.RFC3339Nano), 1024, "closed",
	)
	if err != nil {
		t.Fatalf("insert segment: %v", err)
	}

	// Soft-remove front_door.
	if err := st.MarkCameraRemoved("front_door"); err != nil {
		t.Fatalf("MarkCameraRemoved: %v", err)
	}

	// ListCameras(false) excludes removed; ListCameras(true) includes it and its streams.
	active, activeStreams, err := st.ListCameras(false)
	if err != nil {
		t.Fatalf("ListCameras(false): %v", err)
	}
	if len(active) != 1 || active[0].ID != "legacy_cam" {
		t.Errorf("ListCameras(false) = %+v, want only legacy_cam", active)
	}
	if _, hasRemoved := activeStreams["front_door"]; hasRemoved {
		t.Errorf("ListCameras(false) streamMap should not include removed camera front_door")
	}
	allCams, allStreams, err := st.ListCameras(true)
	if err != nil {
		t.Fatalf("ListCameras(true): %v", err)
	}
	if len(allCams) != 2 {
		t.Errorf("ListCameras(true) len = %d, want 2", len(allCams))
	}
	if len(allStreams["front_door"]) != 2 {
		t.Errorf("ListCameras(true) front_door streams = %d, want 2", len(allStreams["front_door"]))
	}

	// PurgeRemovedCameras keeps front_door while segment exists.
	purged, err := st.PurgeRemovedCameras()
	if err != nil {
		t.Fatalf("PurgeRemovedCameras (with segment): %v", err)
	}
	if purged != 0 {
		t.Errorf("purged = %d, want 0 while segment exists", purged)
	}
	if _, _, err := st.GetCamera("front_door"); err != nil {
		t.Errorf("front_door should still exist while segment exists: %v", err)
	}

	// Delete the segment, then PurgeRemovedCameras should delete front_door.
	if _, err := st.DB().Exec(`DELETE FROM segments WHERE camera_id = ?`, "front_door"); err != nil {
		t.Fatalf("delete segment: %v", err)
	}
	purged, err = st.PurgeRemovedCameras()
	if err != nil {
		t.Fatalf("PurgeRemovedCameras (after segment deleted): %v", err)
	}
	if purged != 1 {
		t.Errorf("purged = %d, want 1", purged)
	}
	if _, _, err := st.GetCamera("front_door"); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetCamera(front_door) after purge = %v, want ErrNotFound", err)
	}

	// DeleteCamera on legacy_cam succeeds, and second delete returns ErrNotFound.
	if err := st.DeleteCamera("legacy_cam"); err != nil {
		t.Fatalf("DeleteCamera: %v", err)
	}
	if err := st.DeleteCamera("legacy_cam"); !errors.Is(err, ErrNotFound) {
		t.Errorf("second DeleteCamera = %v, want ErrNotFound", err)
	}
}

func TestResetAdminClearsPasswordAndSessions(t *testing.T) {
	st := openTestStore(t)

	// Set settings and admin_hash.
	s, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	s.AdminHash = "$argon2id$v=19$m=65536,t=1,p=4$salt$hash"
	s.MinFreeBytes = 10 << 30
	s.SegmentLenSec = 30
	s.SlotBytes = 1 << 30
	if err := st.UpdateSettings(s); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	if err := st.SetStorage("E:\\recordings", "marker-123"); err != nil {
		t.Fatalf("SetStorage: %v", err)
	}

	// Insert 2 sessions.
	now := time.Now().UTC()
	for _, tok := range []string{"hash-1", "hash-2"} {
		_, err := st.DB().Exec(
			`INSERT INTO sessions (token_hash, created_at, expires_at) VALUES (?, ?, ?)`,
			tok, now.Format(time.RFC3339Nano), now.Add(time.Hour).Format(time.RFC3339Nano),
		)
		if err != nil {
			t.Fatalf("insert session %s: %v", tok, err)
		}
	}

	if err := st.ResetAdmin(); err != nil {
		t.Fatalf("ResetAdmin: %v", err)
	}

	got, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings after ResetAdmin: %v", err)
	}
	if got.AdminHash != "" {
		t.Errorf("AdminHash = %q, want empty", got.AdminHash)
	}
	if got.StorageDir != "E:\\recordings" || got.StorageMarker != "marker-123" {
		t.Errorf("storage settings unexpectedly modified: %+v", got)
	}
	if got.SchemaVersion != CurrentSchemaVersion {
		t.Errorf("SchemaVersion = %d, want %d", got.SchemaVersion, CurrentSchemaVersion)
	}

	var count int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&count); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if count != 0 {
		t.Errorf("sessions count = %d, want 0", count)
	}
}

func TestPurgeRemovedCamerasDeletesOrphanedEvents(t *testing.T) {
	st := openTestStore(t)

	for _, id := range []string{"active_cam", "removed_with_seg", "removed_orphan"} {
		if err := st.CreateCamera(Camera{ID: id, Name: id, Enabled: id == "active_cam"}, nil); err != nil {
			t.Fatalf("CreateCamera(%q): %v", id, err)
		}
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if _, err := st.DB().Exec(
		`INSERT INTO segments (camera_id, path, start_utc, bytes, state) VALUES (?, ?, ?, ?, ?)`,
		"removed_with_seg", "removed_with_seg/2026/06/01/12/seg.mp4", now.Format(time.RFC3339Nano), 100, "closed",
	); err != nil {
		t.Fatalf("insert segment: %v", err)
	}

	for _, id := range []string{"active_cam", "removed_with_seg", "removed_orphan"} {
		if _, err := st.InsertEvent(Event{
			CameraID:  id,
			ZoneName:  "all",
			Start:     now,
			End:       now.Add(5 * time.Second),
			HasEnd:    true,
			PeakScore: 2.0,
		}); err != nil {
			t.Fatalf("InsertEvent(%q): %v", id, err)
		}
	}

	if err := st.MarkCameraRemoved("removed_with_seg"); err != nil {
		t.Fatalf("MarkCameraRemoved(removed_with_seg): %v", err)
	}
	if err := st.MarkCameraRemoved("removed_orphan"); err != nil {
		t.Fatalf("MarkCameraRemoved(removed_orphan): %v", err)
	}

	purged, err := st.PurgeRemovedCameras()
	if err != nil {
		t.Fatalf("PurgeRemovedCameras: %v", err)
	}
	if purged != 1 {
		t.Fatalf("purged = %d, want 1", purged)
	}

	if _, _, err := st.GetCamera("removed_orphan"); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetCamera(removed_orphan) = %v, want ErrNotFound", err)
	}
	if evs, err := st.ListEventsForRange("removed_orphan", now.Add(-time.Minute), now.Add(time.Minute)); err != nil || len(evs) != 0 {
		t.Errorf("events for purged camera removed_orphan = %+v (err=%v), want empty", evs, err)
	}
	if evs, err := st.ListEventsForRange("active_cam", now.Add(-time.Minute), now.Add(time.Minute)); err != nil || len(evs) != 1 {
		t.Errorf("events for active_cam = %+v (err=%v), want 1 event", evs, err)
	}
	if evs, err := st.ListEventsForRange("removed_with_seg", now.Add(-time.Minute), now.Add(time.Minute)); err != nil || len(evs) != 1 {
		t.Errorf("events for removed_with_seg = %+v (err=%v), want 1 event", evs, err)
	}
}
