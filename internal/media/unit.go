// Package media holds the types shared by every stage of the video pipeline.
package media

import (
	"bytes"
	"time"
)

// Codec identifies a video codec.
type Codec int

// Supported codecs.
const (
	H264 Codec = iota + 1
	H265
)

func (c Codec) String() string {
	switch c {
	case H264:
		return "h264"
	case H265:
		return "h265"
	}
	return "unknown"
}

// ClockRate is the timescale of PTS and DTS: 90 kHz, the RTP video clock.
const ClockRate = 90000

// Params are the parameter sets a decoder or muxer needs before the first frame.
type Params struct {
	Codec Codec
	VPS   []byte // H265 only
	SPS   []byte
	PPS   []byte
}

// Complete reports whether every parameter set the codec needs is present.
func (p Params) Complete() bool {
	switch p.Codec {
	case H264:
		return len(p.SPS) > 0 && len(p.PPS) > 0
	case H265:
		return len(p.VPS) > 0 && len(p.SPS) > 0 && len(p.PPS) > 0
	}
	return false
}

// Equal reports whether two parameter sets are byte-identical.
func (p Params) Equal(o Params) bool {
	return p.Codec == o.Codec && bytes.Equal(p.VPS, o.VPS) &&
		bytes.Equal(p.SPS, o.SPS) && bytes.Equal(p.PPS, o.PPS)
}

// Unit is one access unit (one coded picture) as received from a camera.
type Unit struct {
	Arrival  time.Duration // server monotonic clock at arrival
	PTS      int64         // presentation time, ClockRate units, from RTP
	DTS      int64         // decode time, ClockRate units
	NALUs    [][]byte
	Keyframe bool
}

// Size is the payload size in bytes.
func (u Unit) Size() int {
	n := 0
	for _, nalu := range u.NALUs {
		n += len(nalu)
	}
	return n
}
