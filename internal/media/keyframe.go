package media

// NALUType returns the type of a NAL unit for the codec. The unit must not be
// empty.
func NALUType(codec Codec, n []byte) byte {
	if codec == H265 {
		return (n[0] >> 1) & 0x3f
	}
	return n[0] & 0x1f
}

// IsKeyframe reports whether an access unit is a keyframe: for H.264 a unit
// holding an IDR slice (NAL unit type 5), for H.265 one holding a BLA, IDR or
// CRA slice (types 16 to 21). This is the one rule the recorder, ingest and
// recovery all apply (spec section 6.8). It is stricter than mediacommon's
// IsRandomAccess, which also accepts an H.264 picture after a recovery-point
// SEI and does not accept H.265 BLA pictures.
func IsKeyframe(codec Codec, au [][]byte) bool {
	for _, n := range au {
		if len(n) == 0 {
			continue
		}
		t := NALUType(codec, n)
		if codec == H265 {
			if t >= 16 && t <= 21 {
				return true
			}
		} else if t == 5 {
			return true
		}
	}
	return false
}
