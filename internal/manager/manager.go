// Package manager coordinates multi-camera recording, shared finalisation,
// start-up/storage-return reconciliation, missing-storage supervision,
// motion-triggered recording, snapshots, and retention.
package manager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/framesource"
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
	deleteRetryInterval        = 25 * time.Millisecond
	stableAfter                = 10 * time.Second
)

// Options configures a Manager.
type Options struct {
	Store               *store.Store
	Log                 *slog.Logger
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
	LastError           string
	RecordingState      recorder.State
	FallbackStartedAt   time.Time
	FallbackBytes       int64
	MotionState         string
	MotionReason        string
	Warnings            []string
	Reconnects          int64
	MotionFramesDropped uint64
	FFmpegRestarts      int64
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

	opMu sync.Mutex // serializes Start, Stop, EditCamera, and RemoveCamera

	mu          sync.Mutex
	started     bool
	stopped     bool
	runCtx      context.Context
	cancel      context.CancelFunc
	segmentLen  time.Duration
	slotBytes   int64
	queue       *finalise.Queue
	childGuard  *framesource.ChildGuard
	snapshotter *framesource.Snapshotter
	ret         *retention.Runner
	ffmpegAvail bool
	ffmpegInfo  framesource.FFmpegInfo
	ffmpegErr   string
	probeErr    error
	runners     map[string]*cameraRunner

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
	secrets := &store.SecretRegistry{}
	log := slog.New(store.NewRedactHandler(baseLog.Handler(), secrets))

	m := &Manager{
		opts:          opts,
		store:         opts.Store,
		log:           log,
		secrets:       secrets,
		leases:        finalise.NewLeaseManager(),
		storageLostCh: make(chan struct{}, 1),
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

// EditCamera persists updated camera configuration and streams, refreshes the
// secret registry, stops any running worker for cam.ID, and restarts it if the
// camera is enabled, not removed, and has a main stream.
func (m *Manager) EditCamera(_ context.Context, cam store.Camera, streams []store.Stream) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	if err := m.store.UpdateCamera(cam, streams); err != nil {
		return err
	}
	m.refreshSecrets()

	m.stopRunner(cam.ID)

	updatedCam, updatedStreams, err := m.store.GetCamera(cam.ID)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started || m.stopped {
		return nil
	}
	if !updatedCam.Enabled || updatedCam.Removed {
		return nil
	}
	m.startRunnerLocked(updatedCam, updatedStreams)
	return nil
}

// RemoveCamera stops the camera runner for id and either soft-removes it
// (keeping recordings) or deletes all of its recordings and events and
// hard-deletes the camera row.
func (m *Manager) RemoveCamera(ctx context.Context, id string, deleteRecordings bool) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.stopRunner(id)

	if !deleteRecordings {
		if err := m.store.MarkCameraRemoved(id); err != nil {
			return err
		}
		m.refreshSecrets()
		return nil
	}

	segs, err := m.store.ListSegmentsByCamera(id)
	if err != nil {
		return fmt.Errorf("manager: list segments for camera %q: %w", id, err)
	}

	if len(segs) > 0 {
		dir, marker := m.storageConfig()
		if dir == "" && marker == "" {
			cfg, serr := m.store.GetSettings()
			if serr != nil {
				return fmt.Errorf("manager: load settings for delete: %w", serr)
			}
			dir, marker = cfg.StorageDir, cfg.StorageMarker
		}
		if err := storage.CheckMarker(dir, marker); err != nil {
			m.markStorageMissing(err)
			return fmt.Errorf("manager: cannot delete recordings for camera %q while storage is unavailable: %w", id, err)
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
	m.floorReached.Store(reached)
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
	m.storageOK = ok
	m.storageErr = errMsg
	m.storageMu.Unlock()
}

func (m *Manager) markStorageMissing(err error) {
	if err == nil {
		return
	}
	m.storageMu.Lock()
	wasOK := m.storageOK
	m.storageOK = false
	m.storageErr = err.Error()
	m.storageMu.Unlock()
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
			dir, marker := m.storageConfig()
			if m.storageAvailable() {
				if err := storage.CheckMarker(dir, marker); err != nil {
					m.markStorageMissing(err)
				}
				continue
			}
			if err := storage.CheckMarker(dir, marker); err != nil {
				m.setStorageState(false, err.Error())
				continue
			}
			q := m.Queue()
			if _, err := recovery.Reconcile(ctx, m.store, dir, marker, q, m.leases, m.log); err != nil {
				if ctx.Err() != nil {
					return
				}
				m.setStorageState(false, err.Error())
				m.log.Warn("storage returned but reconciliation failed; staying paused", "dir", dir, "err", err)
				continue
			}
			m.setStorageState(true, "")
			m.setRunnersStoragePaused(false)
			m.log.Info("storage available; resumed recording", "dir", dir)
		}
	}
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
	m.mu.Unlock()
	if r != nil {
		r.stop()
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
