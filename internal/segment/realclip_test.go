package segment

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/testclip"
)

// accessUnits splits an Annex-B file with an access unit delimiter before
// every picture into access units of NAL units, delimiters left out.
func accessUnits(t *testing.T, path string, codec media.Codec) [][][]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var nalus [][]byte
	start := -1
	for i := 0; i+3 <= len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			if start >= 0 {
				end := i
				if end > start && b[end-1] == 0 {
					end--
				}
				nalus = append(nalus, b[start:end])
			}
			start = i + 3
			i += 2
		}
	}
	nalus = append(nalus, b[start:])
	aud := byte(9)
	if codec == media.H265 {
		aud = 35
	}
	var aus [][][]byte
	for _, n := range nalus {
		if media.NALUType(codec, n) == aud {
			aus = append(aus, nil)
			continue
		}
		aus[len(aus)-1] = append(aus[len(aus)-1], n)
	}
	return aus
}

// recordClip writes a real clip through the writer, one group per keyframe,
// as ingest and the ring buffer would hand it over, into one file.
func recordClip(t *testing.T, codec media.Codec, o testclip.CodedOptions) Info {
	t.Helper()
	clip := testclip.MakeCoded(t, codec, o)
	aus := accessUnits(t, clip.Path, codec)
	if len(aus) != len(clip.Times) {
		t.Fatalf("%d access units, %d times", len(aus), len(clip.Times))
	}
	p := media.Params{Codec: codec}
	for _, n := range aus[0] {
		switch typ := media.NALUType(codec, n); {
		case codec == media.H264 && typ == 7, codec == media.H265 && typ == 33:
			p.SPS = n
		case codec == media.H264 && typ == 8, codec == media.H265 && typ == 34:
			p.PPS = n
		case codec == media.H265 && typ == 32:
			p.VPS = n
		}
	}
	base := clip.Times[0].DTS
	units := make([]media.Unit, len(aus))
	for i, au := range aus {
		d, pt := clip.Times[i].DTS-base, clip.Times[i].PTS-base
		units[i] = media.Unit{Arrival: ticks(d), PTS: pt, DTS: d, NALUs: au, Keyframe: media.IsKeyframe(codec, au)}
	}
	w, infos := newWriter(t, time.Hour)
	for i := 0; i < len(units); {
		j := i + 1
		for j < len(units) && !units[j].Keyframe {
			j++
		}
		next, has := int64(0), j < len(units)
		if has {
			next = units[j].DTS
		}
		if err := w.WriteGOP(p, units[i:j], next, has); err != nil {
			t.Fatal(err)
		}
		i = j
	}
	closeWriter(t, w)
	if len(*infos) != 1 {
		t.Fatalf("%d files, want 1", len(*infos))
	}
	return (*infos)[0]
}

// A file rebuilt from its contents gets, byte for byte, the index a normal
// close gives it (spec section 6.8), for real H.264 and H.265 video with
// B-frames, and for a clip of keyframes only, whose fragments carry no
// per-picture flags.
func TestRebuiltIndexEqualsTheNormalOneForRealVideo(t *testing.T) {
	cases := []struct {
		name  string
		codec media.Codec
		o     testclip.CodedOptions
	}{
		{"H.264 with B-frames", media.H264, testclip.CodedOptions{Seconds: 3, GOP: 10, BFrames: 2}},
		{"H.265 with B-frames", media.H265, testclip.CodedOptions{Seconds: 3, GOP: 10, BFrames: 2}},
		{"H.264 keyframes only", media.H264, testclip.CodedOptions{Seconds: 2, GOP: 1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			info := recordClip(t, c.codec, c.o)
			want, err := BuildIndex(info.Record, 0)
			if err != nil {
				t.Fatal(err)
			}
			got, err := Classify(info.Path)
			if err != nil {
				t.Fatal(err)
			}
			if got.Class != ClassOpen || len(got.Mismatches) != 0 {
				t.Fatalf("%v, mismatches %v", got, got.Mismatches)
			}
			idx, err := BuildIndex(got.Record, 0)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(idx, want) {
				t.Fatalf("rebuilt index (%d bytes) differs from the normal one (%d bytes)", len(idx), len(want))
			}
			// And it is the index of the video: FFmpeg reads every picture
			// back, in order, once finalised.
			if err := Finalise(info.Path, info.Record); err != nil {
				t.Fatal(err)
			}
			nums := testclip.Numbers(t, info.Path)
			for k, n := range nums {
				if n != k {
					t.Fatalf("picture %d carries number %d; numbers %v", k, n, nums)
				}
			}
			if len(nums) != c.o.Seconds*10 {
				t.Fatalf("%d pictures, want %d", len(nums), c.o.Seconds*10)
			}
		})
	}
}
