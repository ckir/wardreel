// Package manager coordinates multi-camera recording, shared finalisation,
// start-up/storage-return reconciliation, missing-storage supervision,
// motion-triggered recording, snapshots, and retention.
package manager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/framesource"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/motion"
	"github.com/ckir/wardreel/internal/recorder"
	"github.com/ckir/wardreel/internal/recovery"
	"github.com/ckir/wardreel/internal/retention"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
)

const (
	defaultStoragePollInterval = 10 * time.Second
	defaultRetryMin            = time.Second
	defaultRetryMax            = 60 * time.Second
	defaultSegmentLen          = 60 * time.Second
	defaultBufferSpan          = 15 * time.Second
	defaultBufferBytes         = 64 << 20
	defaultProbeTimeout        = 5 * time.Second
	defaultRTSPTestTimeout     = 10 * time.Second
	deleteRetryInterval        = 25 * time.Millisecond
	stableAfter                = 10 * time.Second
)

// Options configures a Manager.
type Options struct {
	Store *store.Store
	Log   *slog.Logger
	// Secrets receives the stream passwords to redact. When set, Log is
	// assumed to redact through it already; when nil, the manager creates a
	// registry and wraps Log itself.
	Secrets             *store.SecretRegistry
	DataDir             string
	FFmpegPath          string
	ProbeFFmpeg         func(ctx context.Context, explicitPath string) (framesource.FFmpegInfo, error)
	FrameSourceFactory  func(cam store.Camera, buf *ringbuf.Buffer, info framesource.FFmpegInfo, probeErr error, isConnected func() bool, onStatus func(framesource.Status)) (framesource.Source, error)
	StoragePollInterval time.Duration
	RetentionInterval   time.Duration
	FloorCheckInterval  time.Duration
	ResumeMargin        uint64
	SubStreamWatchdog   time.Duration
	SubStreamReturnHold time.Duration
	ShutdownLimit       time.Duration
	RTSPTestTimeout     time.Duration
	RetryMin            time.Duration
	RetryMax            time.Duration
	FreeSpace           segment.FreeSpace
}

// CameraStatus reports the live status, counters, and warnings for one
// supervised camera.
type CameraStatus struct {
	CameraID            string
	Connected           bool
	Codec               string
	Width               int
	Height              int
	BitrateBps          int64
	AudioCodec          string
	HasBFrames          bool
	LastError           string
	RecordingState      recorder.State
	FallbackStartedAt   time.Time
	FallbackBytes       int64
	MotionState         string
	MotionReason        string
	MotionScores        map[string]float64
	Warnings            []string
	Reconnects          int64
	MotionFramesDropped uint64
	FFmpegRestarts      int64
}

// StatusEvent represents a live camera or system status change for SSE
// subscribers.
type StatusEvent struct {
	Type      string        `json:"type"`
	CameraID  string        `json:"camera_id,omitempty"`
	Status    *CameraStatus `json:"status,omitempty"`
	Timestamp time.Time     `json:"timestamp"`
}

// SystemStatus reports the manager's storage availability, FFmpeg status,
// segment health counters, and per-camera status snapshots.
type SystemStatus struct {
	StorageAvailable   bool
	StorageError       string
	UnfinalisedCount   int
	DamagedCount       int
	KeyframeMismatches int64
	FFmpegAvailable    bool
	FFmpegInfo         framesource.FFmpegInfo
	FFmpegError        string
	FloorPaused        bool
	Cameras            map[string]CameraStatus
}

// Manager supervises multiple cameras, shared finalisation, motion detection,
// retention, and storage marker availability.
type Manager struct {
	opts    Options
	store   *store.Store
	log     *slog.Logger
	secrets *store.SecretRegistry
	leases  *finalise.LeaseManager

	storageMu     sync.RWMutex
	storageDir    string
	storageMarker string
	storageOK     bool
	storageErr    string
	storageLostCh chan struct{}

	floorReached atomic.Bool

	opMu sync.Mutex // serializes Start, Stop, AddCamera, EditCamera, RemoveCamera, ReplaceZones, and UpdateSettings

	reconcileMu sync.Mutex // serializes CheckMarker, recovery.Reconcile, and storage state/config transitions

	testRTSPMu sync.Mutex

	statusSubMu   sync.Mutex
	nextStatusSub int
	statusSubs    map[int]chan StatusEvent

	mu              sync.Mutex
	started         bool
	stopped         bool
	runCtx          context.Context
	cancel          context.CancelFunc
	segmentLen      time.Duration
	slotBytes       int64
	queue           *finalise.Queue
	childGuard      *framesource.ChildGuard
	snapshotter     *framesource.Snapshotter
	ret             *retention.Runner
	ffmpegAvail     bool
	ffmpegInfo      framesource.FFmpegInfo
	ffmpegErr       string
	probeErr        error
	runners         map[string]*cameraRunner
	onCameraStopped func(cameraID string)

	watchWg  sync.WaitGroup
	runnerWg sync.WaitGroup
}

// New creates a Manager with the provided options.
func New(opts Options) (*Manager, error) {
	if opts.Store == nil {
		return nil, errors.New("manager: store is required")
	}
	if opts.ProbeFFmpeg == nil {
		opts.ProbeFFmpeg = framesource.ProbeFFmpeg
	}
	if opts.StoragePollInterval <= 0 {
		opts.StoragePollInterval = defaultStoragePollInterval
	}
	if opts.RetentionInterval <= 0 {
		opts.RetentionInterval = retention.DefaultRetentionInterval
	}
	if opts.FloorCheckInterval <= 0 {
		opts.FloorCheckInterval = retention.DefaultFloorCheckInterval
	}
	if opts.ResumeMargin == 0 {
		opts.ResumeMargin = retention.DefaultResumeMargin
	}
	if opts.SubStreamWatchdog <= 0 {
		opts.SubStreamWatchdog = framesource.DefaultWatchdogPeriod
	}
	if opts.SubStreamReturnHold <= 0 {
		opts.SubStreamReturnHold = framesource.DefaultReturnHold
	}
	if opts.ShutdownLimit <= 0 {
		opts.ShutdownLimit = finalise.DefaultShutdownLimit
	}
	if opts.RTSPTestTimeout <= 0 {
		opts.RTSPTestTimeout = defaultRTSPTestTimeout
	}
	if opts.RetryMin <= 0 {
		opts.RetryMin = defaultRetryMin
	}
	if opts.RetryMax < opts.RetryMin {
		opts.RetryMax = max(defaultRetryMax, opts.RetryMin)
	}
	if opts.FreeSpace == nil {
		opts.FreeSpace = segment.DiskFree
	}

	baseLog := opts.Log
	if baseLog == nil {
		baseLog = slog.Default()
	}
	secrets := opts.Secrets
	log := baseLog
	if secrets == nil {
		secrets = &store.SecretRegistry{}
		log = slog.New(store.NewRedactHandler(baseLog.Handler(), secrets))
	}
	log = log.With(logging.KeyComponent, "manager")

	m := &Manager{
		opts:          opts,
		store:         opts.Store,
		log:           log,
		secrets:       secrets,
		leases:        finalise.NewLeaseManager(),
		storageLostCh: make(chan struct{}, 1),
		statusSubs:    make(map[int]chan StatusEvent),
		runners:       make(map[string]*cameraRunner),
	}
	m.refreshSecrets()
	return m, nil
}

// Leases returns the shared per-segment LeaseManager.
func (m *Manager) Leases() *finalise.LeaseManager {
	return m.leases
}

// Queue returns the shared finalisation Queue, or nil before Start.
func (m *Manager) Queue() *finalise.Queue {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.queue
}

// SetOnCameraStopped registers an optional callback invoked outside m.mu after
// a running camera worker is stopped (callbacks must not call Manager methods
// that acquire opMu). Passing nil clears it.
func (m *Manager) SetOnCameraStopped(fn func(cameraID string)) {
	m.mu.Lock()
	m.onCameraStopped = fn
	m.mu.Unlock()
}

// MainBuffer returns the live main-stream ring buffer for cameraID, or nil and
// false if the camera is not currently running.
func (m *Manager) MainBuffer(cameraID string) (*ringbuf.Buffer, bool) {
	m.mu.Lock()
	started := m.started
	stopped := m.stopped
	r := m.runners[cameraID]
	m.mu.Unlock()
	if !started || stopped || r == nil || r.mainBuf == nil {
		return nil, false
	}
	return r.mainBuf, true
}

// SubscribeStatus registers a non-blocking subscriber for live camera and
// system status events. Slow subscribers drop events rather than blocking
// camera runners or Manager. Call cancel to stop.
func (m *Manager) SubscribeStatus() (<-chan StatusEvent, func()) {
	m.statusSubMu.Lock()
	defer m.statusSubMu.Unlock()
	id := m.nextStatusSub
	m.nextStatusSub++
	ch := make(chan StatusEvent, 64)
	m.statusSubs[id] = ch
	return ch, func() {
		m.statusSubMu.Lock()
		if _, ok := m.statusSubs[id]; ok {
			delete(m.statusSubs, id)
			close(ch)
		}
		m.statusSubMu.Unlock()
	}
}

func (m *Manager) emitStatusEvent(ev StatusEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	m.statusSubMu.Lock()
	for _, ch := range m.statusSubs {
		select {
		case ch <- ev:
		default:
		}
	}
	m.statusSubMu.Unlock()
}

func (m *Manager) emitSystemStatus() {
	m.emitStatusEvent(StatusEvent{
		Type:      "system_status",
		Timestamp: time.Now().UTC(),
	})
}

type ffmpegSetup struct {
	guard *framesource.ChildGuard
	snap  *framesource.Snapshotter
	avail bool
	info  framesource.FFmpegInfo
	err   string
	probe error
}

func (m *Manager) initFFmpegAndSnapshotter(ctx context.Context) (ffmpegSetup, error) {
	if err := framesource.CleanupOrphanedChildren(m.opts.DataDir); err != nil {
		m.log.Warn("cleanup orphaned ffmpeg children failed", "err", err)
	}
	guard, err := framesource.NewChildGuard(m.opts.DataDir)
	if err != nil {
		return ffmpegSetup{}, fmt.Errorf("manager: create child guard: %w", err)
	}

	probeCtx, probeCancel := context.WithTimeout(ctx, defaultProbeTimeout)
	info, probeErr := m.opts.ProbeFFmpeg(probeCtx, m.opts.FFmpegPath)
	probeCancel()

	var (
		avail  bool
		errStr string
	)
	switch {
	case probeErr != nil:
		avail = false
		errStr = probeErr.Error()
		m.log.Warn("ffmpeg unavailable; motion detection and snapshots disabled", "err", probeErr)
	case !info.HasH264 && !info.HasH265:
		avail = false
		errStr = "ffmpeg lacks H.264 and H.265 decoders"
		m.log.Warn("ffmpeg lacks H.264 and H.265 decoders; motion detection and snapshots disabled")
	default:
		avail = true
	}

	var snapInfo *framesource.FFmpegInfo
	if probeErr == nil {
		infoCopy := info
		snapInfo = &infoCopy
	}
	snapPath := m.opts.FFmpegPath
	if snapPath == "" && snapInfo != nil {
		snapPath = snapInfo.Path
	}
	snap := framesource.NewSnapshotter(framesource.SnapshotOptions{
		FFmpegPath: snapPath,
		FFmpegInfo: snapInfo,
		Guard:      guard,
	})

	return ffmpegSetup{
		guard: guard,
		snap:  snap,
		avail: avail,
		info:  info,
		err:   errStr,
		probe: probeErr,
	}, nil
}

func (m *Manager) reconcileAtStart(ctx context.Context, cfg store.Settings, q *finalise.Queue) error {
	if err := storage.CheckMarker(cfg.StorageDir, cfg.StorageMarker); err != nil {
		m.setStorageState(false, err.Error())
		m.log.Warn("storage missing at start-up; recording paused", "dir", cfg.StorageDir, "err", err)
		return nil
	}
	_, rerr := recovery.Reconcile(ctx, m.store, cfg.StorageDir, cfg.StorageMarker, q, m.leases, m.log)
	if rerr == nil {
		m.setStorageState(true, "")
		return nil
	}
	if errors.Is(rerr, storage.ErrMissing) {
		m.setStorageState(false, rerr.Error())
		m.log.Warn("storage disappeared during start-up reconciliation; recording paused", "dir", cfg.StorageDir, "err", rerr)
		return nil
	}
	return fmt.Errorf("manager: start-up reconcile: %w", rerr)
}

// Start cleans up orphaned FFmpeg children, probes FFmpeg, loads settings and
// cameras, starts the shared finalisation queue and retention runner,
// reconciles storage if available (or starts paused if missing), launches the
// storage watch and retention loops, and starts all enabled cameras.
func (m *Manager) Start(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return errors.New("manager: already started")
	}
	m.mu.Unlock()

	cfg, err := m.store.GetSettings()
	if err != nil {
		return fmt.Errorf("manager: load settings: %w", err)
	}
	cams, streamMap, err := m.store.ListCameras(false)
	if err != nil {
		return fmt.Errorf("manager: list cameras: %w", err)
	}
	m.refreshSecrets()

	ff, err := m.initFFmpegAndSnapshotter(ctx)
	if err != nil {
		return err
	}

	segLen := defaultSegmentLen
	if cfg.SegmentLenSec > 0 {
		segLen = time.Duration(cfg.SegmentLenSec) * time.Second
	}

	enabledCount := 0
	for _, cam := range cams {
		if cam.Enabled && !cam.Removed {
			enabledCount++
		}
	}

	m.storageMu.Lock()
	m.storageDir = cfg.StorageDir
	m.storageMarker = cfg.StorageMarker
	m.storageMu.Unlock()

	checkStorage := func() error {
		dir, marker := m.storageConfig()
		err := storage.CheckMarker(dir, marker)
		if err != nil {
			m.markStorageMissing(err)
		}
		return err
	}

	q := finalise.New(finalise.Options{
		Store:        m.store,
		Leases:       m.leases,
		Limit:        max(2, 2*enabledCount),
		FreeSpace:    m.opts.FreeSpace,
		Log:          m.log,
		CheckStorage: checkStorage,
	})

	cleanupPreStart := func() {
		q.Stop(m.opts.ShutdownLimit)
		_ = ff.snap.Close()
		_ = ff.guard.Close()
	}

	if err := m.reconcileAtStart(ctx, cfg, q); err != nil {
		cleanupPreStart()
		return err
	}

	retRunner, err := retention.NewRunner(retention.Options{
		Store:              m.store,
		Leases:             m.leases,
		Queue:              q,
		Cameras:            &managerCameraController{m: m},
		CheckStorage:       checkStorage,
		FreeSpace:          m.opts.FreeSpace,
		ResumeMargin:       m.opts.ResumeMargin,
		RetentionInterval:  m.opts.RetentionInterval,
		FloorCheckInterval: m.opts.FloorCheckInterval,
		Log:                m.log,
	})
	if err != nil {
		cleanupPreStart()
		return fmt.Errorf("manager: create retention runner: %w", err)
	}

	runCtx, cancel := context.WithCancel(ctx)

	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		cancel()
		cleanupPreStart()
		return errors.New("manager: already started")
	}
	m.started = true
	m.runCtx = runCtx
	m.cancel = cancel
	m.segmentLen = segLen
	m.slotBytes = cfg.SlotBytes
	m.queue = q
	m.childGuard = ff.guard
	m.snapshotter = ff.snap
	m.ret = retRunner
	m.ffmpegAvail = ff.avail
	m.ffmpegInfo = ff.info
	m.ffmpegErr = ff.err
	m.probeErr = ff.probe

	for _, cam := range cams {
		if !cam.Enabled || cam.Removed {
			continue
		}
		m.startRunnerLocked(cam, streamMap[cam.ID])
	}
	m.mu.Unlock()

	m.watchWg.Add(2)
	go m.storageWatchLoop(runCtx)
	go m.retentionLoop(runCtx)

	return nil
}

// Stop stops the storage watch and retention loops, all camera runners
// (closing open segments), the snapshotter, the shared child guard, and drains
// the shared finalisation queue. It is idempotent.
func (m *Manager) Stop() {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	if !m.started || m.stopped {
		m.mu.Unlock()
		return
	}
	m.stopped = true
	cancel := m.cancel
	runners := make([]*cameraRunner, 0, len(m.runners))
	for id, r := range m.runners {
		runners = append(runners, r)
		delete(m.runners, id)
	}
	q := m.queue
	snap := m.snapshotter
	guard := m.childGuard
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.watchWg.Wait()
	for _, r := range runners {
		r.stop()
	}
	m.runnerWg.Wait()
	if snap != nil {
		if err := snap.Close(); err != nil {
			m.log.Warn("snapshotter close failed", "err", err)
		}
	}
	if guard != nil {
		if err := guard.Close(); err != nil {
			m.log.Warn("child guard close failed", "err", err)
		}
	}
	if q != nil {
		q.Stop(m.opts.ShutdownLimit)
	}
}

// Snapshot returns a single JPEG frame extracted from the latest buffered
// keyframe of cameraID.
func (m *Manager) Snapshot(ctx context.Context, cameraID string) ([]byte, error) {
	m.mu.Lock()
	started := m.started
	stopped := m.stopped
	ffmpegAvail := m.ffmpegAvail
	ffmpegErr := m.ffmpegErr
	snap := m.snapshotter
	r := m.runners[cameraID]
	m.mu.Unlock()

	if !started || stopped {
		return nil, errors.New("manager: not running")
	}
	if !ffmpegAvail {
		if ffmpegErr != "" {
			return nil, fmt.Errorf("manager: ffmpeg unavailable: %s", ffmpegErr)
		}
		return nil, errors.New("manager: ffmpeg unavailable")
	}
	if snap == nil {
		return nil, errors.New("manager: snapshotter unavailable")
	}
	if r == nil || r.mainBuf == nil {
		return nil, fmt.Errorf("manager: camera %q is not running", cameraID)
	}
	return snap.Snapshot(ctx, cameraID, r.mainBuf)
}

// Status returns the current storage availability, FFmpeg status, segment
// counts, keyframe mismatch counter, and per-camera status snapshots.
func (m *Manager) Status() (SystemStatus, error) {
	m.storageMu.RLock()
	ok := m.storageOK
	serr := m.storageErr
	m.storageMu.RUnlock()

	unfin, dmg, err := m.store.SegmentCounts()
	if err != nil {
		return SystemStatus{}, fmt.Errorf("manager: segment counts: %w", err)
	}

	m.mu.Lock()
	q := m.queue
	ffmpegAvail := m.ffmpegAvail
	ffmpegInfo := m.ffmpegInfo
	ffmpegErr := m.ffmpegErr
	runners := make([]*cameraRunner, 0, len(m.runners))
	for _, r := range m.runners {
		runners = append(runners, r)
	}
	m.mu.Unlock()

	var mismatches int64
	if q != nil {
		mismatches = q.KeyframeMismatches()
	}

	cameras := make(map[string]CameraStatus, len(runners))
	for _, r := range runners {
		cs := r.status()
		fbBytes, err := m.store.TotalSegmentBytes(r.cam.ID, true)
		if err != nil {
			return SystemStatus{}, fmt.Errorf("manager: fallback bytes for %q: %w", r.cam.ID, err)
		}
		cs.FallbackBytes = fbBytes
		cameras[r.cam.ID] = cs
	}

	ctrl := managerCameraController{m: m}
	floorPaused := m.floorReached.Load() || ctrl.HasPausedFallback()

	return SystemStatus{
		StorageAvailable:   ok,
		StorageError:       serr,
		UnfinalisedCount:   unfin,
		DamagedCount:       dmg,
		KeyframeMismatches: mismatches,
		FFmpegAvailable:    ffmpegAvail,
		FFmpegInfo:         ffmpegInfo,
		FFmpegError:        ffmpegErr,
		FloorPaused:        floorPaused,
		Cameras:            cameras,
	}, nil
}

func validateCameraAndStreams(cam store.Camera, streams []store.Stream) error {
	if err := store.ValidCameraID(cam.ID); err != nil {
		return err
	}
	switch cam.RecordMode {
	case "", recorder.ModeContinuous, recorder.ModeMotion:
	default:
		return fmt.Errorf("manager: invalid record mode %q", cam.RecordMode)
	}
	switch cam.FallbackMode {
	case "", recorder.FallbackContinuous, recorder.FallbackPause:
	default:
		return fmt.Errorf("manager: invalid fallback mode %q", cam.FallbackMode)
	}
	switch cam.MotionMode {
	case "", "full", "keyframe", "disabled":
	default:
		return fmt.Errorf("manager: invalid motion mode %q", cam.MotionMode)
	}
	if math.IsNaN(cam.MotionZonePercent) || math.IsInf(cam.MotionZonePercent, 0) || cam.MotionZonePercent < 0 || cam.MotionZonePercent > 100 {
		return errors.New("manager: motion zone percent must be between 0 and 100")
	}
	if cam.MotionPixelThreshold < 0 || cam.MotionStartDelayMs < 0 || cam.MotionStopQuietMs < 0 ||
		cam.BufferSpanSec < 0 || cam.BufferBytes < 0 || cam.PreTriggerSec < 0 || cam.PostTriggerSec < 0 ||
		cam.RetentionMaxAgeSec < 0 || cam.RetentionMaxBytes < 0 || cam.FallbackMaxAgeSec < 0 {
		return errors.New("manager: numeric settings must not be negative")
	}

	var hasMain bool
	seenRoles := make(map[string]struct{}, len(streams))
	for _, st := range streams {
		switch st.Role {
		case "main":
			hasMain = true
		case "sub":
		default:
			return fmt.Errorf("manager: invalid stream role %q (must be main or sub)", st.Role)
		}
		if _, dup := seenRoles[st.Role]; dup {
			return fmt.Errorf("manager: duplicate stream role %q", st.Role)
		}
		seenRoles[st.Role] = struct{}{}
		if _, _, _, err := store.SplitRTSPCredentials(st.RTSPURL); err != nil {
			return fmt.Errorf("manager: stream %q: %w", st.Role, err)
		}
		switch st.Transport {
		case "", "tcp", "udp":
		default:
			return fmt.Errorf("manager: stream %q has invalid transport %q", st.Role, st.Transport)
		}
	}
	if !hasMain {
		return errors.New("manager: camera must include a main stream")
	}

	motionMode := cam.MotionMode
	if motionMode == "" {
		motionMode = "full"
	}
	if motionMode == "full" {
		span := defaultBufferSpan
		if cam.BufferSpanSec > 0 {
			span = time.Duration(cam.BufferSpanSec) * time.Second
		}
		pre := defaultPreTrigger
		if cam.PreTriggerSec > 0 {
			pre = time.Duration(cam.PreTriggerSec) * time.Second
		}
		delay := defaultStartDelay
		if cam.MotionStartDelayMs > 0 {
			delay = time.Duration(cam.MotionStartDelayMs) * time.Millisecond
		}
		if err := ringbuf.ValidateBufferSpan(span, pre, delay, framesource.DefaultLagBound); err != nil {
			return fmt.Errorf("manager: %w", err)
		}
	}
	return nil
}

// AddCamera validates cam and streams, persists them, refreshes the secret
// registry, and starts the camera runner if the manager is running and the
// camera is enabled and not removed.
func (m *Manager) AddCamera(_ context.Context, cam store.Camera, streams []store.Stream) error {
	if err := validateCameraAndStreams(cam, streams); err != nil {
		return err
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	if err := m.store.CreateCamera(cam, streams); err != nil {
		return err
	}
	m.refreshSecrets()

	createdCam, createdStreams, err := m.store.GetCamera(cam.ID)
	if err != nil {
		return err
	}

	m.mu.Lock()
	if m.started && !m.stopped && createdCam.Enabled && !createdCam.Removed {
		m.startRunnerLocked(createdCam, createdStreams)
	}
	m.mu.Unlock()

	m.emitSystemStatus()
	return nil
}

// EditCamera validates and persists updated camera configuration and streams,
// stops any running worker for cam.ID, refreshes the secret registry, and
// restarts it if the camera is enabled, not removed, and has a main stream.
func (m *Manager) EditCamera(_ context.Context, cam store.Camera, streams []store.Stream) error {
	if err := validateCameraAndStreams(cam, streams); err != nil {
		return err
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	if err := m.store.UpdateCamera(cam, streams); err != nil {
		return err
	}

	m.stopRunner(cam.ID)
	m.refreshSecrets()

	updatedCam, updatedStreams, err := m.store.GetCamera(cam.ID)
	if err != nil {
		return err
	}

	m.mu.Lock()
	if m.started && !m.stopped && updatedCam.Enabled && !updatedCam.Removed {
		m.startRunnerLocked(updatedCam, updatedStreams)
	}
	m.mu.Unlock()

	m.emitSystemStatus()
	return nil
}

// ReplaceZones validates all zones before persisting them and hot-reloads the
// active camera runner's motion detector if running.
func (m *Manager) ReplaceZones(_ context.Context, cameraID string, zones []store.Zone) error {
	seenInclude := make(map[string]struct{}, len(zones))
	for _, z := range zones {
		if strings.TrimSpace(z.Name) == "" {
			return errors.New("manager: zone name must not be empty")
		}
		switch z.Mode {
		case "include", "exclude":
		default:
			return fmt.Errorf("manager: zone %q has invalid mode %q", z.Name, z.Mode)
		}
		if _, err := motion.ParsePolygon(z.PointsJSON); err != nil {
			return fmt.Errorf("manager: zone %q: %w", z.Name, err)
		}
		if z.Mode == "include" {
			if _, dup := seenInclude[z.Name]; dup {
				return fmt.Errorf("manager: duplicate include zone name %q", z.Name)
			}
			seenInclude[z.Name] = struct{}{}
		}
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	if err := m.store.ReplaceZones(cameraID, zones); err != nil {
		return err
	}

	m.mu.Lock()
	r := m.runners[cameraID]
	m.mu.Unlock()
	if r != nil {
		if err := r.reloadZones(zones, m.log.With("camera", cameraID)); err != nil {
			return fmt.Errorf("manager: reload zones for %q: %w", cameraID, err)
		}
	}
	return nil
}

// UpdateSettings validates and updates storage and segment settings while
// preserving AdminHash, initializes or reads the storage marker if needed, and
// restarts active camera runners if storage dir, segment length, or slot size
// changed.
func (m *Manager) UpdateSettings(ctx context.Context, storageDir string, minFreeBytes int64, segmentLenSec int, slotBytes int64) error {
	if segmentLenSec < 10 || segmentLenSec > 3600 {
		return fmt.Errorf("manager: segment_len_sec %d must be between 10 and 3600", segmentLenSec)
	}
	if slotBytes != 0 && (slotBytes < segment.MinSlot || slotBytes > segment.MaxSlot) {
		return fmt.Errorf("manager: slot_bytes %d must be 0 or between %d and %d", slotBytes, segment.MinSlot, segment.MaxSlot)
	}
	if minFreeBytes < 0 {
		return fmt.Errorf("manager: min_free_bytes %d must be >= 0", minFreeBytes)
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	cfg, err := m.store.GetSettings()
	if err != nil {
		return fmt.Errorf("manager: load settings: %w", err)
	}
	prevDir, prevMarker := cfg.StorageDir, cfg.StorageMarker
	prevSegLen, prevSlot := cfg.SegmentLenSec, cfg.SlotBytes

	if storageDir != "" {
		storageDir = filepath.Clean(storageDir)
		if storageDir != cfg.StorageDir || cfg.StorageMarker == "" {
			marker, rerr := storage.ReadMarker(storageDir)
			switch {
			case rerr == nil:
				cfg.StorageDir = storageDir
				cfg.StorageMarker = marker
			case errors.Is(rerr, storage.ErrMissing):
				if _, stErr := os.Stat(filepath.Join(storageDir, storage.MarkerFile)); errors.Is(stErr, os.ErrNotExist) {
					marker, ierr := storage.InitMarker(storageDir)
					if ierr != nil {
						return fmt.Errorf("manager: init storage marker: %w", ierr)
					}
					cfg.StorageDir = storageDir
					cfg.StorageMarker = marker
				} else {
					return fmt.Errorf("manager: read storage marker: %w", rerr)
				}
			default:
				return fmt.Errorf("manager: read storage marker: %w", rerr)
			}
		}
	}

	cfg.MinFreeBytes = minFreeBytes
	cfg.SegmentLenSec = segmentLenSec
	cfg.SlotBytes = slotBytes

	if err := m.store.UpdateSettings(cfg); err != nil {
		return err
	}

	m.mu.Lock()
	running := m.started && !m.stopped
	m.mu.Unlock()

	needRestart := cfg.StorageDir != prevDir || cfg.StorageMarker != prevMarker ||
		cfg.SegmentLenSec != prevSegLen || cfg.SlotBytes != prevSlot

	if running && needRestart {
		for _, r := range m.snapshotRunners() {
			m.stopRunner(r.cam.ID)
		}
	}

	var reconcileErr error
	m.reconcileMu.Lock()
	if running && (cfg.StorageDir != prevDir || cfg.StorageMarker != prevMarker) {
		// Mark storage unavailable before switching directory/marker so retentionLoop
		// cannot operate on an unreconciled folder.
		m.setStorageState(false, "switching storage directory")
	}

	m.storageMu.Lock()
	m.storageDir = cfg.StorageDir
	m.storageMarker = cfg.StorageMarker
	m.storageMu.Unlock()

	m.mu.Lock()
	running = m.started && !m.stopped
	m.segmentLen = time.Duration(segmentLenSec) * time.Second
	m.slotBytes = slotBytes
	m.mu.Unlock()

	if running && cfg.StorageDir != "" && cfg.StorageMarker != "" {
		if cerr := storage.CheckMarker(cfg.StorageDir, cfg.StorageMarker); cerr != nil {
			m.setStorageState(false, cerr.Error())
		} else if cfg.StorageDir != prevDir || cfg.StorageMarker != prevMarker || !m.storageAvailable() {
			if _, rerr := recovery.Reconcile(ctx, m.store, cfg.StorageDir, cfg.StorageMarker, m.Queue(), m.leases, m.log); rerr != nil {
				m.setStorageState(false, rerr.Error())
				if !errors.Is(rerr, storage.ErrMissing) {
					reconcileErr = fmt.Errorf("manager: reconcile updated storage: %w", rerr)
				}
			} else {
				m.setStorageState(true, "")
			}
		}
	}
	m.reconcileMu.Unlock()

	if running {
		if needRestart {
			cams, streamMap, lerr := m.store.ListCameras(false)
			if lerr != nil {
				return fmt.Errorf("manager: reload cameras after settings update: %w", lerr)
			}
			m.mu.Lock()
			if m.started && !m.stopped {
				for _, cam := range cams {
					if cam.Enabled && !cam.Removed {
						m.startRunnerLocked(cam, streamMap[cam.ID])
					}
				}
			}
			m.mu.Unlock()
		}
		m.setRunnersStoragePaused(!m.storageAvailable())

		if reconcileErr != nil {
			m.emitSystemStatus()
			return reconcileErr
		}
	}

	m.emitSystemStatus()
	return nil
}

// RemoveCamera stops the camera runner for id and either soft-removes it
// (keeping recordings) or deletes all of its recordings and events and
// hard-deletes the camera row.
func (m *Manager) RemoveCamera(ctx context.Context, id string, deleteRecordings bool) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	if !deleteRecordings {
		m.stopRunner(id)
		if err := m.store.MarkCameraRemoved(id); err != nil {
			return err
		}
		m.refreshSecrets()
		m.emitSystemStatus()
		return nil
	}

	preSegs, err := m.store.ListSegmentsByCamera(id)
	if err != nil {
		return fmt.Errorf("manager: list segments for camera %q: %w", id, err)
	}
	if len(preSegs) > 0 {
		if err := m.checkStorageForDelete(id); err != nil {
			return err
		}
	}

	m.stopRunner(id)

	segs, err := m.store.ListSegmentsByCamera(id)
	if err != nil {
		return fmt.Errorf("manager: list segments for camera %q: %w", id, err)
	}
	if len(segs) > 0 {
		if err := m.checkStorageForDelete(id); err != nil {
			return err
		}
	}

	q := m.Queue()
	for _, seg := range segs {
		if q != nil {
			q.RemovePending(seg.Path)
		}
		release, err := m.acquireDeleteLease(ctx, seg.Path)
		if err != nil {
			return fmt.Errorf("manager: begin delete %q: %w", seg.Path, err)
		}
		if err := os.Remove(seg.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			release()
			return fmt.Errorf("manager: remove segment file %q: %w", seg.Path, err)
		}
		if err := m.store.DeleteSegmentByPath(seg.Path); err != nil {
			release()
			return fmt.Errorf("manager: delete segment row %q: %w", seg.Path, err)
		}
		m.leases.ClearRecovery(seg.Path)
		release()
	}

	if _, err := m.store.DeleteEventsByCamera(id); err != nil {
		return err
	}
	if err := m.store.DeleteCamera(id); err != nil {
		return err
	}
	m.refreshSecrets()
	m.emitSystemStatus()
	return nil
}

func (m *Manager) checkStorageForDelete(id string) error {
	dir, marker := m.storageConfig()
	if dir == "" && marker == "" {
		cfg, err := m.store.GetSettings()
		if err != nil {
			return fmt.Errorf("manager: load settings for delete: %w", err)
		}
		dir, marker = cfg.StorageDir, cfg.StorageMarker
	}
	if err := storage.CheckMarker(dir, marker); err != nil {
		m.markStorageMissing(err)
		return fmt.Errorf("manager: cannot delete recordings for camera %q while storage is unavailable: %w", id, err)
	}
	return nil
}

func (m *Manager) acquireDeleteLease(ctx context.Context, path string) (func(), error) {
	for {
		release, err := m.leases.BeginDelete(ctx, path)
		if !errors.Is(err, finalise.ErrBusy) {
			return release, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(deleteRetryInterval):
		}
	}
}

func (m *Manager) setFloorReached(reached bool) {
	prev := m.floorReached.Swap(reached)
	if prev != reached {
		m.emitSystemStatus()
	}
}

func (m *Manager) storageAvailable() bool {
	m.storageMu.RLock()
	ok := m.storageOK
	m.storageMu.RUnlock()
	return ok
}

func (m *Manager) storageConfig() (dir, marker string) {
	m.storageMu.RLock()
	dir, marker = m.storageDir, m.storageMarker
	m.storageMu.RUnlock()
	return dir, marker
}

func (m *Manager) setStorageState(ok bool, errMsg string) {
	m.storageMu.Lock()
	changed := m.storageOK != ok || m.storageErr != errMsg
	m.storageOK = ok
	m.storageErr = errMsg
	m.storageMu.Unlock()
	if changed {
		m.emitSystemStatus()
	}
}

func (m *Manager) markStorageMissing(err error) {
	if err == nil {
		return
	}
	m.storageMu.Lock()
	wasOK := m.storageOK
	errMsg := err.Error()
	changed := wasOK || m.storageErr != errMsg
	m.storageOK = false
	m.storageErr = errMsg
	m.storageMu.Unlock()
	if changed {
		m.emitSystemStatus()
	}
	if wasOK {
		m.log.Warn("storage missing; pausing recording", "err", err)
		// Signal storageWatchLoop instead of calling SetStoragePaused synchronously
		// because markStorageMissing may be invoked inside Writer.BeforeCreate
		// while Machine.writeMu is held.
		select {
		case m.storageLostCh <- struct{}{}:
		default:
		}
	}
}

func (m *Manager) setRunnersStoragePaused(paused bool) {
	for _, r := range m.snapshotRunners() {
		if err := r.machine.SetStoragePaused(paused); err != nil {
			m.log.Warn("failed to update camera storage pause state", "camera", r.cam.ID, "paused", paused, "err", err)
		} else {
			r.emitStatus()
		}
	}
}

func (m *Manager) storageWatchLoop(ctx context.Context) {
	defer m.watchWg.Done()

	ticker := time.NewTicker(m.opts.StoragePollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.storageLostCh:
			if !m.storageAvailable() {
				m.setRunnersStoragePaused(true)
			}
		case <-ticker.C:
			resumed, err := m.pollStorageOnce(ctx)
			if err != nil {
				return
			}
			if resumed {
				m.setRunnersStoragePaused(false)
			}
		}
	}
}

func (m *Manager) pollStorageOnce(ctx context.Context) (resumed bool, ctxErr error) {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()

	dir, marker := m.storageConfig()
	if m.storageAvailable() {
		if err := storage.CheckMarker(dir, marker); err != nil {
			m.markStorageMissing(err)
		}
		return false, nil
	}
	if err := storage.CheckMarker(dir, marker); err != nil {
		m.setStorageState(false, err.Error())
		return false, nil
	}
	q := m.Queue()
	if _, err := recovery.Reconcile(ctx, m.store, dir, marker, q, m.leases, m.log); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		m.setStorageState(false, err.Error())
		m.log.Warn("storage returned but reconciliation failed; staying paused", "dir", dir, "err", err)
		return false, nil
	}
	m.setStorageState(true, "")
	m.log.Info("storage available; resumed recording", "dir", dir)
	return true, nil
}

func (m *Manager) retentionLoop(ctx context.Context) {
	defer m.watchWg.Done()

	retTicker := time.NewTicker(m.opts.RetentionInterval)
	floorTicker := time.NewTicker(m.opts.FloorCheckInterval)
	defer retTicker.Stop()
	defer floorTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-retTicker.C:
			if !m.storageAvailable() {
				continue
			}
			if err := m.ret.RunOnce(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, storage.ErrMissing) {
				m.log.Warn("retention: periodic run failed", "err", err)
			}
		case <-floorTicker.C:
			if !m.storageAvailable() {
				continue
			}
			err := m.ret.CheckFloor(ctx)
			switch {
			case err == nil:
				m.setFloorReached(false)
			case errors.Is(err, retention.ErrFloorReached):
				m.setFloorReached(true)
			default:
				if ctx.Err() == nil && !errors.Is(err, storage.ErrMissing) {
					m.log.Warn("retention: floor check failed", "err", err)
				}
			}
		}
	}
}

func (m *Manager) refreshSecrets() {
	_, streamMap, err := m.store.ListCameras(true)
	if err != nil {
		m.log.Warn("failed to refresh secret registry", "err", err)
		return
	}
	var secrets []string
	for _, streams := range streamMap {
		for _, st := range streams {
			if st.Password != "" {
				secrets = append(secrets, st.Password)
			}
		}
	}
	m.secrets.Set(secrets)
}

func (m *Manager) snapshotRunners() []*cameraRunner {
	m.mu.Lock()
	runners := make([]*cameraRunner, 0, len(m.runners))
	for _, r := range m.runners {
		runners = append(runners, r)
	}
	m.mu.Unlock()
	return runners
}

func (m *Manager) stopRunner(id string) {
	m.mu.Lock()
	r := m.runners[id]
	delete(m.runners, id)
	onStopped := m.onCameraStopped
	m.mu.Unlock()
	if r != nil {
		r.stop()
		if onStopped != nil {
			onStopped(id)
		}
	}
}

func (m *Manager) startRunnerLocked(cam store.Camera, streams []store.Stream) {
	if _, exists := m.runners[cam.ID]; exists {
		return
	}
	ctx, cancel := context.WithCancel(m.runCtx)
	r, ok := newCameraRunner(m, cam, streams, ctx, cancel)
	if !ok {
		return
	}
	m.runners[cam.ID] = r
	m.runnerWg.Add(1)
	go func() {
		defer m.runnerWg.Done()
		defer close(r.done)
		r.run(ctx)
	}()
}

type managerCameraController struct {
	m *Manager
}

func (c *managerCameraController) IsOpenSegment(path string) bool {
	for _, r := range c.m.snapshotRunners() {
		if r.machine.IsOpenSegment(path) {
			return true
		}
	}
	return false
}

func (c *managerCameraController) PauseAllContinuousFallback() (closedPaths []string, pausedCount int) {
	for _, r := range c.m.snapshotRunners() {
		closedPath, paused, err := r.machine.PauseFallbackAtFloor()
		if err != nil {
			c.m.log.Warn("failed to pause continuous fallback at floor", "camera", r.cam.ID, "err", err)
		}
		if paused {
			pausedCount++
		}
		if closedPath != "" {
			closedPaths = append(closedPaths, closedPath)
		}
	}
	return closedPaths, pausedCount
}

func (c *managerCameraController) ResumePausedFallback() {
	for _, r := range c.m.snapshotRunners() {
		r.machine.ResumeFallbackFromFloor()
	}
	c.m.setFloorReached(false)
}

func (c *managerCameraController) HasPausedFallback() bool {
	for _, r := range c.m.snapshotRunners() {
		if r.machine.IsFallbackPausedAtFloor() {
			return true
		}
	}
	return false
}

func (c *managerCameraController) AnyRecordingNormally() bool {
	for _, r := range c.m.snapshotRunners() {
		if r.machine.IsRecordingNormally() {
			return true
		}
	}
	return false
}
