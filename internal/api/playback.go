package api

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
)

const (
	maxTimelineWindow        = 24 * time.Hour
	segmentRetryAfterSeconds = "5"
)

type timelineSegmentView struct {
	ID         int64  `json:"id"`
	StartUTC   string `json:"start_utc"`
	DurationMs *int64 `json:"duration_ms"`
	Bytes      int64  `json:"bytes"`
	State      string `json:"state"`
	Fallback   bool   `json:"fallback"`
	Version    int64  `json:"version"`
}

type timelineEventView struct {
	ID        int64   `json:"id"`
	ZoneName  string  `json:"zone_name"`
	StartUTC  string  `json:"start_utc"`
	EndUTC    *string `json:"end_utc"`
	PeakScore float64 `json:"peak_score"`
}

type timelineResponse struct {
	Segments []timelineSegmentView `json:"segments"`
	Events   []timelineEventView   `json:"events"`
}

func (s *Server) handleCameraTimeline(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, _, err := s.store.GetCamera(id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "camera not found")
		return
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "lookup camera failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load camera")
		return
	}

	from, to, ok := parseTimelineRange(w, r)
	if !ok {
		return
	}

	segs, err := s.store.ListSegmentsForRange(id, from, to, false)
	if err != nil {
		s.log.ErrorContext(r.Context(), "list timeline segments failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load timeline segments")
		return
	}

	events, err := s.store.ListEventsForRange(id, from, to)
	if err != nil {
		s.log.ErrorContext(r.Context(), "list timeline events failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load timeline events")
		return
	}

	segViews := make([]timelineSegmentView, 0, len(segs))
	for _, seg := range segs {
		var durMs *int64
		if seg.DurationKnown {
			ms := seg.Duration.Milliseconds()
			durMs = &ms
		}
		segViews = append(segViews, timelineSegmentView{
			ID:         seg.ID,
			StartUTC:   formatTimeUTC(seg.Start),
			DurationMs: durMs,
			Bytes:      seg.Bytes,
			State:      seg.State.String(),
			Fallback:   seg.Fallback,
			Version:    seg.Version,
		})
	}

	evViews := make([]timelineEventView, 0, len(events))
	for _, ev := range events {
		var endUTC *string
		if ev.HasEnd {
			formatted := formatTimeUTC(ev.End)
			endUTC = &formatted
		}
		evViews = append(evViews, timelineEventView{
			ID:        ev.ID,
			ZoneName:  ev.ZoneName,
			StartUTC:  formatTimeUTC(ev.Start),
			EndUTC:    endUTC,
			PeakScore: ev.PeakScore,
		})
	}

	writeJSON(w, http.StatusOK, timelineResponse{
		Segments: segViews,
		Events:   evViews,
	})
}

func parseTimelineRange(w http.ResponseWriter, r *http.Request) (time.Time, time.Time, bool) {
	q := r.URL.Query()
	fromVals := q["from"]
	if len(fromVals) != 1 || fromVals[0] == "" {
		writeError(w, http.StatusBadRequest, "from query parameter is required")
		return time.Time{}, time.Time{}, false
	}
	toVals := q["to"]
	if len(toVals) != 1 || toVals[0] == "" {
		writeError(w, http.StatusBadRequest, "to query parameter is required")
		return time.Time{}, time.Time{}, false
	}

	from, err := time.Parse(time.RFC3339Nano, fromVals[0])
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid from timestamp")
		return time.Time{}, time.Time{}, false
	}
	to, err := time.Parse(time.RFC3339Nano, toVals[0])
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid to timestamp")
		return time.Time{}, time.Time{}, false
	}

	fromUTC := from.UTC()
	toUTC := to.UTC()
	if !toUTC.After(fromUTC) {
		writeError(w, http.StatusBadRequest, "to must be after from")
		return time.Time{}, time.Time{}, false
	}
	if toUTC.Sub(fromUTC) > maxTimelineWindow {
		writeError(w, http.StatusBadRequest, "time range must not exceed 24 hours")
		return time.Time{}, time.Time{}, false
	}
	return fromUTC, toUTC, true
}

func (s *Server) handleGetSegment(w http.ResponseWriter, r *http.Request) {
	segID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || segID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid segment id")
		return
	}

	seg, err := s.store.GetSegmentByID(segID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "segment not found")
		return
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "lookup segment failed", "segment_id", segID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load segment")
		return
	}
	if !checkSegmentPlayableState(w, seg) {
		return
	}

	leases := s.mgr.Leases()
	if leases != nil {
		release, err := leases.AcquireServe(seg.Path)
		if err != nil {
			if errors.Is(err, finalise.ErrBusy) {
				w.Header().Set("Retry-After", segmentRetryAfterSeconds)
				writeError(w, http.StatusServiceUnavailable, "segment is busy")
				return
			}
			s.log.ErrorContext(r.Context(), "acquire serve lease failed", "segment_id", segID, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to serve segment")
			return
		}
		defer release()
	}

	// Re-fetch under the serve lease so state, version, and size reflect any
	// finalise/rewrite that completed right before the lease was acquired.
	seg, err = s.store.GetSegmentByID(segID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "segment not found")
		return
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "re-fetch segment failed", "segment_id", segID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load segment")
		return
	}
	if !checkSegmentPlayableState(w, seg) {
		return
	}

	f, err := segment.OpenForRead(seg.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "segment not found")
			return
		}
		if errors.Is(err, os.ErrPermission) {
			if leases != nil && leases.IsDeleting(seg.Path) {
				writeError(w, http.StatusNotFound, "segment not found")
				return
			}
			if _, dbErr := s.store.GetSegmentByID(segID); errors.Is(dbErr, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, "segment not found")
				return
			}
		}
		s.log.ErrorContext(r.Context(), "open segment failed", "segment_id", segID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to open segment")
		return
	}
	defer f.Close()

	if seg.State == segment.Unfinalised {
		if err := segment.ValidateOpenHeadFile(f); err != nil {
			writeError(w, http.StatusConflict, "segment is not playable")
			return
		}
	}

	fi, err := f.Stat()
	if err != nil {
		s.log.ErrorContext(r.Context(), "stat segment failed", "segment_id", segID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to stat segment")
		return
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", fmt.Sprintf(`"v%d-%d"`, seg.Version, fi.Size()))
	http.ServeContent(w, r, "", time.Time{}, f)
}

func checkSegmentPlayableState(w http.ResponseWriter, seg store.Segment) bool {
	switch seg.State {
	case segment.Open:
		writeError(w, http.StatusNotFound, "segment not found")
		return false
	case segment.Damaged:
		writeError(w, http.StatusConflict, "segment is damaged")
		return false
	case segment.Unfinalised:
		if seg.NotClassified {
			w.Header().Set("Retry-After", segmentRetryAfterSeconds)
			writeError(w, http.StatusServiceUnavailable, "segment is awaiting classification")
			return false
		}
		return true
	case segment.Closed:
		return true
	default:
		writeError(w, http.StatusConflict, "segment is not playable")
		return false
	}
}
