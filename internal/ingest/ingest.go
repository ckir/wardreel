// Package ingest reads one RTSP stream and turns it into media.Units.
package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/pion/rtp"

	"github.com/ckir/wardreel/internal/media"
)

// Sink receives what ingest produces. ringbuf.Buffer implements it.
type Sink interface {
	SetParams(media.Params)
	Push(media.Unit)
}

// AudioSink is optionally implemented by a Sink that also accepts audio
// alongside video (decision 0002). ringbuf.Buffer implements it.
type AudioSink interface {
	SetAudioParams(media.AudioParams)
	PushAudio(media.AudioUnit)
}

// Config describes one stream.
type Config struct {
	URL   string
	UDP   bool                 // use UDP; the default is TCP
	Clock func() time.Duration // server monotonic clock

	// StartTimeout is how long to wait after playback starts for the first
	// decodable picture before giving up. The default is 10 seconds.
	StartTimeout time.Duration

	// OnDrop is called, from the stream's goroutine, each time a picture is
	// discarded, with the reason. It may be nil.
	OnDrop func(reason string)

	// OnAudioSkipped is called when the stream carries an audio track whose
	// codec cannot be stored unmodified in fMP4 (for example G.711), with a
	// human-readable reason such as "audio not recorded: G.711". It may be nil.
	OnAudioSkipped func(reason string)
}

// ErrNoVideo is returned when the stream offers neither H264 nor H265.
var ErrNoVideo = errors.New("ingest: stream has no H264 or H265 video")

// ErrNoPicture is returned when a stream plays but delivers no decodable
// picture within StartTimeout: no keyframe, or parameter sets never complete.
var ErrNoPicture = errors.New("ingest: no decodable picture received")

type decoder interface {
	Decode(pkt *rtp.Packet) ([][]byte, error)
}

type dtsExtractor interface {
	Extract(au [][]byte, pts int64) (int64, error)
}

// RunOnce connects, plays until the stream fails or ctx ends, and returns why.
// When ctx ends it returns ctx.Err() promptly, whatever stage it had reached.
func RunOnce(ctx context.Context, cfg Config, sink Sink) error {
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 10 * time.Second
	}
	drop := func(reason string) {
		if cfg.OnDrop != nil {
			cfg.OnDrop(reason)
		}
	}
	// fail reports ctx's error in preference to the one it caused.
	fail := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("ingest: %w", err)
	}

	u, err := base.ParseURL(cfg.URL)
	if err != nil {
		return fail(err)
	}
	c := gortsplib.Client{Scheme: u.Scheme, Host: u.Host}
	if !cfg.UDP {
		p := gortsplib.ProtocolTCP
		c.Protocol = &p
	}
	if err = c.Start(); err != nil {
		return fail(err)
	}
	defer c.Close()
	// Closing the client is what interrupts a request that is waiting on the
	// camera; without this a cancelled context would wait out the timeout.
	stop := context.AfterFunc(ctx, c.Close)
	// Released on every return. The context outlives this call (the
	// supervisor reuses it for each reconnect), so a hook left behind would
	// stay registered, holding this client, for as long as the camera runs.
	defer stop()

	desc, _, err := c.Describe(u)
	if err != nil {
		return fail(err)
	}

	var (
		forma  format.Format
		dec    decoder
		dts    dtsExtractor
		params media.Params
	)
	var f264 *format.H264
	var f265 *format.H265
	medi := desc.FindFormat(&f264)
	if medi != nil {
		forma = f264
		dec, err = f264.CreateDecoder()
		dts = h264.NewDTSExtractor()
		sps, pps := f264.SafeParams()
		params = media.Params{Codec: media.H264, SPS: sps, PPS: pps}
	} else if medi = desc.FindFormat(&f265); medi != nil {
		forma = f265
		dec, err = f265.CreateDecoder()
		dts = h265.NewDTSExtractor()
		vps, sps, pps := f265.SafeParams()
		params = media.Params{Codec: media.H265, VPS: vps, SPS: sps, PPS: pps}
	} else {
		return ErrNoVideo
	}
	if err != nil {
		return fail(err)
	}
	if params.Complete() {
		sink.SetParams(params)
	}

	if _, err = c.Setup(desc.BaseURL, medi, 0, 0); err != nil {
		return fail(err)
	}

	// Optional audio track (decision 0002): record AAC or Opus unmodified;
	// report unsupported codecs (such as G.711) without failing video.
	var (
		audioSink    AudioSink
		audioMedi    *description.Media
		audioForma   format.Format
		audioParams  media.AudioParams
		aacFrameStep int64
		onAudioPkt   func(*rtp.Packet)
	)
	if as, ok := sink.(AudioSink); ok {
		audioSink = as
		audioSink.SetAudioParams(media.AudioParams{})
	}
	var fAAC *format.MPEG4Audio
	var fOpus *format.Opus
	if audioSink != nil {
		if am := desc.FindFormat(&fAAC); am != nil && fAAC.Config != nil {
			cfgBytes, merr := fAAC.Config.Marshal()
			if merr == nil {
				ch := int(fAAC.Config.ChannelConfig)
				if ch == 7 {
					ch = 8
				}
				if ch == 0 {
					ch = fAAC.Config.ChannelCount
				}
				ap := media.AudioParams{
					Codec:      media.AAC,
					SampleRate: fAAC.ClockRate(),
					Channels:   ch,
					Config:     cfgBytes,
				}
				if ap.Complete() {
					if aacDec, derr := fAAC.CreateDecoder(); derr == nil {
						if _, serr := c.Setup(desc.BaseURL, am, 0, 0); serr == nil {
							audioMedi, audioForma, audioParams = am, fAAC, ap
							aacFrameStep = 1024
							if fAAC.Config.FrameLengthFlag {
								aacFrameStep = 960
							}
							audioSink.SetAudioParams(audioParams)
							onAudioPkt = func(pkt *rtp.Packet) {
								pts, ok := c.PacketPTS(audioMedi, pkt)
								if !ok {
									return
								}
								aus, derr := aacDec.Decode(pkt)
								if derr != nil {
									return
								}
								arr := cfg.Clock()
								for i, au := range aus {
									if len(au) == 0 {
										continue
									}
									audioSink.PushAudio(media.AudioUnit{
										Arrival: arr,
										PTS:     pts + int64(i)*aacFrameStep,
										Payload: au,
									})
								}
							}
						}
					}
				}
			}
		} else if am := desc.FindFormat(&fOpus); am != nil {
			ap := media.AudioParams{
				Codec:      media.Opus,
				SampleRate: fOpus.ClockRate(),
				Channels:   fOpus.ChannelCount,
			}
			if ap.Complete() {
				if opusDec, derr := fOpus.CreateDecoder(); derr == nil {
					if _, serr := c.Setup(desc.BaseURL, am, 0, 0); serr == nil {
						audioMedi, audioForma, audioParams = am, fOpus, ap
						audioSink.SetAudioParams(audioParams)
						onAudioPkt = func(pkt *rtp.Packet) {
							pts, ok := c.PacketPTS(audioMedi, pkt)
							if !ok {
								return
							}
							frame, derr := opusDec.Decode(pkt)
							if derr != nil || len(frame) == 0 {
								return
							}
							audioSink.PushAudio(media.AudioUnit{
								Arrival: cfg.Clock(),
								PTS:     pts,
								Payload: frame,
							})
						}
					}
				}
			}
		}
	}
	if audioMedi == nil && cfg.OnAudioSkipped != nil {
		if reason := skippedAudioReason(desc); reason != "" {
			cfg.OnAudioSkipped(reason)
		}
	}

	// The callback is registered with the client's internal state, so it must
	// not be registered while this function's own AfterFunc is closing the
	// client. Disarm it first; if it has already fired, the context is over.
	if !stop() {
		return ctx.Err()
	}
	if audioMedi != nil && onAudioPkt != nil {
		c.OnPacketRTP(audioMedi, audioForma, onAudioPkt)
	}
	var pushed, timedOut atomic.Bool
	started := false
	c.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
		pts, ok := c.PacketPTS(medi, pkt)
		if !ok {
			return
		}
		au, derr := dec.Decode(pkt)
		if derr != nil {
			return // more packets needed, or a lost packet: the decoder resynchronises
		}
		picture, key := pictureKind(au, params.Codec)
		// Parameter sets are taken from keyframes and from units that carry
		// no picture (some cameras send them on their own), never from a
		// picture inside a group. A stream that alternates between several
		// picture parameter sets inside a group is not supported: the
		// container holds one of each.
		if key || !picture {
			if updated, changed := mergeParams(params, au); changed {
				params = updated
				if params.Complete() {
					sink.SetParams(params)
				}
			}
		}
		if !picture {
			return // nothing to record in this unit
		}
		if !started {
			if !key || !params.Complete() {
				return
			}
			started = true
		}
		// The decode-time extractor must see the parameter sets in the
		// stream. Cameras that announce them only in the session description
		// never send them, so they are supplied here.
		forDTS := au
		if key {
			forDTS = withParams(params, au)
		}
		d, derr := dts.Extract(forDTS, pts)
		if derr != nil {
			drop("decode time: " + derr.Error())
			started = false // resume cleanly at the next keyframe
			return
		}
		pushed.Store(true)
		sink.Push(media.Unit{Arrival: cfg.Clock(), PTS: pts, DTS: d, NALUs: au, Keyframe: key})
	})

	// Armed again for the rest of the connection. Client.Close only cancels
	// the client's context and waits for it to finish, so it is safe to call
	// from here, from the watchdog below and from the deferred call above.
	stopPlaying := context.AfterFunc(ctx, c.Close)
	defer stopPlaying()

	if _, err = c.Play(nil); err != nil {
		return fail(err)
	}

	watchdog := time.AfterFunc(cfg.StartTimeout, func() {
		if !pushed.Load() {
			timedOut.Store(true)
			c.Close()
		}
	})
	defer watchdog.Stop()

	err = c.Wait()
	if ctx.Err() == nil && timedOut.Load() {
		return ErrNoPicture
	}
	return fail(err)
}

// pictureKind reports whether an access unit holds a picture and whether that
// picture is a keyframe, by the one rule the recorder and recovery share
// (spec section 6.8).
func pictureKind(au [][]byte, codec media.Codec) (picture, key bool) {
	picture = hasPicture(au, codec)
	return picture, picture && media.IsKeyframe(codec, au)
}

// hasPicture reports whether an access unit contains coded picture data.
func hasPicture(au [][]byte, codec media.Codec) bool {
	for _, n := range au {
		if len(n) == 0 {
			continue
		}
		t := media.NALUType(codec, n)
		if codec == media.H265 {
			if t <= 31 {
				return true
			}
		} else if t >= 1 && t <= 5 {
			return true
		}
	}
	return false
}

// withParams returns au with the parameter sets in front, unless au already
// carries a sequence parameter set of its own.
func withParams(p media.Params, au [][]byte) [][]byte {
	spsType := byte(7)
	if p.Codec == media.H265 {
		spsType = 33
	}
	for _, n := range au {
		if len(n) > 0 && media.NALUType(p.Codec, n) == spsType {
			return au
		}
	}
	out := make([][]byte, 0, len(au)+3)
	if p.Codec == media.H265 {
		out = append(out, p.VPS)
	}
	out = append(out, p.SPS, p.PPS)
	return append(out, au...)
}

// mergeParams returns p updated with any parameter sets found in au.
func mergeParams(p media.Params, au [][]byte) (media.Params, bool) {
	changed := false
	set := func(dst *[]byte, n []byte) {
		if !bytes.Equal(*dst, n) {
			*dst = append([]byte(nil), n...)
			changed = true
		}
	}
	for _, n := range au {
		if len(n) == 0 {
			continue
		}
		t := media.NALUType(p.Codec, n)
		if p.Codec == media.H265 {
			switch t {
			case 32:
				set(&p.VPS, n)
			case 33:
				set(&p.SPS, n)
			case 34:
				set(&p.PPS, n)
			}
			continue
		}
		switch t {
		case 7:
			set(&p.SPS, n)
		case 8:
			set(&p.PPS, n)
		}
	}
	return p, changed
}

// skippedAudioReason reports why an audio track in desc was not set up, or ""
// when the session offers no audio media.
func skippedAudioReason(desc *description.Session) string {
	var fG711 *format.G711
	if desc.FindFormat(&fG711) != nil {
		return "audio not recorded: G.711"
	}
	for _, m := range desc.Medias {
		if m.Type == description.MediaTypeAudio && len(m.Formats) > 0 {
			return "audio not recorded: " + m.Formats[0].Codec()
		}
	}
	return ""
}
