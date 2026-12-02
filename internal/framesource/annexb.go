package framesource

import (
	"bytes"
	"io"

	"github.com/ckir/wardreel/internal/media"
)

var annexBStartCode = []byte{0x00, 0x00, 0x00, 0x01}

// AnnexBWriter writes media access units as an Annex-B byte stream.
// It gates output on the first keyframe (and again after every Reset or parameter
// set change) and prepends the codec parameter sets before that keyframe.
type AnnexBWriter struct {
	w          io.Writer
	sentParams bool
	lastParams media.Params
}

// NewAnnexBWriter returns an AnnexBWriter writing to w.
func NewAnnexBWriter(w io.Writer) *AnnexBWriter {
	return &AnnexBWriter{w: w}
}

// Reset marks parameter sets as unsent so the writer waits for the next keyframe
// and emits parameter sets again before resuming output.
func (a *AnnexBWriter) Reset() {
	a.sentParams = false
}

// WriteUnit writes u in Annex-B format. If parameter sets have not yet been sent
// (or have changed since the last write), non-keyframe units are dropped and
// parameter sets are written immediately before the next keyframe.
func (a *AnnexBWriter) WriteUnit(p media.Params, u media.Unit) error {
	if !a.sentParams || !p.Equal(a.lastParams) {
		if !u.Keyframe || !p.Complete() {
			return nil
		}
		if err := a.writeParams(p); err != nil {
			return err
		}
		a.sentParams = true
		a.lastParams = cloneParams(p)
	}

	for _, nalu := range u.NALUs {
		if len(nalu) == 0 {
			continue
		}
		if err := a.writeNALU(nalu); err != nil {
			return err
		}
	}
	return nil
}

func (a *AnnexBWriter) writeParams(p media.Params) error {
	switch p.Codec {
	case media.H265:
		for _, ps := range [][]byte{p.VPS, p.SPS, p.PPS} {
			if len(ps) > 0 {
				if err := a.writeNALU(ps); err != nil {
					return err
				}
			}
		}
	case media.H264:
		for _, ps := range [][]byte{p.SPS, p.PPS} {
			if len(ps) > 0 {
				if err := a.writeNALU(ps); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (a *AnnexBWriter) writeNALU(nalu []byte) error {
	if _, err := a.w.Write(annexBStartCode); err != nil {
		return err
	}
	_, err := a.w.Write(nalu)
	return err
}

func cloneParams(p media.Params) media.Params {
	return media.Params{
		Codec: p.Codec,
		VPS:   bytes.Clone(p.VPS),
		SPS:   bytes.Clone(p.SPS),
		PPS:   bytes.Clone(p.PPS),
	}
}
