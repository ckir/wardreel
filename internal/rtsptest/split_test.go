package rtsptest

import (
	"bytes"
	"testing"

	"github.com/ckir/wardreel/internal/media"
)

func TestSplitAnnexB(t *testing.T) {
	buf := []byte{0, 0, 0, 1, 0x09, 0xf0, 0, 0, 1, 0x67, 0xaa, 0, 0, 0, 1, 0x65, 0xbb, 0xcc}
	got := splitAnnexB(buf)
	want := [][]byte{{0x09, 0xf0}, {0x67, 0xaa}, {0x65, 0xbb, 0xcc}}
	if len(got) != len(want) {
		t.Fatalf("got %d NAL units, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Errorf("unit %d = %x, want %x", i, got[i], want[i])
		}
	}
}

func TestSplitAccessUnitsAtDelimiters(t *testing.T) {
	nalus := [][]byte{{0x09}, {0x67}, {0x68}, {0x65}, {0x09}, {0x41}, {0x09}, {0x41}}
	aus := splitAccessUnits(nalus, media.H264)
	if len(aus) != 3 || len(aus[0]) != 3 || len(aus[1]) != 1 {
		t.Fatalf("got %d access units (first has %d NAL units), want 3 (first with 3)", len(aus), len(aus[0]))
	}
	for _, au := range aus {
		for _, n := range au {
			if n[0]&0x1f == 9 {
				t.Fatal("delimiter was not removed")
			}
		}
	}
}

func TestH265DelimiterType(t *testing.T) {
	if !isDelimiter([]byte{35 << 1, 1}, media.H265) {
		t.Fatal("H265 NAL unit type 35 not recognised as a delimiter")
	}
	if isDelimiter([]byte{19 << 1, 1}, media.H265) {
		t.Fatal("H265 IDR recognised as a delimiter")
	}
}
