package manager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
)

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

	connected    atomic.Bool
	subConnected atomic.Bool
	motionActive atomic.Bool
	spanInvalid  atomic.Bool
	reconnects   atomic.Int64

	srcMu sync.Mutex
	src   framesource.Source

	metaMu       sync.Mutex
	codec        string
	lastErr      string
	audioWarning string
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

	storageDir, storageMarker := m.storageConfig()
	log := m.log.With("camera", cam.ID)

	var machine *recorder.Machine
	w := &segment.Writer{
		Dir:    storageDir,
		Camera: cam.ID,
		MaxLen: m.segmentLen,
		Slot:   m.slotBytes,
		Wall:   wallClock(time.Now, clock),
		BeforeCreate: func(path string, segStart time.Time, fallback bool) error {
			if err := storage.CheckMarker(storageDir, storageMarker); err != nil {
				m.markStorageMissing(err)
				return err
			}
			if m.ret != nil {
				ferr := m.ret.CheckFloor(ctx)
				if errors.Is(ferr, retention.ErrFloorReached) {
					m.setFloorPaused(true)
					return ferr
				}
				if ferr != nil {
					return ferr
				}
				m.setFloorPaused(false)
				if fallback && machine != nil && machine.IsFallbackPausedAtFloor() {
					return recorder.ErrFallbackPausedAtFloor
				}
			}
			_, err := m.store.InsertSegment(store.Segment{
				CameraID: cam.ID,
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

	var err error
	machine, err = recorder.NewMachine(recorder.Config{
		Mode:         cam.RecordMode,
		FallbackMode: cam.FallbackMode,
		PreTrigger:   preTrigger,
		PostTrigger:  postTrigger,
		LagBound:     framesource.DefaultLagBound,
		Writer:       w,
	})
	if err != nil {
		log.Error("failed to initialize camera recording state machine", "err", err)
		cancel()
		return nil, false
	}

	if !m.storageAvailable() {
		if err := machine.SetStoragePaused(true); err != nil {
			log.Warn("failed to set initial storage pause state", "err", err)
		}
	}
	if cam.MotionMode == "disabled" && cam.RecordMode == recorder.ModeMotion {
		_ = machine.SetMotionAvailable(false, "motion detection disabled")
	}

	return &cameraRunner{
		mgr:         m,
		cam:         cam,
		main:        mainStream,
		sub:         subStream,
		hasSub:      hasSub,
		segmentLen:  m.segmentLen,
		slotBytes:   m.slotBytes,
		bufferSpan:  bufferSpan,
		bufferBytes: bufferBytes,
		preTrigger:  preTrigger,
		postTrigger: postTrigger,
		startDelay:  startDelay,
		start:       start,
		clock:       clock,
		mainBuf:     mainBuf,
		subBuf:      subBuf,
		machine:     machine,
		cancel:      cancel,
		done:        make(chan struct{}),
	}, true
}

func (r *cameraRunner) stop() {
	r.cancel()
	<-r.done
}

func (r *cameraRunner) setCodec(codec string) {
	if codec == "" || codec == "unknown" {
		return
	}
	r.metaMu.Lock()
	r.codec = codec
	r.metaMu.Unlock()
}

func (r *cameraRunner) setLastError(errMsg string) {
	r.metaMu.Lock()
	r.lastErr = errMsg
	r.metaMu.Unlock()
}

func (r *cameraRunner) setAudioWarning(warn string) {
	r.metaMu.Lock()
	r.audioWarning = warn
	r.metaMu.Unlock()
}

func (r *cameraRunner) status() CameraStatus {
	machStatus := r.machine.Status()

	r.metaMu.Lock()
	codec := r.codec
	lastErr := r.lastErr
	audioWarn := r.audioWarning
	r.metaMu.Unlock()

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
		if !machStatus.MotionAvailable && r.cam.MotionMode != "disabled" {
			warnings = append(warnings, "fallback in effect")
		}
	}
	if audioWarn != "" {
		warnings = append(warnings, audioWarn)
	}

	return CameraStatus{
		CameraID:            r.cam.ID,
		Connected:           r.connected.Load(),
		Codec:               codec,
		LastError:           lastErr,
		RecordingState:      machStatus.RecordingState,
		FallbackStartedAt:   machStatus.FallbackStartedAt,
		MotionState:         motionState,
		MotionReason:        motionReason,
		Warnings:            warnings,
		Reconnects:          r.reconnects.Load(),
		MotionFramesDropped: framesDropped,
		FFmpegRestarts:      ffmpegRestarts,
	}
}

type session struct {
	*ringbuf.Buffer
	first    atomic.Int64
	last     atomic.Int64
	onFirst  func()
	onParams func(media.Params)
}

func (s *session) SetParams(p media.Params) {
	s.Buffer.SetParams(p)
	if s.onParams != nil {
		s.onParams(p)
	}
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

	gops, cancelSub := r.mainBuf.Subscribe(16)

	writeGOP := func(g ringbuf.GOP) {
		if err := r.machine.OnGOP(g); err != nil {
			if errors.Is(err, retention.ErrFloorReached) || errors.Is(err, recorder.ErrFallbackPausedAtFloor) {
				log.Debug("segment creation paused at storage floor", "err", err)
			} else if !m.storageAvailable() || errors.Is(err, storage.ErrMissing) {
				log.Debug("segment write skipped while storage unavailable", "err", err)
			} else {
				log.Error("segment write failed", "err", err)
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

	var subWg sync.WaitGroup
	if r.hasSub && r.subBuf != nil {
		subWg.Add(1)
		go func() {
			defer subWg.Done()
			r.runSubIngest(ctx, log)
		}()
	}

	var motionWg sync.WaitGroup
	var motionSrc framesource.Source
	if r.cam.MotionMode != "disabled" {
		motionSrc = r.startMotion(ctx, log, &motionWg)
	}

	dialURL := store.BuildRTSPURL(r.main.RTSPURL, r.main.Username, r.main.Password)
	useUDP := r.main.Transport == "udp"
	delay := m.opts.RetryMin

	for ctx.Err() == nil {
		r.setAudioWarning("")
		s := &session{
			Buffer: r.mainBuf,
			onFirst: func() {
				r.connected.Store(true)
				r.setLastError("")
				log.Info("receiving video")
			},
			onParams: func(p media.Params) {
				r.setCodec(p.Codec.String())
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

		r.connected.Store(false)
		r.mainBuf.Flush()
		ack := make(chan struct{})
		rotate <- ack
		<-ack

		if drops > 0 {
			log.Warn("pictures were discarded on this connection", "count", drops, "last_reason", lastDrop)
		}
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			r.setLastError(err.Error())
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
		var wait time.Duration
		wait, delay = nextDelay(delay, m.opts.RetryMin, m.opts.RetryMax, s.streamed())
		log.Warn("sub-stream ended; reconnecting", "err", err, "retry_in", wait)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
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
		_ = r.machine.SetMotionAvailable(false, fmt.Sprintf("load motion zones: %v", err))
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
		_ = r.machine.SetMotionAvailable(false, fmt.Sprintf("init motion detector: %v", err))
		return nil
	}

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
		_ = r.machine.SetMotionAvailable(false, reason)
		return nil
	}

	onStatus := func(st framesource.Status) {
		if err := r.machine.SetMotionAvailable(st.Available, st.Reason); err != nil {
			log.Warn("failed to update motion availability", "available", st.Available, "err", err)
		}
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
		_ = r.machine.SetMotionAvailable(false, err.Error())
		return nil
	}

	r.srcMu.Lock()
	r.src = src
	r.srcMu.Unlock()

	motionWg.Add(1)
	go func() {
		defer motionWg.Done()
		r.runMotionLoop(ctx, log, src, motionBuf, det, keyframeOnly)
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
	det *motion.Detector,
	keyframeOnly bool,
) {
	m := r.mgr
	openEventIDs := make(map[string]int64)

	finishOpenEvent := func(zone string, end time.Time, peakScore float64) {
		if id, ok := openEventIDs[zone]; ok {
			if err := m.store.FinishEvent(id, end.UTC(), peakScore); err != nil {
				log.Error("failed to finish motion event", "id", id, "zone", zone, "err", err)
			}
			delete(openEventIDs, zone)
		}
	}

	for frame := range src.Frames() {
		if r.cam.RecordMode == recorder.ModeMotion && keyframeOnly {
			if kf, ok := motionBuf.KeyframeInterval(); ok {
				lag := kf + time.Second
				r.machine.SetLagBound(lag)
				err := ringbuf.ValidateBufferSpan(r.bufferSpan, r.preTrigger, 0, lag)
				r.spanInvalid.Store(err != nil)
			}
		}

		events := det.Process(frame)
		r.motionActive.Store(len(det.ActiveZones()) > 0)

		for _, ev := range events {
			switch ev.Kind {
			case motion.EventStart:
				finishOpenEvent(ev.ZoneName, ev.Time, ev.PeakScore)
				id, err := m.store.InsertEvent(store.Event{
					CameraID:  r.cam.ID,
					ZoneName:  ev.ZoneName,
					Start:     ev.Time.UTC(),
					PeakScore: ev.PeakScore,
				})
				if err != nil {
					log.Error("failed to insert motion event", "zone", ev.ZoneName, "err", err)
				} else {
					openEventIDs[ev.ZoneName] = id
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
			case motion.EventStop:
				finishOpenEvent(ev.ZoneName, ev.Time, ev.PeakScore)
				r.machine.OnMotionStop(ev.ZoneName, ev.Time.Sub(r.start))
			}
		}
	}

	now := time.Now()
	flushed := det.Flush(now)
	r.motionActive.Store(false)
	for _, ev := range flushed {
		finishOpenEvent(ev.ZoneName, ev.Time, ev.PeakScore)
		r.machine.OnMotionStop(ev.ZoneName, ev.Time.Sub(r.start))
	}
	for zone, id := range openEventIDs {
		if err := m.store.FinishEvent(id, now.UTC(), 0); err != nil {
			log.Error("failed to finish lingering motion event", "id", id, "zone", zone, "err", err)
		}
		delete(openEventIDs, zone)
	}
}
