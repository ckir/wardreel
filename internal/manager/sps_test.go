package manager

import (
	"bytes"
	"os"
	"testing"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/testclip"
)

func splitAnnexBNALUs(raw []byte) [][]byte {
	var out [][]byte
	start := -1
	for i := 0; i < len(raw); {
		if i+2 < len(raw) && raw[i] == 0 && raw[i+1] == 0 {
			scLen := 0
			if raw[i+2] == 1 {
				scLen = 3
			} else if i+3 < len(raw) && raw[i+2] == 0 && raw[i+3] == 1 {
				scLen = 4
			}
			if scLen > 0 {
				if start >= 0 && start < i {
					out = append(out, bytes.TrimRight(raw[start:i], "\x00"))
				}
				i += scLen
				start = i
				continue
			}
		}
		i++
	}
	if start >= 0 && start < len(raw) {
		out = append(out, raw[start:])
	}
	return out
}

func firstSPSFromClip(t *testing.T, codec media.Codec) []byte {
	t.Helper()
	raw, err := os.ReadFile(testclip.Make(t, codec))
	if err != nil {
		t.Fatalf("read clip: %v", err)
	}
	spsType := byte(7)
	if codec == media.H265 {
		spsType = 33
	}
	for _, nalu := range splitAnnexBNALUs(raw) {
		if len(nalu) > 0 && media.NALUType(codec, nalu) == spsType {
			return nalu
		}
	}
	t.Fatalf("no SPS found in %s test clip", codec)
	return nil
}

func TestParseSPSDimensions(t *testing.T) {
	if w, h, ok := parseSPSDimensions(media.Params{Codec: media.H264}); ok || w != 0 || h != 0 {
		t.Fatalf("empty H264 SPS = (%d, %d, %v), want (0, 0, false)", w, h, ok)
	}
	if w, h, ok := parseSPSDimensions(media.Params{Codec: media.H265, SPS: []byte{0xff, 0x00, 0x01}}); ok || w != 0 || h != 0 {
		t.Fatalf("invalid H265 SPS = (%d, %d, %v), want (0, 0, false)", w, h, ok)
	}
	if w, h, ok := parseSPSDimensions(media.Params{Codec: 0, SPS: []byte{1, 2, 3}}); ok || w != 0 || h != 0 {
		t.Fatalf("unknown codec SPS = (%d, %d, %v), want (0, 0, false)", w, h, ok)
	}

	for _, codec := range []media.Codec{media.H264, media.H265} {
		sps := firstSPSFromClip(t, codec)
		w, h, ok := parseSPSDimensions(media.Params{Codec: codec, SPS: sps})
		if !ok || w != 320 || h != 180 {
			t.Fatalf("%s parseSPSDimensions = (%d, %d, %v), want (320, 180, true)", codec, w, h, ok)
		}
	}
}
