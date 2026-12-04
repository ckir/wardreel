package live

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/ringbuf"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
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

func h264ParamsUpdated() media.Params {
	return media.Params{
		Codec: media.H264,
		SPS:   []byte{0x67, 0x42, 0x00, 0x1f, 0x95, 0xa8, 0x14, 0x01},
		PPS:   []byte{0x68, 0xce, 0x38, 0x80},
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
	answerSDP  string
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
		videoPktCh: make(chan *rtp.Packet, 256),
		audioPktCh: make(chan *rtp.Packet, 128),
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
	cv.answerSDP = answerSDP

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

func assertLANHostOnlyAnswerSDP(t *testing.T, answerSDP string) {
	t.Helper()
	if !strings.Contains(answerSDP, " typ host") {
		t.Fatalf("answer SDP missing LAN host ICE candidate:\n%s", answerSDP)
	}
	if strings.Contains(answerSDP, " typ srflx") || strings.Contains(answerSDP, " typ relay") {
		t.Fatalf("answer SDP unexpectedly contains STUN/TURN candidate:\n%s", answerSDP)
	}
}

func assertAudioSectionInactive(t *testing.T, answerSDP string) {
	t.Helper()
	lines := strings.Split(strings.ReplaceAll(answerSDP, "\r\n", "\n"), "\n")
	inAudio := false
	var audioLines []string
	for _, line := range lines {
		if strings.HasPrefix(line, "m=") {
			inAudio = strings.HasPrefix(line, "m=audio ")
		}
		if inAudio {
			audioLines = append(audioLines, line)
		}
	}
	if len(audioLines) == 0 {
		t.Fatalf("expected m=audio section in answer SDP:\n%s", answerSDP)
	}
	audioSection := strings.Join(audioLines, "\n")
	if strings.Contains(audioSection, "a=sendonly") ||
		strings.Contains(audioSection, "a=sendrecv") ||
		strings.Contains(audioSection, "a=recvonly") {
		t.Fatalf("unmatched m=audio section must not be active/sendonly:\n%s", audioSection)
	}
	if !strings.HasPrefix(audioLines[0], "m=audio 0 ") && !strings.Contains(audioSection, "a=inactive") {
		t.Fatalf("unmatched m=audio section must be a=inactive or port 0:\n%s", audioSection)
	}
}

func splitAnnexBNALUs(data []byte) [][]byte {
	startCode := []byte{0x00, 0x00, 0x00, 0x01}
	var nalus [][]byte
	for len(data) > 0 {
		idx := bytes.Index(data, startCode)
		if idx < 0 {
			break
		}
		rest := data[idx+len(startCode):]
		next := bytes.Index(rest, startCode)
		if next < 0 {
			if len(rest) > 0 {
				nalus = append(nalus, rest)
			}
			break
		}
		if next > 0 {
			nalus = append(nalus, rest[:next])
		}
		data = rest[next:]
	}
	return nalus
}

func depacketizeH264NALUs(t *testing.T, pkt *rtp.Packet) [][]byte {
	t.Helper()
	var depkt codecs.H264Packet
	out, err := depkt.Unmarshal(pkt.Payload)
	if err != nil {
		t.Fatalf("H264Packet.Unmarshal: %v", err)
	}
	return splitAnnexBNALUs(out)
}

func depacketizeH265NALUs(t *testing.T, pkt *rtp.Packet) [][]byte {
	t.Helper()
	var depkt codecs.H265Depacketizer
	out, err := depkt.Unmarshal(pkt.Payload)
	if err != nil {
		t.Fatalf("H265Depacketizer.Unmarshal: %v", err)
	}
	return splitAnnexBNALUs(out)
}

func containsNALU(nalus [][]byte, want []byte) bool {
	for _, n := range nalus {
		if bytes.Equal(n, want) {
			return true
		}
	}
	return false
}

func waitForVideoStreamReady(t *testing.T, buf *ringbuf.Buffer, codec media.Codec, pktCh chan *rtp.Packet) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		arrival := time.Duration(i*20) * time.Millisecond
		if codec == media.H265 {
			buf.Push(h265Unit(arrival, true))
		} else {
			buf.Push(h264Unit(arrival, true))
		}
		select {
		case <-pktCh:
			// Drain any duplicate warmup packets before deterministic assertions.
			time.Sleep(20 * time.Millisecond)
			for len(pktCh) > 0 {
				<-pktCh
			}
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatal("timed out waiting for server viewer subscription to deliver warmup RTP packet")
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
		p1 := h264Params()
		buf.SetParams(p1)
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

		cv := dialClientViewer(t, svc, "cam-opus", true, true)
		defer cv.pc.Close()
		assertLANHostOnlyAnswerSDP(t, cv.answerSDP)

		// Push warmup keyframes until server runViewer completes post-connect subscription
		// and delivers the first RTP packet.
		waitForVideoStreamReady(t, buf, media.H264, cv.videoPktCh)

		// Push two distinct tagged keyframes separated by a tagged P-frame and verify
		// SPS/PPS are prepended on EVERY keyframe, not only the first.
		idr1 := []byte{0x65, 0x88, 0x84, 0x21, 0x11, 0x11}
		pFrame1 := []byte{0x41, 0x9a, 0x22, 0x11, 0x12}
		idr2 := []byte{0x65, 0x88, 0x84, 0x21, 0x22, 0x22}
		buf.Push(media.Unit{Arrival: 1000 * time.Millisecond, PTS: 90000, DTS: 90000, NALUs: [][]byte{idr1}, Keyframe: true})
		buf.Push(media.Unit{Arrival: 1025 * time.Millisecond, PTS: 92250, DTS: 92250, NALUs: [][]byte{pFrame1}})
		buf.Push(media.Unit{Arrival: 1050 * time.Millisecond, PTS: 94500, DTS: 94500, NALUs: [][]byte{idr2}, Keyframe: true})
		buf.PushAudio(opusUnit(1000 * time.Millisecond))

		var received [][]byte
		idrCount := 0
		spsCount := 0
		ppsCount := 0
		var gotIDR1, gotPFrame1, gotIDR2 bool
		deadline := time.After(5 * time.Second)
		for !gotIDR1 || !gotPFrame1 || !gotIDR2 || spsCount < 2 || ppsCount < 2 {
			select {
			case pkt := <-cv.videoPktCh:
				for _, nalu := range depacketizeH264NALUs(t, pkt) {
					received = append(received, nalu)
					switch nalu[0] & 0x1f {
					case 7:
						if bytes.Equal(nalu, p1.SPS) {
							spsCount++
						}
					case 8:
						if bytes.Equal(nalu, p1.PPS) {
							ppsCount++
						}
					case 5:
						idrCount++
						if bytes.Equal(nalu, idr1) {
							gotIDR1 = true
						}
						if bytes.Equal(nalu, idr2) {
							gotIDR2 = true
						}
					case 1:
						if bytes.Equal(nalu, pFrame1) {
							gotPFrame1 = true
						}
					}
				}
			case <-deadline:
				t.Fatalf("timed out waiting for 2 tagged H.264 keyframes with SPS/PPS; got sps=%d pps=%d idr=%d idr1=%v p1=%v idr2=%v total=%d",
					spsCount, ppsCount, idrCount, gotIDR1, gotPFrame1, gotIDR2, len(received))
			}
		}

		// Now change parameter sets, push a tagged P-frame (0xde, must be skipped),
		// then a tagged keyframe (idr3) and tagged P-frame (0xdf, must arrive).
		p2 := h264ParamsUpdated()
		skippedP := []byte{0x41, 0x9a, 0xde, 0xde}
		idr3 := []byte{0x65, 0x88, 0x84, 0x21, 0x33, 0x33}
		postP2 := []byte{0x41, 0x9a, 0xdf, 0xdf}
		buf.SetParams(p2)
		buf.Push(media.Unit{Arrival: 1075 * time.Millisecond, PTS: 96750, DTS: 96750, NALUs: [][]byte{skippedP}})
		buf.Push(media.Unit{Arrival: 1100 * time.Millisecond, PTS: 99000, DTS: 99000, NALUs: [][]byte{idr3}, Keyframe: true})
		buf.Push(media.Unit{Arrival: 1125 * time.Millisecond, PTS: 101250, DTS: 101250, NALUs: [][]byte{postP2}})

		var gotUpdatedSPS, gotUpdatedPPS, gotIDR3, gotPostP2 bool
		deadline = time.After(5 * time.Second)
		for !gotUpdatedSPS || !gotUpdatedPPS || !gotIDR3 || !gotPostP2 {
			select {
			case pkt := <-cv.videoPktCh:
				nalus := depacketizeH264NALUs(t, pkt)
				if containsNALU(nalus, skippedP) {
					t.Fatalf("received post-SetParams skipped P-frame %x before keyframe", skippedP)
				}
				if containsNALU(nalus, p2.SPS) {
					gotUpdatedSPS = true
				}
				if containsNALU(nalus, p2.PPS) {
					gotUpdatedPPS = true
				}
				if containsNALU(nalus, idr3) {
					gotIDR3 = true
				}
				if containsNALU(nalus, postP2) {
					gotPostP2 = true
				}
			case <-deadline:
				t.Fatalf("timed out waiting for updated SPS/PPS/IDR/P (sps=%v pps=%v idr3=%v postP2=%v)",
					gotUpdatedSPS, gotUpdatedPPS, gotIDR3, gotPostP2)
			}
		}

		select {
		case pkt := <-cv.audioPktCh:
			if len(pkt.Payload) == 0 {
				t.Fatal("received empty Opus audio RTP payload")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Opus audio RTP packet")
		}

		// Pushing a non-Opus AudioUnitEvent must be ignored without closing or corrupting Opus track.
		buf.SetAudioParams(media.AudioParams{Codec: media.AAC, SampleRate: 48000, Channels: 2, Config: []byte{0x11, 0x90}})
		buf.PushAudio(media.AudioUnit{Arrival: 150 * time.Millisecond, Payload: []byte{0xaa, 0xbb}})
		select {
		case pkt := <-cv.audioPktCh:
			t.Fatalf("unexpected RTP packet emitted for non-Opus audio unit: %v", pkt.Payload)
		case <-time.After(80 * time.Millisecond):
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

		// Client offers both video and audio (like a browser), but camera has AAC
		// so server must negotiate video-only with inactive audio m-line (Spec 8.3).
		cv := dialClientViewer(t, svc, "cam-aac", true, true)
		defer cv.pc.Close()
		assertLANHostOnlyAnswerSDP(t, cv.answerSDP)
		assertAudioSectionInactive(t, cv.answerSDP)

		stopFeed := startStreamFeeder(buf, media.H264, false)
		defer stopFeed()

		for range 3 {
			select {
			case pkt := <-cv.videoPktCh:
				if len(depacketizeH264NALUs(t, pkt)) == 0 {
					t.Fatal("received video RTP packet with zero depacketized NALUs")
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
		p := h265Params()
		buf.SetParams(p)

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

		cv := dialClientViewer(t, svc, "cam-h265", true, true)
		defer cv.pc.Close()
		assertLANHostOnlyAnswerSDP(t, cv.answerSDP)
		assertAudioSectionInactive(t, cv.answerSDP)

		waitForVideoStreamReady(t, buf, media.H265, cv.videoPktCh)

		buf.Push(h265Unit(1000*time.Millisecond, true))
		buf.Push(h265Unit(1025*time.Millisecond, true))

		var vpsCount, spsCount, ppsCount, idrCount int
		deadline := time.After(5 * time.Second)
		for vpsCount < 2 || spsCount < 2 || ppsCount < 2 || idrCount < 2 {
			select {
			case pkt := <-cv.videoPktCh:
				for _, nalu := range depacketizeH265NALUs(t, pkt) {
					if len(nalu) < 2 {
						continue
					}
					naluType := (nalu[0] >> 1) & 0x3f
					switch naluType {
					case 32:
						if bytes.Equal(nalu, p.VPS) {
							vpsCount++
						}
					case 33:
						if bytes.Equal(nalu, p.SPS) {
							spsCount++
						}
					case 34:
						if bytes.Equal(nalu, p.PPS) {
							ppsCount++
						}
					case 19:
						idrCount++
					}
				}
			case <-deadline:
				t.Fatalf("timed out waiting for 2 H.265 keyframes with VPS/SPS/PPS; got vps=%d sps=%d pps=%d idr=%d",
					vpsCount, spsCount, ppsCount, idrCount)
			}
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

	// Error paths: invalid offer, missing camera, canceled ctx, timeout waiting for params.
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

	// Concurrent Offer race at MaxViewersPerCamera = 4: 8 concurrent Offers must
	// result in exactly 4 succeeding and 4 returning ErrViewerLimitReached.
	raceSvc := NewService(Options{
		BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
			if id == "cam1" {
				return buf, true
			}
			return nil, false
		},
		Log: discardLogger(),
	})
	const raceOffers = 8
	var raceWG sync.WaitGroup
	raceErrs := make(chan error, raceOffers)
	for range raceOffers {
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := raceSvc.Offer(ctx, "cam1", dummySDP)
			raceErrs <- err
		}()
	}
	raceWG.Wait()
	close(raceErrs)
	var raceOK, raceLimit int
	for err := range raceErrs {
		switch {
		case err == nil:
			raceOK++
		case errors.Is(err, ErrViewerLimitReached):
			raceLimit++
		default:
			t.Fatalf("unexpected concurrent Offer error: %v", err)
		}
	}
	if raceOK != DefaultMaxViewersPerCamera || raceLimit != raceOffers-DefaultMaxViewersPerCamera {
		t.Fatalf("concurrent Offer counts: ok=%d limit=%d, want ok=%d limit=%d",
			raceOK, raceLimit, DefaultMaxViewersPerCamera, raceOffers-DefaultMaxViewersPerCamera)
	}
	raceSvc.Close()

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

	// Real slow-subscriber isolation: stop feeder, attach an unread slow
	// subscriber (depth 1) alongside the active healthy WebRTC viewer, push an
	// initial keyframe, then push 120 continuous NON-KEYFRAME units while
	// draining RTP packets on the healthy viewer. Even as the slow subscriber
	// drops >100 units, the healthy viewer must receive non-keyframe P-frames
	// contiguously without dropping frames or stalling.
	stopFeed()
	for len(replacement.videoPktCh) > 0 {
		<-replacement.videoPktCh
	}

	_, slowCancel := buf.SubscribeUnits(1)
	defer slowCancel()

	// Seed one keyframe so the healthy viewer is active in P-frame streaming state.
	buf.Push(h264Unit(10*time.Second, true))
	select {
	case <-replacement.videoPktCh:
	case <-time.After(5 * time.Second):
		t.Fatal("healthy viewer did not receive initial keyframe")
	}
	for len(replacement.videoPktCh) > 0 {
		<-replacement.videoPktCh
	}

	dropsBefore := buf.Stats().UnitDropped
	const nonKeyCount = 120
	pushDone := make(chan struct{})
	go func() {
		defer close(pushDone)
		for i := range nonKeyCount {
			arrival := 10*time.Second + time.Duration(i+1)*10*time.Millisecond
			buf.Push(h264Unit(arrival, false))
			time.Sleep(2 * time.Millisecond)
		}
	}()

	pFramesReceived := 0
	readDeadline := time.After(5 * time.Second)
	for pFramesReceived < nonKeyCount {
		select {
		case pkt := <-replacement.videoPktCh:
			for _, nalu := range depacketizeH264NALUs(t, pkt) {
				if nalu[0]&0x1f == 1 {
					pFramesReceived++
				}
			}
		case <-readDeadline:
			t.Fatalf("healthy viewer stalled or dropped P-frames due to slow subscriber: got %d/%d",
				pFramesReceived, nonKeyCount)
		}
	}
	<-pushDone

	if dropsAfter := buf.Stats().UnitDropped; dropsAfter-dropsBefore < nonKeyCount-1 {
		t.Fatalf("expected slow subscriber to drop >=%d units, got %d", nonKeyCount-1, dropsAfter-dropsBefore)
	}

	// Verify Close() waits for an in-flight Offer waiting on params and cancels it cleanly.
	lookupEntered := make(chan struct{})
	var lookupOnce sync.Once
	slowWaitSvc := NewService(Options{
		BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
			if id == "empty" {
				lookupOnce.Do(func() { close(lookupEntered) })
				return emptyBuf, true
			}
			return nil, false
		},
		WaitParamsTimeout: 5 * time.Second,
		Log:               discardLogger(),
	})
	inFlightDone := make(chan error, 1)
	go func() {
		_, err := slowWaitSvc.Offer(context.Background(), "empty", dummySDP)
		inFlightDone <- err
	}()
	<-lookupEntered
	closeDone := make(chan struct{})
	go func() {
		slowWaitSvc.Close()
		close(closeDone)
	}()
	select {
	case err := <-inFlightDone:
		if !errors.Is(err, ErrServiceClosed) {
			t.Fatalf("in-flight Offer during Close err = %v, want ErrServiceClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight Offer did not abort promptly on Service.Close")
	}
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Service.Close did not return promptly after in-flight Offer aborted")
	}

	// Close main service (idempotent) and verify ErrServiceClosed and viewer cleanup.
	svc.Close()
	svc.Close()

	if got := svc.ActiveViewers("cam1"); got != 0 {
		t.Fatalf("ActiveViewers(cam1) after Close = %d, want 0", got)
	}
	if _, err := svc.Offer(context.Background(), "cam1", dummySDP); !errors.Is(err, ErrServiceClosed) {
		t.Fatalf("Offer after Close err = %v, want ErrServiceClosed", err)
	}

	for _, v := range viewers {
		_ = v.pc.GracefulClose()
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

func TestLiveSlowWebRTCViewerOwnSeqGapIsolation(t *testing.T) {
	buf := ringbuf.New(10*time.Second, 1<<20)
	p := h264Params()
	buf.SetParams(p)

	svc := NewService(Options{
		BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
			if id == "cam-gap" {
				return buf, true
			}
			return nil, false
		},
		Log: discardLogger(),
	})
	defer svc.Close()

	var (
		armed        atomic.Bool
		slowCalls    atomic.Int32
		slowBlocked  = make(chan struct{})
		slowGate     = make(chan struct{})
		slowCaughtUp = make(chan struct{})
		blockOnce    sync.Once
		caughtOnce   sync.Once
	)

	// Viewer 1 is fast; viewer 2 is gated after armed=true on its first write
	// so its own 64-unit ringbuf subscription channel overflows while viewer 1
	// continues receiving every unit without interruption.
	svc.beforeVideoWrite = func(ctx context.Context, _ string, viewerID uint64) {
		if viewerID != 2 || !armed.Load() {
			return
		}
		n := slowCalls.Add(1)
		if n == 1 {
			blockOnce.Do(func() { close(slowBlocked) })
			select {
			case <-slowGate:
			case <-ctx.Done():
			}
			return
		}
		// 1 gated write (P1) + 64 buffered pre-drop P-frames (P2..P65) = 65 writes.
		if n >= 65 {
			caughtOnce.Do(func() { close(slowCaughtUp) })
		}
	}

	fastClient := dialClientViewer(t, svc, "cam-gap", true, false)
	defer fastClient.pc.Close()
	waitForVideoStreamReady(t, buf, media.H264, fastClient.videoPktCh)

	slowClient := dialClientViewer(t, svc, "cam-gap", true, false)
	defer slowClient.pc.Close()
	waitForVideoStreamReady(t, buf, media.H264, slowClient.videoPktCh)

	for len(fastClient.videoPktCh) > 0 {
		<-fastClient.videoPktCh
	}
	for len(slowClient.videoPktCh) > 0 {
		<-slowClient.videoPktCh
	}

	taggedP := func(arrival time.Duration, tag byte) media.Unit {
		return media.Unit{
			Arrival: arrival,
			PTS:     int64(arrival.Seconds() * 90000),
			DTS:     int64(arrival.Seconds() * 90000),
			NALUs:   [][]byte{{0x41, 0x9a, tag, 0x11, 0x22, 0x33}},
		}
	}

	armed.Store(true)

	// Push P1 (blocks viewer 2 in beforeVideoWrite before WriteSample).
	buf.Push(taggedP(1000*time.Millisecond, 1))
	select {
	case <-slowBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow viewer to block in beforeVideoWrite")
	}

	// Push 70 more tagged P-frames (P2..P71), exceeding unitSubscriberDepth (64).
	// Wait for fastClient to receive each frame so fastClient never overflows its
	// own 64-slot channel, while slowClient remains blocked on P1 and drops P66..P71.
	dropsBefore := buf.Stats().UnitDropped
	for i := 2; i <= 71; i++ {
		tag := byte(i)
		pushDone := make(chan struct{})
		go func(arrival time.Duration, tag byte) {
			defer close(pushDone)
			buf.Push(taggedP(arrival, tag))
		}(time.Duration(1000+i*10)*time.Millisecond, tag)
		select {
		case <-pushDone:
		case <-time.After(2 * time.Second):
			close(slowGate)
			t.Fatalf("ringbuf.Push(%d) blocked while slow WebRTC viewer was stalled", i)
		}

		gotTag := false
		waitTag := time.After(5 * time.Second)
		for !gotTag {
			select {
			case pkt := <-fastClient.videoPktCh:
				for _, nalu := range depacketizeH264NALUs(t, pkt) {
					if nalu[0]&0x1f == 1 && len(nalu) >= 3 && nalu[2] == tag {
						gotTag = true
					}
				}
			case <-waitTag:
				close(slowGate)
				t.Fatalf("fast viewer missed P-frame tag %d while slow viewer stalled", tag)
			}
		}
	}
	if drops := buf.Stats().UnitDropped - dropsBefore; drops < 6 {
		close(slowGate)
		t.Fatalf("expected >=6 dropped units on slow viewer channel, got %d", drops)
	}

	// Unblock slow viewer and wait until it finishes draining P1..P65.
	close(slowGate)
	select {
	case <-slowCaughtUp:
	case <-time.After(5 * time.Second):
		t.Fatal("slow viewer did not drain pre-drop buffered units")
	}
	for len(slowClient.videoPktCh) > 0 {
		<-slowClient.videoPktCh
	}

	// Push a tagged post-gap P-frame (0xfe) followed by a tagged recovery keyframe (0xaa).
	const postGapTag byte = 0xfe
	buf.Push(taggedP(2000*time.Millisecond, postGapTag))
	recoveryIDR := []byte{0x65, 0x88, 0xaa, 0xbb, 0xcc, 0xdd}
	buf.Push(media.Unit{
		Arrival:  2033 * time.Millisecond,
		PTS:      int64((2033 * time.Millisecond).Seconds() * 90000),
		DTS:      int64((2033 * time.Millisecond).Seconds() * 90000),
		NALUs:    [][]byte{recoveryIDR},
		Keyframe: true,
	})

	// Fast viewer must receive BOTH the post-gap P-frame and the recovery keyframe.
	var fastGotPostGapP, fastGotRecoveryIDR bool
	fastDeadline := time.After(5 * time.Second)
	for !fastGotPostGapP || !fastGotRecoveryIDR {
		select {
		case pkt := <-fastClient.videoPktCh:
			for _, nalu := range depacketizeH264NALUs(t, pkt) {
				if nalu[0]&0x1f == 1 && len(nalu) >= 3 && nalu[2] == postGapTag {
					fastGotPostGapP = true
				}
				if bytes.Equal(nalu, recoveryIDR) {
					fastGotRecoveryIDR = true
				}
			}
		case <-fastDeadline:
			t.Fatalf("fast viewer missing post-burst units: postGapP=%v recoveryIDR=%v",
				fastGotPostGapP, fastGotRecoveryIDR)
		}
	}

	// Slow viewer must DROP the post-gap P-frame across its Seq gap and resume
	// on the recovery keyframe with SPS and PPS prepended.
	var slowGotSPS, slowGotPPS, slowGotRecoveryIDR bool
	slowDeadline := time.After(5 * time.Second)
	for !slowGotSPS || !slowGotPPS || !slowGotRecoveryIDR {
		select {
		case pkt := <-slowClient.videoPktCh:
			for _, nalu := range depacketizeH264NALUs(t, pkt) {
				if nalu[0]&0x1f == 1 && len(nalu) >= 3 && nalu[2] == postGapTag {
					t.Fatalf("slow viewer emitted post-gap P-frame %#x before recovery keyframe", postGapTag)
				}
				if bytes.Equal(nalu, p.SPS) {
					slowGotSPS = true
				}
				if bytes.Equal(nalu, p.PPS) {
					slowGotPPS = true
				}
				if bytes.Equal(nalu, recoveryIDR) {
					slowGotRecoveryIDR = true
				}
			}
		case <-slowDeadline:
			t.Fatalf("slow viewer did not recover on keyframe with SPS/PPS: sps=%v pps=%v idr=%v",
				slowGotSPS, slowGotPPS, slowGotRecoveryIDR)
		}
	}
	_ = slowClient.pc.GracefulClose()
	_ = fastClient.pc.GracefulClose()
}

func createCustomOfferSDP(t *testing.T, vp8Only bool, videoDir *webrtc.RTPTransceiverDirection, withAudio bool) string {
	t.Helper()
	me := &webrtc.MediaEngine{}
	if vp8Only {
		if err := me.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000},
			PayloadType:        96,
		}, webrtc.RTPCodecTypeVideo); err != nil {
			t.Fatalf("RegisterCodec(VP8): %v", err)
		}
	} else if err := me.RegisterDefaultCodecs(); err != nil {
		t.Fatalf("RegisterDefaultCodecs: %v", err)
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(me))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection: %v", err)
	}
	defer pc.GracefulClose()

	if videoDir != nil {
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
			Direction: *videoDir,
		}); err != nil {
			t.Fatalf("AddTransceiverFromKind(video): %v", err)
		}
	}
	if withAudio {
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
	return offer.SDP
}

func TestLiveOfferValidationInBandParamsOpusClampingAndLifecycle(t *testing.T) {
	t.Run("RejectInvalidVideoOffersWithoutSlotLeak", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 1<<20)
		buf.SetParams(h264Params())
		buf.SetAudioParams(media.AudioParams{Codec: media.Opus, SampleRate: 48000, Channels: 2})

		svc := NewService(Options{
			BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
				if id == "cam" {
					return buf, true
				}
				return nil, false
			},
			Log: discardLogger(),
		})
		defer svc.Close()

		// Audio-only offer.
		audioOnlySDP := createCustomOfferSDP(t, false, nil, true)
		if _, err := svc.Offer(context.Background(), "cam", audioOnlySDP); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("audio-only offer err = %v, want ErrInvalidOffer", err)
		}

		// sendonly video offer (client offers to send, not receive).
		sendOnly := webrtc.RTPTransceiverDirectionSendonly
		sendOnlySDP := createCustomOfferSDP(t, false, &sendOnly, false)
		if _, err := svc.Offer(context.Background(), "cam", sendOnlySDP); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("sendonly video offer err = %v, want ErrInvalidOffer", err)
		}

		// VP8-only offer against H.264 camera.
		recvOnly := webrtc.RTPTransceiverDirectionRecvonly
		vp8OnlySDP := createCustomOfferSDP(t, true, &recvOnly, false)
		if _, err := svc.Offer(context.Background(), "cam", vp8OnlySDP); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("VP8-only offer err = %v, want ErrInvalidOffer", err)
		}

		if got := svc.ActiveViewers("cam"); got != 0 {
			t.Fatalf("ActiveViewers(cam) = %d after rejected offers, want 0", got)
		}
	})

	t.Run("InBandParamDedupAndEmptyNALUGating_H264", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 1<<20)
		p1 := h264Params()
		p2 := h264ParamsUpdated()
		buf.SetParams(p1)

		svc := NewService(Options{
			BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
				if id == "cam" {
					return buf, true
				}
				return nil, false
			},
			Log: discardLogger(),
		})
		defer svc.Close()

		cv := dialClientViewer(t, svc, "cam", true, false)
		defer cv.pc.GracefulClose()
		waitForVideoStreamReady(t, buf, media.H264, cv.videoPktCh)

		// In-band [SEI, SPS, PPS, IDR] must emit exactly 1 SPS and 1 PPS (no duplication).
		sei := []byte{0x06, 0x05, 0x01, 0xaa}
		idr := []byte{0x65, 0x88, 0x84, 0x21, 0x55, 0x66}
		buf.Push(media.Unit{
			Arrival:  500 * time.Millisecond,
			PTS:      45000,
			DTS:      45000,
			NALUs:    [][]byte{sei, p1.SPS, p1.PPS, idr},
			Keyframe: true,
		})

		var spsCount, ppsCount int
		var gotSEI, gotIDR bool
		deadline := time.After(5 * time.Second)
		for !gotSEI || !gotIDR {
			select {
			case pkt := <-cv.videoPktCh:
				for _, nalu := range depacketizeH264NALUs(t, pkt) {
					switch {
					case bytes.Equal(nalu, p1.SPS):
						spsCount++
					case bytes.Equal(nalu, p1.PPS):
						ppsCount++
					case bytes.Equal(nalu, sei):
						gotSEI = true
					case bytes.Equal(nalu, idr):
						gotIDR = true
					}
				}
			case <-deadline:
				t.Fatalf("timed out waiting for in-band H.264 keyframe: gotSEI=%v gotIDR=%v sps=%d pps=%d",
					gotSEI, gotIDR, spsCount, ppsCount)
			}
		}
		// Give any trailing aggregated/extra packet a brief moment to arrive before asserting count == 1.
		time.Sleep(30 * time.Millisecond)
		for len(cv.videoPktCh) > 0 {
			for _, nalu := range depacketizeH264NALUs(t, <-cv.videoPktCh) {
				if bytes.Equal(nalu, p1.SPS) {
					spsCount++
				}
				if bytes.Equal(nalu, p1.PPS) {
					ppsCount++
				}
			}
		}
		if spsCount != 1 || ppsCount != 1 {
			t.Fatalf("in-band H.264 keyframe emitted sps=%d pps=%d, want 1 and 1", spsCount, ppsCount)
		}

		// Degenerate empty-NALU keyframe after SetParams(p2) must NOT clear keyframe
		// gating: a subsequent tagged P-frame (0xee) must be skipped until a real keyframe.
		buf.SetParams(p2)
		buf.Push(media.Unit{
			Arrival:  600 * time.Millisecond,
			PTS:      54000,
			DTS:      54000,
			NALUs:    [][]byte{{}},
			Keyframe: true,
		})
		buf.Push(media.Unit{
			Arrival: 633 * time.Millisecond,
			PTS:     57000,
			DTS:     57000,
			NALUs:   [][]byte{{0x41, 0x9a, 0xee, 0x11}},
		})
		select {
		case pkt := <-cv.videoPktCh:
			t.Fatalf("unexpected RTP packet emitted after empty-NALU keyframe: %v", depacketizeH264NALUs(t, pkt))
		case <-time.After(80 * time.Millisecond):
		}

		realIDR := []byte{0x65, 0x88, 0x84, 0x21, 0x77, 0x88}
		postP := []byte{0x41, 0x9a, 0x33, 0x44}
		buf.Push(media.Unit{
			Arrival:  666 * time.Millisecond,
			PTS:      60000,
			DTS:      60000,
			NALUs:    [][]byte{realIDR},
			Keyframe: true,
		})
		buf.Push(media.Unit{
			Arrival: 700 * time.Millisecond,
			PTS:     63000,
			DTS:     63000,
			NALUs:   [][]byte{postP},
		})

		var gotP2SPS, gotP2PPS, gotRealIDR, gotPostP bool
		deadline = time.After(5 * time.Second)
		for !gotP2SPS || !gotP2PPS || !gotRealIDR || !gotPostP {
			select {
			case pkt := <-cv.videoPktCh:
				for _, nalu := range depacketizeH264NALUs(t, pkt) {
					switch {
					case bytes.Equal(nalu, p2.SPS):
						gotP2SPS = true
					case bytes.Equal(nalu, p2.PPS):
						gotP2PPS = true
					case bytes.Equal(nalu, realIDR):
						gotRealIDR = true
					case bytes.Equal(nalu, postP):
						gotPostP = true
					}
				}
			case <-deadline:
				t.Fatalf("timed out waiting for p2 keyframe+P: sps=%v pps=%v idr=%v p=%v",
					gotP2SPS, gotP2PPS, gotRealIDR, gotPostP)
			}
		}
	})

	t.Run("InBandParamDedup_H265", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 1<<20)
		p := h265Params()
		buf.SetParams(p)

		svc := NewService(Options{
			BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
				if id == "cam" {
					return buf, true
				}
				return nil, false
			},
			Log: discardLogger(),
		})
		defer svc.Close()

		cv := dialClientViewer(t, svc, "cam", true, false)
		defer cv.pc.GracefulClose()
		waitForVideoStreamReady(t, buf, media.H265, cv.videoPktCh)

		idr := []byte{0x26, 0x01, 0xaf, 0x06, 0x77, 0x88}
		buf.Push(media.Unit{
			Arrival:  500 * time.Millisecond,
			PTS:      45000,
			DTS:      45000,
			NALUs:    [][]byte{p.VPS, p.SPS, p.PPS, idr},
			Keyframe: true,
		})

		var vpsCount, spsCount, ppsCount int
		var gotIDR bool
		deadline := time.After(5 * time.Second)
		for !gotIDR {
			select {
			case pkt := <-cv.videoPktCh:
				for _, nalu := range depacketizeH265NALUs(t, pkt) {
					switch {
					case bytes.Equal(nalu, p.VPS):
						vpsCount++
					case bytes.Equal(nalu, p.SPS):
						spsCount++
					case bytes.Equal(nalu, p.PPS):
						ppsCount++
					case bytes.Equal(nalu, idr):
						gotIDR = true
					}
				}
			case <-deadline:
				t.Fatalf("timed out waiting for in-band H.265 keyframe: vps=%d sps=%d pps=%d idr=%v",
					vpsCount, spsCount, ppsCount, gotIDR)
			}
		}
		time.Sleep(30 * time.Millisecond)
		for len(cv.videoPktCh) > 0 {
			for _, nalu := range depacketizeH265NALUs(t, <-cv.videoPktCh) {
				if bytes.Equal(nalu, p.VPS) {
					vpsCount++
				}
				if bytes.Equal(nalu, p.SPS) {
					spsCount++
				}
				if bytes.Equal(nalu, p.PPS) {
					ppsCount++
				}
			}
		}
		if vpsCount != 1 || spsCount != 1 || ppsCount != 1 {
			t.Fatalf("in-band H.265 keyframe emitted vps=%d sps=%d pps=%d, want 1 each", vpsCount, spsCount, ppsCount)
		}
	})

	t.Run("OpusDurationClampingAndAACRecovery", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 1<<20)
		buf.SetParams(h264Params())
		buf.SetAudioParams(media.AudioParams{Codec: media.Opus, SampleRate: 48000, Channels: 2})

		svc := NewService(Options{
			BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
				if id == "cam" {
					return buf, true
				}
				return nil, false
			},
			Log: discardLogger(),
		})
		defer svc.Close()

		cv := dialClientViewer(t, svc, "cam", true, true)
		defer cv.pc.GracefulClose()
		waitForVideoStreamReady(t, buf, media.H264, cv.videoPktCh)

		// Push Opus units exercising: initial (20ms), delta <1ms (500us -> clamped 1ms),
		// delta == 0 (clamped 20ms), delta >1s (2s -> clamped 1s).
		opusPayloads := [][]byte{
			{0xf8, 0xff, 0xfe, 0x01},
			{0xf8, 0xff, 0xfe, 0x02},
			{0xf8, 0xff, 0xfe, 0x03},
			{0xf8, 0xff, 0xfe, 0x04},
		}
		arrivals := []time.Duration{
			100 * time.Millisecond,
			100*time.Millisecond + 500*time.Microsecond,
			100*time.Millisecond + 500*time.Microsecond,
			2500 * time.Millisecond,
		}
		for i, pl := range opusPayloads {
			buf.PushAudio(media.AudioUnit{Arrival: arrivals[i], Payload: pl})
		}

		var gotTS []uint32
		for i, want := range opusPayloads {
			select {
			case pkt := <-cv.audioPktCh:
				if !bytes.Equal(pkt.Payload, want) {
					t.Fatalf("opus pkt %d payload = %x, want %x", i, pkt.Payload, want)
				}
				gotTS = append(gotTS, pkt.Timestamp)
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for opus pkt %d", i)
			}
		}
		// Verify RTP timestamp deltas match clamped durations at 48 kHz:
		// pkt0->pkt1 (default 20ms = 960 ticks), pkt1->pkt2 (<1ms clamped 1ms = 48 ticks),
		// pkt2->pkt3 (==0 defaulted 20ms = 960 ticks).
		if gotTS[1]-gotTS[0] != 960 {
			t.Fatalf("opus ts delta[0->1] = %d, want 960 (20ms)", gotTS[1]-gotTS[0])
		}
		if gotTS[2]-gotTS[1] != 48 {
			t.Fatalf("opus ts delta[1->2] = %d, want 48 (1ms clamped)", gotTS[2]-gotTS[1])
		}
		if gotTS[3]-gotTS[2] != 960 {
			t.Fatalf("opus ts delta[2->3] = %d, want 960 (zero-delta 20ms)", gotTS[3]-gotTS[2])
		}

		// Transition Opus -> AAC (ignored) -> Opus (recovers).
		buf.SetAudioParams(media.AudioParams{Codec: media.AAC, SampleRate: 48000, Channels: 2, Config: []byte{0x11, 0x90}})
		buf.PushAudio(media.AudioUnit{Arrival: 2600 * time.Millisecond, Payload: []byte{0xaa, 0xbb, 0xcc}})
		select {
		case pkt := <-cv.audioPktCh:
			t.Fatalf("unexpected AAC packet delivered on Opus track: %x", pkt.Payload)
		case <-time.After(80 * time.Millisecond):
		}

		buf.SetAudioParams(media.AudioParams{Codec: media.Opus, SampleRate: 48000, Channels: 2})
		recoveredOpus := []byte{0xf8, 0xff, 0xfe, 0x77}
		buf.PushAudio(media.AudioUnit{Arrival: 5000 * time.Millisecond, Payload: recoveredOpus})
		select {
		case pkt := <-cv.audioPktCh:
			if !bytes.Equal(pkt.Payload, recoveredOpus) {
				t.Fatalf("recovered opus payload = %x, want %x", pkt.Payload, recoveredOpus)
			}
			// Prior gap from 2500ms -> 5000ms (>1s) must clamp to 1s (48000 ticks at 48kHz).
			// Note pkt3 carried the 20ms duration from pkt2->pkt3 wait? Actually TrackLocalStaticSample
			// advances timestamp by the PREVIOUS sample's duration: pkt3 used 2500ms-100.5ms >1s -> 48000 ticks!
			if pkt.Timestamp-gotTS[3] != 48000 {
				t.Fatalf("opus ts delta[3->4] = %d, want 48000 (1s max clamped)", pkt.Timestamp-gotTS[3])
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for recovered Opus packet after AAC transition")
		}
	})

	t.Run("CodecChangeAndDisconnectCamera", func(t *testing.T) {
		buf1 := ringbuf.New(10*time.Second, 1<<20)
		buf1.SetParams(h264Params())
		buf2 := ringbuf.New(10*time.Second, 1<<20)
		buf2.SetParams(h264Params())

		svc := NewService(Options{
			BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
				switch id {
				case "cam1":
					return buf1, true
				case "cam2":
					return buf2, true
				default:
					return nil, false
				}
			},
			Log: discardLogger(),
		})
		defer svc.Close()

		cv1 := dialClientViewer(t, svc, "cam1", true, false)
		defer cv1.pc.GracefulClose()
		waitForVideoStreamReady(t, buf1, media.H264, cv1.videoPktCh)

		cv2 := dialClientViewer(t, svc, "cam2", true, false)
		defer cv2.pc.GracefulClose()
		waitForVideoStreamReady(t, buf2, media.H264, cv2.videoPktCh)

		// Mid-stream codec change (H.264 -> H.265) on cam1 tears down cv1 and frees slot.
		buf1.SetParams(h265Params())
		buf1.Push(h265Unit(500*time.Millisecond, true))

		deadline := time.Now().Add(5 * time.Second)
		for svc.ActiveViewers("cam1") != 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if got := svc.ActiveViewers("cam1"); got != 0 {
			t.Fatalf("ActiveViewers(cam1) after codec change = %d, want 0", got)
		}
		if got := svc.ActiveViewers("cam2"); got != 1 {
			t.Fatalf("ActiveViewers(cam2) = %d, want 1", got)
		}

		// DisconnectCamera("cam2") drops cam2 viewers cleanly without affecting anything else.
		svc.DisconnectCamera("cam2")
		if got := svc.ActiveViewers("cam2"); got != 0 {
			t.Fatalf("ActiveViewers(cam2) after DisconnectCamera = %d, want 0", got)
		}
	})
}

func TestLiveDisconnectAll(t *testing.T) {
	buf1 := ringbuf.New(10*time.Second, 1<<20)
	buf1.SetParams(h264Params())
	buf2 := ringbuf.New(10*time.Second, 1<<20)
	buf2.SetParams(h264Params())

	svc := NewService(Options{
		BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
			switch id {
			case "cam1":
				return buf1, true
			case "cam2":
				return buf2, true
			default:
				return nil, false
			}
		},
		Log: discardLogger(),
	})
	defer svc.Close()

	cv1 := dialClientViewer(t, svc, "cam1", true, false)
	defer cv1.pc.GracefulClose()
	waitForVideoStreamReady(t, buf1, media.H264, cv1.videoPktCh)

	cv2 := dialClientViewer(t, svc, "cam2", true, false)
	defer cv2.pc.GracefulClose()
	waitForVideoStreamReady(t, buf2, media.H264, cv2.videoPktCh)

	watchDisconnect := func(pc *webrtc.PeerConnection) <-chan struct{} {
		ch := make(chan struct{})
		var once sync.Once
		check := func(state webrtc.PeerConnectionState) {
			switch state {
			case webrtc.PeerConnectionStateDisconnected,
				webrtc.PeerConnectionStateFailed,
				webrtc.PeerConnectionStateClosed:
				once.Do(func() { close(ch) })
			}
		}
		pc.OnConnectionStateChange(check)
		check(pc.ConnectionState())
		return ch
	}

	disc1 := watchDisconnect(cv1.pc)
	disc2 := watchDisconnect(cv2.pc)

	if got := svc.ActiveViewers("cam1"); got <= 0 {
		t.Fatalf("ActiveViewers(cam1) before DisconnectAll = %d, want > 0", got)
	}
	if got := svc.ActiveViewers("cam2"); got <= 0 {
		t.Fatalf("ActiveViewers(cam2) before DisconnectAll = %d, want > 0", got)
	}

	svc.DisconnectAll()

	if got := svc.ActiveViewers("cam1"); got != 0 {
		t.Fatalf("ActiveViewers(cam1) after DisconnectAll = %d, want 0", got)
	}
	if got := svc.ActiveViewers("cam2"); got != 0 {
		t.Fatalf("ActiveViewers(cam2) after DisconnectAll = %d, want 0", got)
	}

	for name, ch := range map[string]<-chan struct{}{"cam1": disc1, "cam2": disc2} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("client PeerConnection for %s did not disconnect/close after DisconnectAll", name)
		}
	}

	// Service remains open and accepts subsequent offers.
	cv3 := dialClientViewer(t, svc, "cam1", true, false)
	defer cv3.pc.GracefulClose()
	waitForVideoStreamReady(t, buf1, media.H264, cv3.videoPktCh)
	if got := svc.ActiveViewers("cam1"); got != 1 {
		t.Fatalf("ActiveViewers(cam1) after re-Offer = %d, want 1", got)
	}
}

func TestLiveCustomPayloadTypeNegotiation(t *testing.T) {
	t.Run("H264_CustomPayloadTypesPreferPacketizationMode1", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 1<<20)
		buf.SetParams(h264Params())

		svc := NewService(Options{
			BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
				if id == "cam-h264-pt" {
					return buf, true
				}
				return nil, false
			},
			Log: discardLogger(),
		})
		defer svc.Close()

		me := &webrtc.MediaEngine{}
		fb := []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}}
		for _, c := range []webrtc.RTPCodecParameters{
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000, RTCPFeedback: fb}, PayloadType: 102},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=42001f", RTCPFeedback: fb}, PayloadType: 98},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=98"}, PayloadType: 99},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f", RTCPFeedback: fb}, PayloadType: 100},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=100"}, PayloadType: 101},
		} {
			if err := me.RegisterCodec(c, webrtc.RTPCodecTypeVideo); err != nil {
				t.Fatalf("RegisterCodec(%d): %v", c.PayloadType, err)
			}
		}

		api := webrtc.NewAPI(webrtc.WithMediaEngine(me))
		pc, err := api.NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatalf("NewPeerConnection: %v", err)
		}
		defer pc.GracefulClose()

		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			t.Fatalf("AddTransceiverFromKind: %v", err)
		}
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			t.Fatalf("CreateOffer: %v", err)
		}
		if err := pc.SetLocalDescription(offer); err != nil {
			t.Fatalf("SetLocalDescription: %v", err)
		}

		answerSDP, err := svc.Offer(context.Background(), "cam-h264-pt", offer.SDP)
		if err != nil {
			t.Fatalf("svc.Offer: %v", err)
		}

		// Answer must negotiate H.264 PT 100 (packetization-mode=1) first, preserve
		// its RTX PT 101 (apt=100) and fmtp, and NOT emit Pion default PT 102/103.
		if !strings.Contains(answerSDP, "a=rtpmap:100 H264/90000") {
			t.Fatalf("answer SDP missing custom H.264 PT 100:\n%s", answerSDP)
		}
		if !strings.Contains(answerSDP, "a=fmtp:100 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f") {
			t.Fatalf("answer SDP did not preserve PT 100 fmtp:\n%s", answerSDP)
		}
		if !strings.Contains(answerSDP, "a=rtpmap:101 rtx/90000") || !strings.Contains(answerSDP, "a=fmtp:101 apt=100") {
			t.Fatalf("answer SDP missing RTX PT 101 -> apt=100:\n%s", answerSDP)
		}
		if strings.Contains(answerSDP, "a=rtpmap:102 ") || strings.Contains(answerSDP, "a=rtpmap:103 ") {
			t.Fatalf("answer SDP leaked default/VP8 PT 102/103:\n%s", answerSDP)
		}
		// Check m=video format list prioritizes PT 100 before PT 98.
		for _, line := range strings.Split(strings.ReplaceAll(answerSDP, "\r\n", "\n"), "\n") {
			if strings.HasPrefix(line, "m=video ") {
				idx100 := strings.Index(line, " 100")
				idx98 := strings.Index(line, " 98")
				if idx100 < 0 || (idx98 >= 0 && idx100 > idx98) {
					t.Fatalf("m=video line %q did not prioritize PT 100 (packetization-mode=1) before PT 98", line)
				}
			}
		}

		if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answerSDP}); err != nil {
			t.Fatalf("client SetRemoteDescription failed with answer SDP: %v", err)
		}
	})

	t.Run("H265_CustomPayloadTypeAndFMTP", func(t *testing.T) {
		buf := ringbuf.New(10*time.Second, 1<<20)
		buf.SetParams(h265Params())

		svc := NewService(Options{
			BufferLookup: func(id string) (*ringbuf.Buffer, bool) {
				if id == "cam-h265-pt" {
					return buf, true
				}
				return nil, false
			},
			Log: discardLogger(),
		})
		defer svc.Close()

		me := &webrtc.MediaEngine{}
		fb := []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}}
		for _, c := range []webrtc.RTPCodecParameters{
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH265, ClockRate: 90000, SDPFmtpLine: "level-id=93;profile-id=1", RTCPFeedback: fb}, PayloadType: 96},
			{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: "apt=96"}, PayloadType: 97},
		} {
			if err := me.RegisterCodec(c, webrtc.RTPCodecTypeVideo); err != nil {
				t.Fatalf("RegisterCodec(%d): %v", c.PayloadType, err)
			}
		}

		api := webrtc.NewAPI(webrtc.WithMediaEngine(me))
		pc, err := api.NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatalf("NewPeerConnection: %v", err)
		}
		defer pc.GracefulClose()

		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			t.Fatalf("AddTransceiverFromKind: %v", err)
		}
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			t.Fatalf("CreateOffer: %v", err)
		}
		if err := pc.SetLocalDescription(offer); err != nil {
			t.Fatalf("SetLocalDescription: %v", err)
		}

		answerSDP, err := svc.Offer(context.Background(), "cam-h265-pt", offer.SDP)
		if err != nil {
			t.Fatalf("svc.Offer: %v", err)
		}

		if !strings.Contains(answerSDP, "a=rtpmap:96 H265/90000") {
			t.Fatalf("answer SDP missing custom H.265 PT 96:\n%s", answerSDP)
		}
		if !strings.Contains(answerSDP, "a=fmtp:96 level-id=93;profile-id=1") {
			t.Fatalf("answer SDP did not preserve H.265 PT 96 fmtp:\n%s", answerSDP)
		}
		if !strings.Contains(answerSDP, "a=rtpmap:97 rtx/90000") || !strings.Contains(answerSDP, "a=fmtp:97 apt=96") {
			t.Fatalf("answer SDP missing RTX PT 97 -> apt=96:\n%s", answerSDP)
		}
		if strings.Contains(answerSDP, "a=rtpmap:116 ") || strings.Contains(answerSDP, "a=rtpmap:117 ") {
			t.Fatalf("answer SDP leaked default H.265 PT 116/117:\n%s", answerSDP)
		}

		if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answerSDP}); err != nil {
			t.Fatalf("client SetRemoteDescription failed with answer SDP: %v", err)
		}
	})
}
