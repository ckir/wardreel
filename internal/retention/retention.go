// Package retention implements WardReel's 6-step storage retention engine,
// periodic retention runs, and fast free-space floor supervision (spec
// sections 6.3, 6.4, 6.6, and 6.8).
package retention

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"sync"
	"time"

	"github.com/ckir/wardreel/internal/finalise"
	"github.com/ckir/wardreel/internal/logging"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/store"
)

// ErrFloorReached is returned by CheckFloor when disk space remains at or
// below the configured minimum free-space floor even after running retention.
var ErrFloorReached = errors.New("retention: free space remains at or below floor")

const (
	// DefaultResumeMargin is the free space above the floor required before
	// resuming continuous fallback recording (spec section 6.4).
	DefaultResumeMargin uint64 = 1 << 30 // 1 GiB

	// DefaultFallbackMaxAge is the maximum age for fallback segments when a
	// camera has no explicit FallbackMaxAgeSec configured (spec section 6.6).
	DefaultFallbackMaxAge = 24 * time.Hour

	// DefaultRetentionInterval is how often periodic retention runs.
	DefaultRetentionInterval = 60 * time.Second

	// DefaultFloorCheckInterval is how often the fast free-space floor check runs.
	DefaultFloorCheckInterval = 10 * time.Second
)

// CameraController provides the retention engine with live open-segment status
// and continuous-fallback pause/resume controls.
//
// Lock-ordering contract: callers holding Machine.writeMu (such as
// segment.Writer.BeforeCreate invoking Runner.CheckFloor) must ensure
// fallback && IsFallbackPausedAtFloor() aborts both before CheckFloor (enforced
// by recorder.NewMachine) and after CheckFloor (before inserting a DB row or
// creating a -fb.mp4 file when Step 5 paused fallback and Step 6 freed normal
// space), because PauseAllContinuousFallback may acquire Machine.writeMu when
// discarding an open fallback segment.
type CameraController interface {
	IsOpenSegment(path string) bool
	PauseAllContinuousFallback() (closedPaths []string, pausedCount int)
	ResumePausedFallback()
	HasPausedFallback() bool
	AnyRecordingNormally() bool
}

// Options configures a Runner.
type Options struct {
	Store              *store.Store
	Leases             *finalise.LeaseManager
	Queue              *finalise.Queue
	Cameras            CameraController
	CheckStorage       func() error
	FreeSpace          segment.FreeSpace
	ActiveTempBytes    func() uint64
	ResumeMargin       uint64
	RetentionInterval  time.Duration
	FloorCheckInterval time.Duration
	RemoveFile         func(path string) error
	Now                func() time.Time
	Log                *slog.Logger
}

// Runner executes periodic retention and fast free-space floor checks.
type Runner struct {
	store              *store.Store
	leases             *finalise.LeaseManager
	queue              *finalise.Queue
	cameras            CameraController
	checkStorage       func() error
	freeSpace          segment.FreeSpace
	activeTempBytes    func() uint64
	resumeMargin       uint64
	retentionInterval  time.Duration
	floorCheckInterval time.Duration
	removeFile         func(path string) error
	now                func() time.Time
	log                *slog.Logger

	runMu sync.Mutex
}

// NewRunner constructs a retention Runner from opts.
func NewRunner(opts Options) (*Runner, error) {
	if opts.Store == nil {
		return nil, errors.New("retention: store is required")
	}
	if opts.FreeSpace == nil {
		opts.FreeSpace = segment.DiskFree
	}
	activeTempBytes := opts.ActiveTempBytes
	if activeTempBytes == nil {
		if opts.Queue != nil {
			q := opts.Queue
			activeTempBytes = func() uint64 {
				p, ok := q.ActiveFinalisePath()
				if !ok || p == "" {
					return 0
				}
				st, err := os.Stat(p + segment.TmpSuffix)
				if err != nil || st.Size() <= 0 {
					return 0
				}
				return uint64(st.Size())
			}
		} else {
			activeTempBytes = func() uint64 { return 0 }
		}
	}
	if opts.ResumeMargin == 0 {
		opts.ResumeMargin = DefaultResumeMargin
	}
	if opts.RetentionInterval <= 0 {
		opts.RetentionInterval = DefaultRetentionInterval
	}
	if opts.FloorCheckInterval <= 0 {
		opts.FloorCheckInterval = DefaultFloorCheckInterval
	}
	if opts.RemoveFile == nil {
		opts.RemoveFile = os.Remove
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	opts.Log = opts.Log.With(logging.KeyComponent, "retention")

	return &Runner{
		store:              opts.Store,
		leases:             opts.Leases,
		queue:              opts.Queue,
		cameras:            opts.Cameras,
		checkStorage:       opts.CheckStorage,
		freeSpace:          opts.FreeSpace,
		activeTempBytes:    activeTempBytes,
		resumeMargin:       opts.ResumeMargin,
		retentionInterval:  opts.RetentionInterval,
		floorCheckInterval: opts.FloorCheckInterval,
		removeFile:         opts.RemoveFile,
		now:                opts.Now,
		log:                opts.Log,
	}, nil
}

// Run executes periodic retention and fast free-space floor checks until ctx
// is cancelled.
func (r *Runner) Run(ctx context.Context) {
	retTicker := time.NewTicker(r.retentionInterval)
	floorTicker := time.NewTicker(r.floorCheckInterval)
	defer retTicker.Stop()
	defer floorTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-retTicker.C:
			if err := r.RunOnce(ctx); err != nil && ctx.Err() == nil {
				r.log.Warn("retention: periodic run failed", "err", err)
			}
		case <-floorTicker.C:
			if err := r.CheckFloor(ctx); err != nil && !errors.Is(err, ErrFloorReached) && ctx.Err() == nil {
				r.log.Warn("retention: floor check failed", "err", err)
			}
		}
	}
}

const maxAgeDurationSec = math.MaxInt64 / int64(time.Second)

func ageDuration(sec int64) time.Duration {
	if sec <= 0 {
		return 0
	}
	if sec > maxAgeDurationSec {
		sec = maxAgeDurationSec
	}
	return time.Duration(sec) * time.Second
}

func (r *Runner) effectiveFree(storageDir string) (uint64, error) {
	free, err := r.freeSpace(storageDir)
	if err != nil {
		return 0, err
	}
	tmp := r.activeTempBytes()
	if free > math.MaxUint64-tmp {
		return math.MaxUint64, nil
	}
	return free + tmp, nil
}

// removeAndDeleteRow deletes the segment file from disk BEFORE deleting its
// SQLite row, so a file-in-use failure never leaves an orphan file on disk.
func (r *Runner) removeAndDeleteRow(path string) bool {
	if err := r.removeFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		r.log.Warn("retention: file in use or remove failed; skipping", "path", path, "err", err)
		return false
	}
	if err := r.store.DeleteSegmentByPath(path); err != nil {
		r.log.Error("retention: failed to delete segment row", "path", path, "err", err)
		return false
	}
	if r.leases != nil {
		r.leases.ClearRecovery(path)
	}
	return true
}

func (r *Runner) deleteSegment(ctx context.Context, seg store.Segment, forceFallback bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if r.cameras != nil && r.cameras.IsOpenSegment(seg.Path) {
		return false, nil
	}

	if !forceFallback {
		if seg.State == segment.Open {
			return false, nil
		}
		if r.queue != nil && r.queue.IsPending(seg.Path) {
			return false, nil
		}
		if r.leases != nil && (r.leases.IsOnRecoveryList(seg.Path) || r.leases.IsFinalising(seg.Path)) {
			return false, nil
		}
		if r.leases != nil {
			release, ok := r.leases.TryBeginDelete(seg.Path)
			if !ok {
				return false, nil
			}
			defer release()
		}
	} else {
		if r.leases != nil {
			release, err := r.leases.BeginDelete(ctx, seg.Path)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return false, err
				}
				return false, nil
			}
			defer release()
		}
		if r.queue != nil {
			r.queue.RemovePending(seg.Path)
		}
	}

	return r.removeAndDeleteRow(seg.Path), nil
}

func (r *Runner) deleteClosedFallbackPath(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.leases != nil {
		release, err := r.leases.BeginDelete(ctx, path)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			r.log.Warn("retention: failed to acquire delete lease for closed fallback", "path", path, "err", err)
			return nil
		}
		defer release()
	}
	if r.queue != nil {
		r.queue.RemovePending(path)
	}
	r.removeAndDeleteRow(path)
	return nil
}

// RunOnce runs a full retention pass (steps 1–6, resume margin check, event
// pruning, removed camera purging, and finalise retries).
func (r *Runner) RunOnce(ctx context.Context) error {
	r.runMu.Lock()
	defer r.runMu.Unlock()
	return r.runOnceLocked(ctx)
}

func (r *Runner) runOnceLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.checkStorage != nil {
		if err := r.checkStorage(); err != nil {
			return err
		}
	}

	settings, err := r.store.GetSettings()
	if err != nil {
		return err
	}
	cams, _, err := r.store.ListCameras(true)
	if err != nil {
		return err
	}

	now := r.now().UTC()

	// Step 1: Fallback age and 25% size cap per camera.
	for _, cam := range cams {
		fbAge := DefaultFallbackMaxAge
		if cam.FallbackMaxAgeSec > 0 {
			fbAge = ageDuration(cam.FallbackMaxAgeSec)
		}
		cutoff := now.Add(-fbAge)
		fbSegs, err := r.store.ListOldestSegments(cam.ID, true)
		if err != nil {
			return err
		}
		var totalFB int64
		for _, s := range fbSegs {
			totalFB += s.Bytes
		}
		hasSizeCap := cam.RetentionMaxBytes > 0
		fbCap := cam.RetentionMaxBytes / 4

		for _, s := range fbSegs {
			if !s.Start.Before(cutoff) && (!hasSizeCap || totalFB <= fbCap) {
				break
			}
			deleted, err := r.deleteSegment(ctx, s, false)
			if err != nil {
				return err
			}
			if deleted {
				totalFB -= s.Bytes
			}
		}
	}

	// Step 2: Max age per camera.
	for _, cam := range cams {
		if cam.RetentionMaxAgeSec <= 0 {
			continue
		}
		cutoff := now.Add(-ageDuration(cam.RetentionMaxAgeSec))
		segs, err := r.store.ListOldestSegments(cam.ID, false)
		if err != nil {
			return err
		}
		for _, s := range segs {
			if !s.Start.Before(cutoff) {
				break
			}
			if _, err := r.deleteSegment(ctx, s, false); err != nil {
				return err
			}
		}
	}

	// Step 3: Max total size per camera.
	for _, cam := range cams {
		if cam.RetentionMaxBytes <= 0 {
			continue
		}
		total, err := r.store.TotalSegmentBytes(cam.ID, false)
		if err != nil {
			return err
		}
		if total <= cam.RetentionMaxBytes {
			continue
		}
		segs, err := r.store.ListOldestSegments(cam.ID, false)
		if err != nil {
			return err
		}
		for _, s := range segs {
			if total <= cam.RetentionMaxBytes {
				break
			}
			deleted, err := r.deleteSegment(ctx, s, false)
			if err != nil {
				return err
			}
			if deleted {
				total -= s.Bytes
			}
		}
	}

	// Steps 4–6 & resume margin check when a free-space floor is configured.
	if settings.MinFreeBytes > 0 {
		floor := uint64(settings.MinFreeBytes)
		if err := r.enforceFloorLocked(ctx, settings.StorageDir, floor); err != nil {
			return err
		}
		if r.cameras != nil && r.cameras.HasPausedFallback() {
			eff, err := r.effectiveFree(settings.StorageDir)
			if err == nil && eff >= floor && eff-floor >= r.resumeMargin {
				r.log.Info("retention: resuming paused continuous fallback", "effective_free", eff, "floor", floor, "resume_margin", r.resumeMargin)
				r.cameras.ResumePausedFallback()
			}
		}
	} else if r.cameras != nil && r.cameras.HasPausedFallback() {
		r.log.Info("retention: resuming paused continuous fallback (no floor configured)")
		r.cameras.ResumePausedFallback()
	}

	// Event pruning per camera.
	for _, cam := range cams {
		if cam.RetentionMaxAgeSec <= 0 {
			continue
		}
		cutoff := now.Add(-ageDuration(cam.RetentionMaxAgeSec))
		if _, err := r.store.DeleteEventsBefore(cam.ID, cutoff); err != nil {
			return err
		}
	}

	// Purge soft-removed cameras that have no remaining segments.
	if _, err := r.store.PurgeRemovedCameras(); err != nil {
		return err
	}

	// Trigger due unfinalised segment retries after retention cleanup.
	if r.queue != nil {
		r.queue.TriggerRetries(now)
	}

	return nil
}

func (r *Runner) atFloor(storageDir string, floor uint64) (bool, uint64, error) {
	eff, err := r.effectiveFree(storageDir)
	if err != nil {
		return false, 0, err
	}
	return eff <= floor, eff, nil
}

func (r *Runner) runStep4Locked(ctx context.Context, storageDir string, floor uint64) error {
	at, _, err := r.atFloor(storageDir, floor)
	if err != nil || !at {
		return err
	}
	fbSegs, err := r.store.ListOldestSegments("", true)
	if err != nil {
		return err
	}
	for _, s := range fbSegs {
		deleted, err := r.deleteSegment(ctx, s, true)
		if err != nil {
			return err
		}
		if deleted {
			at, _, err := r.atFloor(storageDir, floor)
			if err != nil || !at {
				return err
			}
		}
	}
	return nil
}

func (r *Runner) enforceFloorLocked(ctx context.Context, storageDir string, floor uint64) error {
	// Step 4: Delete oldest fallback segments across all cameras.
	if err := r.runStep4Locked(ctx, storageDir, floor); err != nil {
		return err
	}

	// Step 5: Pause all continuous fallback cameras and delete newly closed
	// fallback segments without finalising, then drain any remaining fallback.
	at, _, err := r.atFloor(storageDir, floor)
	if err != nil || !at {
		return err
	}
	if r.cameras != nil {
		closedPaths, pausedCount := r.cameras.PauseAllContinuousFallback()
		r.log.Warn("retention: paused continuous fallback at storage floor", "paused_cameras", pausedCount, "closed_open_segments", len(closedPaths))
		for _, p := range closedPaths {
			if p == "" {
				continue
			}
			if err := r.deleteClosedFallbackPath(ctx, p); err != nil {
				return err
			}
		}
		if err := r.runStep4Locked(ctx, storageDir, floor); err != nil {
			return err
		}
	}

	// Step 6: Delete oldest normal segments across all cameras only until just
	// above floor, and only if any camera is recording normally.
	at, _, err = r.atFloor(storageDir, floor)
	if err != nil || !at {
		return err
	}
	if r.cameras != nil && !r.cameras.AnyRecordingNormally() {
		return nil
	}
	allSegs, err := r.store.ListOldestSegments("", false)
	if err != nil {
		return err
	}
	for _, s := range allSegs {
		if s.Fallback {
			continue
		}
		deleted, err := r.deleteSegment(ctx, s, false)
		if err != nil {
			return err
		}
		if deleted {
			at, _, err := r.atFloor(storageDir, floor)
			if err != nil || !at {
				return err
			}
		}
	}
	return nil
}

// CheckFloor performs a fast free-space floor check (used every 10s and before
// creating a new segment). If effective free space is at or below the floor, it
// runs full retention and returns ErrFloorReached if space remains at/below
// floor. If paused fallback cameras can safely resume (free >= floor + margin,
// or when MinFreeBytes <= 0), it resumes them.
//
// Callers holding Machine.writeMu (such as segment.Writer.BeforeCreate) must
// ensure fallback && IsFallbackPausedAtFloor() aborts both before CheckFloor
// (enforced by recorder.NewMachine) and after CheckFloor (before inserting a DB
// row or creating a -fb.mp4 file when Step 5 paused fallback and Step 6 freed
// normal space).
func (r *Runner) CheckFloor(ctx context.Context) error {
	r.runMu.Lock()
	defer r.runMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if r.checkStorage != nil {
		if err := r.checkStorage(); err != nil {
			return err
		}
	}

	settings, err := r.store.GetSettings()
	if err != nil {
		return err
	}
	if settings.MinFreeBytes <= 0 {
		if r.cameras != nil && r.cameras.HasPausedFallback() {
			r.log.Info("retention: resuming paused continuous fallback (no floor configured)")
			r.cameras.ResumePausedFallback()
		}
		return nil
	}

	floor := uint64(settings.MinFreeBytes)
	eff, err := r.effectiveFree(settings.StorageDir)
	if err != nil {
		return err
	}

	if eff <= floor {
		if err := r.runOnceLocked(ctx); err != nil {
			return err
		}
		eff, err = r.effectiveFree(settings.StorageDir)
		if err != nil {
			return err
		}
		if eff <= floor {
			return ErrFloorReached
		}
	} else if r.cameras != nil && r.cameras.HasPausedFallback() && eff-floor >= r.resumeMargin {
		r.log.Info("retention: resuming paused continuous fallback", "effective_free", eff, "floor", floor, "resume_margin", r.resumeMargin)
		r.cameras.ResumePausedFallback()
	}

	return nil
}
