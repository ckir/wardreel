// Package live implements WebRTC live view streaming backed by ringbuf.Buffer.
package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/pion/webrtc/v4"
	pionmedia "github.com/pion/webrtc/v4/pkg/media"
)

var (
	// ErrCameraUnavailable indicates the requested camera has no active stream
	// or did not supply complete video parameter sets before the wait timeout.
	ErrCameraUnavailable = errors.New("live: camera unavailable")

	// ErrViewerLimitReached indicates the per-camera concurrent viewer cap is full.
	ErrViewerLimitReached = errors.New("live: viewer limit reached")

	// ErrInvalidOffer indicates the client SDP offer is empty or malformed.
	ErrInvalidOffer = errors.New("live: invalid SDP offer")

	// ErrServiceClosed indicates the live service has been closed.
	ErrServiceClosed = errors.New("live: service closed")
)

const (
	// DefaultMaxViewersPerCamera is the default concurrent WebRTC viewer limit per camera.
	DefaultMaxViewersPerCamera = 4

	// DefaultWaitParamsTimeout is the default time Offer waits for complete video parameter sets.
	DefaultWaitParamsTimeout = 3 * time.Second

	unitSubscriberDepth        = 64
	audioSubscriberDepth       = 128
	paramsPollInterval         = 20 * time.Millisecond
	defaultVideoSampleDuration = 33 * time.Millisecond
	defaultAudioSampleDuration = 20 * time.Millisecond
	minSampleDuration          = 1 * time.Millisecond
	maxSampleDuration          = 1 * time.Second
)

var annexBStartCode = []byte{0x00, 0x00, 0x00, 0x01}

// Options configures a live Service.
type Options struct {
	BufferLookup        func(cameraID string) (*ringbuf.Buffer, bool)
	MaxViewersPerCamera int
	WaitParamsTimeout   time.Duration
	Log                 *slog.Logger
}

type viewer struct {
	id       uint64
	cameraID string
	cancel   context.CancelFunc

	mu sync.Mutex
	pc *webrtc.PeerConnection
}

// Service negotiates WebRTC peer connections for camera live view and pumps
// compressed video and Opus audio samples from ringbuf without blocking ingest.
type Service struct {
	opts              Options
	maxViewers        int
	waitParamsTimeout time.Duration
	log               *slog.Logger

	nextViewerID     atomic.Uint64
	beforeVideoWrite func(ctx context.Context, cameraID string, viewerID uint64)

	mu      sync.Mutex
	closed  bool
	viewers map[string]map[*viewer]struct{}
	wg      sync.WaitGroup
}

// NewService creates a new WebRTC live view Service.
func NewService(opts Options) *Service {
	maxViewers := opts.MaxViewersPerCamera
	if maxViewers <= 0 {
		maxViewers = DefaultMaxViewersPerCamera
	}
	waitTimeout := opts.WaitParamsTimeout
	if waitTimeout <= 0 {
		waitTimeout = DefaultWaitParamsTimeout
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	return &Service{
		opts:              opts,
		maxViewers:        maxViewers,
		waitParamsTimeout: waitTimeout,
		log:               log,
		viewers:           make(map[string]map[*viewer]struct{}),
	}
}

// Offer validates the SDP offer for cameraID, reserves a viewer slot, waits for
// stream parameter sets, negotiates a local-network WebRTC answer, and starts
// streaming from the camera's ringbuf.Buffer.
func (s *Service) Offer(ctx context.Context, cameraID string, offerSDP string) (string, error) {
	if offerSDP == "" {
		return "", ErrInvalidOffer
	}
	if cameraID == "" {
		return "", ErrCameraUnavailable
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", ErrServiceClosed
	}
	s.wg.Add(1)
	s.mu.Unlock()

	var (
		handedOff    bool
		v            *viewer
		viewerCancel context.CancelFunc
		stopAfter    func() bool
		pc           *webrtc.PeerConnection
	)
	defer func() {
		if handedOff {
			return
		}
		if stopAfter != nil {
			stopAfter()
		}
		if v != nil {
			s.removeViewer(v)
		}
		if viewerCancel != nil {
			viewerCancel()
		}
		if pc != nil {
			_ = pc.GracefulClose()
		}
		s.wg.Done()
	}()

	if s.opts.BufferLookup == nil {
		return "", ErrCameraUnavailable
	}
	buf, ok := s.opts.BufferLookup(cameraID)
	if !ok || buf == nil {
		return "", ErrCameraUnavailable
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	var viewerCtx context.Context
	viewerCtx, viewerCancel = context.WithCancel(context.Background())
	v = &viewer{
		id:       s.nextViewerID.Add(1),
		cameraID: cameraID,
		cancel:   viewerCancel,
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", ErrServiceClosed
	}
	camViewers := s.viewers[cameraID]
	if len(camViewers) >= s.maxViewers {
		s.mu.Unlock()
		return "", ErrViewerLimitReached
	}
	if camViewers == nil {
		camViewers = make(map[*viewer]struct{})
		s.viewers[cameraID] = camViewers
	}
	camViewers[v] = struct{}{}
	s.mu.Unlock()

	stopAfter = context.AfterFunc(ctx, viewerCancel)

	videoParams, audioParams, ok := s.waitForParams(viewerCtx, buf)
	if !ok {
		if s.isClosed() {
			return "", ErrServiceClosed
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", ErrCameraUnavailable
	}

	videoMime, ok := videoMimeType(videoParams.Codec)
	if !ok {
		return "", ErrCameraUnavailable
	}
	hasOpus := audioParams.Codec == media.Opus

	me := &webrtc.MediaEngine{}
	if err := me.RegisterDefaultCodecs(); err != nil {
		return "", fmt.Errorf("live: register codecs: %w", err)
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(me))

	// Empty Configuration (no STUN/TURN) gathers LAN host candidates only (Spec 8.3).
	var err error
	pc, err = api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", fmt.Errorf("live: create peer connection: %w", err)
	}

	connectedCh := make(chan struct{})
	var connectedOnce sync.Once
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		switch state {
		case webrtc.PeerConnectionStateConnected:
			connectedOnce.Do(func() { close(connectedCh) })
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			s.removeViewer(v)
		}
	})

	v.mu.Lock()
	v.pc = pc
	v.mu.Unlock()
	if s.isClosed() {
		return "", ErrServiceClosed
	}

	videoTrack, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: videoMime, ClockRate: media.ClockRate},
		cameraID+"-video",
		"wardreel-"+cameraID,
	)
	if err != nil {
		return "", fmt.Errorf("live: create video track: %w", err)
	}
	videoSender, err := pc.AddTrack(videoTrack)
	if err != nil {
		return "", fmt.Errorf("live: add video track: %w", err)
	}
	if videoTr := findTransceiverBySender(pc.GetTransceivers(), videoSender); videoTr != nil {
		if prefs := preferredVideoCodecs(videoMime); len(prefs) > 0 {
			if err := videoTr.SetCodecPreferences(prefs); err != nil {
				return "", fmt.Errorf("live: set video codec preferences: %w", err)
			}
		}
	}

	var audioTrack *webrtc.TrackLocalStaticSample
	var audioSender *webrtc.RTPSender
	if hasOpus {
		// RFC 7587 requires Opus SDP/RTP channel count to be 2 regardless of mono/stereo payload.
		audioTrack, err = webrtc.NewTrackLocalStaticSample(
			webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2},
			cameraID+"-audio",
			"wardreel-"+cameraID,
		)
		if err != nil {
			return "", fmt.Errorf("live: create audio track: %w", err)
		}
		audioSender, err = pc.AddTrack(audioTrack)
		if err != nil {
			return "", fmt.Errorf("live: add audio track: %w", err)
		}
	}

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  offerSDP,
	}); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidOffer, err)
	}

	transceivers := pc.GetTransceivers()
	videoTr := findTransceiverBySender(transceivers, videoSender)
	if videoTr == nil || videoTr.Mid() == "" || !isSendableDirection(videoTr.Direction()) {
		return "", fmt.Errorf("%w: offer has no receivable video media section", ErrInvalidOffer)
	}

	audioMatched := false
	for _, tr := range transceivers {
		if tr.Kind() != webrtc.RTPCodecTypeAudio {
			continue
		}
		if audioSender != nil && tr.Sender() == audioSender {
			if tr.Mid() != "" && isSendableDirection(tr.Direction()) {
				audioMatched = true
			} else {
				_ = tr.Stop()
			}
		} else if tr.Sender() == nil {
			// Deactivate unmatched audio transceivers (e.g. client offered m=audio recvonly
			// for a video-only/AAC camera) so the answer carries a=inactive instead of a=sendonly.
			if err := tr.Stop(); err != nil {
				return "", fmt.Errorf("live: stop unmatched audio transceiver: %w", err)
			}
		}
	}

	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		if errors.Is(err, webrtc.ErrUnsupportedCodec) {
			return "", fmt.Errorf("%w: %v", ErrInvalidOffer, err)
		}
		return "", fmt.Errorf("live: create answer: %w", err)
	}
	if !sdpMediaSectionSendable(answer.SDP, videoTr.Mid()) {
		return "", fmt.Errorf("%w: offer has no compatible %s codec", ErrInvalidOffer, videoMime)
	}

	gatherComplete := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		if errors.Is(err, webrtc.ErrUnsupportedCodec) {
			return "", fmt.Errorf("%w: %v", ErrInvalidOffer, err)
		}
		return "", fmt.Errorf("live: set local description: %w", err)
	}

	select {
	case <-gatherComplete:
	case <-viewerCtx.Done():
		if s.isClosed() {
			return "", ErrServiceClosed
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", viewerCtx.Err()
	}

	localDesc := pc.LocalDescription()
	if localDesc == nil || localDesc.SDP == "" {
		return "", errors.New("live: missing local description after gathering")
	}

	// Detach HTTP request cancellation before handing ownership to runViewer.
	if !stopAfter() {
		return "", ctx.Err()
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", ErrServiceClosed
	}
	if viewerCtx.Err() != nil {
		s.mu.Unlock()
		return "", viewerCtx.Err()
	}
	handedOff = true
	s.mu.Unlock()

	go s.runViewer(
		viewerCtx,
		v,
		buf,
		videoParams.Codec,
		audioMatched,
		videoTrack,
		audioTrack,
		pc,
		connectedCh,
	)

	return localDesc.SDP, nil
}

// ActiveViewers returns the number of currently active or negotiating viewers for cameraID.
func (s *Service) ActiveViewers(cameraID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.viewers[cameraID])
}

// DisconnectCamera closes and removes all active or negotiating viewers for cameraID.
func (s *Service) DisconnectCamera(cameraID string) {
	if cameraID == "" {
		return
	}
	s.mu.Lock()
	camViewers := s.viewers[cameraID]
	if len(camViewers) == 0 {
		s.mu.Unlock()
		return
	}
	active := make([]*viewer, 0, len(camViewers))
	for v := range camViewers {
		active = append(active, v)
	}
	delete(s.viewers, cameraID)
	s.mu.Unlock()

	closeViewers(active)
}

// Close stops all active viewers, closes their peer connections, and waits for
// all in-flight Offer calls and streaming goroutines to exit. Close is idempotent.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	var active []*viewer
	for camID, camViewers := range s.viewers {
		for v := range camViewers {
			active = append(active, v)
		}
		delete(s.viewers, camID)
	}
	s.mu.Unlock()

	closeViewers(active)
	s.wg.Wait()
}

func closeViewers(active []*viewer) {
	for _, v := range active {
		v.cancel()
		v.mu.Lock()
		pc := v.pc
		v.mu.Unlock()
		if pc != nil {
			_ = pc.Close()
		}
	}
}

func (s *Service) isClosed() bool {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	return closed
}

func (s *Service) removeViewer(v *viewer) {
	s.mu.Lock()
	if camViewers, ok := s.viewers[v.cameraID]; ok {
		delete(camViewers, v)
		if len(camViewers) == 0 {
			delete(s.viewers, v.cameraID)
		}
	}
	s.mu.Unlock()
	v.cancel()
}

func (s *Service) waitForParams(ctx context.Context, buf *ringbuf.Buffer) (media.Params, media.AudioParams, bool) {
	vp, ap := buf.LatestParams()
	if isSupportedVideoParams(vp) {
		return vp, ap, true
	}

	deadline := time.NewTimer(s.waitParamsTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(paramsPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return media.Params{}, media.AudioParams{}, false
		case <-deadline.C:
			vp, ap = buf.LatestParams()
			return vp, ap, isSupportedVideoParams(vp)
		case <-ticker.C:
			vp, ap = buf.LatestParams()
			if isSupportedVideoParams(vp) {
				return vp, ap, true
			}
		}
	}
}

func (s *Service) runViewer(
	ctx context.Context,
	v *viewer,
	buf *ringbuf.Buffer,
	videoCodec media.Codec,
	hasAudio bool,
	videoTrack *webrtc.TrackLocalStaticSample,
	audioTrack *webrtc.TrackLocalStaticSample,
	pc *webrtc.PeerConnection,
	connectedCh <-chan struct{},
) {
	defer s.wg.Done()

	var (
		unitCh     <-chan ringbuf.UnitEvent
		unsubUnits func()
		audioCh    <-chan ringbuf.AudioUnitEvent
		unsubAudio func()
	)
	defer func() {
		s.removeViewer(v)
		if unsubAudio != nil {
			unsubAudio()
		}
		if unsubUnits != nil {
			unsubUnits()
		}
		_ = pc.GracefulClose()
	}()

	select {
	case <-connectedCh:
	case <-ctx.Done():
		return
	}

	unitCh, unsubUnits = buf.SubscribeUnits(unitSubscriberDepth)
	if hasAudio && audioTrack != nil {
		audioCh, unsubAudio = buf.SubscribeAudio(audioSubscriberDepth)
	}

	var (
		lastSeq          uint64
		haveLastSeq      bool
		sentParams       bool
		needKeyframe     = true
		lastParams       media.Params
		lastVideoArrival time.Duration
		hasVideoArrival  bool
		lastAudioArrival time.Duration
		hasAudioArrival  bool
	)

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-unitCh:
			if !ok {
				return
			}
			if ev.Params.Codec != videoCodec {
				s.log.Info("live stream codec changed, closing viewer",
					slog.String("camera_id", v.cameraID),
					slog.String("from", videoCodec.String()),
					slog.String("to", ev.Params.Codec.String()))
				return
			}

			if haveLastSeq && ev.Seq != lastSeq+1 {
				needKeyframe = true
			}
			lastSeq = ev.Seq
			haveLastSeq = true

			if !sentParams || !ev.Params.Equal(lastParams) {
				needKeyframe = true
			}
			if !hasNonEmptyNALU(ev.Unit.NALUs) {
				continue
			}
			if needKeyframe && (!ev.Unit.Keyframe || !ev.Params.Complete()) {
				continue
			}

			includeParams := false
			if ev.Unit.Keyframe && ev.Params.Complete() {
				includeParams = true
				sentParams = true
				lastParams = cloneParams(ev.Params)
				needKeyframe = false
			}

			payload := formatAnnexB(ev.Params, ev.Unit, includeParams)
			if len(payload) == 0 {
				continue
			}

			dur := sampleDuration(ev.Unit.Arrival, lastVideoArrival, hasVideoArrival, defaultVideoSampleDuration)
			lastVideoArrival = ev.Unit.Arrival
			hasVideoArrival = true

			if s.beforeVideoWrite != nil {
				s.beforeVideoWrite(ctx, v.cameraID, v.id)
			}

			if err := videoTrack.WriteSample(pionmedia.Sample{
				Data:     payload,
				Duration: dur,
			}); err != nil {
				if ctx.Err() == nil {
					s.log.Debug("live video write failed",
						slog.String("camera_id", v.cameraID),
						slog.Any("err", err))
				}
				return
			}

		case aev, ok := <-audioCh:
			if !ok {
				audioCh = nil
				continue
			}
			if audioTrack == nil || len(aev.Unit.Payload) == 0 || aev.Params.Codec != media.Opus {
				continue
			}

			dur := sampleDuration(aev.Unit.Arrival, lastAudioArrival, hasAudioArrival, defaultAudioSampleDuration)
			lastAudioArrival = aev.Unit.Arrival
			hasAudioArrival = true

			if err := audioTrack.WriteSample(pionmedia.Sample{
				Data:     aev.Unit.Payload,
				Duration: dur,
			}); err != nil {
				if ctx.Err() == nil {
					s.log.Debug("live audio write failed",
						slog.String("camera_id", v.cameraID),
						slog.Any("err", err))
				}
				return
			}
		}
	}
}

func findTransceiverBySender(transceivers []*webrtc.RTPTransceiver, sender *webrtc.RTPSender) *webrtc.RTPTransceiver {
	if sender == nil {
		return nil
	}
	for _, tr := range transceivers {
		if tr.Sender() == sender {
			return tr
		}
	}
	return nil
}

func isSendableDirection(dir webrtc.RTPTransceiverDirection) bool {
	return dir == webrtc.RTPTransceiverDirectionSendonly || dir == webrtc.RTPTransceiverDirectionSendrecv
}

func sdpMediaSectionSendable(sdpText, mid string) bool {
	if mid == "" {
		return false
	}
	lines := strings.Split(strings.ReplaceAll(sdpText, "\r\n", "\n"), "\n")
	var currentMLine string
	var sectionLines []string
	checkSection := func() (matched bool, ok bool) {
		if currentMLine == "" {
			return false, false
		}
		hasMid := false
		active := false
		for _, l := range sectionLines {
			if l == "a=mid:"+mid {
				hasMid = true
			}
			if l == "a=sendonly" || l == "a=sendrecv" {
				active = true
			}
		}
		if !hasMid {
			return false, false
		}
		fields := strings.Fields(currentMLine)
		if len(fields) < 2 || fields[1] == "0" {
			return true, false
		}
		return true, active
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "m=") {
			if matched, ok := checkSection(); matched {
				return ok
			}
			currentMLine = line
			sectionLines = nil
			continue
		}
		if currentMLine != "" {
			sectionLines = append(sectionLines, line)
		}
	}
	_, ok := checkSection()
	return ok
}

func preferredVideoCodecs(videoMime string) []webrtc.RTPCodecParameters {
	feedback := []webrtc.RTCPFeedback{
		{Type: "goog-remb"},
		{Type: "ccm", Parameter: "fir"},
		{Type: "nack"},
		{Type: "nack", Parameter: "pli"},
	}
	switch videoMime {
	case webrtc.MimeTypeH264:
		return []webrtc.RTPCodecParameters{
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f", RTCPFeedback: feedback}, PayloadType: 102},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=102"}, PayloadType: 103},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f", RTCPFeedback: feedback}, PayloadType: 106},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=106"}, PayloadType: 107},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f", RTCPFeedback: feedback}, PayloadType: 127},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=127"}, PayloadType: 125},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=64001f", RTCPFeedback: feedback}, PayloadType: 112},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=112"}, PayloadType: 113},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=42001f", RTCPFeedback: feedback}, PayloadType: 104},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=104"}, PayloadType: 105},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=42e01f", RTCPFeedback: feedback}, PayloadType: 108},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=108"}, PayloadType: 109},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=4d001f", RTCPFeedback: feedback}, PayloadType: 39},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=39"}, PayloadType: 40},
		}
	case webrtc.MimeTypeH265:
		return []webrtc.RTPCodecParameters{
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH265, ClockRate: 90000, RTCPFeedback: feedback}, PayloadType: 116},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=116"}, PayloadType: 117},
		}
	default:
		return nil
	}
}

func isSupportedVideoParams(p media.Params) bool {
	return (p.Codec == media.H264 || p.Codec == media.H265) && p.Complete()
}

func videoMimeType(codec media.Codec) (string, bool) {
	switch codec {
	case media.H264:
		return webrtc.MimeTypeH264, true
	case media.H265:
		return webrtc.MimeTypeH265, true
	default:
		return "", false
	}
}

func hasNonEmptyNALU(nalus [][]byte) bool {
	for _, n := range nalus {
		if len(n) > 0 {
			return true
		}
	}
	return false
}

func formatAnnexB(p media.Params, u media.Unit, includeParams bool) []byte {
	var paramSets [][]byte
	if includeParams {
		var hasVPS, hasSPS, hasPPS bool
		for _, n := range u.NALUs {
			if len(n) == 0 {
				continue
			}
			typ := media.NALUType(p.Codec, n)
			switch p.Codec {
			case media.H265:
				switch typ {
				case 32:
					hasVPS = true
				case 33:
					hasSPS = true
				case 34:
					hasPPS = true
				}
			case media.H264:
				switch typ {
				case 7:
					hasSPS = true
				case 8:
					hasPPS = true
				}
			}
		}
		switch p.Codec {
		case media.H265:
			if !hasVPS && len(p.VPS) > 0 {
				paramSets = append(paramSets, p.VPS)
			}
			if !hasSPS && len(p.SPS) > 0 {
				paramSets = append(paramSets, p.SPS)
			}
			if !hasPPS && len(p.PPS) > 0 {
				paramSets = append(paramSets, p.PPS)
			}
		case media.H264:
			if !hasSPS && len(p.SPS) > 0 {
				paramSets = append(paramSets, p.SPS)
			}
			if !hasPPS && len(p.PPS) > 0 {
				paramSets = append(paramSets, p.PPS)
			}
		}
	}

	totalLen := 0
	for _, ps := range paramSets {
		totalLen += len(annexBStartCode) + len(ps)
	}
	for _, nalu := range u.NALUs {
		if len(nalu) > 0 {
			totalLen += len(annexBStartCode) + len(nalu)
		}
	}
	if totalLen == 0 {
		return nil
	}

	buf := make([]byte, 0, totalLen)
	for _, ps := range paramSets {
		buf = append(buf, annexBStartCode...)
		buf = append(buf, ps...)
	}
	for _, nalu := range u.NALUs {
		if len(nalu) > 0 {
			buf = append(buf, annexBStartCode...)
			buf = append(buf, nalu...)
		}
	}
	return buf
}

func sampleDuration(arrival, prevArrival time.Duration, hasPrev bool, defaultDur time.Duration) time.Duration {
	if !hasPrev {
		return defaultDur
	}
	d := arrival - prevArrival
	if d <= 0 {
		return defaultDur
	}
	if d < minSampleDuration {
		return minSampleDuration
	}
	if d > maxSampleDuration {
		return maxSampleDuration
	}
	return d
}

func cloneParams(p media.Params) media.Params {
	return media.Params{
		Codec: p.Codec,
		VPS:   bytes.Clone(p.VPS),
		SPS:   bytes.Clone(p.SPS),
		PPS:   bytes.Clone(p.PPS),
	}
}
