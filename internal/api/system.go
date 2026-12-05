package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"

	"github.com/ckir/wardreel/internal/logging"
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
	LogLevel           string         `json:"log_level"`
	LogFile            string         `json:"log_file"`
	LogFileError       string         `json:"log_file_error"`
}

type updateSystemSettingsRequest struct {
	StorageDir    *string `json:"storage_dir"`
	MinFreeBytes  *int64  `json:"min_free_bytes"`
	SegmentLenSec *int    `json:"segment_len_sec"`
	SlotBytes     *int64  `json:"slot_bytes"`
	LogLevel      *string `json:"log_level"`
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

	var logLevel, logFile, logFileErr string
	if s.logs != nil {
		logLevel = logging.LevelName(s.logs.Level.Level())
		logFile = s.logs.FilePath()
		logFileErr = s.logs.FileError()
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
		LogLevel:          logLevel,
		LogFile:           logFile,
		LogFileError:      logFileErr,
	}, nil
}

func (s *Server) handleGetSystem(w http.ResponseWriter, r *http.Request) {
	resp, err := s.buildSystemResponse()
	if err != nil {
		s.log.ErrorContext(r.Context(), "failed to read system status", "err", err)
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

	// Validate log_level before anything is written.
	var newLevel slog.Level
	if req.LogLevel != nil {
		if s.logs == nil {
			writeError(w, http.StatusServiceUnavailable, "logging unavailable")
			return
		}
		lvl, err := logging.ParseLevel(*req.LogLevel)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid log_level")
			return
		}
		newLevel = lvl
	}
	onlyLogLevel := req.LogLevel != nil && req.StorageDir == nil && req.MinFreeBytes == nil &&
		req.SegmentLenSec == nil && req.SlotBytes == nil

	cfg, err := s.store.GetSettings()
	if err != nil {
		s.log.ErrorContext(r.Context(), "failed to read settings", "err", err)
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

	if !onlyLogLevel {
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
	}

	if req.LogLevel != nil {
		name := logging.LevelName(newLevel)
		if err := s.store.SetLogLevel(name); err != nil {
			s.log.ErrorContext(r.Context(), "failed to save log level", "err", err)
			writeError(w, http.StatusInternalServerError, "failed to save log level")
			return
		}
		old := logging.LevelName(s.logs.Level.Level())
		s.logs.Level.Set(newLevel)
		s.log.InfoContext(r.Context(), "log level changed", "from", old, "to", name)
	}

	resp, err := s.buildSystemResponse()
	if err != nil {
		s.log.ErrorContext(r.Context(), "failed to read updated system status", "err", err)
		writeError(w, http.StatusInternalServerError, "failed to load updated system status")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
