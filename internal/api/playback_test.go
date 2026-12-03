package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

	missingClosedSegID, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-play",
		Path:          filepath.Join(env.storageDir, "missing-closed.mp4"),
		Start:         base.Add(-3 * time.Hour),
		Duration:      10 * time.Second,
		DurationKnown: true,
		Bytes:         123,
		State:         segment.Closed,
	})
	if err != nil {
		t.Fatalf("InsertSegment(missing-closed): %v", err)
	}

	missingUnfinSegID, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-play",
		Path:          filepath.Join(env.storageDir, "missing-unfin.mp4"),
		Start:         base.Add(-4 * time.Hour),
		DurationKnown: false,
		Bytes:         123,
		State:         segment.Unfinalised,
	})
	if err != nil {
		t.Fatalf("InsertSegment(missing-unfin): %v", err)
	}

	// Soft-removed camera recordings & events (Spec 6.3), including sub-second timestamp.
	removedSegPath := filepath.Join(env.storageDir, "removed-cam.mp4")
	if err := os.WriteFile(removedSegPath, closedBytes, 0o644); err != nil {
		t.Fatalf("WriteFile(removed-cam): %v", err)
	}
	removedSegStart := base.Add(15*time.Minute + 250*time.Millisecond)
	removedSegID, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-removed",
		Path:          removedSegPath,
		Start:         removedSegStart,
		Duration:      closedInfo.Duration,
		DurationKnown: true,
		Bytes:         int64(len(closedBytes)),
		State:         segment.Closed,
	})
	if err != nil {
		t.Fatalf("InsertSegment(cam-removed): %v", err)
	}
	removedEvID, err := env.st.InsertEvent(store.Event{
		CameraID:  "cam-removed",
		ZoneName:  "gate",
		Start:     base.Add(16 * time.Minute),
		End:       base.Add(16*time.Minute + 5*time.Second),
		HasEnd:    true,
		PeakScore: 0.77,
	})
	if err != nil {
		t.Fatalf("InsertEvent(cam-removed): %v", err)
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

	// GET /api/v1/cameras include_removed validation & soft-removed visibility.
	for _, tc := range []struct {
		name      string
		query     string
		wantIDs   []string
		wantFlags map[string]bool
	}{
		{"default", "", []string{"cam-play"}, map[string]bool{"cam-play": false}},
		{"empty", "?include_removed=", []string{"cam-play"}, map[string]bool{"cam-play": false}},
		{"false", "?include_removed=false", []string{"cam-play"}, map[string]bool{"cam-play": false}},
		{"true", "?include_removed=true", []string{"cam-play", "cam-removed"}, map[string]bool{"cam-play": false, "cam-removed": true}},
	} {
		r, b := doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/cameras"+tc.query, nil, nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET /cameras%s = %d, want 200; body=%s", tc.query, r.StatusCode, b)
		}
		var cams []struct {
			ID      string `json:"id"`
			Removed bool   `json:"removed"`
		}
		if err := json.Unmarshal(b, &cams); err != nil {
			t.Fatalf("unmarshal GET /cameras%s: %v", tc.query, err)
		}
		if len(cams) != len(tc.wantIDs) {
			t.Fatalf("GET /cameras%s count = %d, want %d; body=%s", tc.query, len(cams), len(tc.wantIDs), b)
		}
		for i, wantID := range tc.wantIDs {
			if cams[i].ID != wantID || cams[i].Removed != tc.wantFlags[wantID] {
				t.Fatalf("GET /cameras%s[%d] = %+v, want id=%s removed=%v", tc.query, i, cams[i], wantID, tc.wantFlags[wantID])
			}
		}
	}
	for _, badQuery := range []string{"?include_removed=bogus", "?include_removed=1", "?include_removed=true&include_removed=false"} {
		r, b := doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/cameras"+badQuery, nil, nil)
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET /cameras%s = %d, want 400; body=%s", badQuery, r.StatusCode, b)
		}
	}
	// Active camera endpoints must still return 404 for soft-removed cameras.
	if r, _ := doJSON(t, client, http.MethodGet, env.ts.URL+"/api/v1/cameras/cam-removed", nil, nil); r.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /cameras/cam-removed = %d, want 404", r.StatusCode)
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

	// Soft-removed camera timeline remains queryable (Spec 6.3) and preserves sub-second UTC timestamps.
	removedTLURL := fmt.Sprintf("%s/api/v1/cameras/cam-removed/timeline?from=%s&to=%s", env.ts.URL, validFrom, validTo)
	resp, body = doJSON(t, client, http.MethodGet, removedTLURL, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET removed camera timeline = %d, want 200; body=%s", resp.StatusCode, body)
	}
	var removedTL timelineResponsePayload
	if err := json.Unmarshal(body, &removedTL); err != nil {
		t.Fatalf("unmarshal removed camera timeline: %v", err)
	}
	if len(removedTL.Segments) != 1 || removedTL.Segments[0].ID != removedSegID {
		t.Fatalf("removed camera segments = %+v, want [%d]", removedTL.Segments, removedSegID)
	}
	if wantStart := removedSegStart.UTC().Format(time.RFC3339Nano); removedTL.Segments[0].StartUTC != wantStart {
		t.Fatalf("removed segment StartUTC = %q, want %q", removedTL.Segments[0].StartUTC, wantStart)
	}
	if len(removedTL.Events) != 1 || removedTL.Events[0].ID != removedEvID || removedTL.Events[0].ZoneName != "gate" {
		t.Fatalf("removed camera events = %+v, want [%d]", removedTL.Events, removedEvID)
	}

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
		{"missing_file_closed", fmt.Sprintf("/api/v1/segments/%d", missingClosedSegID), http.StatusNotFound},
		{"missing_file_unfinalised", fmt.Sprintf("/api/v1/segments/%d", missingUnfinSegID), http.StatusNotFound},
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

	// If-None-Match with matching strong ETag -> 304 Not Modified.
	resp, body = doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/api/v1/segments/%d", env.ts.URL, closedSegID), nil, map[string]string{
		"If-None-Match": wantClosedETag,
	})
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304; body=%s", resp.StatusCode, body)
	}
	if len(body) != 0 {
		t.Fatalf("If-None-Match body = %d bytes, want 0", len(body))
	}

	// HEAD /api/v1/segments/{id} -> 200 OK with headers and empty body.
	resp, body = doJSON(t, client, http.MethodHead, fmt.Sprintf("%s/api/v1/segments/%d", env.ts.URL, closedSegID), nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD segment status = %d, want 200; body=%s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "video/mp4" {
		t.Fatalf("HEAD Content-Type = %q, want video/mp4", ct)
	}
	if etag := resp.Header.Get("ETag"); etag != wantClosedETag {
		t.Fatalf("HEAD ETag = %q, want %q", etag, wantClosedETag)
	}
	if cl := resp.Header.Get("Content-Length"); cl != fmt.Sprintf("%d", len(closedBytes)) {
		t.Fatalf("HEAD Content-Length = %q, want %d", cl, len(closedBytes))
	}
	if len(body) != 0 {
		t.Fatalf("HEAD body = %d bytes, want 0", len(body))
	}

	// Out-of-bounds Range -> 416 Requested Range Not Satisfiable.
	resp, _ = doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/api/v1/segments/%d", env.ts.URL, closedSegID), nil, map[string]string{
		"Range": fmt.Sprintf("bytes=%d-", len(closedBytes)+100),
	})
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("out-of-bounds Range status = %d, want 416", resp.StatusCode)
	}
	if cr := resp.Header.Get("Content-Range"); cr != fmt.Sprintf("bytes */%d", len(closedBytes)) {
		t.Fatalf("416 Content-Range = %q, want bytes */%d", cr, len(closedBytes))
	}
}

type segmentStreamGate struct {
	next       http.Handler
	targetPath string

	once         sync.Once
	chunkWritten chan struct{}
	unblock      chan struct{}
}

func (g *segmentStreamGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == g.targetPath {
		claimed := false
		g.once.Do(func() { claimed = true })
		if claimed {
			gw := &gatedResponseWriter{
				ResponseWriter: w,
				chunkWritten:   g.chunkWritten,
				unblock:        g.unblock,
			}
			g.next.ServeHTTP(gw, r)
			return
		}
	}
	g.next.ServeHTTP(w, r)
}

type gatedResponseWriter struct {
	http.ResponseWriter
	chunkWritten chan struct{}
	unblock      chan struct{}
	gatedOnce    sync.Once
}

func (w *gatedResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.gatedOnce.Do(func() {
		if fl, ok := w.ResponseWriter.(http.Flusher); ok {
			fl.Flush()
		}
		close(w.chunkWritten)
		<-w.unblock
	})
	return n, err
}

func (w *gatedResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func TestAPIPlaybackAcrossFinaliseAndWindowsDelete(t *testing.T) {
	env := newTestEnv(t, envOpts{storageMarker: true})
	insertPlaybackTestCamera(t, env.st, "cam-ifrange", false)
	client := setupAndLoginClient(t, env)

	// Part 1a: If-Range across Finalise.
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

	// Part 1b: If-Range mismatch across segment.Rewrite.
	rewPath, rewOpenBytes, rewRec, rewInfo := makeTestSegmentFiles(t, env.storageDir, "cam-ifrange")
	rewSegID, err := env.st.InsertSegment(store.Segment{
		CameraID:      "cam-ifrange",
		Path:          rewPath,
		Start:         rewInfo.Start.Add(2 * time.Minute),
		DurationKnown: false,
		Bytes:         int64(len(rewOpenBytes)),
		State:         segment.Unfinalised,
	})
	if err != nil {
		t.Fatalf("InsertSegment(rewrite): %v", err)
	}
	rewURL := fmt.Sprintf("%s/api/v1/segments/%d", env.ts.URL, rewSegID)

	respR1, bodyR1 := doJSON(t, client, http.MethodGet, rewURL, nil, map[string]string{
		"Range": "bytes=0-127",
	})
	if respR1.StatusCode != http.StatusPartialContent {
		t.Fatalf("rewrite range 1 status = %d, want 206; body=%s", respR1.StatusCode, bodyR1)
	}
	rewETag1 := respR1.Header.Get("ETag")
	if rewETag1 == "" || strings.HasPrefix(rewETag1, "W/") {
		t.Fatalf("expected strong ETag before rewrite, got %q", rewETag1)
	}

	if err := segment.Rewrite(context.Background(), rewPath, rewRec, nil); err != nil {
		t.Fatalf("segment.Rewrite: %v", err)
	}
	rewClosedBytes, err := os.ReadFile(rewPath)
	if err != nil {
		t.Fatalf("ReadFile after rewrite: %v", err)
	}
	if err := env.st.UpdateSegment(rewPath, segment.Closed, rewInfo.Duration, true, int64(len(rewClosedBytes)), false); err != nil {
		t.Fatalf("UpdateSegment(rewrite): %v", err)
	}

	respR2, bodyR2 := doJSON(t, client, http.MethodGet, rewURL, nil, map[string]string{
		"Range":    "bytes=128-255",
		"If-Range": rewETag1,
	})
	if respR2.StatusCode != http.StatusOK {
		t.Fatalf("stale If-Range after Rewrite = %d, want 200; body=%s", respR2.StatusCode, bodyR2)
	}
	rewETag2 := respR2.Header.Get("ETag")
	if rewETag2 == "" || rewETag2 == rewETag1 || strings.HasPrefix(rewETag2, "W/") {
		t.Fatalf("expected distinct strong ETag after Rewrite, got %q (old %q)", rewETag2, rewETag1)
	}
	if !bytes.Equal(bodyR2, rewClosedBytes) {
		t.Fatalf("stale If-Range after Rewrite body mismatch: got %d, want %d", len(bodyR2), len(rewClosedBytes))
	}
	respR3, bodyR3 := doJSON(t, client, http.MethodGet, rewURL, nil, map[string]string{
		"Range":    "bytes=128-255",
		"If-Range": rewETag2,
	})
	if respR3.StatusCode != http.StatusPartialContent || !bytes.Equal(bodyR3, rewClosedBytes[128:256]) {
		t.Fatalf("matching If-Range after Rewrite = %d (len=%d), want 206", respR3.StatusCode, len(bodyR3))
	}

	// Part 2: Deterministic delete-while-reading on Windows (~4 MiB closed segment)
	// plus concurrent second GET returning 404 while the open handle is held post-os.Remove.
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

	bigPathRoute := fmt.Sprintf("/api/v1/segments/%d", bigSegID)
	gate := &segmentStreamGate{
		next:         env.srv,
		targetPath:   bigPathRoute,
		chunkWritten: make(chan struct{}),
		unblock:      make(chan struct{}),
	}
	gatedTS := httptest.NewServer(gate)
	defer gatedTS.Close()

	var unblockOnce sync.Once
	releaseGate := func() { unblockOnce.Do(func() { close(gate.unblock) }) }
	defer releaseGate()

	gatedURL := gatedTS.URL + bigPathRoute
	req, err := http.NewRequest(http.MethodGet, gatedURL, nil)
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

	select {
	case <-gate.chunkWritten:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first chunk to be written by ServeContent")
	}

	head := make([]byte, 4096)
	if _, err := io.ReadFull(streamResp.Body, head); err != nil {
		t.Fatalf("ReadFull(first 4KiB): %v", err)
	}
	if !bytes.Equal(head, bigPayload[:4096]) {
		t.Fatal("first 4KiB mismatch")
	}

	// Delete file while ServeContent is blocked holding the open file handle.
	relDel, err := env.mgr.Leases().BeginDelete(context.Background(), bigPath)
	if err != nil {
		t.Fatalf("BeginDelete while ServeContent open: %v", err)
	}
	if err := os.Remove(bigPath); err != nil {
		relDel()
		t.Fatalf("os.Remove while HTTP stream open: %v", err)
	}
	// Verify OpenForRead sees DELETE_PENDING (ErrPermission on Windows) or ErrNotExist (Unix) while handle is open.
	if fProbe, probeErr := segment.OpenForRead(bigPath); probeErr == nil {
		_ = fProbe.Close()
		relDel()
		t.Fatalf("OpenForRead(%q) succeeded post-os.Remove while open handle held", bigPath)
	} else if !errors.Is(probeErr, os.ErrPermission) && !errors.Is(probeErr, os.ErrNotExist) {
		relDel()
		t.Fatalf("OpenForRead(%q) post-os.Remove err = %v, want ErrPermission or ErrNotExist", bigPath, probeErr)
	}
	if err := env.st.DeleteSegmentByPath(bigPath); err != nil {
		relDel()
		t.Fatalf("DeleteSegmentByPath: %v", err)
	}
	relDel()

	// While the open handle is still held post-os.Remove, a second concurrent GET must return 404 (not 500/409).
	respConcurrent, bodyConcurrent := doJSON(t, client, http.MethodGet, gatedURL, nil, nil)
	if respConcurrent.StatusCode != http.StatusNotFound {
		t.Fatalf("concurrent GET post-os.Remove status = %d, want 404; body=%s", respConcurrent.StatusCode, bodyConcurrent)
	}

	// Unblock ServeContent and verify the open reader finishes receiving all remaining bytes intact.
	releaseGate()
	rest, err := io.ReadAll(streamResp.Body)
	if err != nil {
		t.Fatalf("ReadAll(remaining): %v", err)
	}
	if !bytes.Equal(rest, bigPayload[4096:]) {
		t.Fatalf("remaining payload mismatch: got %d bytes, want %d", len(rest), len(bigPayload)-4096)
	}
}
