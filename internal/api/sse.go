package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/ckir/wardreel/internal/manager"
)

type sseSystemSummary struct {
	StorageAvailable   bool   `json:"storage_available"`
	StorageError       string `json:"storage_error"`
	UnfinalisedCount   int    `json:"unfinalised_count"`
	DamagedCount       int    `json:"damaged_count"`
	KeyframeMismatches int64  `json:"keyframe_mismatches"`
	FloorPaused        bool   `json:"floor_paused"`
	FFmpegAvailable    bool   `json:"ffmpeg_available"`
	FFmpegError        string `json:"ffmpeg_error"`
}

type sseSnapshotPayload struct {
	Type      string                       `json:"type"`
	System    sseSystemSummary             `json:"system"`
	Cameras   map[string]*CameraStatusView `json:"cameras"`
	Timestamp string                       `json:"timestamp"`
}

type sseCameraStatusPayload struct {
	Type      string            `json:"type"`
	CameraID  string            `json:"camera_id"`
	Status    *CameraStatusView `json:"status"`
	Timestamp string            `json:"timestamp"`
}

func buildSSESnapshot(eventType string, st manager.SystemStatus, ts time.Time) sseSnapshotPayload {
	cams := make(map[string]*CameraStatusView, len(st.Cameras))
	for id, cs := range st.Cameras {
		cams[id] = toCameraStatusView(cs)
	}
	return sseSnapshotPayload{
		Type: eventType,
		System: sseSystemSummary{
			StorageAvailable:   st.StorageAvailable,
			StorageError:       st.StorageError,
			UnfinalisedCount:   st.UnfinalisedCount,
			DamagedCount:       st.DamagedCount,
			KeyframeMismatches: st.KeyframeMismatches,
			FloorPaused:        st.FloorPaused,
			FFmpegAvailable:    st.FFmpegAvailable,
			FFmpegError:        st.FFmpegError,
		},
		Cameras:   cams,
		Timestamp: formatTimeUTC(ts),
	}
}

func writeSSEEvent(w http.ResponseWriter, rc *http.ResponseController, writeTimeout time.Duration, eventName string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, data); err != nil {
		return err
	}
	if err := rc.Flush(); err != nil {
		return err
	}
	_ = rc.SetWriteDeadline(time.Time{})
	return nil
}

func (s *Server) handleEventsStream(w http.ResponseWriter, r *http.Request) {
	select {
	case <-s.closedCh:
		writeError(w, http.StatusServiceUnavailable, "server shutting down")
		return
	default:
	}

	subCh, unsub := s.mgr.SubscribeStatus()
	defer unsub()

	initial, err := s.mgr.Status()
	if err != nil {
		s.log.ErrorContext(r.Context(), "sse initial status failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load status")
		return
	}

	rc := http.NewResponseController(w)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	if err := writeSSEEvent(w, rc, s.sseWriteTimeout, "status", buildSSESnapshot("status", initial, time.Now())); err != nil {
		return
	}

	ticker := time.NewTicker(s.sseHeartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-s.closedCh:
			return
		case <-r.Context().Done():
			return
		case ev, ok := <-subCh:
			if !ok {
				return
			}
			ts := ev.Timestamp
			if ts.IsZero() {
				ts = time.Now()
			}
			switch ev.Type {
			case "camera_status":
				if ev.Status == nil {
					continue
				}
				payload := sseCameraStatusPayload{
					Type:      "camera_status",
					CameraID:  ev.CameraID,
					Status:    toCameraStatusView(*ev.Status),
					Timestamp: formatTimeUTC(ts),
				}
				if err := writeSSEEvent(w, rc, s.sseWriteTimeout, "camera_status", payload); err != nil {
					return
				}
			case "system_status":
				st, err := s.mgr.Status()
				if err != nil {
					continue
				}
				if err := writeSSEEvent(w, rc, s.sseWriteTimeout, "system_status", buildSSESnapshot("system_status", st, ts)); err != nil {
					return
				}
			}
		case <-ticker.C:
			st, err := s.mgr.Status()
			if err != nil {
				continue
			}
			if err := writeSSEEvent(w, rc, s.sseWriteTimeout, "status", buildSSESnapshot("status", st, time.Now())); err != nil {
				return
			}
		}
	}
}
