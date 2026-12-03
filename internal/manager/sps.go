package manager

import (
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"

	"github.com/ckir/wardreel/internal/media"
)

// parseSPSDimensions extracts video width and height from H.264 or H.265 SPS
// bytes in p. Invalid, unsupported, or empty parameter sets return (0, 0, false).
func parseSPSDimensions(p media.Params) (width, height int, ok bool) {
	defer func() {
		if recover() != nil {
			width, height, ok = 0, 0, false
		}
	}()
	if len(p.SPS) == 0 {
		return 0, 0, false
	}
	switch p.Codec {
	case media.H264:
		var sps h264.SPS
		if err := sps.Unmarshal(p.SPS); err != nil {
			return 0, 0, false
		}
		w, h := sps.Width(), sps.Height()
		if w <= 0 || h <= 0 {
			return 0, 0, false
		}
		return w, h, true
	case media.H265:
		var sps h265.SPS
		if err := sps.Unmarshal(p.SPS); err != nil {
			return 0, 0, false
		}
		w, h := sps.Width(), sps.Height()
		if w <= 0 || h <= 0 {
			return 0, 0, false
		}
		return w, h, true
	default:
		return 0, 0, false
	}
}
