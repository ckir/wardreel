package manager

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sync"
	"time"

	"github.com/ckir/wardreel/internal/ingest"
	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/store"
)

// ErrTestBusy is returned by TestRTSP when another RTSP connection test is
// already in progress.
var ErrTestBusy = errors.New("manager: an RTSP connection test is already in progress")

var genericCredPattern = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)([^\s/]+)@`)

// RTSPTestResult describes the stream properties discovered by TestRTSP.
type RTSPTestResult struct {
	Codec      string
	Width      int
	Height     int
	AudioCodec string
	HasBFrames bool
	Warnings   []string
}

func collectRawURLSecrets(rawURL string, reg *store.SecretRegistry) {
	if u, err := url.Parse(rawURL); err == nil && u.User != nil {
		if pw, ok := u.User.Password(); ok && pw != "" {
			reg.Add(pw)
		}
	}
}

type rtspTestSink struct {
	mu           sync.Mutex
	params       media.Params
	audio        media.AudioParams
	audioWarn    string
	units        int
	hasFrame     bool
	hasBFrames   bool
	done         bool
	bframeWindow time.Duration
	timer        *time.Timer
	onComplete   func()
}

func (s *rtspTestSink) SetParams(p media.Params) {
	s.mu.Lock()
	s.params = p
	s.mu.Unlock()
}

func (s *rtspTestSink) SetAudioParams(p media.AudioParams) {
	s.mu.Lock()
	s.audio = p
	s.mu.Unlock()
}

func (s *rtspTestSink) PushAudio(media.AudioUnit) {}

func (s *rtspTestSink) setAudioWarning(reason string) {
	s.mu.Lock()
	s.audioWarn = reason
	s.mu.Unlock()
}

func (s *rtspTestSink) Push(u media.Unit) {
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return
	}
	s.hasFrame = true
	s.units++
	if s.params.Codec == media.H264 && u.PTS != u.DTS {
		s.hasBFrames = true
	}

	complete := false
	if s.params.Complete() {
		if s.params.Codec != media.H264 || s.hasBFrames || s.units >= 4 {
			complete = true
			s.done = true
			if s.timer != nil {
				s.timer.Stop()
			}
		} else if s.timer == nil && s.bframeWindow > 0 {
			s.timer = time.AfterFunc(s.bframeWindow, func() {
				s.mu.Lock()
				alreadyDone := s.done
				s.done = true
				s.mu.Unlock()
				if !alreadyDone && s.onComplete != nil {
					s.onComplete()
				}
			})
		}
	}
	cb := s.onComplete
	s.mu.Unlock()

	if complete && cb != nil {
		cb()
	}
}

func (s *rtspTestSink) stopTimer() {
	s.mu.Lock()
	if s.timer != nil {
		s.timer.Stop()
	}
	s.done = true
	s.mu.Unlock()
}

func (s *rtspTestSink) snapshot() (params media.Params, audio media.AudioParams, audioWarn string, hasFrame, hasBFrames bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.params, s.audio, s.audioWarn, s.hasFrame, s.hasBFrames
}

// TestRTSP tests connectivity to rawURL over RTSP/RTSPS, collects initial
// codec/resolution/audio/B-frame metadata, and disconnects cleanly. Only one
// test runs at a time; concurrent callers receive ErrTestBusy immediately.
func (m *Manager) TestRTSP(ctx context.Context, rawURL, transport string) (RTSPTestResult, error) {
	localSecrets := &store.SecretRegistry{}
	collectRawURLSecrets(rawURL, localSecrets)
	redact := func(s string) string {
		s = m.secrets.RedactString(s)
		s = genericCredPattern.ReplaceAllString(s, "${1}***@")
		return localSecrets.RedactString(s)
	}

	switch transport {
	case "", "tcp", "udp":
	default:
		return RTSPTestResult{}, fmt.Errorf("manager: invalid RTSP transport %q (must be tcp or udp)", transport)
	}

	cleanURL, username, password, err := store.SplitRTSPCredentials(rawURL)
	if err != nil {
		return RTSPTestResult{}, errors.New(redact(err.Error()))
	}
	if password != "" {
		localSecrets.Add(password)
	}
	dialURL := store.BuildRTSPURL(cleanURL, username, password)

	if err := ctx.Err(); err != nil {
		return RTSPTestResult{}, err
	}

	if !m.testRTSPMu.TryLock() {
		return RTSPTestResult{}, ErrTestBusy
	}
	defer m.testRTSPMu.Unlock()

	testTimeout := m.opts.RTSPTestTimeout
	if testTimeout <= 0 {
		testTimeout = defaultRTSPTestTimeout
	}

	timeoutCtx, timeoutCancel := context.WithTimeout(ctx, testTimeout)
	defer timeoutCancel()
	probeCtx, probeCancel := context.WithCancel(timeoutCtx)
	defer probeCancel()

	bframeWindow := min(300*time.Millisecond, testTimeout/2)
	start := time.Now()
	sink := &rtspTestSink{
		bframeWindow: bframeWindow,
		onComplete:   probeCancel,
	}
	defer sink.stopTimer()

	err = ingest.RunOnce(probeCtx, ingest.Config{
		URL:          dialURL,
		UDP:          transport == "udp",
		Clock:        func() time.Duration { return time.Since(start) },
		StartTimeout: testTimeout,
		OnAudioSkipped: func(reason string) {
			sink.setAudioWarning(redact(reason))
		},
	}, sink)

	if err := ctx.Err(); err != nil {
		return RTSPTestResult{}, err
	}

	params, audio, audioWarn, hasFrame, hasBFrames := sink.snapshot()
	if hasFrame && params.Complete() {
		w, h, _ := parseSPSDimensions(params)
		var audioCodec string
		if audio.Codec != media.AudioNone {
			audioCodec = audio.Codec.String()
		}
		var warnings []string
		if audioWarn != "" {
			warnings = append(warnings, audioWarn)
		}
		if hasBFrames {
			warnings = append(warnings, "live view unsupported")
		}
		return RTSPTestResult{
			Codec:      params.Codec.String(),
			Width:      w,
			Height:     h,
			AudioCodec: audioCodec,
			HasBFrames: hasBFrames,
			Warnings:   warnings,
		}, nil
	}
	if errors.Is(err, context.DeadlineExceeded) || timeoutCtx.Err() != nil {
		return RTSPTestResult{}, fmt.Errorf("manager: RTSP test timed out after %s: %w", testTimeout, context.DeadlineExceeded)
	}
	if err == nil {
		return RTSPTestResult{}, errors.New("manager: RTSP stream closed before delivering video")
	}
	return RTSPTestResult{}, errors.New(redact(err.Error()))
}
