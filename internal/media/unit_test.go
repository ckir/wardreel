package media

import "testing"

func TestParamsComplete(t *testing.T) {
	cases := []struct {
		name string
		p    Params
		want bool
	}{
		{"h264 with both", Params{Codec: H264, SPS: []byte{1}, PPS: []byte{2}}, true},
		{"h264 without pps", Params{Codec: H264, SPS: []byte{1}}, false},
		{"h265 with all three", Params{Codec: H265, VPS: []byte{1}, SPS: []byte{2}, PPS: []byte{3}}, true},
		{"h265 without vps", Params{Codec: H265, SPS: []byte{2}, PPS: []byte{3}}, false},
		{"no codec", Params{SPS: []byte{1}, PPS: []byte{2}}, false},
	}
	for _, c := range cases {
		if got := c.p.Complete(); got != c.want {
			t.Errorf("%s: Complete() = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestParamsEqual(t *testing.T) {
	a := Params{Codec: H264, SPS: []byte{1, 2}, PPS: []byte{3}}
	b := Params{Codec: H264, SPS: []byte{1, 2}, PPS: []byte{3}}
	if !a.Equal(b) {
		t.Fatal("identical parameters reported as different")
	}
	b.PPS = []byte{4}
	if a.Equal(b) {
		t.Fatal("different PPS reported as equal")
	}
	b = a
	b.Codec = H265
	if a.Equal(b) {
		t.Fatal("different codecs reported as equal")
	}
}

func TestUnitSize(t *testing.T) {
	u := Unit{NALUs: [][]byte{make([]byte, 3), make([]byte, 5)}}
	if u.Size() != 8 {
		t.Fatalf("Size() = %d, want 8", u.Size())
	}
}

func TestCodecString(t *testing.T) {
	if H264.String() != "h264" || H265.String() != "h265" || Codec(0).String() != "unknown" {
		t.Fatal("unexpected codec names")
	}
}

// Every parameter set counts: a camera that changes resolution sends a new
// SPS (and, for H.265, VPS) while the PPS may stay the same.
func TestParamsEqualComparesEverySet(t *testing.T) {
	a := Params{Codec: H265, VPS: []byte{1}, SPS: []byte{2}, PPS: []byte{3}}
	for name, b := range map[string]Params{
		"VPS": {Codec: H265, VPS: []byte{9}, SPS: []byte{2}, PPS: []byte{3}},
		"SPS": {Codec: H265, VPS: []byte{1}, SPS: []byte{9}, PPS: []byte{3}},
		"PPS": {Codec: H265, VPS: []byte{1}, SPS: []byte{2}, PPS: []byte{9}},
	} {
		if a.Equal(b) {
			t.Errorf("a different %s reported as equal", name)
		}
	}
}

func TestParamsCompleteNeedsEverySet(t *testing.T) {
	for name, p := range map[string]Params{
		"h264 without sps": {Codec: H264, PPS: []byte{2}},
		"h265 without sps": {Codec: H265, VPS: []byte{1}, PPS: []byte{3}},
		"h265 without pps": {Codec: H265, VPS: []byte{1}, SPS: []byte{2}},
	} {
		if p.Complete() {
			t.Errorf("%s reported as complete", name)
		}
	}
}
