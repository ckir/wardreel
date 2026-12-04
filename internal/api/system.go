package api

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
)

const ffmpegInstallHintText = "Install FFmpeg with H.264/H.265 decoders and ensure 'ffmpeg' is in PATH, or pass --ffmpeg <path> at startup."

type ffmpegDecodersView struct {
	H264 bool `json:"h264"`
	H265 bool `json:"h265"`
}

type ffmpegInfoView struct {
	Version  string             `json:"version"`
	Decoders ffmpegDecodersView `json:"decoders"`
}

type systemResponse struct {
	StorageDir         string         `json:"storage_dir"`
	MinFreeBytes       int64          `json:"min_free_bytes"`
	SegmentLenSec      int            `json:"segment_len_sec"`
	SlotBytes          int64          `json:"slot_bytes"`
	StorageAvailable   bool           `json:"storage_available"`
	StorageError       string         `json:"storage_error"`
	TotalSegmentBytes  int64          `json:"total_segment_bytes"`
	FreeBytes          *uint64        `json:"free_bytes"`
	UnfinalisedCount   int            `json:"unfinalised_count"`
	DamagedCount       int            `json:"damaged_count"`
	KeyframeMismatches int64          `json:"keyframe_mismatches"`
	FloorPaused        bool           `json:"floor_paused"`
	FFmpegAvailable    bool           `json:"ffmpeg_available"`
	FFmpegInfo         ffmpegInfoView `json:"ffmpeg_info"`
	FFmpegError        string         `json:"ffmpeg_error"`
	FFmpegInstallHint  string         `json:"ffmpeg_install_hint,omitempty"`
	Version            string         `json:"version"`
}

type updateSystemSettingsRequest struct {
	StorageDir    *string `json:"storage_dir"`
	MinFreeBytes  *int64  `json:"min_free_bytes"`
	SegmentLenSec *int    `json:"segment_len_sec"`
	SlotBytes     *int64  `json:"slot_bytes"`
}

func (s *Server) buildSystemResponse() (systemResponse, error) {
	cfg, err := s.store.GetSettings()
	if err != nil {
		return systemResponse{}, err
	}
	st, err := s.mgr.Status()
	if err != nil {
		return systemResponse{}, err
	}
	totalBytes, err := s.store.TotalAllSegmentBytes()
	if err != nil {
		return systemResponse{}, err
	}

	var freeBytes *uint64
	if cfg.StorageDir != "" && st.StorageAvailable {
		if fb, ferr := s.freeSpace(cfg.StorageDir); ferr == nil {
			freeBytes = &fb
		}
	}

	var installHint string
	if !st.FFmpegAvailable {
		installHint = ffmpegInstallHintText
	}

	return systemResponse{
		StorageDir:         cfg.StorageDir,
		MinFreeBytes:       cfg.MinFreeBytes,
		SegmentLenSec:      cfg.SegmentLenSec,
		SlotBytes:          cfg.SlotBytes,
		StorageAvailable:   st.StorageAvailable,
		StorageError:       st.StorageError,
		TotalSegmentBytes:  totalBytes,
		FreeBytes:          freeBytes,
		UnfinalisedCount:   st.UnfinalisedCount,
		DamagedCount:       st.DamagedCount,
		KeyframeMismatches: st.KeyframeMismatches,
		FloorPaused:        st.FloorPaused,
		FFmpegAvailable:    st.FFmpegAvailable,
		FFmpegInfo: ffmpegInfoView{
			Version: st.FFmpegInfo.Version,
			Decoders: ffmpegDecodersView{
				H264: st.FFmpegInfo.HasH264,
				H265: st.FFmpegInfo.HasH265,
			},
		},
		FFmpegError:       st.FFmpegError,
		FFmpegInstallHint: installHint,
		Version:           s.version,
	}, nil
}

func (s *Server) handleGetSystem(w http.ResponseWriter, _ *http.Request) {
	resp, err := s.buildSystemResponse()
	if err != nil {
		s.log.Error("failed to read system status", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load system status")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUpdateSystemSettings(w http.ResponseWriter, r *http.Request) {
	var req updateSystemSettingsRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	cfg, err := s.store.GetSettings()
	if err != nil {
		s.log.Error("failed to read settings", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load settings")
		return
	}

	storageDir := cfg.StorageDir
	if req.StorageDir != nil {
		storageDir = *req.StorageDir
	}
	minFreeBytes := cfg.MinFreeBytes
	if req.MinFreeBytes != nil {
		minFreeBytes = *req.MinFreeBytes
	}
	segmentLenSec := cfg.SegmentLenSec
	if req.SegmentLenSec != nil {
		segmentLenSec = *req.SegmentLenSec
	}
	slotBytes := cfg.SlotBytes
	if req.SlotBytes != nil {
		slotBytes = *req.SlotBytes
	}

	needRestart := (storageDir != "" && (filepath.Clean(storageDir) != cfg.StorageDir || cfg.StorageMarker == "")) ||
		segmentLenSec != cfg.SegmentLenSec || slotBytes != cfg.SlotBytes

	if err := s.mgr.UpdateSettings(r.Context(), storageDir, minFreeBytes, segmentLenSec, slotBytes); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			writeError(w, http.StatusRequestTimeout, "request canceled")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if needRestart && s.live != nil {
		s.live.DisconnectAll()
	}

	resp, err := s.buildSystemResponse()
	if err != nil {
		s.log.Error("failed to read updated system status", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load updated system status")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
