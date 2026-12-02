package media

import "testing"

// nal makes a NAL unit whose header carries the given type.
func nal(codec Codec, typ byte) []byte {
	if codec == H265 {
		return []byte{typ << 1, 1, 0xAA}
	}
	return []byte{0x60 | typ, 0xAA}
}

// The rule of spec section 6.8: an H.264 picture is a keyframe if it is an
// IDR picture; an H.265 picture if it is an IDR, CRA or BLA picture. The
// recorder, ingest and recovery must all apply this one rule, or a rebuilt
// index differs from the one written at close.
func TestIsKeyframeFollowsTheSpecRule(t *testing.T) {
	cases := []struct {
		name  string
		codec Codec
		types []byte
		want  bool
	}{
		{"H.264 IDR slice", H264, []byte{5}, true},
		{"H.264 IDR after SPS, PPS and SEI", H264, []byte{7, 8, 6, 5}, true},
		{"H.264 non-IDR slice", H264, []byte{1}, false},
		// A recovery-point SEI makes mediacommon's IsRandomAccess say yes;
		// the spec counts only IDR pictures.
		{"H.264 non-IDR slice after an SEI", H264, []byte{6, 1}, false},
		{"H.264 parameter sets only", H264, []byte{7, 8}, false},
		{"H.265 BLA_W_LP", H265, []byte{16}, true},
		{"H.265 BLA_W_RADL", H265, []byte{17}, true},
		{"H.265 BLA_N_LP", H265, []byte{18}, true},
		{"H.265 IDR_W_RADL", H265, []byte{19}, true},
		{"H.265 IDR_N_LP", H265, []byte{20}, true},
		{"H.265 CRA", H265, []byte{21}, true},
		{"H.265 reserved IRAP 22", H265, []byte{22}, false},
		{"H.265 trailing picture", H265, []byte{1}, false},
		{"H.265 RASL picture", H265, []byte{8}, false},
		{"H.265 parameter sets then CRA", H265, []byte{32, 33, 34, 21}, true},
		{"H.265 parameter sets only", H265, []byte{32, 33, 34}, false},
	}
	for _, c := range cases {
		au := make([][]byte, len(c.types))
		for i, typ := range c.types {
			au[i] = nal(c.codec, typ)
		}
		if got := IsKeyframe(c.codec, au); got != c.want {
			t.Errorf("%s: IsKeyframe = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestIsKeyframeSkipsEmptyUnits(t *testing.T) {
	if IsKeyframe(H264, [][]byte{{}, nal(H264, 5)}) != true {
		t.Fatal("an empty NAL unit before the IDR slice hid it")
	}
	if IsKeyframe(H264, [][]byte{{}}) {
		t.Fatal("an empty NAL unit counted as a keyframe")
	}
}

func TestNALUType(t *testing.T) {
	if got := NALUType(H264, []byte{0x65}); got != 5 {
		t.Errorf("H.264 0x65: type %d, want 5", got)
	}
	if got := NALUType(H265, []byte{0x2A, 0x01}); got != 21 {
		t.Errorf("H.265 0x2A: type %d, want 21", got)
	}
}
