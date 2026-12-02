package testclip

import (
	"path/filepath"
	"testing"

	"github.com/ckir/wardreel/internal/media"
)

func checkCoded(t *testing.T, codec media.Codec, bframes int) {
	t.Helper()
	c := MakeCoded(t, codec, CodedOptions{Seconds: 2, BFrames: bframes})
	const want = 20
	nums := Numbers(t, filepath.Join(filepath.Dir(c.Path), "clip.mp4"))
	if len(nums) != want {
		t.Fatalf("pictures = %d, want %d", len(nums), want)
	}
	for i, n := range nums {
		if n != i {
			t.Fatalf("picture %d carries number %d; numbers = %v", i, n, nums)
		}
	}
	if len(c.Times) != want {
		t.Fatalf("times = %d, want one per access unit (%d)", len(c.Times), want)
	}
	reordered := false
	for _, x := range c.Times {
		if x.PTS != x.DTS {
			reordered = true
		}
	}
	if reordered != (bframes > 0) {
		t.Errorf("PTS differs from DTS somewhere = %v with %d B-frames; times = %v", reordered, bframes, c.Times)
	}
}

func TestCodedClipWithoutBFramesIsNumberedFromZero(t *testing.T)  { checkCoded(t, media.H264, 0) }
func TestCodedH264ClipWithBFramesIsNumberedFromZero(t *testing.T) { checkCoded(t, media.H264, 2) }
func TestCodedH265ClipWithBFramesIsNumberedFromZero(t *testing.T) { checkCoded(t, media.H265, 2) }
