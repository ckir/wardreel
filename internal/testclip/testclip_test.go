package testclip

import (
	"bytes"
	"os"
	"testing"

	"github.com/ckir/wardreel/internal/media"
)

func TestMakeWritesAnnexB(t *testing.T) {
	for _, codec := range []media.Codec{media.H264, media.H265} {
		path := Make(t, codec)
		if got := PixelFormat(t, path); got != "yuv420p" {
			t.Fatalf("%v: pixel format %q, want yuv420p as a camera sends", codec, got)
		}
		buf, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(buf) < 1000 {
			t.Fatalf("%v: clip is only %d bytes", codec, len(buf))
		}
		if !bytes.HasPrefix(buf, []byte{0, 0, 0, 1}) && !bytes.HasPrefix(buf, []byte{0, 0, 1}) {
			t.Fatalf("%v: clip does not begin with an Annex-B start code", codec)
		}
	}
}
