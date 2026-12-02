// Package rtsptest is an in-process RTSP server that plays an Annex-B clip
// in a loop. It exists only for tests.
package rtsptest

import (
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/pion/rtp"

	"github.com/ckir/wardreel/internal/media"
)

// Options describe the camera to imitate.
type Options struct {
	Addr  string      // listen address; "127.0.0.1:0" picks a free port
	Path  string      // Annex-B file; every picture must begin with an access unit delimiter
	Codec media.Codec // codec of the file
	FPS   int         // pictures sent per second

	// ParamsInSDPOnly announces the parameter sets in the session description
	// and removes them from the stream, as some cameras do.
	ParamsInSDPOnly bool

	// ParamsInOwnUnit sends each keyframe's parameter sets as an access unit
	// of their own, just before the keyframe and with its timestamp, as some
	// cameras do.
	ParamsInOwnUnit bool

	// SkipKeyframes never sends a keyframe, imitating a camera whose stream
	// cannot be decoded.
	SkipKeyframes bool

	// PTS gives each access unit's presentation time in 90 kHz ticks, one per
	// access unit of the clip in file (decode) order, as ffprobe lists them
	// for an MP4 of the same clip. Units are still sent in file order, but each
	// carries its own presentation time as its RTP timestamp, so a clip with
	// B-frames reaches the client the way a camera's does: timestamps that do
	// not rise with every packet. When nil, timestamps rise by one frame
	// period per unit. It cannot be combined with SkipKeyframes, which removes
	// units and would leave the times pointing at the wrong ones.
	PTS []int64

	// NoVideo serves a stream that offers no H.264 or H.265 video (an audio-only
	// G.711 PCMA stream). Path and Codec are ignored.
	NoVideo bool

	// DelayParams strips parameter sets from the first DelayParams access units
	// of the first pass, so keyframes arrive before parameter sets are complete.
	DelayParams int

	// CorruptDTSAt replaces the CorruptDTSAt-th access unit (1-based) of the
	// first pass with a slice whose header cannot be parsed for decode time.
	CorruptDTSAt int

	// UDP enables UDP RTP/RTCP transport on free local ports alongside TCP.
	UDP bool

	// AudioCodec adds an AAC or Opus audio track alongside video, sending
	// valid silent audio frames at 48 kHz stereo.
	AudioCodec media.AudioCodec

	// AudioG711 adds a G.711 PCMA audio track alongside video (unsupported by
	// fMP4, used to test that wardreel skips and reports it).
	AudioG711 bool
}

// frame is one access unit to send. together marks a unit sent in the same
// tick and with the same timestamp as the one after it.
type frame struct {
	au       [][]byte
	together bool
	rel      int64 // RTP timestamp within one pass of the clip; used only with Options.PTS
}

// Server serves one stream at URL().
type Server struct {
	srv    *gortsplib.Server
	stream *gortsplib.ServerStream
	mu     sync.RWMutex
	played atomic.Bool
	done   chan struct{}
	wg     sync.WaitGroup
}

type encoder interface {
	Encode(au [][]byte) ([]*rtp.Packet, error)
}

// Start serves the clip at path on a free local port.
func Start(path string, codec media.Codec, fps int) (*Server, error) {
	return StartWith(Options{Addr: "127.0.0.1:0", Path: path, Codec: codec, FPS: fps})
}

// StartOn is Start on a chosen listen address, so a test can stop a server
// and bring another up where the first one was.
func StartOn(addr, path string, codec media.Codec, fps int) (*Server, error) {
	return StartWith(Options{Addr: addr, Path: path, Codec: codec, FPS: fps})
}

// StartWith starts a server with every option available.
func StartWith(o Options) (*Server, error) {
	if o.Addr == "" {
		o.Addr = "127.0.0.1:0"
	}
	if o.NoVideo {
		return startNoVideo(o)
	}
	buf, err := os.ReadFile(o.Path)
	if err != nil {
		return nil, err
	}
	aus := splitAccessUnits(splitAnnexB(buf), o.Codec)
	if len(aus) == 0 {
		return nil, fmt.Errorf("rtsptest: no access units in %s", o.Path)
	}

	if o.PTS != nil {
		if o.SkipKeyframes {
			return nil, fmt.Errorf("rtsptest: PTS cannot be combined with SkipKeyframes")
		}
		if len(o.PTS) != len(aus) {
			return nil, fmt.Errorf("rtsptest: %d presentation times for %d access units in %s", len(o.PTS), len(aus), o.Path)
		}
	}

	var forma format.Format
	switch o.Codec {
	case media.H264:
		f := &format.H264{PayloadTyp: 96, PacketizationMode: 1}
		if o.ParamsInSDPOnly {
			f.SPS, f.PPS = firstOfType(aus, o.Codec, 7), firstOfType(aus, o.Codec, 8)
		}
		forma = f
	case media.H265:
		f := &format.H265{PayloadTyp: 96}
		if o.ParamsInSDPOnly {
			f.VPS, f.SPS, f.PPS = firstOfType(aus, o.Codec, 32), firstOfType(aus, o.Codec, 33), firstOfType(aus, o.Codec, 34)
		}
		forma = f
	default:
		return nil, fmt.Errorf("rtsptest: unsupported codec %v", o.Codec)
	}
	if o.ParamsInSDPOnly {
		aus = withoutParams(aus, o.Codec)
		if o.PTS != nil && len(o.PTS) != len(aus) {
			return nil, fmt.Errorf("rtsptest: removing parameter sets left %d access units, but %d presentation times were given", len(aus), len(o.PTS))
		}
	}
	if o.SkipKeyframes {
		aus = withoutKeyframes(aus, o.Codec)
		if len(aus) == 0 {
			return nil, fmt.Errorf("rtsptest: %s has only keyframes", o.Path)
		}
	}

	s := &Server{done: make(chan struct{})}
	s.mu.Lock()
	s.srv = &gortsplib.Server{Handler: s, RTSPAddress: o.Addr}
	if o.UDP {
		rtpAddr, rtcpAddr, err := freeUDPPair()
		if err != nil {
			s.mu.Unlock()
			return nil, err
		}
		s.srv.UDPRTPAddress = rtpAddr
		s.srv.UDPRTCPAddress = rtcpAddr
	}
	if err = s.srv.Start(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	medias := []*description.Media{{
		Type:    description.MediaTypeVideo,
		Formats: []format.Format{forma},
	}}
	var (
		audioMedia *description.Media
		audioSend  func(ts uint32)
		audioStep  uint32
		audioTick  time.Duration
	)
	switch {
	case o.AudioCodec == media.AAC:
		fAAC := &format.MPEG4Audio{
			PayloadTyp:       97,
			ProfileLevelID:   1,
			SizeLength:       13,
			IndexLength:      3,
			IndexDeltaLength: 3,
			Config: &mpeg4audio.AudioSpecificConfig{
				Type:          mpeg4audio.ObjectTypeAACLC,
				SampleRate:    48000,
				ChannelConfig: 2,
			},
		}
		aenc, aerr := fAAC.CreateEncoder()
		if aerr != nil {
			s.mu.Unlock()
			s.srv.Close()
			return nil, aerr
		}
		audioMedia = &description.Media{
			Type:    description.MediaTypeAudio,
			Formats: []format.Format{fAAC},
		}
		medias = append(medias, audioMedia)
		silentAAC := []byte{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c}
		audioStep = 1024
		audioTick = time.Duration(1024) * time.Second / 48000
		audioSend = func(ts uint32) {
			if pkts, perr := aenc.Encode([][]byte{silentAAC}); perr == nil {
				for _, p := range pkts {
					p.Timestamp = ts
					_ = s.stream.WritePacketRTP(audioMedia, p)
				}
			}
		}
	case o.AudioCodec == media.Opus:
		fOpus := &format.Opus{PayloadTyp: 97, ChannelCount: 2}
		oenc, oerr := fOpus.CreateEncoder()
		if oerr != nil {
			s.mu.Unlock()
			s.srv.Close()
			return nil, oerr
		}
		audioMedia = &description.Media{
			Type:    description.MediaTypeAudio,
			Formats: []format.Format{fOpus},
		}
		medias = append(medias, audioMedia)
		silentOpus := []byte{0xf8, 0xff, 0xfe}
		audioStep = 960
		audioTick = 20 * time.Millisecond
		audioSend = func(ts uint32) {
			if pkt, perr := oenc.Encode(silentOpus); perr == nil {
				pkt.Timestamp = ts
				_ = s.stream.WritePacketRTP(audioMedia, pkt)
			}
		}
	case o.AudioG711:
		medias = append(medias, &description.Media{
			Type:    description.MediaTypeAudio,
			Formats: []format.Format{&format.G711{PayloadTyp: 8, MULaw: false, SampleRate: 8000, ChannelCount: 1}},
		})
	}
	desc := &description.Session{Medias: medias}
	s.stream = &gortsplib.ServerStream{Server: s.srv, Desc: desc}
	if err = s.stream.Initialize(); err != nil {
		s.mu.Unlock()
		s.srv.Close()
		return nil, err
	}
	s.mu.Unlock()

	var enc encoder
	switch f := forma.(type) {
	case *format.H264:
		enc, err = f.CreateEncoder()
	case *format.H265:
		enc, err = f.CreateEncoder()
	}
	if err != nil {
		s.Close()
		return nil, err
	}

	var minPTS int64
	var clipTicks int64
	if o.PTS != nil {
		minPTS = o.PTS[0]
		for _, p := range o.PTS {
			minPTS = min(minPTS, p)
		}
		clipTicks = int64(len(aus)) * int64(media.ClockRate/o.FPS)
	}
	frames := make([]frame, 0, len(aus))
	for n, au := range aus {
		var rel int64
		if o.PTS != nil {
			rel = o.PTS[n] - minPTS
		}
		if o.ParamsInOwnUnit {
			var params, rest [][]byte
			for _, n := range au {
				if isParam(n, o.Codec) {
					params = append(params, n)
				} else {
					rest = append(rest, n)
				}
			}
			if len(params) > 0 && len(rest) > 0 {
				frames = append(frames, frame{au: params, together: true, rel: rel}, frame{au: rest, rel: rel})
				continue
			}
		}
		frames = append(frames, frame{au: au, rel: rel})
	}

	s.wg.Add(1)
	go s.play(enc, desc.Medias[0], frames, o.FPS, o.PTS != nil, clipTicks, o.Codec, o.DelayParams, o.CorruptDTSAt)
	if audioSend != nil {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			tick := time.NewTicker(audioTick)
			defer tick.Stop()
			var ts uint32
			for {
				select {
				case <-s.done:
					return
				case <-tick.C:
					audioSend(ts)
					ts += audioStep
				}
			}
		}()
	}
	return s, nil
}

func startNoVideo(o Options) (*Server, error) {
	s := &Server{done: make(chan struct{})}
	s.mu.Lock()
	s.srv = &gortsplib.Server{Handler: s, RTSPAddress: o.Addr}
	if err := s.srv.Start(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	desc := &description.Session{Medias: []*description.Media{{
		Type:    description.MediaTypeAudio,
		Formats: []format.Format{&format.G711{PayloadTyp: 8, MULaw: false, SampleRate: 8000, ChannelCount: 1}},
	}}}
	s.stream = &gortsplib.ServerStream{Server: s.srv, Desc: desc}
	if err := s.stream.Initialize(); err != nil {
		s.mu.Unlock()
		s.srv.Close()
		return nil, err
	}
	s.mu.Unlock()
	return s, nil
}

// freeUDPPair finds an even/odd pair of free local UDP ports for RTP and RTCP.
func freeUDPPair() (rtpAddr, rtcpAddr string, err error) {
	for range 32 {
		c1, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			return "", "", err
		}
		p1 := c1.LocalAddr().(*net.UDPAddr).Port
		p2 := p1 + 1
		if p1%2 != 0 {
			p2 = p1 - 1
		}
		c2, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", p2))
		c1.Close()
		if err != nil {
			continue
		}
		c2.Close()
		if p1%2 == 0 {
			return fmt.Sprintf("127.0.0.1:%d", p1), fmt.Sprintf("127.0.0.1:%d", p2), nil
		}
		return fmt.Sprintf("127.0.0.1:%d", p2), fmt.Sprintf("127.0.0.1:%d", p1), nil
	}
	return "", "", fmt.Errorf("rtsptest: could not find a free UDP port pair")
}

func (s *Server) play(enc encoder, medi *description.Media, frames []frame, fps int, stamped bool, clipTicks int64, codec media.Codec, delayParams, corruptDTSAt int) {
	defer s.wg.Done()
	tick := time.NewTicker(time.Second / time.Duration(fps))
	defer tick.Stop()
	step := uint32(media.ClockRate / fps)
	var ts uint32
	sentAfterPlay := 0
	for i := 0; ; i++ {
		f := frames[i%len(frames)]
		if !(i > 0 && frames[(i-1)%len(frames)].together) {
			select {
			case <-s.done:
				return
			case <-tick.C:
			}
		}
		au := f.au
		if s.played.Load() {
			sentAfterPlay++
		}
		if delayParams > 0 && (!s.played.Load() || sentAfterPlay <= delayParams) {
			au = stripParams(au, codec)
		}
		if corruptDTSAt > 0 && s.played.Load() && sentAfterPlay == corruptDTSAt {
			// Include a truncated SPS alongside a non-IDR slice so DTSExtractor
			// fails to parse it without altering the stream's saved parameters.
			if codec == media.H265 {
				au = [][]byte{{33 << 1, 1, 0xff}, {1 << 1, 1, 0x00}}
			} else {
				au = [][]byte{{0x67, 0xff}, {0x41, 0x00}}
			}
		}
		if len(au) > 0 {
			pkts, err := enc.Encode(au)
			if err == nil {
				for _, p := range pkts {
					p.Timestamp = ts
					if stamped {
						// Each pass of the clip starts one clip length after the last,
						// so the times keep rising across the loop as a camera's do.
						p.Timestamp = uint32(int64(i/len(frames))*clipTicks + f.rel)
					}
					_ = s.stream.WritePacketRTP(medi, p)
				}
			}
		}
		if !f.together {
			ts += step
		}
	}
}

func stripParams(au [][]byte, codec media.Codec) [][]byte {
	var kept [][]byte
	for _, n := range au {
		if !isParam(n, codec) {
			kept = append(kept, n)
		}
	}
	return kept
}

// Addr is the address the server listens on, as host:port.
func (s *Server) Addr() string {
	return s.srv.NetListener().Addr().String()
}

// URL is the address a client connects to.
func (s *Server) URL() string {
	return "rtsp://" + s.Addr() + "/stream"
}

// Close stops the server.
func (s *Server) Close() {
	close(s.done)
	s.wg.Wait()
	s.stream.Close()
	s.srv.Close()
}

// naluType returns the NAL unit type for the codec.
func naluType(n []byte, codec media.Codec) byte {
	if codec == media.H265 {
		return (n[0] >> 1) & 0x3f
	}
	return n[0] & 0x1f
}

// isParam reports whether a NAL unit is a parameter set.
func isParam(n []byte, codec media.Codec) bool {
	t := naluType(n, codec)
	if codec == media.H265 {
		return t >= 32 && t <= 34
	}
	return t == 7 || t == 8
}

// isKeyframeNALU reports whether a NAL unit is a slice of a keyframe, by the
// rule the recorder applies.
func isKeyframeNALU(n []byte, codec media.Codec) bool {
	return media.IsKeyframe(codec, [][]byte{n})
}

func firstOfType(aus [][][]byte, codec media.Codec, typ byte) []byte {
	for _, au := range aus {
		for _, n := range au {
			if naluType(n, codec) == typ {
				return n
			}
		}
	}
	return nil
}

func withoutParams(aus [][][]byte, codec media.Codec) [][][]byte {
	out := make([][][]byte, 0, len(aus))
	for _, au := range aus {
		var kept [][]byte
		for _, n := range au {
			if !isParam(n, codec) {
				kept = append(kept, n)
			}
		}
		if len(kept) > 0 {
			out = append(out, kept)
		}
	}
	return out
}

func withoutKeyframes(aus [][][]byte, codec media.Codec) [][][]byte {
	var out [][][]byte
	for _, au := range aus {
		key := false
		for _, n := range au {
			if isKeyframeNALU(n, codec) {
				key = true
			}
		}
		if !key {
			out = append(out, au)
		}
	}
	return out
}

// splitAnnexB cuts an Annex-B byte stream into NAL units at each start code
// (00 00 01, optionally preceded by further zero bytes). The format is the
// same for H264 and H265. mediacommon's own parser is not used because it is
// built for a single access unit and rejects a whole file.
func splitAnnexB(buf []byte) [][]byte {
	var out [][]byte
	start := -1
	for i := 0; i+2 < len(buf); i++ {
		if buf[i] != 0 || buf[i+1] != 0 || buf[i+2] != 1 {
			continue
		}
		if start >= 0 {
			end := i
			for end > start && buf[end-1] == 0 {
				end--
			}
			out = append(out, buf[start:end])
		}
		start = i + 3
		i += 2
	}
	if start >= 0 && start < len(buf) {
		out = append(out, buf[start:])
	}
	return out
}

// splitAccessUnits groups NAL units into access units at each delimiter.
func splitAccessUnits(nalus [][]byte, codec media.Codec) [][][]byte {
	var out [][][]byte
	var cur [][]byte
	for _, n := range nalus {
		if len(n) == 0 {
			continue
		}
		if isDelimiter(n, codec) {
			if len(cur) > 0 {
				out = append(out, cur)
			}
			cur = nil
			continue // the delimiter itself is not sent
		}
		cur = append(cur, n)
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

func isDelimiter(n []byte, codec media.Codec) bool {
	if codec == media.H265 {
		return naluType(n, codec) == 35
	}
	return naluType(n, codec) == 9
}

// OnDescribe implements gortsplib.ServerHandlerOnDescribe.
func (s *Server) OnDescribe(_ *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

// OnSetup implements gortsplib.ServerHandlerOnSetup.
func (s *Server) OnSetup(_ *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

// OnPlay implements gortsplib.ServerHandlerOnPlay.
func (s *Server) OnPlay(_ *gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	s.played.Store(true)
	return &base.Response{StatusCode: base.StatusOK}, nil
}
