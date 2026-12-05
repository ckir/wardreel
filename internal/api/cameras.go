package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"

	"github.com/ckir/wardreel/internal/live"
	"github.com/ckir/wardreel/internal/manager"
	"github.com/ckir/wardreel/internal/motion"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
)

// StreamView is the credential-safe HTTP representation of a camera stream.
type StreamView struct {
	Role        string `json:"role"`
	RTSPURL     string `json:"rtsp_url"`
	Username    string `json:"username"`
	HasPassword bool   `json:"has_password"`
	Transport   string `json:"transport"`
}

// StreamInput is the request DTO for creating or editing a camera stream.
// On PUT, a nil Password preserves the existing stored password for that role.
type StreamInput struct {
	Role      string  `json:"role"`
	RTSPURL   string  `json:"rtsp_url"`
	Username  string  `json:"username"`
	Password  *string `json:"password"`
	Transport string  `json:"transport"`
}

// CameraStatusView is the JSON representation of a camera's live status.
type CameraStatusView struct {
	CameraID            string             `json:"camera_id"`
	Connected           bool               `json:"connected"`
	Codec               string             `json:"codec"`
	Width               int                `json:"width"`
	Height              int                `json:"height"`
	BitrateBps          int64              `json:"bitrate_bps"`
	AudioCodec          string             `json:"audio_codec"`
	HasBFrames          bool               `json:"has_b_frames"`
	LastError           string             `json:"last_error"`
	RecordingState      string             `json:"recording_state"`
	FallbackStartedAt   string             `json:"fallback_started_at,omitempty"`
	FallbackBytes       int64              `json:"fallback_bytes"`
	MotionState         string             `json:"motion_state"`
	MotionReason        string             `json:"motion_reason"`
	MotionScores        map[string]float64 `json:"motion_scores"`
	Warnings            []string           `json:"warnings"`
	Reconnects          int64              `json:"reconnects"`
	MotionFramesDropped uint64             `json:"motion_frames_dropped"`
	FFmpegRestarts      int64              `json:"ffmpeg_restarts"`
}

// CameraView is the HTTP representation of a camera, its streams, and status.
type CameraView struct {
	ID                   string            `json:"id"`
	Name                 string            `json:"name"`
	Enabled              bool              `json:"enabled"`
	RecordMode           string            `json:"record_mode"`
	RetentionMaxAgeSec   int64             `json:"retention_max_age_sec"`
	RetentionMaxBytes    int64             `json:"retention_max_bytes"`
	FallbackMode         string            `json:"fallback_mode"`
	FallbackMaxAgeSec    int64             `json:"fallback_max_age_sec"`
	MotionMode           string            `json:"motion_mode"`
	MotionPixelThreshold int               `json:"motion_pixel_threshold"`
	MotionZonePercent    float64           `json:"motion_zone_percent"`
	MotionStartDelayMs   int               `json:"motion_start_delay_ms"`
	MotionStopQuietMs    int               `json:"motion_stop_quiet_ms"`
	PreTriggerSec        int               `json:"pre_trigger_sec"`
	PostTriggerSec       int               `json:"post_trigger_sec"`
	BufferSpanSec        int               `json:"buffer_span_sec"`
	BufferBytes          int64             `json:"buffer_bytes"`
	Removed              bool              `json:"removed"`
	CreatedAt            string            `json:"created_at"`
	UpdatedAt            string            `json:"updated_at"`
	Streams              []StreamView      `json:"streams"`
	Status               *CameraStatusView `json:"status"`
}

type cameraInput struct {
	ID                   string         `json:"id"`
	Name                 *string        `json:"name"`
	Enabled              *bool          `json:"enabled"`
	RecordMode           *string        `json:"record_mode"`
	RetentionMaxAgeSec   *int64         `json:"retention_max_age_sec"`
	RetentionMaxBytes    *int64         `json:"retention_max_bytes"`
	FallbackMode         *string        `json:"fallback_mode"`
	FallbackMaxAgeSec    *int64         `json:"fallback_max_age_sec"`
	MotionMode           *string        `json:"motion_mode"`
	MotionPixelThreshold *int           `json:"motion_pixel_threshold"`
	MotionZonePercent    *float64       `json:"motion_zone_percent"`
	MotionStartDelayMs   *int           `json:"motion_start_delay_ms"`
	MotionStopQuietMs    *int           `json:"motion_stop_quiet_ms"`
	PreTriggerSec        *int           `json:"pre_trigger_sec"`
	PostTriggerSec       *int           `json:"post_trigger_sec"`
	BufferSpanSec        *int           `json:"buffer_span_sec"`
	BufferBytes          *int64         `json:"buffer_bytes"`
	Streams              *[]StreamInput `json:"streams"`
}

type testRTSPRequest struct {
	RTSPURL   string `json:"rtsp_url"`
	Transport string `json:"transport"`
}

type testRTSPResponse struct {
	Codec      string   `json:"codec"`
	Width      int      `json:"width"`
	Height     int      `json:"height"`
	AudioCodec string   `json:"audio_codec"`
	HasBFrames bool     `json:"has_b_frames"`
	Warnings   []string `json:"warnings"`
}

type zoneInput struct {
	Name       string       `json:"name"`
	Mode       string       `json:"mode"`
	PointsJSON string       `json:"points_json"`
	Points     [][]*float64 `json:"points"`
}

type zoneView struct {
	ID         int64       `json:"id"`
	CameraID   string      `json:"camera_id"`
	Name       string      `json:"name"`
	Mode       string      `json:"mode"`
	PointsJSON string      `json:"points_json"`
	Points     [][]float64 `json:"points,omitempty"`
}

type liveOfferRequest struct {
	SDP string `json:"sdp"`
}

type liveOfferResponse struct {
	SDP string `json:"sdp"`
}

func toCameraStatusView(cs manager.CameraStatus) *CameraStatusView {
	scores := cs.MotionScores
	if scores == nil {
		scores = map[string]float64{}
	}
	warnings := cs.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	var fallbackAt string
	if !cs.FallbackStartedAt.IsZero() {
		fallbackAt = formatTimeUTC(cs.FallbackStartedAt)
	}
	return &CameraStatusView{
		CameraID:            cs.CameraID,
		Connected:           cs.Connected,
		Codec:               cs.Codec,
		Width:               cs.Width,
		Height:              cs.Height,
		BitrateBps:          cs.BitrateBps,
		AudioCodec:          cs.AudioCodec,
		HasBFrames:          cs.HasBFrames,
		LastError:           cs.LastError,
		RecordingState:      string(cs.RecordingState),
		FallbackStartedAt:   fallbackAt,
		FallbackBytes:       cs.FallbackBytes,
		MotionState:         cs.MotionState,
		MotionReason:        cs.MotionReason,
		MotionScores:        scores,
		Warnings:            warnings,
		Reconnects:          cs.Reconnects,
		MotionFramesDropped: cs.MotionFramesDropped,
		FFmpegRestarts:      cs.FFmpegRestarts,
	}
}

func toCameraView(cam store.Camera, streams []store.Stream, st *manager.CameraStatus) CameraView {
	streamViews := make([]StreamView, len(streams))
	for i, st := range streams {
		streamViews[i] = StreamView{
			Role:        st.Role,
			RTSPURL:     st.RTSPURL,
			Username:    st.Username,
			HasPassword: st.Password != "",
			Transport:   st.Transport,
		}
	}
	var statusView *CameraStatusView
	if st != nil {
		statusView = toCameraStatusView(*st)
	}
	return CameraView{
		ID:                   cam.ID,
		Name:                 cam.Name,
		Enabled:              cam.Enabled,
		RecordMode:           cam.RecordMode,
		RetentionMaxAgeSec:   cam.RetentionMaxAgeSec,
		RetentionMaxBytes:    cam.RetentionMaxBytes,
		FallbackMode:         cam.FallbackMode,
		FallbackMaxAgeSec:    cam.FallbackMaxAgeSec,
		MotionMode:           cam.MotionMode,
		MotionPixelThreshold: cam.MotionPixelThreshold,
		MotionZonePercent:    cam.MotionZonePercent,
		MotionStartDelayMs:   cam.MotionStartDelayMs,
		MotionStopQuietMs:    cam.MotionStopQuietMs,
		PreTriggerSec:        cam.PreTriggerSec,
		PostTriggerSec:       cam.PostTriggerSec,
		BufferSpanSec:        cam.BufferSpanSec,
		BufferBytes:          cam.BufferBytes,
		Removed:              cam.Removed,
		CreatedAt:            formatTimeUTC(cam.CreatedAt),
		UpdatedAt:            formatTimeUTC(cam.UpdatedAt),
		Streams:              streamViews,
		Status:               statusView,
	}
}

func applyCameraInput(cam *store.Camera, req cameraInput, defaultEnabled bool) {
	if req.Name != nil {
		cam.Name = *req.Name
	}
	if req.Enabled != nil {
		cam.Enabled = *req.Enabled
	} else if defaultEnabled {
		cam.Enabled = true
	}
	if req.RecordMode != nil {
		cam.RecordMode = *req.RecordMode
	}
	if req.RetentionMaxAgeSec != nil {
		cam.RetentionMaxAgeSec = *req.RetentionMaxAgeSec
	}
	if req.RetentionMaxBytes != nil {
		cam.RetentionMaxBytes = *req.RetentionMaxBytes
	}
	if req.FallbackMode != nil {
		cam.FallbackMode = *req.FallbackMode
	}
	if req.FallbackMaxAgeSec != nil {
		cam.FallbackMaxAgeSec = *req.FallbackMaxAgeSec
	}
	if req.MotionMode != nil {
		cam.MotionMode = *req.MotionMode
	}
	if req.MotionPixelThreshold != nil {
		cam.MotionPixelThreshold = *req.MotionPixelThreshold
	}
	if req.MotionZonePercent != nil {
		cam.MotionZonePercent = *req.MotionZonePercent
	}
	if req.MotionStartDelayMs != nil {
		cam.MotionStartDelayMs = *req.MotionStartDelayMs
	}
	if req.MotionStopQuietMs != nil {
		cam.MotionStopQuietMs = *req.MotionStopQuietMs
	}
	if req.PreTriggerSec != nil {
		cam.PreTriggerSec = *req.PreTriggerSec
	}
	if req.PostTriggerSec != nil {
		cam.PostTriggerSec = *req.PostTriggerSec
	}
	if req.BufferSpanSec != nil {
		cam.BufferSpanSec = *req.BufferSpanSec
	}
	if req.BufferBytes != nil {
		cam.BufferBytes = *req.BufferBytes
	}
}

func buildStoreStreams(cameraID string, inputs []StreamInput, existing []store.Stream) []store.Stream {
	existingPass := make(map[string]string, len(existing))
	for _, st := range existing {
		existingPass[st.Role] = st.Password
	}

	out := make([]store.Stream, len(inputs))
	for i, in := range inputs {
		st := store.Stream{
			CameraID:  cameraID,
			Role:      in.Role,
			RTSPURL:   in.RTSPURL,
			Username:  in.Username,
			Transport: in.Transport,
		}
		if in.Password != nil {
			st.Password = *in.Password
		} else if existing != nil {
			_, _, urlPass, err := store.SplitRTSPCredentials(in.RTSPURL)
			if err != nil || in.Username != "" || urlPass == "" {
				st.Password = existingPass[in.Role]
			}
		}
		out[i] = st
	}
	return out
}

func (s *Server) getActiveCamera(id string) (store.Camera, []store.Stream, bool) {
	cam, streams, err := s.store.GetCamera(id)
	if err != nil || cam.Removed {
		return store.Camera{}, nil, false
	}
	return cam, streams, true
}

func cameraStatusFrom(sysStatus manager.SystemStatus, id string) *manager.CameraStatus {
	cs, found := sysStatus.Cameras[id]
	if !found {
		return nil
	}
	return &cs
}

func parseBoolQueryParam(w http.ResponseWriter, r *http.Request, name string) (bool, bool) {
	vals := r.URL.Query()[name]
	if len(vals) > 1 {
		writeError(w, http.StatusBadRequest, "duplicate "+name+" parameter")
		return false, false
	}
	if len(vals) == 1 {
		switch vals[0] {
		case "", "false":
			return false, true
		case "true":
			return true, true
		default:
			writeError(w, http.StatusBadRequest, name+" must be true or false")
			return false, false
		}
	}
	return false, true
}

func (s *Server) handleListCameras(w http.ResponseWriter, r *http.Request) {
	includeRemoved, ok := parseBoolQueryParam(w, r, "include_removed")
	if !ok {
		return
	}
	cams, streamMap, err := s.store.ListCameras(includeRemoved)
	if err != nil {
		s.log.ErrorContext(r.Context(), "list cameras failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list cameras")
		return
	}
	mgrStatus, err := s.mgr.Status()
	if err != nil {
		s.log.ErrorContext(r.Context(), "manager status failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read camera status")
		return
	}

	views := make([]CameraView, len(cams))
	for i, cam := range cams {
		views[i] = toCameraView(cam, streamMap[cam.ID], cameraStatusFrom(mgrStatus, cam.ID))
	}
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) handleCreateCamera(w http.ResponseWriter, r *http.Request) {
	var req cameraInput
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	cam := store.Camera{ID: req.ID}
	applyCameraInput(&cam, req, true)
	var streamInputs []StreamInput
	if req.Streams != nil {
		streamInputs = *req.Streams
	}
	streams := buildStoreStreams(req.ID, streamInputs, nil)

	if err := store.ValidCameraID(cam.ID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, _, err := s.store.GetCamera(cam.ID); err == nil {
		writeError(w, http.StatusConflict, "camera already exists")
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		s.log.ErrorContext(r.Context(), "lookup camera failed", "camera", cam.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to check camera")
		return
	}

	if err := s.mgr.AddCamera(r.Context(), cam, streams); err != nil {
		if isUniqueConstraintErr(err) {
			writeError(w, http.StatusConflict, "camera already exists")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	createdCam, createdStreams, ok := s.getActiveCamera(cam.ID)
	if !ok {
		writeError(w, http.StatusInternalServerError, "created camera not found")
		return
	}
	var stPtr *manager.CameraStatus
	if mgrStatus, err := s.mgr.Status(); err == nil {
		stPtr = cameraStatusFrom(mgrStatus, cam.ID)
	}
	writeJSON(w, http.StatusCreated, toCameraView(createdCam, createdStreams, stPtr))
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed")
}

func (s *Server) handleGetCamera(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cam, streams, ok := s.getActiveCamera(id)
	if !ok {
		writeError(w, http.StatusNotFound, "camera not found")
		return
	}

	mgrStatus, err := s.mgr.Status()
	if err != nil {
		s.log.ErrorContext(r.Context(), "manager status failed", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read camera status")
		return
	}
	writeJSON(w, http.StatusOK, toCameraView(cam, streams, cameraStatusFrom(mgrStatus, id)))
}

func (s *Server) handleUpdateCamera(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existingCam, existingStreams, ok := s.getActiveCamera(id)
	if !ok {
		writeError(w, http.StatusNotFound, "camera not found")
		return
	}

	var req cameraInput
	if !decodeStrictJSON(w, r, &req) {
		return
	}
	if req.ID != "" && req.ID != id {
		writeError(w, http.StatusBadRequest, "camera id in body does not match path")
		return
	}

	updated := existingCam
	applyCameraInput(&updated, req, false)
	streams := existingStreams
	if req.Streams != nil {
		streams = buildStoreStreams(id, *req.Streams, existingStreams)
	}

	if err := s.mgr.EditCamera(r.Context(), updated, streams); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "camera not found")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if s.live != nil {
		s.live.DisconnectCamera(id)
	}

	cam, storedStreams, ok := s.getActiveCamera(id)
	if !ok {
		writeError(w, http.StatusNotFound, "camera not found")
		return
	}
	var stPtr *manager.CameraStatus
	if mgrStatus, err := s.mgr.Status(); err == nil {
		stPtr = cameraStatusFrom(mgrStatus, id)
	}
	writeJSON(w, http.StatusOK, toCameraView(cam, storedStreams, stPtr))
}

func (s *Server) handleDeleteCamera(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, _, ok := s.getActiveCamera(id); !ok {
		writeError(w, http.StatusNotFound, "camera not found")
		return
	}

	deleteRecordings, ok := parseBoolQueryParam(w, r, "delete_recordings")
	if !ok {
		return
	}

	if err := s.mgr.RemoveCamera(r.Context(), id, deleteRecordings); err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeError(w, http.StatusNotFound, "camera not found")
		case errors.Is(err, storage.ErrMissing):
			writeError(w, http.StatusServiceUnavailable, "storage unavailable")
		case r.Context().Err() != nil:
			writeError(w, http.StatusRequestTimeout, "request canceled")
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusGatewayTimeout, "remove camera timed out")
		default:
			s.log.ErrorContext(r.Context(), "remove camera failed", "camera", id, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to remove camera")
		}
		return
	}
	if s.live != nil {
		s.live.DisconnectCamera(id)
	}
	writeJSON(w, http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleTestRTSP(w http.ResponseWriter, r *http.Request) {
	var req testRTSPRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	res, err := s.mgr.TestRTSP(r.Context(), req.RTSPURL, req.Transport)
	if err != nil {
		switch {
		case errors.Is(err, manager.ErrTestBusy):
			writeError(w, http.StatusTooManyRequests, err.Error())
		case isTestRTSPValidationError(err):
			writeError(w, http.StatusBadRequest, err.Error())
		case r.Context().Err() != nil:
			writeError(w, http.StatusRequestTimeout, "request canceled")
		case errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusGatewayTimeout, err.Error())
		default:
			writeError(w, http.StatusBadGateway, err.Error())
		}
		return
	}

	warnings := res.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	writeJSON(w, http.StatusOK, testRTSPResponse{
		Codec:      res.Codec,
		Width:      res.Width,
		Height:     res.Height,
		AudioCodec: res.AudioCodec,
		HasBFrames: res.HasBFrames,
		Warnings:   warnings,
	})
}

func isTestRTSPValidationError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "invalid RTSP transport") ||
		strings.Contains(msg, "empty RTSP URL") ||
		strings.Contains(msg, "invalid RTSP URL") ||
		strings.Contains(msg, "unsupported RTSP URL scheme") ||
		strings.Contains(msg, "RTSP URL missing host")
}

func toZoneViews(zones []store.Zone) []zoneView {
	views := make([]zoneView, len(zones))
	for i, z := range zones {
		zv := zoneView{
			ID:         z.ID,
			CameraID:   z.CameraID,
			Name:       z.Name,
			Mode:       z.Mode,
			PointsJSON: z.PointsJSON,
		}
		if pts, err := motion.ParsePolygon(z.PointsJSON); err == nil {
			coords := make([][]float64, len(pts))
			for j, pt := range pts {
				coords[j] = []float64{pt.X, pt.Y}
			}
			zv.Points = coords
		}
		views[i] = zv
	}
	return views
}

func (s *Server) handleGetZones(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, _, ok := s.getActiveCamera(id); !ok {
		writeError(w, http.StatusNotFound, "camera not found")
		return
	}

	zones, err := s.store.ListZones(id)
	if err != nil {
		s.log.ErrorContext(r.Context(), "list zones failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to list zones")
		return
	}
	writeJSON(w, http.StatusOK, toZoneViews(zones))
}

func (s *Server) handlePutZones(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, _, ok := s.getActiveCamera(id); !ok {
		writeError(w, http.StatusNotFound, "camera not found")
		return
	}

	var req []zoneInput
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	zones := make([]store.Zone, len(req))
	for i, in := range req {
		if in.PointsJSON != "" && len(in.Points) > 0 {
			writeError(w, http.StatusBadRequest, "zone must specify either points or points_json, not both")
			return
		}
		pointsJSON := in.PointsJSON
		if len(in.Points) > 0 {
			pts := make([][]float64, len(in.Points))
			for j, pt := range in.Points {
				if len(pt) != 2 || pt[0] == nil || pt[1] == nil ||
					math.IsNaN(*pt[0]) || math.IsInf(*pt[0], 0) ||
					math.IsNaN(*pt[1]) || math.IsInf(*pt[1], 0) {
					writeError(w, http.StatusBadRequest, "invalid zone polygon point")
					return
				}
				pts[j] = []float64{*pt[0], *pt[1]}
			}
			b, err := json.Marshal(pts)
			if err != nil {
				writeError(w, http.StatusBadRequest, "failed to encode zone points")
				return
			}
			pointsJSON = string(b)
		}
		zones[i] = store.Zone{
			CameraID:   id,
			Name:       in.Name,
			Mode:       in.Mode,
			PointsJSON: pointsJSON,
		}
	}

	if err := s.mgr.ReplaceZones(r.Context(), id, zones); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "camera not found")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	saved, err := s.store.ListZones(id)
	if err != nil {
		s.log.ErrorContext(r.Context(), "list saved zones failed", "camera", id, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load updated zones")
		return
	}
	writeJSON(w, http.StatusOK, toZoneViews(saved))
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, _, ok := s.getActiveCamera(id); !ok {
		writeError(w, http.StatusNotFound, "camera not found")
		return
	}

	jpegBytes, err := s.mgr.Snapshot(r.Context(), id)
	if err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "is not running"):
			writeError(w, http.StatusNotFound, msg)
		case r.Context().Err() != nil:
			writeError(w, http.StatusRequestTimeout, "request canceled")
		case errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusGatewayTimeout, "snapshot timed out")
		default:
			writeError(w, http.StatusServiceUnavailable, msg)
		}
		return
	}

	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(jpegBytes)
}

func (s *Server) handleLiveOffer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, _, ok := s.getActiveCamera(id); !ok {
		writeError(w, http.StatusNotFound, "camera not found")
		return
	}

	var req liveOfferRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}
	if s.live == nil {
		writeError(w, http.StatusServiceUnavailable, "live view service unavailable")
		return
	}

	answer, err := s.live.Offer(r.Context(), id, req.SDP)
	if err != nil {
		switch {
		case errors.Is(err, live.ErrInvalidOffer):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, live.ErrViewerLimitReached):
			writeError(w, http.StatusTooManyRequests, err.Error())
		case errors.Is(err, live.ErrCameraUnavailable), errors.Is(err, live.ErrServiceClosed):
			writeError(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusRequestTimeout, "live offer canceled")
		default:
			s.log.ErrorContext(r.Context(), "live offer failed", "camera", id, "err", err)
			writeError(w, http.StatusInternalServerError, "live offer failed")
		}
		return
	}

	writeJSON(w, http.StatusOK, liveOfferResponse{SDP: answer})
}
