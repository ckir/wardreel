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

	"github.com/ckir/wardreel/internal/framesource"
	"github.com/ckir/wardreel/internal/ingest"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/motion"
	"github.com/ckir/wardreel/internal/recorder"
	"github.com/ckir/wardreel/internal/retention"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/ckir/wardreel/internal/segment"
	"github.com/ckir/wardreel/internal/storage"
	"github.com/ckir/wardreel/internal/store"
)

const (
	defaultPreTrigger  = 5 * time.Second
	defaultPostTrigger = 10 * time.Second
	defaultStartDelay  = 500 * time.Millisecond
	bitrateWindow      = 5 * time.Second
)

type bitrateSample struct {
	arrival time.Duration
	bytes   int
}

type cameraRunner struct {
	mgr         *Manager
	cam         store.Camera
	main        store.Stream
	sub         store.Stream
	hasSub      bool
	segmentLen  time.Duration
	slotBytes   int64
	bufferSpan  time.Duration
	bufferBytes int
	preTrigger  time.Duration
	postTrigger time.Duration
	startDelay  time.Duration

	start   time.Time
	clock   func() time.Duration
	mainBuf *ringbuf.Buffer
	subBuf  *ringbuf.Buffer
	machine *recorder.Machine

	cancel context.CancelFunc
	done   chan struct{}

	connected      atomic.Bool
	subConnected   atomic.Bool
	motionActive   atomic.Bool
	effectiveAvail atomic.Bool
	spanInvalid    atomic.Bool
	reconnects     atomic.Int64

	srcMu sync.Mutex
	src   framesource.Source

	motionMu     sync.Mutex
	det          *motion.Detector
	openEventIDs map[string]int64
	motionEpoch  uint64

	availUpdateMu sync.Mutex
	availMu       sync.Mutex
	ffmpegAvail   bool
	ffmpegReason  string
	subAvail      bool
	subReason     string
	lastAvail     bool
	lastReason    string

	metaMu             sync.Mutex
	codec              string
	width              int
	height             int
	audioCodec         string
	hasBFrames         bool
	lastErr            string
	subErr             string
	audioWarning       string
	bitrateSamples     []bitrateSample
	bitrateWindowStart time.Duration
	hasBitrateStart    bool
}

type pendingEventStop struct {
	id        int64
	zone      string
	end       time.Time
	peakScore float64
}

func findStream(streams []store.Stream, role string) (store.Stream, bool) {
	for _, st := range streams {
		if st.Role == role {
			return st, true
		}
	}
	return store.Stream{}, false
}

func newCameraRunner(m *Manager, cam store.Camera, streams []store.Stream, ctx context.Context, cancel context.CancelFunc) (*cameraRunner, bool) {
	mainStream, ok := findStream(streams, "main")
	if !ok {
		cancel()
		return nil, false
	}
	subStream, hasSub := findStream(streams, "sub")

	bufferSpan := defaultBufferSpan
	if cam.BufferSpanSec > 0 {
		bufferSpan = time.Duration(cam.BufferSpanSec) * time.Second
	}
	bufferBytes := defaultBufferBytes
	if cam.BufferBytes > 0 {
		bufferBytes = int(cam.BufferBytes)
	}
	preTrigger := defaultPreTrigger
	if cam.PreTriggerSec > 0 {
		preTrigger = time.Duration(cam.PreTriggerSec) * time.Second
	}
	postTrigger := defaultPostTrigger
	if cam.PostTriggerSec > 0 {
		postTrigger = time.Duration(cam.PostTriggerSec) * time.Second
	}
	startDelay := defaultStartDelay
	if cam.MotionStartDelayMs > 0 {
		startDelay = time.Duration(cam.MotionStartDelayMs) * time.Millisecond
	}

	start := time.Now()
	clock := func() time.Duration { return time.Since(start) }
	mainBuf := ringbuf.New(bufferSpan, bufferBytes)
	var subBuf *ringbuf.Buffer
	if hasSub && cam.MotionMode != "disabled" {
		subBuf = ringbuf.New(bufferSpan, bufferBytes)
	}

	log := m.log.With("camera", cam.ID)
	r := &cameraRunner{
		mgr:          m,
		cam:          cam,
		main:         mainStream,
		sub:          subStream,
		hasSub:       hasSub,
		segmentLen:   m.segmentLen,
		slotBytes:    m.slotBytes,
		bufferSpan:   bufferSpan,
		bufferBytes:  bufferBytes,
		preTrigger:   preTrigger,
		postTrigger:  postTrigger,
		startDelay:   startDelay,
		start:        start,
		clock:        clock,
		mainBuf:      mainBuf,
		subBuf:       subBuf,
		cancel:       cancel,
		done:         make(chan struct{}),
		openEventIDs: make(map[string]int64),
		ffmpegAvail:  true,
		subAvail:     true,
		lastAvail:    true,
	}
	r.effectiveAvail.Store(cam.MotionMode != "disabled")

	w := r.newSegmentWriter(ctx, log)
	machine, err := recorder.NewMachine(recorder.Config{
		Mode:         cam.RecordMode,
		FallbackMode: cam.FallbackMode,
		PreTrigger:   preTrigger,
		PostTrigger:  postTrigger,
		LagBound:     framesource.DefaultLagBound,
		Writer:       w,
		OnFloorDiscard: func(path string) {
			err := os.Remove(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Warn("failed to remove floor-discarded fallback file", "path", path, "err", err)
				return
			}
			if err := m.store.DeleteSegmentByPath(path); err != nil {
				log.Error("failed to delete floor-discarded segment row", "path", path, "err", err)
			}
		},
	})
	if err != nil {
		log.Error("failed to initialize camera recording state machine", "err", err)
		cancel()
		return nil, false
	}
	r.machine = machine

	if !m.storageAvailable() {
		if err := machine.SetStoragePaused(true); err != nil {
			log.Warn("failed to set initial storage pause state", "err", err)
		}
	}
	if cam.MotionMode == "disabled" && cam.RecordMode == recorder.ModeMotion {
		_ = machine.SetMotionAvailable(false, "motion detection disabled")
	}

	return r, true
}

func (r *cameraRunner) newSegmentWriter(ctx context.Context, log *slog.Logger) *segment.Writer {
	m := r.mgr
	initialDir, _ := m.storageConfig()
	return &segment.Writer{
		Dir:    initialDir,
		Camera: r.cam.ID,
		MaxLen: r.segmentLen,
		Slot:   r.slotBytes,
		Wall:   wallClock(time.Now, r.clock),
		BeforeCreate: func(path string, segStart time.Time, fallback bool) error {
			storageDir, storageMarker := m.storageConfig()
			if err := storage.CheckMarker(storageDir, storageMarker); err != nil {
				m.markStorageMissing(err)
				return err
			}
			if m.ret != nil {
				ferr := m.ret.CheckFloor(ctx)
				if errors.Is(ferr, retention.ErrFloorReached) {
					m.setFloorReached(true)
					return ferr
				}
				if ferr != nil {
					return ferr
				}
				m.setFloorReached(false)
				if fallback && r.machine != nil && r.machine.IsFallbackPausedAtFloor() {
					return recorder.ErrFallbackPausedAtFloor
				}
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
}

func (r *cameraRunner) stop() {
	r.cancel()
	<-r.done
}

func (r *cameraRunner) emitStatus() {
	if r.mgr == nil {
		return
	}
	cs := r.status()
	r.mgr.emitStatusEvent(StatusEvent{
		Type:      "camera_status",
		CameraID:  r.cam.ID,
		Status:    &cs,
		Timestamp: time.Now().UTC(),
	})
}

func (r *cameraRunner) setParamsMeta(p media.Params) {
	codec := p.Codec.String()
	w, h, ok := parseSPSDimensions(p)

	r.metaMu.Lock()
	changed := false
	if codec != "" && codec != "unknown" && r.codec != codec {
		r.codec = codec
		changed = true
	}
	if ok && (r.width != w || r.height != h) {
		r.width = w
		r.height = h
		changed = true
	}
	r.metaMu.Unlock()

	if changed {
		r.emitStatus()
	}
}

func (r *cameraRunner) setAudioCodec(p media.AudioParams) {
	var ac string
	if p.Codec != media.AudioNone {
		ac = p.Codec.String()
	}
	r.metaMu.Lock()
	changed := r.audioCodec != ac
	r.audioCodec = ac
	r.metaMu.Unlock()
	if changed {
		r.emitStatus()
	}
}

func (r *cameraRunner) recordMainUnit(codec media.Codec, u media.Unit) {
	r.metaMu.Lock()
	bframeTransition := false
	if codec == media.H264 && u.PTS != u.DTS && !r.hasBFrames {
		r.hasBFrames = true
		bframeTransition = true
	}
	if !r.hasBitrateStart {
		r.hasBitrateStart = true
		r.bitrateWindowStart = u.Arrival
	}
	r.bitrateSamples = append(r.bitrateSamples, bitrateSample{
		arrival: u.Arrival,
		bytes:   u.Size(),
	})
	r.pruneBitrateLocked(u.Arrival)
	r.metaMu.Unlock()

	if bframeTransition {
		r.emitStatus()
	}
}

func (r *cameraRunner) pruneBitrateLocked(now time.Duration) {
	cutoff := now - bitrateWindow
	drop := 0
	for drop < len(r.bitrateSamples) && r.bitrateSamples[drop].arrival < cutoff {
		drop++
	}
	if drop == 0 {
		return
	}
	if drop == len(r.bitrateSamples) {
		r.bitrateSamples = r.bitrateSamples[:0]
		return
	}
	copy(r.bitrateSamples, r.bitrateSamples[drop:])
	r.bitrateSamples = r.bitrateSamples[:len(r.bitrateSamples)-drop]
}

func (r *cameraRunner) bitrateBpsLocked(now time.Duration) int64 {
	r.pruneBitrateLocked(now)
	if len(r.bitrateSamples) == 0 || !r.hasBitrateStart {
		return 0
	}
	var totalBytes int64
	for _, s := range r.bitrateSamples {
		totalBytes += int64(s.bytes)
	}
	elapsed := now - r.bitrateWindowStart
	if elapsed > bitrateWindow {
		elapsed = bitrateWindow
	}
	if elapsed < time.Second {
		elapsed = time.Second
	}
	return int64(float64(totalBytes*8) / elapsed.Seconds())
}

func (r *cameraRunner) resetSessionStreamMeta() {
	r.metaMu.Lock()
	r.audioWarning = ""
	r.hasBFrames = false
	r.bitrateSamples = r.bitrateSamples[:0]
	r.hasBitrateStart = false
	r.bitrateWindowStart = 0
	r.metaMu.Unlock()
}

func (r *cameraRunner) clearBitrateOnDisconnect() {
	r.metaMu.Lock()
	r.bitrateSamples = r.bitrateSamples[:0]
	r.hasBitrateStart = false
	r.bitrateWindowStart = 0
	r.metaMu.Unlock()
}

func (r *cameraRunner) setLastError(errMsg string) {
	errMsg = r.mgr.secrets.RedactString(errMsg)
	r.metaMu.Lock()
	changed := r.lastErr != errMsg
	r.lastErr = errMsg
	r.metaMu.Unlock()
	if changed {
		r.emitStatus()
	}
}

func (r *cameraRunner) setSubError(errMsg string) {
	errMsg = r.mgr.secrets.RedactString(errMsg)
	r.metaMu.Lock()
	changed := r.subErr != errMsg
	r.subErr = errMsg
	r.metaMu.Unlock()
	if changed {
		r.emitStatus()
	}
}

func (r *cameraRunner) setAudioWarning(warn string) {
	warn = r.mgr.secrets.RedactString(warn)
	r.metaMu.Lock()
	changed := r.audioWarning != warn
	r.audioWarning = warn
	r.metaMu.Unlock()
	if changed {
		r.emitStatus()
	}
}

func (r *cameraRunner) subUnavailableReason() string {
	r.metaMu.Lock()
	subErr := r.subErr
	r.metaMu.Unlock()
	if subErr == "" {
		return "sub-stream unavailable"
	}
	return "sub-stream unavailable: " + subErr
}

func (r *cameraRunner) setFFmpegMotionAvail(avail bool, reason string, log *slog.Logger) {
	reason = r.mgr.secrets.RedactString(reason)
	r.availMu.Lock()
	r.ffmpegAvail = avail
	r.ffmpegReason = reason
	r.availMu.Unlock()
	r.syncMotionAvailability(log)
}

func (r *cameraRunner) setSubMotionAvail(avail bool, reason string, log *slog.Logger) {
	reason = r.mgr.secrets.RedactString(reason)
	r.availMu.Lock()
	r.subAvail = avail
	r.subReason = reason
	r.availMu.Unlock()
	r.syncMotionAvailability(log)
}

func (r *cameraRunner) syncMotionAvailability(log *slog.Logger) {
	r.availUpdateMu.Lock()
	r.availMu.Lock()
	avail := r.ffmpegAvail && (!r.hasSub || r.subAvail)
	var reason string
	switch {
	case !r.ffmpegAvail:
		reason = r.ffmpegReason
	case r.hasSub && !r.subAvail:
		reason = r.subReason
	}
	reason = r.mgr.secrets.RedactString(reason)
	changed := avail != r.lastAvail || reason != r.lastReason
	if !changed {
		r.availMu.Unlock()
		r.availUpdateMu.Unlock()
		return
	}
	wasAvail := r.lastAvail
	r.lastAvail = avail
	r.lastReason = reason
	r.effectiveAvail.Store(avail)
	r.availMu.Unlock()

	if !avail {
		if wasAvail {
			r.flushMotion(time.Now(), log, false)
		}
		if err := r.machine.SetMotionAvailable(false, reason); err != nil {
			log.Warn("failed to update motion unavailability", "reason", reason, "err", err)
		}
		r.availUpdateMu.Unlock()
		r.emitStatus()
		return
	}

	if err := r.machine.SetMotionAvailable(true, ""); err != nil {
		log.Warn("failed to restore motion availability", "err", err)
	}
	r.availUpdateMu.Unlock()
	r.emitStatus()
}

func (r *cameraRunner) flushMotionLocked(now time.Time) []pendingEventStop {
	r.motionEpoch++
	var toFinish []pendingEventStop
	if r.det != nil {
		flushed := r.det.Flush(now)
		toFinish = make([]pendingEventStop, 0, len(flushed)+len(r.openEventIDs))
		for _, ev := range flushed {
			id := r.openEventIDs[ev.ZoneName]
			delete(r.openEventIDs, ev.ZoneName)
			toFinish = append(toFinish, pendingEventStop{
				id:        id,
				zone:      ev.ZoneName,
				end:       ev.Time,
				peakScore: ev.PeakScore,
			})
		}
	}
	for zone, id := range r.openEventIDs {
		toFinish = append(toFinish, pendingEventStop{
			id:   id,
			zone: zone,
			end:  now,
		})
		delete(r.openEventIDs, zone)
	}
	r.motionActive.Store(false)
	return toFinish
}

func (r *cameraRunner) flushMotion(now time.Time, log *slog.Logger, emit bool) {
	r.motionMu.Lock()
	wasActive := r.motionActive.Load()
	toFinish := r.flushMotionLocked(now)
	r.motionMu.Unlock()

	for _, item := range toFinish {
		if item.id > 0 {
			if err := r.mgr.store.FinishEvent(item.id, item.end.UTC(), item.peakScore); err != nil {
				log.Error("failed to finish flushed motion event", "id", item.id, "zone", item.zone, "err", err)
			}
		}
	}
	if emit && (wasActive || len(toFinish) > 0) {
		r.emitStatus()
	}
}

func (r *cameraRunner) reloadZones(zones []store.Zone, log *slog.Logger) error {
	if r.cam.MotionMode == "disabled" {
		return nil
	}
	keyframeOnly := r.cam.MotionMode == "keyframe"
	det, err := motion.NewDetector(motion.Config{
		CameraID:       r.cam.ID,
		Zones:          zones,
		PixelThreshold: r.cam.MotionPixelThreshold,
		ZonePercent:    r.cam.MotionZonePercent,
		StartDelay:     r.startDelay,
		StopQuiet:      r.postQuietDuration(),
		KeyframeOnly:   keyframeOnly,
	})
	if err != nil {
		return err
	}

	now := time.Now()
	r.motionMu.Lock()
	toFinish := r.flushMotionLocked(now)
	r.det = det
	r.motionMu.Unlock()

	for _, item := range toFinish {
		if item.id > 0 {
			if ferr := r.mgr.store.FinishEvent(item.id, item.end.UTC(), item.peakScore); ferr != nil {
				log.Error("failed to finish motion event on zone reload", "id", item.id, "zone", item.zone, "err", ferr)
			}
		}
		r.machine.OnMotionStop(item.zone, item.end.Sub(r.start))
	}

	r.emitStatus()
	return nil
}

func (r *cameraRunner) status() CameraStatus {
	machStatus := r.machine.Status()

	now := r.clock()
	r.metaMu.Lock()
	codec := r.codec
	width := r.width
	height := r.height
	bitrateBps := r.bitrateBpsLocked(now)
	audioCodec := r.audioCodec
	hasBFrames := r.hasBFrames
	lastErr := r.lastErr
	subErr := r.subErr
	audioWarn := r.audioWarning
	r.metaMu.Unlock()

	r.availMu.Lock()
	subAvail := r.subAvail
	r.availMu.Unlock()

	r.motionMu.Lock()
	det := r.det
	r.motionMu.Unlock()
	var motionScores map[string]float64
	if det != nil {
		motionScores = det.Levels()
	}

	if lastErr == "" && r.hasSub && subErr != "" {
		lastErr = "sub-stream: " + subErr
	}

	var (
		framesDropped  uint64
		ffmpegRestarts int64
	)
	r.srcMu.Lock()
	src := r.src
	r.srcMu.Unlock()
	if src != nil {
		st := src.Status()
		framesDropped = st.FramesDropped
		ffmpegRestarts = st.Restarts
	}

	var motionState, motionReason string
	switch {
	case r.cam.MotionMode == "disabled":
		motionState = "disabled"
	case !machStatus.MotionAvailable:
		motionState = "unavailable"
		motionReason = machStatus.MotionReason
	case r.motionActive.Load() || len(machStatus.ActiveZones) > 0:
		motionState = "active"
	default:
		motionState = "quiet"
	}

	var warnings []string
	if r.cam.RecordMode == recorder.ModeMotion {
		if r.mainBuf.Stats().CapHit || r.spanInvalid.Load() {
			warnings = append(warnings, "pre-trigger cannot be met")
		}
		if machStatus.RecordingState == recorder.StateFallbackContinuous ||
			machStatus.RecordingState == recorder.StateFallbackPausedSetting ||
			machStatus.RecordingState == recorder.StateFallbackPausedFloor {
			warnings = append(warnings, "fallback in effect")
		}
	}
	if r.hasSub && r.cam.MotionMode != "disabled" && (subErr != "" || !subAvail) {
		warn := "sub-stream unavailable"
		if subErr != "" {
			warn = "sub-stream unavailable: " + subErr
		}
		warnings = append(warnings, warn)
	}
	if audioWarn != "" {
		warnings = append(warnings, audioWarn)
	}
	if hasBFrames {
		warnings = append(warnings, "live view unsupported")
	}

	return CameraStatus{
		CameraID:            r.cam.ID,
		Connected:           r.connected.Load(),
		Codec:               codec,
		Width:               width,
		Height:              height,
		BitrateBps:          bitrateBps,
		AudioCodec:          audioCodec,
		HasBFrames:          hasBFrames,
		LastError:           lastErr,
		RecordingState:      machStatus.RecordingState,
		FallbackStartedAt:   machStatus.FallbackStartedAt,
		MotionState:         motionState,
		MotionReason:        motionReason,
		MotionScores:        motionScores,
		Warnings:            warnings,
		Reconnects:          r.reconnects.Load(),
		MotionFramesDropped: framesDropped,
		FFmpegRestarts:      ffmpegRestarts,
	}
}

type session struct {
	*ringbuf.Buffer
	codec         media.Codec
	first         atomic.Int64
	last          atomic.Int64
	onFirst       func()
	onParams      func(media.Params)
	onAudioParams func(media.AudioParams)
	onUnit        func(media.Codec, media.Unit)
}

func (s *session) SetParams(p media.Params) {
	s.codec = p.Codec
	s.Buffer.SetParams(p)
	if s.onParams != nil {
		s.onParams(p)
	}
}

func (s *session) SetAudioParams(p media.AudioParams) {
	s.Buffer.SetAudioParams(p)
	if s.onAudioParams != nil {
		s.onAudioParams(p)
	}
}

func (s *session) Push(u media.Unit) {
	at := int64(u.Arrival) + 1
	if s.first.CompareAndSwap(0, at) && s.onFirst != nil {
		s.onFirst()
	}
	s.last.Store(at)
	if s.onUnit != nil {
		s.onUnit(s.codec, u)
	}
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

func (r *cameraRunner) startWriterLoop(log *slog.Logger) (gopsCancel func(), rotateCh chan chan struct{}, doneCh chan struct{}) {
	gops, cancelSub := r.mainBuf.Subscribe(16)
	rotate := make(chan chan struct{})
	writerDone := make(chan struct{})

	writeGOP := func(g ringbuf.GOP) {
		prevState := r.machine.Status().RecordingState
		if err := r.machine.OnGOP(g); err != nil {
			if errors.Is(err, retention.ErrFloorReached) || errors.Is(err, recorder.ErrFallbackPausedAtFloor) {
				log.Debug("segment creation paused at storage floor", "err", err)
			} else if !r.mgr.storageAvailable() || errors.Is(err, storage.ErrMissing) {
				log.Debug("segment write skipped while storage unavailable", "err", err)
			} else {
				log.Error("segment write failed", "err", err)
			}
		}
		if r.machine.Status().RecordingState != prevState {
			r.emitStatus()
		}
	}

	go func() {
		defer close(writerDone)
		for {
			select {
			case g, ok := <-gops:
				if !ok {
					if err := r.machine.Close(); err != nil {
						log.Error("segment close failed on shutdown", "err", err)
					}
					return
				}
				writeGOP(g)
			case ack := <-rotate:
			drain:
				for {
					select {
					case g, ok := <-gops:
						if !ok {
							break drain
						}
						writeGOP(g)
					default:
						break drain
					}
				}
				if err := r.machine.Close(); err != nil {
					log.Error("segment close failed on stream rotation", "err", err)
				}
				close(ack)
			}
		}
	}()

	return cancelSub, rotate, writerDone
}

func (r *cameraRunner) run(ctx context.Context) {
	m := r.mgr
	log := m.log.With("camera", r.cam.ID)

	cancelSub, rotate, writerDone := r.startWriterLoop(log)

	var subWg sync.WaitGroup
	if r.hasSub && r.subBuf != nil {
		subWg.Add(2)
		go func() {
			defer subWg.Done()
			r.runSubIngest(ctx, log)
		}()
		go func() {
			defer subWg.Done()
			r.runSubMonitor(ctx, log)
		}()
	}

	var motionWg sync.WaitGroup
	var motionSrc framesource.Source
	if r.cam.MotionMode != "disabled" {
		motionSrc = r.startMotion(ctx, log, &motionWg)
	}

	r.runMainIngest(ctx, log, rotate)

	subWg.Wait()
	if motionSrc != nil {
		_ = motionSrc.Close()
	}
	motionWg.Wait()

	cancelSub()
	<-writerDone
	if st := r.mainBuf.Stats(); st.Dropped > 0 || st.Aborted > 0 {
		log.Warn("video was lost in the buffer", "groups_writer_missed", st.Dropped, "groups_over_byte_cap", st.Aborted)
	}
}

func (r *cameraRunner) runMainIngest(ctx context.Context, log *slog.Logger, rotate chan<- chan struct{}) {
	m := r.mgr
	dialURL := store.BuildRTSPURL(r.main.RTSPURL, r.main.Username, r.main.Password)
	useUDP := r.main.Transport == "udp"
	delay := m.opts.RetryMin

	for ctx.Err() == nil {
		r.resetSessionStreamMeta()
		s := &session{
			Buffer: r.mainBuf,
			onFirst: func() {
				r.connected.Store(true)
				r.setLastError("")
				log.Info("receiving video")
				r.emitStatus()
			},
			onParams: func(p media.Params) {
				r.setParamsMeta(p)
			},
			onAudioParams: func(p media.AudioParams) {
				r.setAudioCodec(p)
			},
			onUnit: func(codec media.Codec, u media.Unit) {
				r.recordMainUnit(codec, u)
			},
		}
		drops, lastDrop := 0, ""
		err := ingest.RunOnce(ctx, ingest.Config{
			URL:   dialURL,
			UDP:   useUDP,
			Clock: r.clock,
			OnDrop: func(reason string) {
				drops++
				lastDrop = reason
			},
			OnAudioSkipped: func(reason string) {
				r.setAudioWarning(reason)
				log.Info(reason)
			},
		}, s)

		wasConnected := r.connected.Swap(false)
		r.clearBitrateOnDisconnect()
		r.mainBuf.Flush()
		ack := make(chan struct{})
		rotate <- ack
		<-ack

		if drops > 0 {
			log.Warn("pictures were discarded on this connection", "count", drops, "last_reason", lastDrop)
		}
		if ctx.Err() != nil {
			if wasConnected {
				r.emitStatus()
			}
			break
		}
		if err != nil {
			r.setLastError(err.Error())
		}
		if wasConnected {
			r.emitStatus()
		}
		r.reconnects.Add(1)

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
}

func (r *cameraRunner) runSubIngest(ctx context.Context, log *slog.Logger) {
	m := r.mgr
	dialURL := store.BuildRTSPURL(r.sub.RTSPURL, r.sub.Username, r.sub.Password)
	useUDP := r.sub.Transport == "udp"
	delay := m.opts.RetryMin

	for ctx.Err() == nil {
		s := &session{
			Buffer: r.subBuf,
			onFirst: func() {
				r.subConnected.Store(true)
				r.setSubError("")
			},
		}
		err := ingest.RunOnce(ctx, ingest.Config{
			URL:   dialURL,
			UDP:   useUDP,
			Clock: r.clock,
		}, s)
		r.subConnected.Store(false)
		r.subBuf.Flush()

		if ctx.Err() != nil {
			break
		}
		if err != nil {
			r.setSubError(err.Error())
		}
		var wait time.Duration
		wait, delay = nextDelay(delay, m.opts.RetryMin, m.opts.RetryMax, s.streamed())
		log.Warn("sub-stream ended; reconnecting", "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

func (r *cameraRunner) runSubMonitor(ctx context.Context, log *slog.Logger) {
	watchdog := r.mgr.opts.SubStreamWatchdog
	returnHold := r.mgr.opts.SubStreamReturnHold

	tickInterval := min(watchdog/4, returnHold/4)
	if tickInterval > 250*time.Millisecond {
		tickInterval = 250 * time.Millisecond
	}
	if tickInterval < 10*time.Millisecond {
		tickInterval = 10 * time.Millisecond
	}

	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	var (
		outageStart time.Time
		healthyFrom time.Time
		subAvail    = true
		lastReason  string
	)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now()
			if r.subConnected.Load() {
				outageStart = time.Time{}
				if !subAvail {
					if healthyFrom.IsZero() {
						healthyFrom = now
					} else if now.Sub(healthyFrom) >= returnHold {
						subAvail = true
						lastReason = ""
						healthyFrom = time.Time{}
						r.setSubMotionAvail(true, "", log)
					}
				}
				continue
			}

			healthyFrom = time.Time{}
			if !r.connected.Load() {
				outageStart = time.Time{}
				continue
			}
			if outageStart.IsZero() {
				outageStart = now
				continue
			}
			if now.Sub(outageStart) >= watchdog {
				reason := r.subUnavailableReason()
				if subAvail || reason != lastReason {
					subAvail = false
					lastReason = reason
					r.setSubMotionAvail(false, reason, log)
				}
			}
		}
	}
}

func (r *cameraRunner) startMotion(ctx context.Context, log *slog.Logger, motionWg *sync.WaitGroup) framesource.Source {
	m := r.mgr
	motionBuf := r.mainBuf
	isMotionConnected := r.connected.Load
	if r.hasSub && r.subBuf != nil {
		motionBuf = r.subBuf
		isMotionConnected = r.subConnected.Load
	}
	keyframeOnly := r.cam.MotionMode == "keyframe"

	zones, err := m.store.ListZones(r.cam.ID)
	if err != nil {
		log.Error("failed to load motion zones", "err", err)
		r.setFFmpegMotionAvail(false, fmt.Sprintf("load motion zones: %v", err), log)
		return nil
	}

	det, err := motion.NewDetector(motion.Config{
		CameraID:       r.cam.ID,
		Zones:          zones,
		PixelThreshold: r.cam.MotionPixelThreshold,
		ZonePercent:    r.cam.MotionZonePercent,
		StartDelay:     r.startDelay,
		StopQuiet:      r.postQuietDuration(),
		KeyframeOnly:   keyframeOnly,
	})
	if err != nil {
		log.Error("failed to initialize motion detector", "err", err)
		r.setFFmpegMotionAvail(false, fmt.Sprintf("init motion detector: %v", err), log)
		return nil
	}

	r.motionMu.Lock()
	r.det = det
	r.motionMu.Unlock()

	if r.cam.RecordMode == recorder.ModeMotion && !keyframeOnly {
		if err := ringbuf.ValidateBufferSpan(r.bufferSpan, r.preTrigger, r.startDelay, framesource.DefaultLagBound); err != nil {
			r.spanInvalid.Store(true)
		}
	}

	if !m.ffmpegAvail && m.opts.FrameSourceFactory == nil {
		reason := m.ffmpegErr
		if reason == "" {
			reason = "ffmpeg unavailable"
		}
		r.setFFmpegMotionAvail(false, reason, log)
		return nil
	}

	onStatus := func(st framesource.Status) {
		r.setFFmpegMotionAvail(st.Available, st.Reason, log)
	}

	var src framesource.Source
	if m.opts.FrameSourceFactory != nil {
		src, err = m.opts.FrameSourceFactory(r.cam, motionBuf, m.ffmpegInfo, m.probeErr, isMotionConnected, onStatus)
	} else {
		var infoPtr *framesource.FFmpegInfo
		if m.probeErr == nil {
			infoCopy := m.ffmpegInfo
			infoPtr = &infoCopy
		}
		ffmpegPath := m.opts.FFmpegPath
		if ffmpegPath == "" && infoPtr != nil {
			ffmpegPath = infoPtr.Path
		}
		src, err = framesource.NewFFmpegSource(framesource.FFmpegOptions{
			FFmpegPath:   ffmpegPath,
			FFmpegInfo:   infoPtr,
			Buffer:       motionBuf,
			Guard:        m.childGuard,
			DataDir:      m.opts.DataDir,
			KeyframeOnly: keyframeOnly,
			IsConnected:  isMotionConnected,
			OnStatus:     onStatus,
			Log:          log,
		})
	}
	if err != nil {
		log.Error("failed to start motion frame source", "err", err)
		r.setFFmpegMotionAvail(false, err.Error(), log)
		return nil
	}

	r.srcMu.Lock()
	r.src = src
	r.srcMu.Unlock()

	motionWg.Add(1)
	go func() {
		defer motionWg.Done()
		r.runMotionLoop(ctx, log, src, motionBuf, keyframeOnly)
	}()

	return src
}

func (r *cameraRunner) postQuietDuration() time.Duration {
	if r.cam.MotionStopQuietMs > 0 {
		return time.Duration(r.cam.MotionStopQuietMs) * time.Millisecond
	}
	return 5 * time.Second
}

func (r *cameraRunner) runMotionLoop(
	_ context.Context,
	log *slog.Logger,
	src framesource.Source,
	motionBuf *ringbuf.Buffer,
	keyframeOnly bool,
) {
	for frame := range src.Frames() {
		if r.cam.RecordMode == recorder.ModeMotion && keyframeOnly {
			if kf, ok := motionBuf.KeyframeInterval(); ok {
				lag := kf + time.Second
				r.machine.SetLagBound(lag)
				err := ringbuf.ValidateBufferSpan(r.bufferSpan, r.preTrigger, 0, lag)
				r.spanInvalid.Store(err != nil)
			}
		}

		if !r.effectiveAvail.Load() {
			continue
		}
		r.processMotionFrame(frame, log)
	}

	r.flushMotion(time.Now(), log, true)
}

func (r *cameraRunner) processMotionFrame(frame framesource.Frame, log *slog.Logger) {
	m := r.mgr

	r.motionMu.Lock()
	if !r.effectiveAvail.Load() || r.det == nil {
		r.motionMu.Unlock()
		return
	}
	epoch := r.motionEpoch
	wasActive := r.motionActive.Load()
	events := r.det.Process(frame)
	nowActive := len(r.det.ActiveZones()) > 0
	r.motionActive.Store(nowActive)

	var (
		starts []motion.Event
		stops  []pendingEventStop
	)
	for _, ev := range events {
		switch ev.Kind {
		case motion.EventStart:
			starts = append(starts, ev)
		case motion.EventStop:
			id := r.openEventIDs[ev.ZoneName]
			delete(r.openEventIDs, ev.ZoneName)
			stops = append(stops, pendingEventStop{
				id:        id,
				zone:      ev.ZoneName,
				end:       ev.Time,
				peakScore: ev.PeakScore,
			})
		}
	}
	r.motionMu.Unlock()

	for _, st := range stops {
		if st.id > 0 {
			if err := m.store.FinishEvent(st.id, st.end.UTC(), st.peakScore); err != nil {
				log.Error("failed to finish motion event", "id", st.id, "zone", st.zone, "err", err)
			}
		}
		r.machine.OnMotionStop(st.zone, st.end.Sub(r.start))
	}

	for _, ev := range starts {
		id, err := m.store.InsertEvent(store.Event{
			CameraID:  r.cam.ID,
			ZoneName:  ev.ZoneName,
			Start:     ev.Time.UTC(),
			PeakScore: ev.PeakScore,
		})
		if err != nil {
			log.Error("failed to insert motion event", "zone", ev.ZoneName, "err", err)
		}

		var staleID int64
		aborted := false

		r.motionMu.Lock()
		if r.motionEpoch != epoch || !r.effectiveAvail.Load() {
			aborted = true
		} else if err == nil {
			if prev, exists := r.openEventIDs[ev.ZoneName]; exists {
				staleID = prev
			}
			r.openEventIDs[ev.ZoneName] = id
		}
		r.motionMu.Unlock()

		if aborted {
			if err == nil {
				if ferr := m.store.FinishEvent(id, ev.Time.UTC(), ev.PeakScore); ferr != nil {
					log.Error("failed to finish superseded motion event", "id", id, "zone", ev.ZoneName, "err", ferr)
				}
			}
			continue
		}
		if staleID > 0 {
			if ferr := m.store.FinishEvent(staleID, ev.Time.UTC(), ev.PeakScore); ferr != nil {
				log.Error("failed to finish prior motion event", "id", staleID, "zone", ev.ZoneName, "err", ferr)
			}
		}

		if err := r.machine.OnMotionStart(ev.ZoneName, ev.Time.Sub(r.start), r.mainBuf); err != nil {
			if errors.Is(err, retention.ErrFloorReached) || errors.Is(err, recorder.ErrFallbackPausedAtFloor) {
				log.Debug("motion segment creation paused at storage floor", "err", err)
			} else if !m.storageAvailable() || errors.Is(err, storage.ErrMissing) {
				log.Debug("motion reach-back skipped while storage unavailable", "err", err)
			} else {
				log.Error("motion reach-back write failed", "zone", ev.ZoneName, "err", err)
			}
		}
	}

	if wasActive != nowActive || len(starts) > 0 || len(stops) > 0 {
		r.emitStatus()
	}
}
