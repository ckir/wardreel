// Package manager coordinates multi-camera recording, shared finalisation,
// start-up/storage-return reconciliation, and missing-storage supervision.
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
	"github.com/ckir/wardreel/internal/ingest"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/recovery"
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
	stableAfter                = 10 * time.Second
)

// Options configures a Manager.
type Options struct {
	Store               *store.Store
	Log                 *slog.Logger
	StoragePollInterval time.Duration
	ShutdownLimit       time.Duration
	RetryMin            time.Duration
	RetryMax            time.Duration
	FreeSpace           segment.FreeSpace
}

// SystemStatus reports the manager's storage availability and segment health
// counters.
type SystemStatus struct {
	StorageAvailable   bool
	StorageError       string
	UnfinalisedCount   int
	DamagedCount       int
	KeyframeMismatches int64
}

// Manager supervises multiple cameras, shared finalisation, and storage marker
// availability.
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

	opMu sync.Mutex // serializes Start, Stop, EditCamera, and RemoveCamera

	mu         sync.Mutex
	started    bool
	stopped    bool
	runCtx     context.Context
	cancel     context.CancelFunc
	segmentLen time.Duration
	slotBytes  int64
	queue      *finalise.Queue
	runners    map[string]*cameraRunner

	watchWg  sync.WaitGroup
	runnerWg sync.WaitGroup
}

// New creates a Manager with the provided options.
func New(opts Options) (*Manager, error) {
	if opts.Store == nil {
		return nil, errors.New("manager: store is required")
	}
	if opts.StoragePollInterval <= 0 {
		opts.StoragePollInterval = defaultStoragePollInterval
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
		opts:    opts,
		store:   opts.Store,
		log:     log,
		secrets: secrets,
		leases:  finalise.NewLeaseManager(),
		runners: make(map[string]*cameraRunner),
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

// Start loads settings and cameras, starts the shared finalisation queue,
// reconciles storage if available (or starts paused if missing), launches the
// storage watch loop, and starts all enabled cameras.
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
	queueLimit := max(2, 2*enabledCount)

	m.storageMu.Lock()
	m.storageDir = cfg.StorageDir
	m.storageMarker = cfg.StorageMarker
	m.storageMu.Unlock()

	q := finalise.New(finalise.Options{
		Store:     m.store,
		Leases:    m.leases,
		Limit:     queueLimit,
		FreeSpace: m.opts.FreeSpace,
		Log:       m.log,
		CheckStorage: func() error {
			dir, marker := m.storageConfig()
			err := storage.CheckMarker(dir, marker)
			if err != nil {
				m.markStorageMissing(err)
			}
			return err
		},
	})

	if err := storage.CheckMarker(cfg.StorageDir, cfg.StorageMarker); err != nil {
		m.setStorageState(false, err.Error())
		m.log.Warn("storage missing at start-up; recording paused", "dir", cfg.StorageDir, "err", err)
	} else {
		if _, rerr := recovery.Reconcile(ctx, m.store, cfg.StorageDir, cfg.StorageMarker, q, m.leases, m.log); rerr != nil {
			if errors.Is(rerr, storage.ErrMissing) {
				m.setStorageState(false, rerr.Error())
				m.log.Warn("storage disappeared during start-up reconciliation; recording paused", "dir", cfg.StorageDir, "err", rerr)
			} else {
				q.Stop(m.opts.ShutdownLimit)
				return fmt.Errorf("manager: start-up reconcile: %w", rerr)
			}
		} else {
			m.setStorageState(true, "")
		}
	}

	runCtx, cancel := context.WithCancel(ctx)

	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		cancel()
		q.Stop(m.opts.ShutdownLimit)
		return errors.New("manager: already started")
	}
	m.started = true
	m.runCtx = runCtx
	m.cancel = cancel
	m.segmentLen = segLen
	m.slotBytes = cfg.SlotBytes
	m.queue = q

	for _, cam := range cams {
		if !cam.Enabled || cam.Removed {
			continue
		}
		main, ok := findMainStream(streamMap[cam.ID])
		if !ok {
			continue
		}
		m.startRunnerLocked(cam, main)
	}
	m.mu.Unlock()

	m.watchWg.Add(1)
	go m.storageWatchLoop(runCtx)

	return nil
}

// Stop stops the storage watch loop, all camera runners (closing open
// segments), and drains the shared finalisation queue. It is idempotent.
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
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.watchWg.Wait()
	for _, r := range runners {
		r.stop()
	}
	m.runnerWg.Wait()
	if q != nil {
		q.Stop(m.opts.ShutdownLimit)
	}
}

// Status returns the current storage availability, segment counts, and
// keyframe mismatch counter.
func (m *Manager) Status() (SystemStatus, error) {
	m.storageMu.RLock()
	ok := m.storageOK
	serr := m.storageErr
	m.storageMu.RUnlock()

	unfin, dmg, err := m.store.SegmentCounts()
	if err != nil {
		return SystemStatus{}, fmt.Errorf("manager: segment counts: %w", err)
	}

	var mismatches int64
	if q := m.Queue(); q != nil {
		mismatches = q.KeyframeMismatches()
	}

	return SystemStatus{
		StorageAvailable:   ok,
		StorageError:       serr,
		UnfinalisedCount:   unfin,
		DamagedCount:       dmg,
		KeyframeMismatches: mismatches,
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
	main, ok := findMainStream(updatedStreams)
	if !ok {
		return nil
	}
	m.startRunnerLocked(updatedCam, main)
	return nil
}

// RemoveCamera stops the camera runner for id and either soft-removes it
// (keeping recordings) or deletes all of its recordings and hard-deletes the
// camera row.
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
		release, err := m.leases.BeginDelete(ctx, seg.Path)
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

	if err := m.store.DeleteCamera(id); err != nil {
		return err
	}
	m.refreshSecrets()
	return nil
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
			m.log.Info("storage available; resumed recording", "dir", dir)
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

func (m *Manager) stopRunner(id string) {
	m.mu.Lock()
	r := m.runners[id]
	delete(m.runners, id)
	m.mu.Unlock()
	if r != nil {
		r.stop()
	}
}

func (m *Manager) startRunnerLocked(cam store.Camera, main store.Stream) {
	if _, exists := m.runners[cam.ID]; exists {
		return
	}
	ctx, cancel := context.WithCancel(m.runCtx)
	r := &cameraRunner{
		mgr:        m,
		cam:        cam,
		main:       main,
		segmentLen: m.segmentLen,
		slotBytes:  m.slotBytes,
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	m.runners[cam.ID] = r
	m.runnerWg.Add(1)
	go func() {
		defer m.runnerWg.Done()
		defer close(r.done)
		r.run(ctx)
	}()
}

func findMainStream(streams []store.Stream) (store.Stream, bool) {
	for _, st := range streams {
		if st.Role == "main" {
			return st, true
		}
	}
	return store.Stream{}, false
}

type cameraRunner struct {
	mgr        *Manager
	cam        store.Camera
	main       store.Stream
	segmentLen time.Duration
	slotBytes  int64
	cancel     context.CancelFunc
	done       chan struct{}
}

func (r *cameraRunner) stop() {
	r.cancel()
	<-r.done
}

type session struct {
	*ringbuf.Buffer
	first   atomic.Int64
	last    atomic.Int64
	onFirst func()
}

func (s *session) Push(u media.Unit) {
	at := int64(u.Arrival) + 1
	if s.first.CompareAndSwap(0, at) && s.onFirst != nil {
		s.onFirst()
	}
	s.last.Store(at)
	s.Buffer.Push(u)
}

func (s *session) streamed() time.Duration {
	first := s.first.Load()
	if first == 0 {
		return 0
	}
	return time.Duration(s.last.Load() - first)
}

func nextDelay(cur, lo, hi, streamed time.Duration) (wait, next time.Duration) {
	if streamed >= stableAfter {
		cur = lo
	}
	return cur, min(cur*2, hi)
}

func wallClock(now func() time.Time, clock func() time.Duration) func(time.Duration) time.Time {
	return func(a time.Duration) time.Time { return now().Add(a - clock()) }
}

func (r *cameraRunner) run(ctx context.Context) {
	m := r.mgr
	log := m.log.With("camera", r.cam.ID)
	storageDir, storageMarker := m.storageConfig()

	bufferSpan := defaultBufferSpan
	if r.cam.BufferSpanSec > 0 {
		bufferSpan = time.Duration(r.cam.BufferSpanSec) * time.Second
	}
	bufferBytes := defaultBufferBytes
	if r.cam.BufferBytes > 0 {
		bufferBytes = int(r.cam.BufferBytes)
	}

	start := time.Now()
	clock := func() time.Duration { return time.Since(start) }
	buf := ringbuf.New(bufferSpan, bufferBytes)
	gops, cancelSub := buf.Subscribe(16)

	w := &segment.Writer{
		Dir:    storageDir,
		Camera: r.cam.ID,
		MaxLen: r.segmentLen,
		Slot:   r.slotBytes,
		Wall:   wallClock(time.Now, clock),
		BeforeCreate: func(path string, segStart time.Time, fallback bool) error {
			if err := storage.CheckMarker(storageDir, storageMarker); err != nil {
				m.markStorageMissing(err)
				return err
			}
			_, err := m.store.InsertSegment(store.Segment{
				CameraID: r.cam.ID,
				Path:     path,
				Start:    segStart,
				State:    segment.Open,
				Fallback: fallback,
			})
			if err != nil {
				return fmt.Errorf("manager: insert open segment %q: %w", path, err)
			}
			return nil
		},
		OnCreateAborted: func(path string) {
			if err := m.store.DeleteSegmentByPath(path); err != nil {
				log.Error("failed to delete aborted segment row", "path", path, "err", err)
			}
		},
		OnClose: func(info segment.Info) {
			if err := m.store.UpdateSegment(info.Path, info.State, info.Duration, !info.Damaged, info.Bytes, false); err != nil && !errors.Is(err, store.ErrNotFound) {
				log.Error("failed to update closed segment row", "path", info.Path, "err", err)
			}
			if !info.Damaged && info.Record != nil {
				if q := m.Queue(); q != nil {
					q.AddFresh(info)
				}
			}
		},
	}

	write := func(g ringbuf.GOP) {
		if !m.storageAvailable() {
			if err := w.Close(); err != nil {
				log.Error("segment close failed while pausing for missing storage", "err", err)
			}
			return
		}
		if err := w.WriteGOPWithAudio(g.Params, g.AudioParams, g.Units, g.Audio, g.NextDTS, g.HasNext); err != nil {
			if !m.storageAvailable() {
				if cerr := w.Close(); cerr != nil {
					log.Error("segment close failed after storage loss", "err", cerr)
				}
				return
			}
			log.Error("segment write failed; closing the file", "err", err)
			if cerr := w.Close(); cerr != nil {
				log.Error("segment close failed", "err", cerr)
			}
		}
	}

	rotate := make(chan chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case g, ok := <-gops:
				if !ok {
					if err := w.Close(); err != nil {
						log.Error("segment close failed on shutdown", "err", err)
					}
					return
				}
				write(g)
			case ack := <-rotate:
			drain:
				for {
					select {
					case g, ok := <-gops:
						if !ok {
							break drain
						}
						write(g)
					default:
						break drain
					}
				}
				if err := w.Close(); err != nil {
					log.Error("segment close failed on stream rotation", "err", err)
				}
				close(ack)
			}
		}
	}()

	dialURL := store.BuildRTSPURL(r.main.RTSPURL, r.main.Username, r.main.Password)
	useUDP := r.main.Transport == "udp"
	delay := m.opts.RetryMin

	for ctx.Err() == nil {
		s := &session{Buffer: buf, onFirst: func() { log.Info("receiving video") }}
		drops, lastDrop := 0, ""
		err := ingest.RunOnce(ctx, ingest.Config{
			URL:            dialURL,
			UDP:            useUDP,
			Clock:          clock,
			OnDrop:         func(reason string) { drops++; lastDrop = reason },
			OnAudioSkipped: func(reason string) { log.Info(reason) },
		}, s)

		buf.Flush()
		ack := make(chan struct{})
		rotate <- ack
		<-ack

		if drops > 0 {
			log.Warn("pictures were discarded on this connection", "count", drops, "last_reason", lastDrop)
		}
		if ctx.Err() != nil {
			break
		}
		var wait time.Duration
		wait, delay = nextDelay(delay, m.opts.RetryMin, m.opts.RetryMax, s.streamed())
		if s.first.Load() == 0 {
			log.Warn("no video received; trying again", "err", err, "retry_in", wait)
		} else {
			log.Warn("stream ended; reconnecting", "err", err, "retry_in", wait)
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}

	cancelSub()
	<-writerDone
	if st := buf.Stats(); st.Dropped > 0 || st.Aborted > 0 {
		log.Warn("video was lost in the buffer", "groups_writer_missed", st.Dropped, "groups_over_byte_cap", st.Aborted)
	}
}
