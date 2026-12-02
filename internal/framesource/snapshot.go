package framesource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
)

const (
	defaultSnapshotTimeout  = 5 * time.Second
	defaultSnapshotCacheTTL = 5 * time.Second
	maxSnapshotBytes        = 16 * 1024 * 1024
	maxSnapshotStderrBytes  = 64 * 1024
)

// SnapshotOptions configures a Snapshotter.
type SnapshotOptions struct {
	FFmpegPath     string
	FFmpegInfo     *FFmpegInfo
	Guard          *ChildGuard
	Timeout        time.Duration
	CacheTTL       time.Duration
	StopTimeout    time.Duration
	Now            func() time.Time
	CommandBuilder func(codec media.Codec) *exec.Cmd
}

type cachedSnapshot struct {
	data []byte
	at   time.Time
}

type snapshotCall struct {
	done chan struct{}
	data []byte
	err  error
}

// Snapshotter extracts single JPEG frames from a camera's latest keyframe with
// per-camera single-flight deduplication and short-lived caching.
type Snapshotter struct {
	ffmpegPath     string
	ffmpegInfo     *FFmpegInfo
	guard          *ChildGuard
	timeout        time.Duration
	cacheTTL       time.Duration
	stopTimeout    time.Duration
	now            func() time.Time
	commandBuilder func(codec media.Codec) *exec.Cmd

	baseCtx    context.Context
	cancelBase context.CancelFunc
	wg         sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	cache    map[string]cachedSnapshot
	inflight map[string]*snapshotCall
}

// NewSnapshotter constructs a Snapshotter with the given options.
func NewSnapshotter(opts SnapshotOptions) *Snapshotter {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultSnapshotTimeout
	}
	cacheTTL := opts.CacheTTL
	if cacheTTL <= 0 {
		cacheTTL = defaultSnapshotCacheTTL
	}
	stopTimeout := opts.StopTimeout
	if stopTimeout <= 0 {
		stopTimeout = DefaultStopTimeout
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}

	baseCtx, cancelBase := context.WithCancel(context.Background())
	return &Snapshotter{
		ffmpegPath:     opts.FFmpegPath,
		ffmpegInfo:     opts.FFmpegInfo,
		guard:          opts.Guard,
		timeout:        timeout,
		cacheTTL:       cacheTTL,
		stopTimeout:    stopTimeout,
		now:            now,
		commandBuilder: opts.CommandBuilder,
		baseCtx:        baseCtx,
		cancelBase:     cancelBase,
		cache:          make(map[string]cachedSnapshot),
		inflight:       make(map[string]*snapshotCall),
	}
}

// Snapshot returns a JPEG image decoded from the latest keyframe in buf for
// cameraID, reusing a cached result within CacheTTL and coalescing concurrent
// requests for the same cameraID.
func (s *Snapshotter) Snapshot(ctx context.Context, cameraID string, buf *ringbuf.Buffer) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if buf == nil {
		return nil, errors.New("framesource: Buffer is required")
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, errors.New("framesource: snapshotter is closed")
	}
	if entry, ok := s.cache[cameraID]; ok && s.now().Sub(entry.at) < s.cacheTTL {
		data := bytes.Clone(entry.data)
		s.mu.Unlock()
		return data, nil
	}

	call, ok := s.inflight[cameraID]
	if !ok {
		call = &snapshotCall{done: make(chan struct{})}
		s.inflight[cameraID] = call
		s.wg.Add(1)
		go s.executeCall(cameraID, buf, call)
	}
	s.mu.Unlock()

	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		return bytes.Clone(call.data), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close cancels all in-flight snapshot processes and waits for them to stop.
func (s *Snapshotter) Close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.cancelBase()
	}
	s.mu.Unlock()

	s.wg.Wait()
	return nil
}

func (s *Snapshotter) executeCall(cameraID string, buf *ringbuf.Buffer, call *snapshotCall) {
	defer s.wg.Done()

	data, err := s.runSnapshot(buf)

	s.mu.Lock()
	delete(s.inflight, cameraID)
	if err == nil && !s.closed {
		s.cache[cameraID] = cachedSnapshot{
			data: bytes.Clone(data),
			at:   s.now(),
		}
	}
	s.mu.Unlock()

	call.data = data
	call.err = err
	close(call.done)
}

func (s *Snapshotter) buildCommand(codec media.Codec) *exec.Cmd {
	if s.commandBuilder != nil {
		return s.commandBuilder(codec)
	}
	return exec.Command(
		s.ffmpegPath,
		"-hide_banner",
		"-loglevel", "error",
		"-f", ffmpegInputFormat(codec),
		"-i", "pipe:0",
		"-frames:v", "1",
		"-f", "image2pipe",
		"-vcodec", "mjpeg",
		"pipe:1",
	)
}

func (s *Snapshotter) runSnapshot(buf *ringbuf.Buffer) ([]byte, error) {
	params, kf, ok := buf.LatestKeyframe()
	if !ok || !params.Complete() {
		return nil, errors.New("framesource: no complete keyframe available for snapshot")
	}
	if avail, reason := checkCodecAvailability(s.ffmpegPath, s.ffmpegInfo, s.commandBuilder != nil, params.Codec); !avail {
		return nil, errors.New(reason)
	}

	cmd := s.buildCommand(params.Codec)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("snapshot stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("snapshot stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("snapshot stderr pipe: %w", err)
	}

	if s.guard != nil {
		s.guard.Prepare(cmd)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, fmt.Errorf("start snapshot ffmpeg: %w", err)
	}
	if s.guard != nil {
		if err := s.guard.Track(cmd); err != nil {
			_ = cmd.Process.Kill()
			_ = stdin.Close()
			_ = stdout.Close()
			_ = stderr.Close()
			_ = cmd.Wait()
			return nil, fmt.Errorf("track snapshot ffmpeg: %w", err)
		}
		pid := cmd.Process.Pid
		defer s.guard.Untrack(pid)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	stdinCloser := newAsyncCloser(stdin)

	var (
		ioWG      sync.WaitGroup
		jpegBytes []byte
		stdoutErr error
		stderrMsg string
	)

	ioWG.Add(3)
	go func() {
		defer ioWG.Done()
		aw := NewAnnexBWriter(stdin)
		_ = aw.WriteUnit(params, kf)
		_ = stdinCloser.Close()
	}()

	go func() {
		defer ioWG.Done()
		b, _ := io.ReadAll(io.LimitReader(stderr, maxSnapshotStderrBytes))
		_, _ = io.Copy(io.Discard, stderr)
		stderrMsg = strings.TrimSpace(string(b))
	}()

	go func() {
		defer ioWG.Done()
		b, err := io.ReadAll(io.LimitReader(stdout, maxSnapshotBytes+1))
		if len(b) > maxSnapshotBytes {
			_, _ = io.Copy(io.Discard, stdout)
			stdoutErr = fmt.Errorf("snapshot output exceeds %d bytes", maxSnapshotBytes)
			return
		}
		jpegBytes = b
		stdoutErr = err
	}()

	timer := time.NewTimer(s.timeout)
	defer timer.Stop()

	var (
		waitErr   error
		timedOut  bool
		cancelled bool
	)

	select {
	case waitErr = <-waitCh:
	case <-timer.C:
		timedOut = true
		waitErr = StopProcess(cmd, stdinCloser, waitCh, s.stopTimeout)
	case <-s.baseCtx.Done():
		cancelled = true
		waitErr = StopProcess(cmd, stdinCloser, waitCh, s.stopTimeout)
	}

	// Child has exited or been killed above; now wait for IO goroutines and stdin close.
	stdinCloser.Wait()
	ioWG.Wait()

	if cancelled {
		return nil, s.baseCtx.Err()
	}
	if timedOut {
		return nil, fmt.Errorf("snapshot ffmpeg timed out after %s: %w", s.timeout, context.DeadlineExceeded)
	}
	if waitErr != nil {
		if stderrMsg != "" {
			return nil, fmt.Errorf("snapshot ffmpeg failed: %w: %s", waitErr, stderrMsg)
		}
		return nil, fmt.Errorf("snapshot ffmpeg failed: %w", waitErr)
	}
	if stdoutErr != nil {
		return nil, fmt.Errorf("read snapshot output: %w", stdoutErr)
	}
	if len(jpegBytes) == 0 {
		return nil, errors.New("snapshot ffmpeg produced empty output")
	}
	return jpegBytes, nil
}
