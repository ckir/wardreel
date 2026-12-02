package framesource

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
)

// Default configuration constants for FFmpegSource.
const (
	DefaultWidth          = 320
	DefaultHeight         = 180
	DefaultAnalysisFPS    = 5.0
	DefaultQueueSpan      = time.Second
	DefaultWatchdogPeriod = 10 * time.Second
	DefaultReturnHold     = 30 * time.Second
	DefaultRestartMin     = time.Second
	DefaultRestartMax     = 30 * time.Second
	DefaultLagBound       = 2 * time.Second
)

const (
	maxQueueUnits      = 256
	unitSubDepth       = 64
	framesChannelDepth = 2
)

// FFmpegOptions configures a supervised FFmpegSource.
type FFmpegOptions struct {
	FFmpegPath     string
	FFmpegInfo     *FFmpegInfo
	Buffer         *ringbuf.Buffer
	Guard          *ChildGuard
	DataDir        string
	Width          int
	Height         int
	AnalysisFPS    float64
	KeyframeOnly   bool
	QueueSpan      time.Duration
	WatchdogPeriod time.Duration
	ReturnHold     time.Duration
	RestartMin     time.Duration
	RestartMax     time.Duration
	StopTimeout    time.Duration
	IsConnected    func() bool
	OnStatus       func(Status)
	CommandBuilder func(codec media.Codec, width, height int) *exec.Cmd
	Log            *slog.Logger
}

// FFmpegSource decodes a camera's ringbuf stream into low-rate greyscale frames
// using a supervised FFmpeg child process.
type FFmpegSource struct {
	buf              *ringbuf.Buffer
	ffmpegPath       string
	ffmpegInfo       *FFmpegInfo
	guard            *ChildGuard
	ownsGuard        bool
	width            int
	height           int
	analysisInterval time.Duration
	queueSpan        time.Duration
	watchdogPeriod   time.Duration
	returnHold       time.Duration
	restartMin       time.Duration
	restartMax       time.Duration
	stopTimeout      time.Duration
	isConnected      func() bool
	onStatus         func(Status)
	commandBuilder   func(codec media.Codec, width, height int) *exec.Cmd
	log              *slog.Logger

	queue    *unitQueue
	framesCh chan Frame

	subCh           <-chan ringbuf.UnitEvent
	subCancel       func()
	lastUnitDropped uint64

	restarts       atomic.Int64
	framesFed      atomic.Uint64
	framesReturned atomic.Uint64
	framesDropped  atomic.Uint64

	statusMu    sync.Mutex
	mu          sync.Mutex
	available   bool
	reason      string
	healthyFrom time.Time

	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// NewFFmpegSource creates and starts a supervised FFmpegSource reading units
// from opts.Buffer.
func NewFFmpegSource(opts FFmpegOptions) (*FFmpegSource, error) {
	if opts.Buffer == nil {
		return nil, errors.New("framesource: Buffer is required")
	}

	width := opts.Width
	if width <= 0 {
		width = DefaultWidth
	}
	height := opts.Height
	if height <= 0 {
		height = DefaultHeight
	}
	fps := opts.AnalysisFPS
	if fps <= 0 || math.IsNaN(fps) || math.IsInf(fps, 0) {
		fps = DefaultAnalysisFPS
	}
	analysisInterval := time.Duration(float64(time.Second) / fps)

	queueSpan := opts.QueueSpan
	if queueSpan <= 0 {
		queueSpan = DefaultQueueSpan
	}
	watchdog := opts.WatchdogPeriod
	if watchdog <= 0 {
		watchdog = DefaultWatchdogPeriod
	}
	returnHold := opts.ReturnHold
	if returnHold <= 0 {
		returnHold = DefaultReturnHold
	}
	restartMin := opts.RestartMin
	if restartMin <= 0 {
		restartMin = DefaultRestartMin
	}
	restartMax := opts.RestartMax
	if restartMax <= 0 {
		restartMax = DefaultRestartMax
	}
	if restartMax < restartMin {
		restartMax = restartMin
	}
	stopTimeout := opts.StopTimeout
	if stopTimeout <= 0 {
		stopTimeout = DefaultStopTimeout
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	guard := opts.Guard
	ownsGuard := false
	if guard == nil {
		var err error
		guard, err = NewChildGuard(opts.DataDir)
		if err != nil {
			return nil, fmt.Errorf("framesource: create child guard: %w", err)
		}
		ownsGuard = true
	}

	s := &FFmpegSource{
		buf:              opts.Buffer,
		ffmpegPath:       opts.FFmpegPath,
		ffmpegInfo:       opts.FFmpegInfo,
		guard:            guard,
		ownsGuard:        ownsGuard,
		width:            width,
		height:           height,
		analysisInterval: analysisInterval,
		queueSpan:        queueSpan,
		watchdogPeriod:   watchdog,
		returnHold:       returnHold,
		restartMin:       restartMin,
		restartMax:       restartMax,
		stopTimeout:      stopTimeout,
		isConnected:      opts.IsConnected,
		onStatus:         opts.OnStatus,
		commandBuilder:   opts.CommandBuilder,
		log:              log,
		framesCh:         make(chan Frame, framesChannelDepth),
		available:        true,
		stopCh:           make(chan struct{}),
		doneCh:           make(chan struct{}),
	}
	s.queue = &unitQueue{
		queueSpan:     queueSpan,
		keyframeOnly:  opts.KeyframeOnly,
		framesDropped: &s.framesDropped,
		notify:        make(chan struct{}, 1),
	}

	if s.commandBuilder == nil && s.ffmpegPath == "" {
		s.available = false
		s.reason = "ffmpeg binary not available"
		if s.onStatus != nil {
			s.onStatus(s.Status())
		}
	}

	// Subscribe synchronously before returning so no Push after NewFFmpegSource can be missed.
	s.subCh, s.subCancel = s.buf.SubscribeUnits(unitSubDepth)
	s.lastUnitDropped = s.buf.Stats().UnitDropped

	go s.run()
	return s, nil
}

// Frames returns the channel delivering decimated greyscale frames.
func (s *FFmpegSource) Frames() <-chan Frame {
	return s.framesCh
}

// Status returns a snapshot of the source's current availability and counters.
func (s *FFmpegSource) Status() Status {
	s.mu.Lock()
	avail := s.available
	reason := s.reason
	s.mu.Unlock()

	return Status{
		Available:      avail,
		Reason:         reason,
		Restarts:       s.restarts.Load(),
		FramesFed:      s.framesFed.Load(),
		FramesReturned: s.framesReturned.Load(),
		FramesDropped:  s.framesDropped.Load(),
	}
}

// Close stops the supervised child process and releases owned resources.
// Close is safe to call multiple times.
func (s *FFmpegSource) Close() error {
	s.closeOnce.Do(func() {
		close(s.stopCh)
		<-s.doneCh
	})
	return s.closeErr
}

func (s *FFmpegSource) setUnavailable(reason string) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()

	s.mu.Lock()
	s.healthyFrom = time.Time{}
	changed := s.available || s.reason != reason
	s.available = false
	s.reason = reason
	var snap Status
	if changed && s.onStatus != nil {
		snap = s.statusLocked()
	}
	s.mu.Unlock()

	if changed && s.onStatus != nil {
		s.onStatus(snap)
	}
}

func (s *FFmpegSource) recordReturnedFrame(now time.Time) {
	s.framesReturned.Add(1)

	s.mu.Lock()
	if s.available {
		s.mu.Unlock()
		return
	}
	if s.healthyFrom.IsZero() {
		s.healthyFrom = now
		s.mu.Unlock()
		return
	}
	if now.Sub(s.healthyFrom) < s.returnHold {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	// Re-check under statusMu -> mu lock ordering before transitioning to available.
	s.statusMu.Lock()
	defer s.statusMu.Unlock()

	s.mu.Lock()
	changed := false
	var snap Status
	if !s.available && !s.healthyFrom.IsZero() && now.Sub(s.healthyFrom) >= s.returnHold {
		s.available = true
		s.reason = ""
		s.healthyFrom = time.Time{}
		changed = true
		if s.onStatus != nil {
			snap = s.statusLocked()
		}
	}
	s.mu.Unlock()

	if changed && s.onStatus != nil {
		s.onStatus(snap)
	}
}

func (s *FFmpegSource) statusLocked() Status {
	return Status{
		Available:      s.available,
		Reason:         s.reason,
		Restarts:       s.restarts.Load(),
		FramesFed:      s.framesFed.Load(),
		FramesReturned: s.framesReturned.Load(),
		FramesDropped:  s.framesDropped.Load(),
	}
}

func (s *FFmpegSource) run() {
	subCh := s.subCh
	subCancel := s.subCancel
	lastUnitDropped := s.lastUnitDropped

	var subWG sync.WaitGroup
	subWG.Add(1)
	go func() {
		defer subWG.Done()
		for {
			select {
			case <-s.stopCh:
				return
			case ev, ok := <-subCh:
				if !ok {
					return
				}
				curDropped := s.buf.Stats().UnitDropped
				if curDropped > lastUnitDropped {
					// Drain all pre-drop items still buffered in subCh so a pre-drop
					// keyframe cannot prematurely satisfy waitingForKeyframe across the gap.
					prevDropped := lastUnitDropped
					discarded := uint64(1) // ev itself
					for {
						lastUnitDropped = curDropped
						n, closed := drainSubCh(subCh)
						discarded += n
						if closed {
							s.queue.onRingbufDrop((lastUnitDropped - prevDropped) + discarded)
							return
						}
						curDropped = s.buf.Stats().UnitDropped
						if curDropped == lastUnitDropped {
							break
						}
					}
					s.queue.onRingbufDrop((lastUnitDropped - prevDropped) + discarded)
					continue
				}
				s.queue.enqueue(ev)
			}
		}
	}()

	defer func() {
		subCancel()
		subWG.Wait()
		if s.ownsGuard && s.guard != nil {
			s.closeErr = s.guard.Close()
		}
		close(s.framesCh)
		close(s.doneCh)
	}()

	backoff := s.restartMin
	var (
		hasLastParams bool
		lastParams    media.Params
	)

	for {
		select {
		case <-s.stopCh:
			return
		default:
		}

		var activeParams media.Params
		if hasLastParams {
			if p, ok := s.queue.peekReadyParams(); ok {
				activeParams = p
			} else {
				activeParams = lastParams
			}
		} else {
			p, ok := s.waitForReadyParams()
			if !ok {
				return
			}
			activeParams = p
		}
		lastParams = activeParams
		hasLastParams = true

		if avail, reason := checkCodecAvailability(s.ffmpegPath, s.ffmpegInfo, s.commandBuilder != nil, activeParams.Codec); !avail {
			s.setUnavailable(reason)
			if !s.waitForSupportedParams() {
				return
			}
			hasLastParams = false
			continue
		}

		outcome, childHealthy := s.runChild(activeParams)
		switch outcome {
		case runStopped:
			return
		case runParamChange:
			backoff = s.restartMin
			continue
		case runFailed:
			if childHealthy {
				backoff = s.restartMin
			}
			timer := time.NewTimer(backoff)
			select {
			case <-s.stopCh:
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff *= 2
			if backoff > s.restartMax {
				backoff = s.restartMax
			}
		}
	}
}

type childOutcome int

const (
	runStopped childOutcome = iota
	runParamChange
	runFailed
)

func (s *FFmpegSource) waitForReadyParams() (media.Params, bool) {
	for {
		if p, ok := s.queue.peekReadyParams(); ok {
			return p, true
		}
		select {
		case <-s.stopCh:
			return media.Params{}, false
		case <-s.queue.notify:
		}
	}
}

func (s *FFmpegSource) waitForSupportedParams() bool {
	isSupported := func(p media.Params) bool {
		ok, _ := checkCodecAvailability(s.ffmpegPath, s.ffmpegInfo, s.commandBuilder != nil, p.Codec)
		return ok
	}
	for {
		if s.queue.discardUntilSupported(isSupported) {
			return true
		}
		select {
		case <-s.stopCh:
			return false
		case <-s.queue.notify:
		}
	}
}

func (s *FFmpegSource) buildCommand(codec media.Codec) *exec.Cmd {
	if s.commandBuilder != nil {
		return s.commandBuilder(codec, s.width, s.height)
	}
	return exec.Command(
		s.ffmpegPath,
		"-hide_banner",
		"-loglevel", "error",
		"-probesize", "32768",
		"-analyzeduration", "100000",
		"-f", ffmpegInputFormat(codec),
		"-i", "pipe:0",
		"-vf", fmt.Sprintf("scale=%d:%d,format=gray", s.width, s.height),
		"-fps_mode", "passthrough",
		"-f", "yuv4mpegpipe",
		"pipe:1",
	)
}

func (s *FFmpegSource) runChild(activeParams media.Params) (childOutcome, bool) {
	cmd := s.buildCommand(activeParams.Codec)
	pipes, err := startGuardedCommand(cmd, s.guard)
	if err != nil {
		s.setUnavailable(fmt.Sprintf("ffmpeg %v", err))
		s.restarts.Add(1)
		return runFailed, false
	}

	pid := cmd.Process.Pid
	defer s.guard.Untrack(pid)
	// Closed only after ioWG.Wait() completes on every return path below.
	defer pipes.closeParentReadEnds()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	epoch := time.Now()
	var lastActivityMono atomic.Int64
	lastActivityMono.Store(int64(time.Since(epoch)))

	var firstFrameNano atomic.Int64
	runStopCh := make(chan struct{})
	paramChangeCh := make(chan struct{}, 1)
	stdinCloser := newAsyncCloser(pipes.stdin)

	var ioWG sync.WaitGroup
	ioWG.Add(3)

	// Stderr drainer.
	go func() {
		defer ioWG.Done()
		drainStderr(pipes.stderr, s.log)
	}()

	// Stdout Y4M reader.
	go func() {
		defer ioWG.Done()
		var lastEmit time.Time
		_ = ParseY4M(pipes.stdout, s.width, s.height, func(gray []byte) error {
			now := time.Now()
			lastActivityMono.Store(int64(now.Sub(epoch)))
			firstFrameNano.CompareAndSwap(0, now.Sub(epoch).Nanoseconds()+1)
			s.recordReturnedFrame(now)

			if s.analysisInterval <= 0 || lastEmit.IsZero() || now.Sub(lastEmit) >= s.analysisInterval {
				lastEmit = now
				frame := Frame{
					Width:   s.width,
					Height:  s.height,
					Gray:    gray,
					Arrival: now,
				}
				select {
				case s.framesCh <- frame:
				default:
					s.framesDropped.Add(1)
				}
			}
			return nil
		})
	}()

	// Dedicated stdin writer.
	go func() {
		defer ioWG.Done()
		tracker := &writeTracker{w: pipes.stdin}
		annexB := NewAnnexBWriter(tracker)
		for {
			select {
			case <-runStopCh:
				return
			default:
			}
			ev, needReset, ok := s.queue.popFront()
			if !ok {
				select {
				case <-runStopCh:
					return
				case <-s.queue.notify:
					continue
				}
			}
			if !ev.Params.Equal(activeParams) {
				s.queue.pushFront(ev, needReset)
				select {
				case paramChangeCh <- struct{}{}:
				default:
				}
				return
			}
			if needReset {
				annexB.Reset()
			}
			tracker.wrote = false
			if err := annexB.WriteUnit(ev.Params, ev.Unit); err != nil {
				return
			}
			if tracker.wrote {
				s.framesFed.Add(1)
			}
		}
	}()

	tickInterval := s.watchdogPeriod / 4
	if tickInterval > 250*time.Millisecond {
		tickInterval = 250 * time.Millisecond
	}
	if tickInterval < 5*time.Millisecond {
		tickInterval = 5 * time.Millisecond
	}
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	stayedHealthy := func() bool {
		ff := firstFrameNano.Load()
		if ff == 0 {
			return false
		}
		firstFrameElapsed := time.Duration(ff - 1)
		return time.Since(epoch)-firstFrameElapsed >= s.returnHold
	}

	cleanupAfterDeadChild := func() {
		close(runStopCh)
		stdinCloser.Wait()
		ioWG.Wait()
	}

	for {
		select {
		case <-s.stopCh:
			close(runStopCh)
			_ = StopProcess(cmd, stdinCloser, waitCh, s.stopTimeout)
			stdinCloser.Wait()
			ioWG.Wait()
			return runStopped, false

		case <-paramChangeCh:
			close(runStopCh)
			_ = StopProcess(cmd, stdinCloser, waitCh, s.stopTimeout)
			stdinCloser.Wait()
			ioWG.Wait()
			select {
			case <-s.stopCh:
				return runStopped, false
			default:
			}
			return runParamChange, true

		case err := <-waitCh:
			reason := "ffmpeg exited unexpectedly"
			if err != nil {
				reason = fmt.Sprintf("ffmpeg exited: %v", err)
			}
			healthy := stayedHealthy()
			cleanupAfterDeadChild()
			s.setUnavailable(reason)
			s.restarts.Add(1)
			return runFailed, healthy

		case <-ticker.C:
			effective := s.effectiveWatchdog()
			nowMono := int64(time.Since(epoch))
			if s.isConnected != nil && !s.isConnected() {
				lastActivityMono.Store(nowMono)
				continue
			}
			if time.Duration(nowMono-lastActivityMono.Load()) >= effective {
				healthy := stayedHealthy()
				// Kill child immediately before closing stdin/waiting IO goroutines
				// so a blocked stdin pipe write unblocks with broken pipe on Windows.
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				close(runStopCh)
				stdinCloser.Close()
				<-waitCh
				stdinCloser.Wait()
				ioWG.Wait()
				s.setUnavailable("ffmpeg watchdog timeout")
				s.restarts.Add(1)
				return runFailed, healthy
			}
		}
	}
}

func (s *FFmpegSource) effectiveWatchdog() time.Duration {
	effective := s.watchdogPeriod
	if s.queue.keyframeOnly {
		if kf, ok := s.buf.KeyframeInterval(); ok && 3*kf > effective {
			effective = 3 * kf
		}
	}
	return effective
}

type unitQueue struct {
	mu                 sync.Mutex
	items              []ringbuf.UnitEvent
	waitingForKeyframe bool
	needReset          bool
	queueSpan          time.Duration
	keyframeOnly       bool
	framesDropped      *atomic.Uint64
	notify             chan struct{}
}

func (q *unitQueue) signal() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *unitQueue) onRingbufDrop(delta uint64) {
	q.mu.Lock()
	dropped := uint64(len(q.items)) + delta
	clear(q.items)
	q.items = q.items[:0]
	q.waitingForKeyframe = true
	q.needReset = true
	q.mu.Unlock()
	q.framesDropped.Add(dropped)
}

func (q *unitQueue) enqueue(ev ringbuf.UnitEvent) {
	if q.keyframeOnly && !ev.Unit.Keyframe {
		return
	}

	q.mu.Lock()
	if q.waitingForKeyframe {
		if !ev.Unit.Keyframe {
			q.mu.Unlock()
			q.framesDropped.Add(1)
			return
		}
		q.waitingForKeyframe = false
	} else if len(q.items) > 0 &&
		(ev.Unit.Arrival-q.items[0].Unit.Arrival > q.queueSpan || len(q.items) >= maxQueueUnits) {
		dropped := uint64(len(q.items))
		clear(q.items)
		q.items = q.items[:0]
		q.waitingForKeyframe = true
		q.needReset = true
		if !ev.Unit.Keyframe {
			q.mu.Unlock()
			q.framesDropped.Add(dropped + 1)
			return
		}
		q.waitingForKeyframe = false
		q.framesDropped.Add(dropped)
	}

	q.items = append(q.items, ev)
	q.mu.Unlock()
	q.signal()
}

func (q *unitQueue) popFront() (ringbuf.UnitEvent, bool, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return ringbuf.UnitEvent{}, false, false
	}
	ev := q.items[0]
	needReset := q.needReset
	q.needReset = false
	copy(q.items, q.items[1:])
	q.items[len(q.items)-1] = ringbuf.UnitEvent{}
	q.items = q.items[:len(q.items)-1]
	return ev, needReset, true
}

func (q *unitQueue) pushFront(ev ringbuf.UnitEvent, needReset bool) {
	q.mu.Lock()
	q.items = append(q.items, ringbuf.UnitEvent{})
	copy(q.items[1:], q.items)
	q.items[0] = ev
	if needReset {
		q.needReset = true
	}
	q.mu.Unlock()
	q.signal()
}

func (q *unitQueue) peekReadyParams() (media.Params, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) > 0 && !q.items[0].Params.Complete() {
		copy(q.items, q.items[1:])
		q.items[len(q.items)-1] = ringbuf.UnitEvent{}
		q.items = q.items[:len(q.items)-1]
	}
	if len(q.items) == 0 {
		return media.Params{}, false
	}
	return q.items[0].Params, true
}

func (q *unitQueue) discardUntilSupported(isSupported func(media.Params) bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) > 0 && (!q.items[0].Params.Complete() || !isSupported(q.items[0].Params)) {
		copy(q.items, q.items[1:])
		q.items[len(q.items)-1] = ringbuf.UnitEvent{}
		q.items = q.items[:len(q.items)-1]
	}
	return len(q.items) > 0
}

type writeTracker struct {
	w     io.Writer
	wrote bool
}

func (t *writeTracker) Write(p []byte) (int, error) {
	if len(p) > 0 {
		t.wrote = true
	}
	return t.w.Write(p)
}

type asyncCloser struct {
	once sync.Once
	c    io.Closer
	done chan struct{}
}

func newAsyncCloser(c io.Closer) *asyncCloser {
	return &asyncCloser{c: c, done: make(chan struct{})}
}

func (a *asyncCloser) Close() error {
	a.once.Do(func() {
		go func() {
			if a.c != nil {
				_ = a.c.Close()
			}
			close(a.done)
		}()
	})
	return nil
}

func (a *asyncCloser) Wait() {
	_ = a.Close()
	<-a.done
}

func checkCodecAvailability(ffmpegPath string, info *FFmpegInfo, hasBuilder bool, codec media.Codec) (bool, string) {
	if !hasBuilder && ffmpegPath == "" {
		return false, "ffmpeg binary not available"
	}
	switch codec {
	case media.H264:
		if info != nil && !info.HasH264 {
			return false, "ffmpeg lacks h264 decoder"
		}
	case media.H265:
		if info != nil && !info.HasH265 {
			return false, "ffmpeg lacks h265 decoder"
		}
	default:
		return false, fmt.Sprintf("unsupported codec %v", codec)
	}
	return true, ""
}

func ffmpegInputFormat(codec media.Codec) string {
	switch codec {
	case media.H265:
		return "hevc"
	case media.H264:
		return "h264"
	default:
		return codec.String()
	}
}

func drainStderr(r io.Reader, log *slog.Logger) {
	br := bufio.NewReaderSize(r, 8*1024)
	const maxTokens = 5
	tokens := maxTokens
	lastRefill := time.Now()

	for {
		line, truncated, err := readBoundedStderrLine(br, 4096)
		if line != "" {
			now := time.Now()
			if elapsed := now.Sub(lastRefill); elapsed >= time.Second {
				add := int(elapsed / time.Second)
				tokens += add
				if tokens > maxTokens {
					tokens = maxTokens
				}
				lastRefill = lastRefill.Add(time.Duration(add) * time.Second)
			}
			if tokens > 0 {
				tokens--
				if truncated {
					log.Warn("ffmpeg stderr", "line", line+"...")
				} else {
					log.Warn("ffmpeg stderr", "line", line)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func readBoundedStderrLine(br *bufio.Reader, maxLen int) (string, bool, error) {
	var buf []byte
	truncated := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !truncated {
			remain := maxLen - len(buf)
			if len(chunk) > remain {
				buf = append(buf, chunk[:remain]...)
				truncated = true
			} else {
				buf = append(buf, chunk...)
			}
		}
		if err == nil {
			s := strings.TrimRight(string(buf), "\r\n")
			return s, truncated, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		s := strings.TrimRight(string(buf), "\r\n")
		return s, truncated, err
	}
}

func drainSubCh(ch <-chan ringbuf.UnitEvent) (uint64, bool) {
	var drained uint64
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return drained, true
			}
			drained++
		default:
			return drained, false
		}
	}
}

type childPipes struct {
	stdin  *os.File
	stdout *os.File
	stderr *os.File
}

func (p *childPipes) closeParentReadEnds() {
	if p.stdout != nil {
		_ = p.stdout.Close()
		p.stdout = nil
	}
	if p.stderr != nil {
		_ = p.stderr.Close()
		p.stderr = nil
	}
}

// startGuardedCommand attaches explicit os.Pipe handles to cmd so the parent
// controls pipe lifetimes independently of cmd.Wait().
func startGuardedCommand(cmd *exec.Cmd, guard *ChildGuard) (childPipes, error) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return childPipes{}, fmt.Errorf("stdin pipe: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return childPipes{}, fmt.Errorf("stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return childPipes{}, fmt.Errorf("stderr pipe: %w", err)
	}

	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	if guard != nil {
		guard.Prepare(cmd)
	}
	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return childPipes{}, fmt.Errorf("start: %w", err)
	}
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()

	if guard != nil {
		if err := guard.Track(cmd); err != nil {
			_ = cmd.Process.Kill()
			_ = stdinW.Close()
			_ = stdoutR.Close()
			_ = stderrR.Close()
			_ = cmd.Wait()
			return childPipes{}, fmt.Errorf("track: %w", err)
		}
	}

	return childPipes{stdin: stdinW, stdout: stdoutR, stderr: stderrR}, nil
}
