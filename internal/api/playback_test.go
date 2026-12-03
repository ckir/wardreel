package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
)

type timelineSegmentPayload struct {
	ID         int64  `json:"id"`
	StartUTC   string `json:"start_utc"`
	DurationMs *int64 `json:"duration_ms"`
	Bytes      int64  `json:"bytes"`
	State      string `json:"state"`
	Fallback   bool   `json:"fallback"`
	Version    int64  `json:"version"`
}

type timelineEventPayload struct {
	ID        int64   `json:"id"`
	ZoneName  string  `json:"zone_name"`
	StartUTC  string  `json:"start_utc"`
	EndUTC    *string `json:"end_utc"`
	PeakScore float64 `json:"peak_score"`
}

type timelineResponsePayload struct {
	Segments []timelineSegmentPayload `json:"segments"`
	Events   []timelineEventPayload   `json:"events"`
}

func makeTestSegmentFiles(t *testing.T, dir, cameraID string) (openPath string, openBytes []byte, rec *segment.Record, info segment.Info) {
	t.Helper()
	sps, err := hex.DecodeString("6764000bacb202833f3e022000000300200000030281e28549")
	if err != nil {
		t.Fatal(err)
	}
	pps, err := hex.DecodeString("68ebc3cb22c0")
	if err != nil {
		t.Fatal(err)
	}
	params := media.Params{Codec: media.H264, SPS: sps, PPS: pps}

	epoch := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	var infos []segment.Info
	w := &segment.Writer{
		Dir:     dir,
		Camera:  cameraID,
		MaxLen:  time.Minute,
		Wall:    func(arrival time.Duration) time.Time { return epoch.Add(arrival) },
		OnClose: func(i segment.Info) { infos = append(infos, i) },
	}

	const step = media.ClockRate / 10
	var dts int64
	for g := 0; g < 3; g++ {
		units := make([]media.Unit, 10)
		for i := range units {
			nalu := []byte{0x41, 0x9a, 0x00, byte(g), byte(i)}
			if i == 0 {
				nalu = []byte{0x65, 0x88, 0x80, byte(g), byte(i)}
			}
			d := dts + int64(i)*step
			units[i] = media.Unit{
				Arrival:  time.Duration(d) * time.Second / media.ClockRate,
				PTS:      d,
				DTS:      d,
				NALUs:    [][]byte{nalu},
				Keyframe: i == 0,
			}
		}
		if err := w.WriteGOP(params, units, 0, false); err != nil {
			t.Fatalf("WriteGOP: %v", err)
		}
		dts += 10 * step
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Writer.Close: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("expected 1 segment info, got %d", len(infos))
	}
	info = infos[0]
	b, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", info.Path, err)
	}
	return info.Path, b, info.Record, info
}

func insertPlaybackTestCamera(t *testing.T, st *store.Store, id string, removed bool) {
	t.Helper()
	if err := st.CreateCamera(store.Camera{
		ID:                 id,
		Name:               "Camera " + id,
		Enabled:            true,
		RecordMode:         "continuous",
		RetentionMaxAgeSec: 86400,
		FallbackMode:       "continuous",
		FallbackMaxAgeSec:  3600,
		MotionMode:         "disabled",
		BufferSpanSec:      5,
		Removed:            removed,
	}, []store.Stream{
		{CameraID: id, Role: "main", RTSPURL: "rtsp://127.0.0.1:8554/" + id, Transport: "tcp"},
	}); err != nil {
		t.Fatalf("CreateCamera(%q): %v", id, err)
	}
}

func TestAPITimelineAndSegmentPlayback(t *testing.T) {
	env := newTestEnv(t, envOpts{storageMarker: true})
	insertPlaybackTestCamera(t, env.st, "cam-play", false)
	insertPlaybackTestCamera(t, env.st, "cam-removed", true)

	base := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	// Unauthenticated requests must be rejected with 401.
	anon := newCookieClient(t)
	unauthURLs := []string{
		fmt.Sprintf("%s/api/v1/cameras/cam-play/timeline?from=%s&to=%s",
			env.ts.URL, url.QueryEscape(base.Format(time.RFC3339)), url.QueryEscape(base.Add(time.Hour).Format(time.RFC3339))),
		env.ts.URL + "/api/v1/segments/1",
	}
	for _, u := range unauthURLs {
		resp, _ := doJSON(t, anon, http.MethodGet, u, nil, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401", u, resp.StatusCode)
		}
	}

	client := setupAndLoginClient(t, env)

	// Prepare real segment files for each state.
	unfinPath, unfinBytes, _, _ := makeTestSegmentFiles(t, env.storageDir, "cam-play")

	closedPath, _, closedRec, closedInfo := makeTestSegmentFiles(t, env.storageDir, "cam-play")
	if err := segment.Finalise(closedPath, closedRec); err != nil {
		t.Fatalf("segment.Finalise(closed): %v", err)
	}
	closedBytes, err := os.ReadFile(closedPath)
	if err != nil {
		t.Fatalf("ReadFile(closed): %v", err)
	}

	badHeadPath := filepath.Join(env.storageDir, "badhead.mp4")
	if err := os.WriteFile(badHeadPath, closedBytes, 0o644); err != nil {
		t.Fatalf("WriteFile(badhead): %v", err)
	}

	openPath := filepath.Join(env.storageDir, "open.mp4")
	if err := os.WriteFile(openPath, unfinBytes, 0o644); err != nil {
		t.Fatalf("WriteFile(open): %v", err)
	}

	damagedPath := filepath.Join(env.storageDir, "damaged.mp4")
	if err := os.WriteFile(damagedPath, []byte("not-an-mp4"), 0o644); err != nil {
		t.Fatalf("WriteFile(damaged): %v", err)
	}

	unclassPath := filepath.Join(env.storageDir, "unclassified.mp4")
	if err := os.WriteFile(unclassPath, unfinBytes, 0o644); err != nil {
		t.Fatalf("WriteFile(unclassified): %v", err)
	}

	outOfRangePath := filepath.Join(env.storageDir, "old.mp4")
	if err := os.WriteFile(outOfRangePath, closedBytes, 0o644); err != nil {
		t.Fatalf("WriteFile(old): %v", err)
	}

	openSegID, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-play",
		Path:          openPath,
		Start:         base.Add(5 * time.Minute),
		DurationKnown: false,
		Bytes:         int64(len(unfinBytes)),
		State:         segment.Open,
	})
	if err != nil {
		t.Fatalf("InsertSegment(open): %v", err)
	}

	closedSegID, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-play",
		Path:          closedPath,
		Start:         base.Add(10 * time.Minute),
		Duration:      closedInfo.Duration,
		DurationKnown: true,
		Bytes:         int64(len(closedBytes)),
		State:         segment.Closed,
	})
	if err != nil {
		t.Fatalf("InsertSegment(closed): %v", err)
	}

	unfinSegID, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-play",
		Path:          unfinPath,
		Start:         base.Add(20 * time.Minute),
		DurationKnown: false,
		Bytes:         int64(len(unfinBytes)),
		State:         segment.Unfinalised,
		Fallback:      true,
	})
	if err != nil {
		t.Fatalf("InsertSegment(unfin): %v", err)
	}

	damagedSegID, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-play",
		Path:          damagedPath,
		Start:         base.Add(30 * time.Minute),
		DurationKnown: false,
		Bytes:         10,
		State:         segment.Damaged,
	})
	if err != nil {
		t.Fatalf("InsertSegment(damaged): %v", err)
	}

	unclassSegID, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-play",
		Path:          unclassPath,
		Start:         base.Add(35 * time.Minute),
		DurationKnown: false,
		Bytes:         int64(len(unfinBytes)),
		State:         segment.Unfinalised,
		NotClassified: true,
	})
	if err != nil {
		t.Fatalf("InsertSegment(unclassified): %v", err)
	}

	badHeadSegID, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-play",
		Path:          badHeadPath,
		Start:         base.Add(40 * time.Minute),
		DurationKnown: false,
		Bytes:         int64(len(closedBytes)),
		State:         segment.Unfinalised,
	})
	if err != nil {
		t.Fatalf("InsertSegment(badhead): %v", err)
	}

	if _, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-play",
		Path:          outOfRangePath,
		Start:         base.Add(-2 * time.Hour),
		Duration:      30 * time.Second,
		DurationKnown: true,
		Bytes:         int64(len(closedBytes)),
		State:         segment.Closed,
	}); err != nil {
		t.Fatalf("InsertSegment(out-of-range): %v", err)
	}

	ev1ID, err := env.st.InsertEvent(store.Event{
		CameraID:  "cam-play",
		ZoneName:  "driveway",
		Start:     base.Add(12 * time.Minute),
		End:       base.Add(12*time.Minute + 15*time.Second),
		HasEnd:    true,
		PeakScore: 0.85,
	})
	if err != nil {
		t.Fatalf("InsertEvent(ev1): %v", err)
	}
	ev2ID, err := env.st.InsertEvent(store.Event{
		CameraID:  "cam-play",
		ZoneName:  "porch",
		Start:     base.Add(25 * time.Minute),
		HasEnd:    false,
		PeakScore: 0.42,
	})
	if err != nil {
		t.Fatalf("InsertEvent(ev2): %v", err)
	}
	if _, err := env.st.InsertEvent(store.Event{
		CameraID:  "cam-play",
		ZoneName:  "old",
		Start:     base.Add(-2 * time.Hour),
		End:       base.Add(-110 * time.Minute),
		HasEnd:    true,
		PeakScore: 0.99,
	}); err != nil {
		t.Fatalf("InsertEvent(old): %v", err)
	}

	// Timeline validation failures.
	validFrom := url.QueryEscape(base.Format(time.RFC3339))
	validTo := url.QueryEscape(base.Add(time.Hour).Format(time.RFC3339))
	badTimelineCases := []struct {
		name   string
		url    string
		status int
	}{
		{"unknown_camera", env.ts.URL + "/api/v1/cameras/cam-missing/timeline?from=" + validFrom + "&to=" + validTo, http.StatusNotFound},
		{"removed_camera", env.ts.URL + "/api/v1/cameras/cam-removed/timeline?from=" + validFrom + "&to=" + validTo, http.StatusNotFound},
		{"missing_from", env.ts.URL + "/api/v1/cameras/cam-play/timeline?to=" + validTo, http.StatusBadRequest},
		{"missing_to", env.ts.URL + "/api/v1/cameras/cam-play/timeline?from=" + validFrom, http.StatusBadRequest},
		{"bad_from", env.ts.URL + "/api/v1/cameras/cam-play/timeline?from=not-a-time&to=" + validTo, http.StatusBadRequest},
		{"bad_to", env.ts.URL + "/api/v1/cameras/cam-play/timeline?from=" + validFrom + "&to=not-a-time", http.StatusBadRequest},
		{"dup_from", env.ts.URL + "/api/v1/cameras/cam-play/timeline?from=" + validFrom + "&from=" + validFrom + "&to=" + validTo, http.StatusBadRequest},
		{"dup_to", env.ts.URL + "/api/v1/cameras/cam-play/timeline?from=" + validFrom + "&to=" + validTo + "&to=" + validTo, http.StatusBadRequest},
		{"to_equals_from", env.ts.URL + "/api/v1/cameras/cam-play/timeline?from=" + validFrom + "&to=" + validFrom, http.StatusBadRequest},
		{"to_before_from", env.ts.URL + "/api/v1/cameras/cam-play/timeline?from=" + validTo + "&to=" + validFrom, http.StatusBadRequest},
		{"over_24h", env.ts.URL + "/api/v1/cameras/cam-play/timeline?from=" + validFrom + "&to=" + url.QueryEscape(base.Add(24*time.Hour+time.Second).Format(time.RFC3339)), http.StatusBadRequest},
	}
	for _, tc := range badTimelineCases {
		resp, body := doJSON(t, client, http.MethodGet, tc.url, nil, nil)
		if resp.StatusCode != tc.status {
			t.Fatalf("%s: status = %d, want %d; body=%s", tc.name, resp.StatusCode, tc.status, body)
		}
	}

	// Empty 24h range (before all segments/events) returns [] arrays, not null.
	emptyURL := fmt.Sprintf("%s/api/v1/cameras/cam-play/timeline?from=%s&to=%s",
		env.ts.URL,
		url.QueryEscape(base.Add(-28*time.Hour).Format(time.RFC3339)),
		url.QueryEscape(base.Add(-4*time.Hour).Format(time.RFC3339)),
	)
	resp, body := doJSON(t, client, http.MethodGet, emptyURL, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("24h empty timeline = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var emptyTL timelineResponsePayload
	if err := json.Unmarshal(body, &emptyTL); err != nil {
		t.Fatalf("unmarshal empty timeline: %v", err)
	}
	if emptyTL.Segments == nil || len(emptyTL.Segments) != 0 || emptyTL.Events == nil || len(emptyTL.Events) != 0 {
		t.Fatalf("expected non-nil empty slices, got %+v", emptyTL)
	}

	// Valid timeline query with non-UTC offset inputs; verify UTC outputs, exclusion of open segment, and zero path leakage.
	locPlus2 := time.FixedZone("UTC+2", 2*3600)
	tlURL := fmt.Sprintf("%s/api/v1/cameras/cam-play/timeline?from=%s&to=%s",
		env.ts.URL,
		url.QueryEscape(base.In(locPlus2).Format(time.RFC3339)),
		url.QueryEscape(base.Add(time.Hour).In(locPlus2).Format(time.RFC3339)),
	)
	resp, body = doJSON(t, client, http.MethodGet, tlURL, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET timeline = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), env.storageDir) || strings.Contains(string(body), `"path"`) {
		t.Fatalf("timeline response leaked filesystem path: %s", body)
	}

	var tl timelineResponsePayload
	if err := json.Unmarshal(body, &tl); err != nil {
		t.Fatalf("unmarshal timeline: %v", err)
	}
	if len(tl.Segments) != 5 {
		t.Fatalf("expected 5 non-open segments in range, got %d (%+v)", len(tl.Segments), tl.Segments)
	}
	segByID := make(map[int64]timelineSegmentPayload, len(tl.Segments))
	for _, s := range tl.Segments {
		if s.ID == openSegID {
			t.Fatalf("open segment %d leaked into timeline", openSegID)
		}
		assertUTCRFC3339(t, s.StartUTC)
		segByID[s.ID] = s
	}
	if got := segByID[closedSegID]; got.State != "closed" || got.DurationMs == nil || *got.DurationMs != closedInfo.Duration.Milliseconds() || got.Version != 1 || got.Fallback {
		t.Fatalf("closed segment view mismatch: %+v", got)
	}
	if got := segByID[unfinSegID]; got.State != "unfinalised" || got.DurationMs != nil || !got.Fallback || got.Bytes != int64(len(unfinBytes)) {
		t.Fatalf("unfinalised segment view mismatch: %+v", got)
	}
	if got := segByID[damagedSegID]; got.State != "damaged" || got.DurationMs != nil {
		t.Fatalf("damaged segment view mismatch: %+v", got)
	}

	if len(tl.Events) != 2 {
		t.Fatalf("expected 2 events in range, got %d (%+v)", len(tl.Events), tl.Events)
	}
	if tl.Events[0].ID != ev1ID || tl.Events[0].ZoneName != "driveway" || tl.Events[0].EndUTC == nil {
		t.Fatalf("ev1 mismatch: %+v", tl.Events[0])
	}
	assertUTCRFC3339(t, tl.Events[0].StartUTC)
	assertUTCRFC3339(t, *tl.Events[0].EndUTC)
	if tl.Events[1].ID != ev2ID || tl.Events[1].ZoneName != "porch" || tl.Events[1].EndUTC != nil {
		t.Fatalf("ev2 mismatch: %+v", tl.Events[1])
	}
	assertUTCRFC3339(t, tl.Events[1].StartUTC)

	// Segment playback error cases.
	for _, tc := range []struct {
		name   string
		path   string
		status int
	}{
		{"non_numeric_id", "/api/v1/segments/notanint", http.StatusBadRequest},
		{"zero_id", "/api/v1/segments/0", http.StatusBadRequest},
		{"negative_id", "/api/v1/segments/-3", http.StatusBadRequest},
		{"missing_id", "/api/v1/segments/999999", http.StatusNotFound},
		{"open_segment", fmt.Sprintf("/api/v1/segments/%d", openSegID), http.StatusNotFound},
		{"damaged_segment", fmt.Sprintf("/api/v1/segments/%d", damagedSegID), http.StatusConflict},
		{"bad_open_head_unfinalised", fmt.Sprintf("/api/v1/segments/%d", badHeadSegID), http.StatusConflict},
	} {
		resp, body := doJSON(t, client, http.MethodGet, env.ts.URL+tc.path, nil, nil)
		if resp.StatusCode != tc.status {
			t.Fatalf("%s: status = %d, want %d; body=%s", tc.name, resp.StatusCode, tc.status, body)
		}
	}

	// Unfinalised & NotClassified -> 503 + Retry-After.
	resp, _ = doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/api/v1/segments/%d", env.ts.URL, unclassSegID), nil, nil)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("not_classified unfinalised: status=%d Retry-After=%q, want 503 + Retry-After", resp.StatusCode, resp.Header.Get("Retry-After"))
	}

	// Unfinalised while finalise lease active -> 503 + Retry-After.
	_, relFin, ok := env.mgr.Leases().TryBeginFinalise(unfinPath)
	if !ok {
		t.Fatal("TryBeginFinalise returned ok=false")
	}
	resp, _ = doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/api/v1/segments/%d", env.ts.URL, unfinSegID), nil, nil)
	relFin()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("active finalise unfinalised: status=%d Retry-After=%q, want 503 + Retry-After", resp.StatusCode, resp.Header.Get("Retry-After"))
	}

	// Unfinalised while on recovery list -> 503 + Retry-After.
	env.mgr.Leases().MarkRecovery(unfinPath)
	resp, _ = doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/api/v1/segments/%d", env.ts.URL, unfinSegID), nil, nil)
	env.mgr.Leases().ClearRecovery(unfinPath)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("recovery list unfinalised: status=%d Retry-After=%q, want 503 + Retry-After", resp.StatusCode, resp.Header.Get("Retry-After"))
	}

	// Closed while delete lease active -> 503 + Retry-After.
	relDel, err := env.mgr.Leases().BeginDelete(context.Background(), closedPath)
	if err != nil {
		t.Fatalf("BeginDelete: %v", err)
	}
	resp, _ = doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/api/v1/segments/%d", env.ts.URL, closedSegID), nil, nil)
	relDel()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("deleting closed: status=%d Retry-After=%q, want 503 + Retry-After", resp.StatusCode, resp.Header.Get("Retry-After"))
	}

	// Valid unfinalised segment -> 200 + exact bytes + strong ETag.
	resp, body = doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/api/v1/segments/%d", env.ts.URL, unfinSegID), nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid unfinalised status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "video/mp4" {
		t.Fatalf("Content-Type = %q, want video/mp4", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("Cache-Control = %q, want private, no-cache", cc)
	}
	wantUnfinETag := fmt.Sprintf(`"v1-%d"`, len(unfinBytes))
	if etag := resp.Header.Get("ETag"); etag != wantUnfinETag {
		t.Fatalf("unfinalised ETag = %q, want %q", etag, wantUnfinETag)
	}
	if !bytes.Equal(body, unfinBytes) {
		t.Fatalf("unfinalised body mismatch: got %d bytes, want %d", len(body), len(unfinBytes))
	}

	// Closed segment range request (0-127) -> 206 Partial Content.
	resp, body = doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/api/v1/segments/%d", env.ts.URL, closedSegID), nil, map[string]string{
		"Range": "bytes=0-127",
	})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range status = %d, want 206; body=%s", resp.StatusCode, body)
	}
	wantCR := fmt.Sprintf("bytes 0-127/%d", len(closedBytes))
	if cr := resp.Header.Get("Content-Range"); cr != wantCR {
		t.Fatalf("Content-Range = %q, want %q", cr, wantCR)
	}
	wantClosedETag := fmt.Sprintf(`"v1-%d"`, len(closedBytes))
	if etag := resp.Header.Get("ETag"); etag != wantClosedETag {
		t.Fatalf("closed ETag = %q, want %q", etag, wantClosedETag)
	}
	if !bytes.Equal(body, closedBytes[:128]) {
		t.Fatalf("range 0-127 body mismatch")
	}
}

func TestAPIPlaybackAcrossFinaliseAndWindowsDelete(t *testing.T) {
	env := newTestEnv(t, envOpts{storageMarker: true})
	insertPlaybackTestCamera(t, env.st, "cam-ifrange", false)
	client := setupAndLoginClient(t, env)

	// Part 1: If-Range across finalise/rewrite.
	segPath, openBytes, rec, info := makeTestSegmentFiles(t, env.storageDir, "cam-ifrange")
	if len(openBytes) < 300 {
		t.Fatalf("expected test segment >= 300 bytes, got %d", len(openBytes))
	}
	segID, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-ifrange",
		Path:          segPath,
		Start:         info.Start,
		DurationKnown: false,
		Bytes:         int64(len(openBytes)),
		State:         segment.Unfinalised,
	})
	if err != nil {
		t.Fatalf("InsertSegment: %v", err)
	}

	segURL := fmt.Sprintf("%s/api/v1/segments/%d", env.ts.URL, segID)

	// Request 1: Range 0-127 on unfinalised file, capture strong ETag.
	resp1, body1 := doJSON(t, client, http.MethodGet, segURL, nil, map[string]string{
		"Range": "bytes=0-127",
	})
	if resp1.StatusCode != http.StatusPartialContent {
		t.Fatalf("range 1 status = %d, want 206; body=%s", resp1.StatusCode, body1)
	}
	etag1 := resp1.Header.Get("ETag")
	if etag1 == "" || strings.HasPrefix(etag1, "W/") {
		t.Fatalf("expected strong ETag, got %q", etag1)
	}
	if !bytes.Equal(body1, openBytes[:128]) {
		t.Fatal("range 1 bytes mismatch")
	}

	// Finalise on disk and update SQLite row (bumping version).
	if err := segment.Finalise(segPath, rec); err != nil {
		t.Fatalf("segment.Finalise: %v", err)
	}
	closedBytes, err := os.ReadFile(segPath)
	if err != nil {
		t.Fatalf("ReadFile after finalise: %v", err)
	}
	if err := env.st.UpdateSegment(segPath, segment.Closed, info.Duration, true, int64(len(closedBytes)), false); err != nil {
		t.Fatalf("UpdateSegment: %v", err)
	}

	// Request 2: Range 128-255 with stale If-Range must return 200 OK with full updated file and new ETag.
	resp2, body2 := doJSON(t, client, http.MethodGet, segURL, nil, map[string]string{
		"Range":    "bytes=128-255",
		"If-Range": etag1,
	})
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("stale If-Range status = %d, want 200; body=%s", resp2.StatusCode, body2)
	}
	etag2 := resp2.Header.Get("ETag")
	if etag2 == "" || etag2 == etag1 || strings.HasPrefix(etag2, "W/") {
		t.Fatalf("expected distinct strong ETag after finalise, got %q (old %q)", etag2, etag1)
	}
	if !bytes.Equal(body2, closedBytes) {
		t.Fatalf("stale If-Range body mismatch: got %d bytes, want %d", len(body2), len(closedBytes))
	}

	// Request 3: Range 128-255 with matching new ETag must return 206 Partial Content.
	resp3, body3 := doJSON(t, client, http.MethodGet, segURL, nil, map[string]string{
		"Range":    "bytes=128-255",
		"If-Range": etag2,
	})
	if resp3.StatusCode != http.StatusPartialContent {
		t.Fatalf("matching If-Range status = %d, want 206; body=%s", resp3.StatusCode, body3)
	}
	if !bytes.Equal(body3, closedBytes[128:256]) {
		t.Fatal("matching If-Range bytes mismatch")
	}

	// Part 2: Delete-while-reading on Windows (~4 MiB closed segment).
	const bigSize = 4 * 1024 * 1024
	bigPayload := make([]byte, bigSize)
	for i := range bigPayload {
		bigPayload[i] = byte((i*31 + (i >> 8)) & 0xff)
	}
	bigPath := filepath.Join(env.storageDir, "big-delete-while-read.mp4")
	if err := os.WriteFile(bigPath, bigPayload, 0o644); err != nil {
		t.Fatalf("WriteFile(big): %v", err)
	}
	bigSegID, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-ifrange",
		Path:          bigPath,
		Start:         info.Start.Add(5 * time.Minute),
		Duration:      30 * time.Second,
		DurationKnown: true,
		Bytes:         bigSize,
		State:         segment.Closed,
	})
	if err != nil {
		t.Fatalf("InsertSegment(big): %v", err)
	}

	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/v1/segments/%d", env.ts.URL, bigSegID), nil)
	if err != nil {
		t.Fatalf("NewRequest(big): %v", err)
	}
	streamResp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do(big): %v", err)
	}
	defer streamResp.Body.Close()
	if streamResp.StatusCode != http.StatusOK {
		t.Fatalf("GET big status = %d, want 200", streamResp.StatusCode)
	}

	head := make([]byte, 4096)
	if _, err := io.ReadFull(streamResp.Body, head); err != nil {
		t.Fatalf("ReadFull(first 4KiB): %v", err)
	}
	if !bytes.Equal(head, bigPayload[:4096]) {
		t.Fatal("first 4KiB mismatch")
	}

	// Delete file while HTTP response stream still has it open.
	if err := os.Remove(bigPath); err != nil {
		t.Fatalf("os.Remove while HTTP stream open: %v", err)
	}

	rest, err := io.ReadAll(streamResp.Body)
	if err != nil {
		t.Fatalf("ReadAll(remaining): %v", err)
	}
	if !bytes.Equal(rest, bigPayload[4096:]) {
		t.Fatalf("remaining payload mismatch: got %d bytes, want %d", len(rest), len(bigPayload)-4096)
	}
}
