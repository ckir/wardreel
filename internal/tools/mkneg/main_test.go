package main

import (
	"os"
	"path/filepath"
	"testing"

	amp4 "github.com/abema/go-mp4"

	"github.com/ckir/wardreel/internal/media"
	"github.com/ckir/wardreel/internal/testclip"
)

// The controls are checked with a third-party MP4 parser and FFmpeg, not
// with this tool's own box walker.
func TestControlsAreBrokenAsDescribed(t *testing.T) {
	c := testclip.MakeCoded(t, media.H264, testclip.CodedOptions{Seconds: 3})
	prefix := filepath.Join(t.TempDir(), "neg")
	if _, err := run(c.MP4, prefix); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(prefix + "-emptystss.mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stbl := amp4.BoxPath{amp4.BoxTypeMoov(), amp4.BoxTypeTrak(), amp4.BoxTypeMdia(), amp4.BoxTypeMinf(), amp4.BoxTypeStbl()}
	got, err := amp4.ExtractBoxWithPayload(f, nil, append(stbl, amp4.BoxTypeStss()))
	if err != nil || len(got) != 1 {
		t.Fatalf("stss: %d boxes, %v", len(got), err)
	}
	if n := got[0].Payload.(*amp4.Stss).EntryCount; n != 0 {
		t.Fatalf("keyframe table has %d entries, want 0", n)
	}
	if n := testclip.Numbers(t, prefix+"-emptystss.mp4"); len(n) != 30 || n[0] != 0 {
		t.Fatalf("empty keyframe table: %d pictures, first %v; want 30 pictures from 0", len(n), n[:1])
	}

	if n := testclip.Numbers(t, c.MP4); n[0] != 0 {
		t.Fatalf("input starts at picture %d, want 0", n[0])
	}
	if n := testclip.Numbers(t, prefix+"-elst2.mp4"); n[0] != 2 {
		t.Fatalf("late edit list: first picture shown is %d, want 2", n[0])
	}
}

func TestInputThatIsNotAnMP4IsRefused(t *testing.T) {
	in := filepath.Join(t.TempDir(), "x.mp4")
	if err := os.WriteFile(in, []byte("not an mp4 at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := run(in, in); err == nil {
		t.Fatal("no error for a file that is not an MP4")
	}
}
