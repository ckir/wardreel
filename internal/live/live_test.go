package live

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func h264Params() media.Params {
	return media.Params{
		Codec: media.H264,
		SPS:   []byte{0x67, 0x42, 0x00, 0x1e, 0x95, 0xa8, 0x28, 0x28},
		PPS:   []byte{0x68, 0xce, 0x3c, 0x80},
	}
}

func h265Params() media.Params {
	return media.Params{
		Codec: media.H265,
		VPS:   []byte{0x40, 0x01, 0x0c, 0x01, 0xff, 0xff, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5d, 0x95, 0x98, 0x09},
		SPS:   []byte{0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5d, 0xa0, 0x02, 0x80, 0x80, 0x2d, 0x16, 0x59, 0x59, 0xa4, 0x93, 0x2b, 0x80},
		PPS:   []byte{0x44, 0x01, 0xc1, 0x73, 0xd1, 0x89},
	}
}

func h264Unit(arrival time.Duration, keyframe bool) media.Unit {
	nalu := []byte{0x41, 0x9a, 0x22, 0x11, 0x22, 0x33, 0x44, 0x55}
	if keyframe {
		nalu = []byte{0x65, 0x88, 0x84, 0x21, 0xaa, 0xbb, 0xcc, 0xdd}
	}
	return media.Unit{
		Arrival:  arrival,
		PTS:      int64(arrival.Seconds() * 90000),
		DTS:      int64(arrival.Seconds() * 90000),
		NALUs:    [][]byte{nalu},
		Keyframe: keyframe,
	}
}

func h265Unit(arrival time.Duration, keyframe bool) media.Unit {
	nalu := []byte{0x02, 0x01, 0xd0, 0x01, 0x22, 0x33, 0x44, 0x55}
	if keyframe {
		nalu = []byte{0x26, 0x01, 0xaf, 0x06, 0x11, 0x22, 0x33, 0x44}
	}
	return media.Unit{
		Arrival:  arrival,
		PTS:      int64(arrival.Seconds() * 90000),
		DTS:      int64(arrival.Seconds() * 90000),
		NALUs:    [][]byte{nalu},
		Keyframe: keyframe,
	}
}

func opusUnit(arrival time.Duration) media.AudioUnit {
	return media.AudioUnit{
		Arrival: arrival,
		PTS:     int64(arrival.Seconds() * 48000),
		Payload: []byte{0xf8, 0xff, 0xfe, 0x01, 0x02, 0x03, 0x04},
	}
}

type clientViewer struct {
	pc         *webrtc.PeerConnection
	videoPktCh chan *rtp.Packet
	audioPktCh chan *rtp.Packet
	mu         sync.Mutex
	videoMime  string
	audioMime  string
	trackCount int
	connected  chan struct{}
}

func dialClientViewer(t *testing.T, svc *Service, cameraID string, offerVideo, offerAudio bool) *clientViewer {
	t.Helper()

	me := &webrtc.MediaEngine{}
	if err := me.RegisterDefaultCodecs(); err != nil {
		t.Fatalf("RegisterDefaultCodecs: %v", err)
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(me))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection: %v", err)
	}

	cv := &clientViewer{
		pc:         pc,
		videoPktCh: make(chan *rtp.Packet, 32),
		audioPktCh: make(chan *rtp.Packet, 32),
		connected:  make(chan struct{}),
	}

	var connOnce sync.Once
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			connOnce.Do(func() { close(cv.connected) })
		}
	})

	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		mime := track.Codec().MimeType
		cv.mu.Lock()
		cv.trackCount++
		switch track.Kind() {
		case webrtc.RTPCodecTypeVideo:
			cv.videoMime = mime
		case webrtc.RTPCodecTypeAudio:
			cv.audioMime = mime
		}
		cv.mu.Unlock()

		target := cv.videoPktCh
		if track.Kind() == webrtc.RTPCodecTypeAudio {
			target = cv.audioPktCh
		}
		for {
			pkt, _, readErr := track.ReadRTP()
			if readErr != nil {
				return
			}
			select {
			case target <- pkt:
			default:
			}
		}
	})

	if offerVideo {
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			t.Fatalf("AddTransceiverFromKind(video): %v", err)
		}
	}
	if offerAudio {
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			t.Fatalf("AddTransceiverFromKind(audio): %v", err)
		}
	}

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer: %v", err)
	}
	gatherComplete := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatalf("SetLocalDescription: %v", err)
	}
	<-gatherComplete

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	answerSDP, err := svc.Offer(ctx, cameraID, pc.LocalDescription().SDP)
	if err != nil {
		_ = pc.Close()
		t.Fatalf("svc.Offer(%s): %v", cameraID, err)
	}

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  answerSDP,
	}); err != nil {
		_ = pc.Close()
		t.Fatalf("SetRemoteDescription: %v", err)
	}

	select {
	case <-cv.connected:
	case <-time.After(5 * time.Second):
		_ = pc.Close()
		t.Fatal("timed out waiting for WebRTC PeerConnection connected state")
	}

	return cv
}

func startStreamFeeder(buf *ringbuf.Buffer, codec media.Codec, withOpus bool) func() {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		var i int
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				arrival := time.Duration(i*25) * time.Millisecond
				key := i%4 == 0
				if codec == media.H265 {
					buf.Push(h265Unit(arrival, key))
				} else {
					buf.Push(h264Unit(arrival, key))
				}
				if withOpus {
					buf.PushAudio(opusUnit(arrival))
				}
				i++
			}
		}
	}()
	return func() {
		close(stop)
		wg.Wait()
	}
}

func TestLiveWebRTCH264VideoAndOpusAudio(t *testing.T) {
	t.Run("H264_Opus", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 1<<20)
		buf.SetParams(h264Params())
		buf.SetAudioParams(media.AudioParams{Codec: media.Opus, SampleRate: 48000, Channels: 1})

		svc := NewService(Options{
			BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
				if id == "cam-opus" {
					return buf, true
				}
				return nil, false
			},
			Log: discardLogger(),
		})
		defer svc.Close()

		stopFeed := startStreamFeeder(buf, media.H264, true)
		defer stopFeed()

		cv := dialClientViewer(t, svc, "cam-opus", true, true)
		defer cv.pc.Close()

		select {
		case pkt := <-cv.videoPktCh:
			if len(pkt.Payload) == 0 {
				t.Fatal("received empty video RTP payload")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for H.264 video RTP packet")
		}

		select {
		case pkt := <-cv.audioPktCh:
			if len(pkt.Payload) == 0 {
				t.Fatal("received empty Opus audio RTP payload")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Opus audio RTP packet")
		}

		cv.mu.Lock()
		defer cv.mu.Unlock()
		if !strings.EqualFold(cv.videoMime, webrtc.MimeTypeH264) {
			t.Fatalf("videoMime = %q, want %q", cv.videoMime, webrtc.MimeTypeH264)
		}
		if !strings.EqualFold(cv.audioMime, webrtc.MimeTypeOpus) {
			t.Fatalf("audioMime = %q, want %q", cv.audioMime, webrtc.MimeTypeOpus)
		}
		if cv.trackCount != 2 {
			t.Fatalf("trackCount = %d, want 2", cv.trackCount)
		}
	})

	t.Run("H264_AAC_VideoOnly", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 1<<20)
		buf.SetParams(h264Params())
		buf.SetAudioParams(media.AudioParams{
			Codec:      media.AAC,
			SampleRate: 48000,
			Channels:   2,
			Config:     []byte{0x11, 0x90},
		})

		svc := NewService(Options{
			BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
				if id == "cam-aac" {
					return buf, true
				}
				return nil, false
			},
			Log: discardLogger(),
		})
		defer svc.Close()

		stopFeed := startStreamFeeder(buf, media.H264, false)
		defer stopFeed()

		// Client offers both video and audio (like a browser), but camera has AAC
		// so server must negotiate video-only (Spec section 8.3).
		cv := dialClientViewer(t, svc, "cam-aac", true, true)
		defer cv.pc.Close()

		for range 3 {
			select {
			case pkt := <-cv.videoPktCh:
				if len(pkt.Payload) == 0 {
					t.Fatal("received empty video RTP payload")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for H.264 video RTP packet")
			}
		}

		select {
		case pkt := <-cv.audioPktCh:
			t.Fatalf("unexpected audio RTP packet on AAC camera: %+v", pkt.Header)
		case <-time.After(150 * time.Millisecond):
		}

		cv.mu.Lock()
		defer cv.mu.Unlock()
		if cv.trackCount != 1 {
			t.Fatalf("trackCount = %d, want 1 (video-only)", cv.trackCount)
		}
		if cv.audioMime != "" {
			t.Fatalf("audioMime = %q, want empty", cv.audioMime)
		}
	})

	t.Run("H265_Video", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 1<<20)
		buf.SetParams(h265Params())

		svc := NewService(Options{
			BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
				if id == "cam-h265" {
					return buf, true
				}
				return nil, false
			},
			Log: discardLogger(),
		})
		defer svc.Close()

		stopFeed := startStreamFeeder(buf, media.H265, false)
		defer stopFeed()

		cv := dialClientViewer(t, svc, "cam-h265", true, true)
		defer cv.pc.Close()

		select {
		case pkt := <-cv.videoPktCh:
			if len(pkt.Payload) == 0 {
				t.Fatal("received empty H.265 video RTP payload")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for H.265 video RTP packet")
		}

		cv.mu.Lock()
		defer cv.mu.Unlock()
		if !strings.EqualFold(cv.videoMime, webrtc.MimeTypeH265) {
			t.Fatalf("videoMime = %q, want %q", cv.videoMime, webrtc.MimeTypeH265)
		}
		if cv.trackCount != 1 {
			t.Fatalf("trackCount = %d, want 1", cv.trackCount)
		}
	})
}

func createDummyOfferSDP(t *testing.T) string {
	t.Helper()
	me := &webrtc.MediaEngine{}
	if err := me.RegisterDefaultCodecs(); err != nil {
		t.Fatalf("RegisterDefaultCodecs: %v", err)
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(me))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection: %v", err)
	}
	defer pc.Close()
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("AddTransceiverFromKind: %v", err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer: %v", err)
	}
	return offer.SDP
}

func TestLiveViewerCapAndSlowViewerIsolation(t *testing.T) {
	baseGoroutines := runtime.NumGoroutine()

	buf := ringbuf.New(10*time.Second, 1<<20)
	buf.SetParams(h264Params())
	emptyBuf := ringbuf.New(10*time.Second, 1<<20)

	svc := NewService(Options{
		BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
			switch id {
			case "cam1":
				return buf, true
			case "empty":
				return emptyBuf, true
			default:
				return nil, false
			}
		},
		WaitParamsTimeout: 100 * time.Millisecond,
		Log:               discardLogger(),
	})

	// Error paths: invalid offer, missing camera, timeout waiting for params.
	dummySDP := createDummyOfferSDP(t)
	if _, err := svc.Offer(context.Background(), "cam1", ""); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("empty offer err = %v, want ErrInvalidOffer", err)
	}
	if _, err := svc.Offer(context.Background(), "cam1", "not-an-sdp"); !errors.Is(err, ErrInvalidOffer) {
		t.Fatalf("malformed offer err = %v, want ErrInvalidOffer", err)
	}
	if _, err := svc.Offer(context.Background(), "missing", dummySDP); !errors.Is(err, ErrCameraUnavailable) {
		t.Fatalf("missing camera err = %v, want ErrCameraUnavailable", err)
	}
	if _, err := svc.Offer(context.Background(), "", dummySDP); !errors.Is(err, ErrCameraUnavailable) {
		t.Fatalf("empty cameraID err = %v, want ErrCameraUnavailable", err)
	}
	if _, err := svc.Offer(context.Background(), "empty", dummySDP); !errors.Is(err, ErrCameraUnavailable) {
		t.Fatalf("empty buffer timeout err = %v, want ErrCameraUnavailable", err)
	}
	if got := svc.ActiveViewers("empty"); got != 0 {
		t.Fatalf("ActiveViewers(empty) after failed offer = %d, want 0", got)
	}

	canceledCtx, cancelFn := context.WithCancel(context.Background())
	cancelFn()
	if _, err := svc.Offer(canceledCtx, "cam1", dummySDP); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}
	if got := svc.ActiveViewers("cam1"); got != 0 {
		t.Fatalf("ActiveViewers(cam1) after canceled Offer = %d, want 0", got)
	}

	// Nil BufferLookup must not panic.
	nilSvc := NewService(Options{Log: discardLogger()})
	if _, err := nilSvc.Offer(context.Background(), "cam1", dummySDP); !errors.Is(err, ErrCameraUnavailable) {
		t.Fatalf("nil BufferLookup err = %v, want ErrCameraUnavailable", err)
	}
	nilSvc.Close()

	stopFeed := startStreamFeeder(buf, media.H264, false)

	// Connect DefaultMaxViewersPerCamera (4) viewers.
	viewers := make([]*clientViewer, DefaultMaxViewersPerCamera)
	for i := range viewers {
		viewers[i] = dialClientViewer(t, svc, "cam1", true, false)
	}
	if got := svc.ActiveViewers("cam1"); got != DefaultMaxViewersPerCamera {
		t.Fatalf("ActiveViewers(cam1) = %d, want %d", got, DefaultMaxViewersPerCamera)
	}

	// 5th viewer must be rejected immediately with ErrViewerLimitReached.
	if _, err := svc.Offer(context.Background(), "cam1", dummySDP); !errors.Is(err, ErrViewerLimitReached) {
		t.Fatalf("5th viewer err = %v, want ErrViewerLimitReached", err)
	}

	// Closing one viewer releases its slot and allows a 5th viewer to connect.
	if err := viewers[0].pc.Close(); err != nil {
		t.Fatalf("close viewer 0: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for svc.ActiveViewers("cam1") >= DefaultMaxViewersPerCamera && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := svc.ActiveViewers("cam1"); got != DefaultMaxViewersPerCamera-1 {
		t.Fatalf("ActiveViewers(cam1) after close = %d, want %d", got, DefaultMaxViewersPerCamera-1)
	}

	replacement := dialClientViewer(t, svc, "cam1", true, false)
	viewers[0] = replacement
	select {
	case pkt := <-replacement.videoPktCh:
		if len(pkt.Payload) == 0 {
			t.Fatal("replacement viewer received empty RTP payload")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("replacement viewer timed out waiting for RTP packet")
	}

	// Slow consumer / burst isolation: stopping feeder, attaching an unread slow
	// subscriber to force ringbuf drops, and bursting 500 units into ringbuf must
	// never block Push, and active viewers must resync cleanly on the next keyframe.
	stopFeed()
	_, slowCancel := buf.SubscribeUnits(1)
	burstDone := make(chan struct{})
	go func() {
		defer close(burstDone)
		for i := range 500 {
			arrival := time.Duration(10_000+i*10) * time.Millisecond
			buf.Push(h264Unit(arrival, i%100 == 0))
		}
	}()
	select {
	case <-burstDone:
	case <-time.After(2 * time.Second):
		slowCancel()
		t.Fatal("ringbuf.Push blocked during burst with active WebRTC viewers")
	}
	slowCancel()
	if drops := buf.Stats().UnitDropped; drops == 0 {
		t.Fatal("expected ringbuf UnitDropped > 0 after slow-subscriber burst")
	}

	// Wait briefly for viewers to process the burst/drop, drain stale RTP packets,
	// push a P-frame (which must be skipped across the drop) then a keyframe, and
	// confirm delivery resumes on the keyframe.
	time.Sleep(50 * time.Millisecond)
	for len(replacement.videoPktCh) > 0 {
		<-replacement.videoPktCh
	}
	buf.Push(h264Unit(20*time.Second, false))
	select {
	case pkt := <-replacement.videoPktCh:
		t.Fatalf("unexpected non-keyframe RTP packet delivered after drop: seq=%d", pkt.SequenceNumber)
	case <-time.After(80 * time.Millisecond):
	}
	buf.Push(h264Unit(20*time.Second+33*time.Millisecond, true))
	select {
	case pkt := <-replacement.videoPktCh:
		if len(pkt.Payload) == 0 {
			t.Fatal("received empty RTP payload after burst")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("viewer did not recover on keyframe after burst")
	}

	// Close service (idempotent) and verify ErrServiceClosed and viewer cleanup.
	svc.Close()
	svc.Close()

	if got := svc.ActiveViewers("cam1"); got != 0 {
		t.Fatalf("ActiveViewers(cam1) after Close = %d, want 0", got)
	}
	if _, err := svc.Offer(context.Background(), "cam1", dummySDP); !errors.Is(err, ErrServiceClosed) {
		t.Fatalf("Offer after Close err = %v, want ErrServiceClosed", err)
	}

	for _, v := range viewers {
		_ = v.pc.Close()
	}

	// Allow pion background goroutines to settle and verify no sustained leak.
	leakDeadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > baseGoroutines+6 && time.Now().Before(leakDeadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if diff := runtime.NumGoroutine() - baseGoroutines; diff > 10 {
		t.Fatalf("goroutine count elevated after Close: base=%d now=%d (diff=%d)", baseGoroutines, runtime.NumGoroutine(), diff)
	}
}
