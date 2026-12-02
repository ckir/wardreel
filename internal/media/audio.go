package media

import (
	"bytes"
	"time"
)

// AudioCodec identifies an audio codec that wardreel can store in fMP4
// unmodified (decision 0002).
type AudioCodec int

// Supported audio codecs.
const (
	AudioNone AudioCodec = iota
	AAC
	Opus
)

func (c AudioCodec) String() string {
	switch c {
	case AudioNone:
		return "none"
	case AAC:
		return "aac"
	case Opus:
		return "opus"
	}
	return "unknown"
}

// AudioParams describe the audio track of a camera stream.
type AudioParams struct {
	Codec      AudioCodec
	SampleRate int    // RTP clock rate (e.g. 48000 for Opus, AudioSpecificConfig rate for AAC)
	Channels   int    // channel count
	Config     []byte // marshalled MPEG-4 AudioSpecificConfig for AAC; nil for Opus
}

// Complete reports whether the audio parameters are usable for muxing.
func (p AudioParams) Complete() bool {
	if p.SampleRate <= 0 || p.Channels <= 0 {
		return false
	}
	switch p.Codec {
	case AAC:
		return len(p.Config) > 0
	case Opus:
		return true
	}
	return false
}

// Equal reports whether two audio parameter sets are identical.
func (p AudioParams) Equal(o AudioParams) bool {
	return p.Codec == o.Codec && p.SampleRate == o.SampleRate &&
		p.Channels == o.Channels && bytes.Equal(p.Config, o.Config)
}

// AudioUnit is one coded audio access unit (one AAC frame or one Opus packet).
type AudioUnit struct {
	Arrival time.Duration // server monotonic clock at arrival
	PTS     int64         // presentation time, AudioParams.SampleRate units, from RTP
	Payload []byte
}

// Size is the payload size in bytes.
func (u AudioUnit) Size() int { return len(u.Payload) }
